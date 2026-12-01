package processor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"kx-inner-processor/internal/config"
	"kx-inner-processor/internal/machine"
)

// 回写列的压缩方式：加列时指定；已有列不一致时启动时改过来（只影响之后落盘的数据）。
const (
	compressAlgo  = "zstd"
	compressLevel = "high"
)

// selfTestTable 自检用的临时子表，不带子表前缀，不会被当成炉台处理，自检完即删除。
const selfTestTable = "zz_inner_selftest"

// sourceRow 是从子表读出的一行。
type sourceRow struct {
	ts      int64 // 库精度的整数时间戳
	state   any
	furnace sql.NullString
	crystal sql.NullString
	isFirst sql.NullInt64
	capture any   // 上位机时间
	vals    []any // 抄进晶棒台账的源列（ledger.values），与 crystalValues 一一对应，只有 fetch 读
}

func (r *sourceRow) dest() []any {
	return []any{&r.ts, &r.state, &r.furnace, &r.crystal, &r.isFirst, &r.capture}
}

// code 是这一行归一化后的工步号。
func (r sourceRow) code() string { return machine.Normalize(r.state) }

// captureText 是这一行的上位机时间，写进台账；超长截断。
func (r sourceRow) captureText() string {
	if r.capture == nil {
		return ""
	}
	s := strings.TrimSpace(text(r.capture))
	return s[:min(len(s), captureLength)]
}

// columnsSQL 是读取 sourceRow 的列：ts、工步号、三个回写列、上位机时间。
// 列不存在时（试算模式下还没加回写列、没有上位机时间列）读 NULL。
func (p *Processor) columnsSQL() string {
	col := func(name string) string {
		if !p.columns[name] {
			return "NULL"
		}
		return quote(name)
	}
	c := p.cfg.Columns
	return fmt.Sprintf("CAST(ts AS BIGINT), %s, %s, %s, %s, %s",
		quote(c.State), col(c.FurnaceNo), col(c.CrystalNo), col(c.IsFirst), col(c.CaptureTime))
}

// valueColumnsSQL 是抄进晶棒台账的源列（ledger.values 的 source），源列不存在时读 NULL。
func (p *Processor) valueColumnsSQL() string {
	cols := make([]string, 0, len(p.crystalValues()))
	for _, v := range p.crystalValues() {
		if p.columns[v.Source] {
			cols = append(cols, quote(v.Source))
		} else {
			cols = append(cols, "NULL")
		}
	}
	return strings.Join(cols, ", ")
}

// matches 判断库里已有的值是否与计算结果一致，一致则不必回写。空缺段的号为空，对应库里的 NULL。
func (r sourceRow) matches(res machine.Result) bool {
	return sameText(r.furnace, res.FurnaceNo) && sameText(r.crystal, res.CrystalNo) &&
		r.isFirst.Valid && r.isFirst.Int64 == boolInt(res.IsFirst)
}

func sameText(v sql.NullString, s string) bool {
	if s == "" {
		return !v.Valid || v.String == ""
	}
	return v.Valid && v.String == s
}

// output 是要回写的一行。
type output struct {
	ts  int64
	res machine.Result
}

func (p *Processor) exec(ctx context.Context, query string) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	_, err := p.db.ExecContext(ctx, query)
	return err
}

func (p *Processor) queryRow(ctx context.Context, query string, dest ...any) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return p.db.QueryRowContext(ctx, query).Scan(dest...)
}

func (p *Processor) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return p.db.PingContext(ctx)
}

// prepare 读取库精度、检查超级表的列、补上回写的列，并自检 TDengine 是否支持部分列更新。
func (p *Processor) prepare(ctx context.Context) error {
	q := fmt.Sprintf("SELECT `precision` FROM information_schema.ins_databases WHERE name = '%s'", p.database)
	if err := p.queryRow(ctx, q, &p.precision); err != nil {
		return fmt.Errorf("查询库 %s 的时间精度: %w", p.database, err)
	}

	columns, compression, tagCount, err := p.describe(ctx, p.stable)
	if err != nil {
		return err
	}
	p.columns = columns
	cols := p.cfg.Columns
	if !columns[cols.State] {
		return fmt.Errorf("超级表 %s 没有工步号列 %s", p.stable, cols.State)
	}
	if cols.Queue != "" && !columns[cols.Queue] {
		return fmt.Errorf("超级表 %s 没有数据来源列 %s（不区分实时/补发时把 columns.queue 设为空）", p.stable, cols.Queue)
	}
	for _, c := range []struct{ name, typ string }{
		{cols.FurnaceNo, "VARCHAR(64)"}, {cols.CrystalNo, "VARCHAR(64)"}, {cols.IsFirst, "TINYINT"},
	} {
		want := compressAlgo + "/" + compressLevel
		clause := fmt.Sprintf("COMPRESS '%s' LEVEL '%s'", compressAlgo, compressLevel)
		switch {
		case columns[c.name] && (compression[c.name] == "" || compression[c.name] == want):
			// 已有且压缩方式一致（老版本 DESCRIBE 不返回压缩信息时不处理）
		case p.opts.DryRun:
			p.log.Info("试算模式：回写列需要添加或修改压缩方式，正式运行时处理", "column", c.name, "compress", compression[c.name])
		case columns[c.name]:
			if err := p.exec(ctx, fmt.Sprintf("ALTER STABLE %s MODIFY COLUMN %s %s", p.stable, quote(c.name), clause)); err != nil {
				p.log.Warn("修改回写列的压缩方式失败，沿用原设置", "column", c.name, "compress", compression[c.name], "error", err)
				continue
			}
			p.log.Info("已修改回写列的压缩方式", "column", c.name, "from", compression[c.name], "to", want)
		default:
			if err := p.exec(ctx, fmt.Sprintf("ALTER STABLE %s ADD COLUMN %s %s %s", p.stable, quote(c.name), c.typ, clause)); err != nil {
				return fmt.Errorf("给超级表 %s 添加列 %s: %w", p.stable, c.name, err)
			}
			columns[c.name] = true
			p.log.Info("已给超级表添加列", "column", c.name, "type", c.typ, "compress", want)
		}
	}
	if cols.CaptureTime != "" && !columns[cols.CaptureTime] {
		p.log.Warn("超级表没有上位机时间列，台账的 start_capture_time / end_capture_time 写 NULL", "column", cols.CaptureTime)
	}
	if p.opts.DryRun {
		return nil
	}
	if err := p.selfTest(ctx, tagCount); err != nil {
		return err
	}
	return p.ensureLedgers(ctx)
}

// describe 返回超级表的普通列集合、各列压缩方式（"算法/级别"，TDengine 3.3 起才有）和标签个数。
func (p *Processor) describe(ctx context.Context, table string) (map[string]bool, map[string]string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	rows, err := p.db.QueryContext(ctx, "DESCRIBE "+table)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("读取超级表 %s 结构: %w", table, err)
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, nil, 0, err
	}
	columns := map[string]bool{}
	compression := map[string]string{}
	tags := 0
	values := make([]any, len(names))
	ptrs := make([]any, len(names))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, 0, err
		}
		// DESCRIBE 的列依次为 field、type、length、note（标签为 TAG），3.3 起还有 encode、compress、level
		if len(values) > 3 && strings.EqualFold(strings.TrimSpace(text(values[3])), "TAG") {
			tags++
			continue
		}
		name := text(values[0])
		columns[name] = true
		if len(values) > 6 {
			compression[name] = text(values[5]) + "/" + text(values[6])
		}
	}
	return columns, compression, tags, rows.Err()
}

// selfTest 在临时子表上验证：同一时间戳只写部分列时，其余列保留原值（TDengine 3.x 的部分列更新）。
// 本程序靠这一点把三列回写到网关写入的行上；不支持时直接拒绝运行，以免冲掉原始数据。
func (p *Processor) selfTest(ctx context.Context, tagCount int) error {
	table := p.database + "." + quote(selfTestTable)
	tags := strings.TrimSuffix(strings.Repeat("NULL,", tagCount), ",")
	if err := p.exec(ctx, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s USING %s TAGS (%s)", table, p.stable, tags)); err != nil {
		return fmt.Errorf("自检：创建临时子表 %s: %w", table, err)
	}
	defer func() {
		if err := p.exec(context.WithoutCancel(ctx), "DROP TABLE IF EXISTS "+table); err != nil {
			p.log.Warn("自检：删除临时子表失败，可手动删除", "table", table, "error", err)
		}
	}()

	cols := p.cfg.Columns
	ts := p.fromTime(time.Now().Add(-time.Hour))
	steps := []string{
		fmt.Sprintf("INSERT INTO %s (ts, %s) VALUES (%d, 'selftest')", table, quote(cols.FurnaceNo), ts),
		fmt.Sprintf("INSERT INTO %s (ts, %s) VALUES (%d, 1)", table, quote(cols.IsFirst), ts),
	}
	for _, s := range steps {
		if err := p.exec(ctx, s); err != nil {
			return fmt.Errorf("自检：写入临时子表: %w", err)
		}
	}
	var furnace sql.NullString
	var isFirst sql.NullInt64
	q := fmt.Sprintf("SELECT %s, %s FROM %s WHERE ts = %d", quote(cols.FurnaceNo), quote(cols.IsFirst), table, ts)
	if err := p.queryRow(ctx, q, &furnace, &isFirst); err != nil {
		return fmt.Errorf("自检：读回临时子表: %w", err)
	}
	if furnace.String != "selftest" || isFirst.Int64 != 1 {
		return errors.New("自检失败：TDengine 同一时间戳只写部分列时没有保留其余列（不支持部分列更新），为免冲掉原始数据，拒绝运行")
	}
	return nil
}

// listTables 列出超级表下以子表前缀开头的子表，以及它们的 device_id、device_ip 标签（写进台账）。
func (p *Processor) listTables(ctx context.Context) ([]string, map[string]tagInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	q := fmt.Sprintf("SELECT table_name FROM information_schema.ins_tables WHERE db_name = '%s' AND stable_name = '%s'",
		p.database, p.cfg.TDengine.SuperTable)
	rows, err := p.db.QueryContext(ctx, q)
	if err != nil {
		return nil, nil, fmt.Errorf("列出子表: %w", err)
	}
	defer rows.Close()
	var tables []string
	tags := map[string]tagInfo{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, nil, err
		}
		if strings.HasPrefix(name, p.cfg.TDengine.TablePrefix) && name != selfTestTable && config.ValidIdentifier(name) {
			tables = append(tables, name)
			// 没有 device_ip 标签时按子表名推出 IP：opc_10_65_111_4 -> 10.65.111.4
			tags[name] = tagInfo{deviceIP: strings.ReplaceAll(strings.TrimPrefix(name, p.cfg.TDengine.TablePrefix), "_", ".")}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	sort.Strings(tables)

	q = fmt.Sprintf("SELECT table_name, tag_name, tag_value FROM information_schema.ins_tags WHERE db_name = '%s' AND stable_name = '%s' AND table_name LIKE '%s%%'",
		p.database, p.cfg.TDengine.SuperTable, p.cfg.TDengine.TablePrefix)
	tagRows, err := p.db.QueryContext(ctx, q)
	if err != nil {
		return nil, nil, fmt.Errorf("读取子表标签: %w", err)
	}
	defer tagRows.Close()
	for tagRows.Next() {
		var name, tag string
		var value any
		if err := tagRows.Scan(&name, &tag, &value); err != nil {
			return nil, nil, err
		}
		info, ok := tags[name]
		if !ok || value == nil {
			continue
		}
		switch tag {
		case "device_id":
			info.deviceID = text(value)
		case "device_ip":
			info.deviceIP = text(value)
		}
		tags[name] = info
	}
	return tables, tags, tagRows.Err()
}

// fetch 读取进度之后的一批实时行，按时间升序。
func (p *Processor) fetch(ctx context.Context, table string, cursor int64) ([]sourceRow, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	// 另外读要抄进晶棒台账的源列
	vals := ""
	if len(p.crystalValues()) > 0 {
		vals = ", " + p.valueColumnsSQL()
	}
	q := fmt.Sprintf("SELECT %s%s FROM %s WHERE ts > %d%s ORDER BY ts LIMIT %d",
		p.columnsSQL(), vals, p.child(table), cursor, p.realtimeCond(), p.cfg.Processor.BatchSize)
	rows, err := p.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sourceRow
	for rows.Next() {
		var r sourceRow
		r.vals = make([]any, len(p.crystalValues()))
		dest := r.dest()
		for i := range r.vals {
			dest = append(dest, &r.vals[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// write 把计算结果回写到原行（同一时间戳只写三列，其余列保持不变）。
func (p *Processor) write(ctx context.Context, table string, out []output) error {
	if len(out) == 0 {
		return nil
	}
	cols := p.cfg.Columns
	head := fmt.Sprintf("INSERT INTO %s (ts, %s, %s, %s) VALUES", p.child(table),
		quote(cols.FurnaceNo), quote(cols.CrystalNo), quote(cols.IsFirst))
	var b strings.Builder
	flush := func() error {
		if b.Len() == 0 {
			return nil
		}
		err := p.exec(ctx, b.String())
		b.Reset()
		return err
	}
	for _, o := range out {
		tuple := fmt.Sprintf(" (%d,%s,%s,%d)", o.ts, quoteOrNull(o.res.FurnaceNo), quoteOrNull(o.res.CrystalNo), boolInt(o.res.IsFirst))
		if b.Len() > 0 && b.Len()+len(tuple) > maxSQLBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		if b.Len() == 0 {
			b.WriteString(head)
		}
		b.WriteString(tuple)
	}
	return flush()
}

// recoverState 没有进度记录的子表：从库里本程序回写过的最后一行恢复状态（is_first 只有本程序写，
// 空缺段也写 0，用它判断是否处理过）。最后一行炉次号为空说明停在空缺段。一行都没处理过时从 start_from 开始。
func (p *Processor) recoverState(ctx context.Context, table string) (*tableState, error) {
	var r sourceRow
	q := fmt.Sprintf("SELECT %s FROM %s WHERE %s IS NOT NULL%s ORDER BY ts DESC LIMIT 1",
		p.columnsSQL(), p.child(table), quote(p.cfg.Columns.IsFirst), p.realtimeCond())
	err := p.queryRow(ctx, q, r.dest()...)
	if errors.Is(err, sql.ErrNoRows) {
		p.log.Info("子表没有处理记录，从 start_from 开始", "table", table, "start_from", p.cfg.Processor.StartFrom)
		return &tableState{Cursor: p.startCursor}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("恢复处理进度: %w", err)
	}

	st := &machine.State{FurnaceNo: r.furnace.String, CrystalNo: r.crystal.String, IsFirst: r.isFirst.Int64 == 1}
	if err := p.recoverFlags(ctx, table, r.ts, st); err != nil {
		// 工步号列不是数值类型等情况查不出来，退化为按最后一行的工步号近似
		st.StateNo = r.code()
		st.PreStateNo = st.StateNo
		st.Ending = machine.IsEnding(st.StateNo)
		st.Stopped = machine.IsStop(st.StateNo)
		p.log.Warn("从库里精确恢复状态失败，按最后一行近似恢复", "table", table, "error", err)
	}
	switch {
	case !r.furnace.Valid || r.furnace.String == "":
		st.Stopped, st.Idle, st.IsFirst = true, true, false
	case !r.crystal.Valid || r.crystal.String == "":
		// 开炉后第一个 7 之前，或结束之后的加料段：等下一个生长工步开新晶
		st.Ending, st.IsFirst = true, false
	}
	res := st.Result()
	ledger, err := p.recoverLedger(ctx, p.tagsOf(table).deviceIP, res.FurnaceNo, res.CrystalNo)
	if err != nil {
		return nil, err
	}
	if t := p.cfg.Ledger.CrystalTable; t != "" && res.FurnaceNo != "" && ledger.FurnaceKey != 0 {
		// 看得到开头的这一炉：棒次接着台账里本炉最大的棒次数
		var seq sql.NullInt64
		q := fmt.Sprintf("SELECT MAX(`crystal_seq`) FROM %s WHERE `device_ip` = %s AND `inner_furnace_no` = %s",
			p.ledger(t), quoteOrNull(p.tagsOf(table).deviceIP), quoteOrNull(res.FurnaceNo))
		if err := p.queryRow(ctx, q, &seq); err != nil && !errors.Is(err, sql.ErrNoRows) && !isNotExist(err) {
			return nil, fmt.Errorf("恢复棒次: %w", err)
		}
		st.Seq, st.SeqOK = int(seq.Int64), true
	}
	if res.FurnaceNo != "" && res.CrystalNo == "" && ledger.FurnaceKey != 0 {
		// 看得到开头的这一炉从开始到现在还没出过晶编号：下一根是首棒
		var hit sql.NullTime
		q := fmt.Sprintf("SELECT ts FROM %s WHERE ts >= %d AND ts <= %d AND %s IS NOT NULL%s LIMIT 1",
			p.child(table), ledger.FurnaceKey, r.ts, quote(p.cfg.Columns.CrystalNo), p.realtimeCond())
		switch err := p.queryRow(ctx, q, &hit); {
		case errors.Is(err, sql.ErrNoRows):
			st.Fresh = true
		case err != nil:
			return nil, fmt.Errorf("恢复首棒标记: %w", err)
		}
	}
	if err := p.recoverMarks(ctx, table, r.ts, &ledger); err != nil {
		return nil, err
	}
	ledger.PrevTs, ledger.PrevCapture = r.ts, r.captureText()
	p.log.Info("从库里恢复处理进度", "table", table, "time", p.format(r.ts), "state", st.StateNo,
		"furnace", st.FurnaceNo, "crystal", st.CrystalNo, "is_first", st.IsFirst, "ending", st.Ending, "stopped", st.Stopped, "idle", st.Idle,
		"open_furnace", p.formatKey(ledger.FurnaceKey), "open_crystal", p.formatKey(ledger.CrystalKey))
	return &tableState{Cursor: r.ts, State: st, Ledger: ledger}, nil
}

// recoverFlags 用截至 cursor 的历史还原状态机的工步号与两个标记，结果与一路推进过来的一致：
//   - StateNo：最后一个非空工步号；PreStateNo：最后一个非手动工步号；
//   - Ending：结束段、停炉、开炉（冷启动）置位，之后第一个生长工步清除，所以等于最后一次结束/冷启动晚于最后一次生长工步；
//   - Stopped：停炉、拆炉置位，之后第一个冷启动清除，所以等于最后一次停炉/拆炉晚于最后一次冷启动；
//   - Fresh：开炉后还没开出晶棒，由调用方按“有炉次号、没有晶编号”判断。
func (p *Processor) recoverFlags(ctx context.Context, table string, cursor int64, st *machine.State) error {
	state := quote(p.cfg.Columns.State)
	upTo := fmt.Sprintf("ts <= %d%s", cursor, p.realtimeCond())

	last, err := p.lastState(ctx, table, upTo)
	if err != nil {
		return err
	}
	nonManual, err := p.lastState(ctx, table, fmt.Sprintf("%s AND (%s <= -0.05 OR %s >= 0.05)", upTo, state, state))
	if err != nil {
		return err
	}
	lastStop, err := p.lastTime(ctx, table, upTo+" AND "+codesCond(state, append([]string{machine.Dismantle}, machine.StopSteps...)))
	if err != nil {
		return err
	}
	lastCold, err := p.lastTime(ctx, table, upTo+" AND "+codesCond(state, machine.ColdSteps))
	if err != nil {
		return err
	}
	lastEnding, err := p.lastTime(ctx, table, upTo+" AND "+codesCond(state, machine.EndingSteps))
	if err != nil {
		return err
	}
	lastGrowth, err := p.lastTime(ctx, table, fmt.Sprintf("%s AND %s >= 6.95 AND %s < 13.95", upTo, state, state))
	if err != nil {
		return err
	}
	st.StateNo = last
	st.PreStateNo = nonManual
	st.Ending = after(lastEnding, lastGrowth) || after(lastCold, lastGrowth)
	st.Stopped = after(lastStop, lastCold)
	return nil
}

// after 判断 a 有值且晚于 b（b 没有值时视为最早）。
func after(a, b sql.NullTime) bool {
	return a.Valid && (!b.Valid || a.Time.After(b.Time))
}

// lastState 返回满足条件的最后一个非空工步码。
func (p *Processor) lastState(ctx context.Context, table, where string) (string, error) {
	var r sourceRow
	q := fmt.Sprintf("SELECT %s FROM %s WHERE %s AND %s IS NOT NULL ORDER BY ts DESC LIMIT 1",
		p.columnsSQL(), p.child(table), where, quote(p.cfg.Columns.State))
	if err := p.queryRow(ctx, q, r.dest()...); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return r.code(), nil
}

func (p *Processor) lastTime(ctx context.Context, table, where string) (sql.NullTime, error) {
	var t sql.NullTime
	q := fmt.Sprintf("SELECT LAST(ts) FROM %s WHERE %s", p.child(table), where)
	if err := p.queryRow(ctx, q, &t); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return t, err
	}
	return t, nil
}

// countLate 统计 (low, cursor] 之间没有处理到的实时行：网关时钟回拨时新行的 ts 可能落在进度之前。
func (p *Processor) countLate(ctx context.Context, table string, low, cursor int64) (int64, error) {
	var n int64
	q := fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE ts > %d AND ts <= %d AND %s IS NULL%s",
		p.child(table), low, cursor, quote(p.cfg.Columns.IsFirst), p.realtimeCond())
	if err := p.queryRow(ctx, q, &n); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return n, nil
}

// realtimeCond 只取实时行的条件：补发行的 ts 是补发到达的时刻，不是采集顺序，不能参与状态机。
func (p *Processor) realtimeCond() string {
	if p.cfg.Columns.Queue == "" {
		return ""
	}
	return fmt.Sprintf(" AND %s = 1", quote(p.cfg.Columns.Queue))
}

func (p *Processor) child(table string) string { return p.database + "." + quote(table) }

// codesCond 匹配一组工步号；工步号可能存为 FLOAT，用 ±0.05 的区间比较而不是等号。
func codesCond(column string, codes []string) string {
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		f, _ := strconv.ParseFloat(c, 64)
		parts = append(parts, fmt.Sprintf("(%s >= %.2f AND %s < %.2f)", column, f-0.05, column, f+0.05))
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

// fromTime、toTime 按库的时间精度换算整数时间戳。
func (p *Processor) fromTime(t time.Time) int64 {
	switch p.precision {
	case "us":
		return t.UnixMicro()
	case "ns":
		return t.UnixNano()
	default:
		return t.UnixMilli()
	}
}

func (p *Processor) toTime(ts int64) time.Time {
	switch p.precision {
	case "us":
		return time.UnixMicro(ts)
	case "ns":
		return time.Unix(0, ts)
	default:
		return time.UnixMilli(ts)
	}
}

// formatKey 格式化台账行的 ts，0（没有）显示为空。
func (p *Processor) formatKey(ts int64) string {
	if ts == 0 {
		return ""
	}
	return p.format(ts)
}

func (p *Processor) format(ts int64) string {
	return p.toTime(ts).In(config.Location).Format("2006-01-02 15:04:05.000")
}

func quote(name string) string { return "`" + name + "`" }

// quoteOrNull 非空字符串转成单引号字面量，空串写 NULL（空缺段的炉次号、晶编号）。
func quoteOrNull(s string) string {
	if s == "" {
		return "NULL"
	}
	return "'" + escape(s) + "'"
}

// escape 转义单引号字符串字面量。
func escape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `'`, `\'`)
}

func text(v any) string {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return fmt.Sprint(v)
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
