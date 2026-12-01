package processor

// 炉次台账、晶棒台账：每一炉、每一根晶一行，记录开始和结束。
//
//	<库>.inner_furnace_info   普通表，复合主键 (ts, device_ip)，全部炉台写在一张表里
//	<库>.inner_crystal_info   同上
//
// 主键 = (这一炉/这一根晶开始那一行的 ts, 炉台 IP)：同一行重复处理会写回同一行，结果不变；
// 不同炉台同一毫秒开始也不会互相覆盖。
// 开始时插入一行（结束两列为空）；结束时补写 end_ts、end_capture_time 以及 is_calcination / is_whole
// （部分列更新，开始时写的列不变）。结束 = 换号前的最后一行：下一炉/下一根晶开始，或进入停炉后的空缺段。
// 其余各列在对应时刻补写：工步时间点（第一次进入该工步）、引晶（每次进入、离开都覆盖，以最后一次为准）、
// 等径长度（第一段等径结束时）、目标直径（晶棒开始时）。
//
// 表结构都在本文件里：加列改 furnaceColumns / crystalColumns，加工步时间点改 furnaceMilestones /
// crystalMilestones，在某个时刻抄主表的值改配置 ledger.values。表已存在时，启动会自动补上新加的列。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"kx-inner-processor/internal/config"
	"kx-inner-processor/internal/machine"
)

const captureLength = 32 // 上位机时间列的长度，如 2026-10-28 16:45:37.123

// ledgerColumn 是台账表的一列（不含主键 ts、device_ip）。
type ledgerColumn struct{ name, typ string }

var furnaceColumns = append([]ledgerColumn{
	{"device_id", "VARCHAR(64)"},
	{"inner_furnace_no", "VARCHAR(64)"},
	{"start_ts", "TIMESTAMP"},
	{"start_capture_time", fmt.Sprintf("VARCHAR(%d)", captureLength)},
	{"end_ts", "TIMESTAMP"},
	{"end_capture_time", fmt.Sprintf("VARCHAR(%d)", captureLength)},
	{"is_calcination", "TINYINT"}, // 是否煅烧炉次：这一炉（开炉到结束）出现过 19.x 为 1，否则 0；炉次结束时写
}, milestoneColumns(furnaceMilestones)...)

var crystalColumns = append([]ledgerColumn{
	{"device_id", "VARCHAR(64)"},
	{"inner_furnace_no", "VARCHAR(64)"},
	{"inner_crystal_no", "VARCHAR(64)"},
	{"start_ts", "TIMESTAMP"},
	{"start_capture_time", fmt.Sprintf("VARCHAR(%d)", captureLength)},
	{"end_ts", "TIMESTAMP"},
	{"end_capture_time", fmt.Sprintf("VARCHAR(%d)", captureLength)},
	{"is_first", "TINYINT"},
	{"crystal_seq", "INT"},    // 棒次：本炉第几根，从 1 起；看不到开炉的炉次为 NULL
	{neckColumn, "TIMESTAMP"}, // 进入引晶（10）的 ts，引晶多次时为最后一次
	{"is_whole", "TINYINT"},   // 是否整棒：经过收尾 14.0/14.1/15.0 为 1，其他结束方式为 0；晶棒结束时写
}, milestoneColumns(crystalMilestones)...)

// milestone 是一个工步时间点：这一炉 / 这一根晶里第一次进入该大工步（含小数工步，如 7.1、7.2 都算 7）那一行的 ts。
type milestone struct {
	column string
	label  string
	step   int // 大工步
}

// furnaceMilestones 每一炉的初始阶段（开炉到首棒结束）里第一次进入熔料（5 Melt）、熔料预热准备（7.x，
// 首棒开始）、预热/熔接（8 Preheat/Dip）。有的炉没有 7.x、首棒直接从 8 开始，所以 8 也单独记；
// 首棒之后的晶棒再进入 7、8 不记（那时为空就一直为空）。
var furnaceMilestones = []milestone{
	{"melt_ts", "炉次进入熔料", 5},
	{"preheat_prep_ts", "炉次进入熔料预热准备", 7},
	{"preheat_dip_ts", "炉次进入预热熔接", 8},
}

// crystalMilestones 晶棒的工步时间点（第一次进入）。晶棒从 7 开始，进入预热的时间就是 start_ts，不另记；
// 引晶以最后一次为准，单独处理（neckMilestone）。
var crystalMilestones = []milestone{
	{"body_ts", "晶棒进入等径", 13},
}

const (
	neckColumn = "neck_ts"
	neckStep   = 10 // 引晶
	bodyStep   = 13 // 等径
	calcStep   = 19 // 煅烧
)

// neckMilestone 只用于日志：每次进入引晶都会记一条。
var neckMilestone = milestone{neckColumn, "晶棒进入引晶", neckStep}

func milestoneColumns(ms []milestone) []ledgerColumn {
	cols := make([]ledgerColumn, len(ms))
	for i, m := range ms {
		cols[i] = ledgerColumn{m.column, "TIMESTAMP"}
	}
	return cols
}

// ledgerState 是两张台账表里还没结束的那一行（值为它的 ts，0 表示没有）、这一炉 / 这一根晶已记录的工步时间点，
// 结束时要写的标记，以及上一行的时间和抄值源列（用于补写结束、等径长度）。
type ledgerState struct {
	FurnaceKey   int64            `json:"furnace_key,omitempty"`
	CrystalKey   int64            `json:"crystal_key,omitempty"`
	FurnaceMarks map[string]int64 `json:"furnace_marks,omitempty"` // 工步时间点列 -> ts；修改时整份复制，不改调用方持有的那一份
	Marks        map[string]int64 `json:"marks,omitempty"`         // 晶棒的，同上
	Calcined     bool             `json:"calcined,omitempty"`      // 当前炉次出现过煅烧 19.x
	Tailed       bool             `json:"tailed,omitempty"`        // 当前晶棒经过收尾
	BodyDone     bool             `json:"body_done,omitempty"`     // 当前晶棒的第一段等径已结束，等径长度已写
	PrevTs       int64            `json:"prev_ts,omitempty"`
	PrevCapture  string           `json:"prev_capture,omitempty"`
	PrevVals     []any            `json:"prev_vals,omitempty"` // 上一行的抄值源列，与 crystalValues 一一对应
}

// ledgerOp 是一条台账语句；mark 非空表示这条语句记录了一个工步时间点，执行成功后记日志。
type ledgerOp struct {
	sql  string
	mark *milestone
	at   int64
}

// tagInfo 是主表子表的标签。
type tagInfo struct {
	deviceID string
	deviceIP string
}

// ledgerTables 返回要建的台账表（名称 -> 列，不含主键）。
func (p *Processor) ledgerTables() map[string][]ledgerColumn {
	tables := map[string][]ledgerColumn{}
	if t := p.cfg.Ledger.FurnaceTable; t != "" {
		tables[t] = furnaceColumns
	}
	if t := p.cfg.Ledger.CrystalTable; t != "" {
		cols := slices.Clone(crystalColumns)
		for _, v := range p.crystalValues() {
			cols = append(cols, ledgerColumn{v.Column, "DOUBLE"})
		}
		tables[t] = cols
	}
	return tables
}

// crystalValues 是在晶棒各时刻抄进晶棒台账的列（ledger.values）；不写晶棒台账时为空。
func (p *Processor) crystalValues() []config.LedgerValue {
	if p.cfg.Ledger.CrystalTable == "" {
		return nil
	}
	return p.cfg.Ledger.CrystalValues()
}

// ensureLedgers 建两张台账表（已存在则补上缺的列），每一列都带压缩选项。
// 同名的超级表是上一版建的，不能直接改成普通表：报错让人确认后删掉，程序不自己删。
func (p *Processor) ensureLedgers(ctx context.Context) error {
	clause := fmt.Sprintf(" COMPRESS '%s' LEVEL '%s'", compressAlgo, compressLevel)
	for name, columns := range p.ledgerTables() {
		var n int64
		q := fmt.Sprintf("SELECT COUNT(*) FROM information_schema.ins_stables WHERE db_name = '%s' AND stable_name = '%s'", p.database, name)
		if err := p.queryRow(ctx, q, &n); err != nil {
			return fmt.Errorf("检查台账表 %s: %w", name, err)
		}
		if n > 0 {
			return fmt.Errorf("台账表 %s.%s 是上一版建的超级表，现在改为普通表：请先确认里面没有要保留的数据，执行 DROP STABLE %s.%s 后再启动",
				p.database, name, p.database, name)
		}

		table := p.ledger(name)
		defs := []string{"`ts` TIMESTAMP" + clause, "`device_ip` VARCHAR(64) PRIMARY KEY" + clause}
		for _, c := range columns {
			defs = append(defs, quote(c.name)+" "+c.typ+clause)
		}
		if err := p.exec(ctx, fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (%s)", table, strings.Join(defs, ", "))); err != nil {
			return fmt.Errorf("创建台账表 %s: %w", name, err)
		}
		existing, _, _, err := p.describe(ctx, table)
		if err != nil {
			return err
		}
		for _, c := range columns {
			if existing[c.name] {
				continue
			}
			if err := p.exec(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s%s", table, quote(c.name), c.typ, clause)); err != nil {
				return fmt.Errorf("给台账表 %s 添加列 %s: %w", name, c.name, err)
			}
			p.log.Info("已给台账表添加列", "table", name, "column", c.name, "type", c.typ)
		}
	}
	return nil
}

func (p *Processor) ledger(name string) string { return p.database + "." + quote(name) }

// major 是工步号的大工步；空、不是数字时为 -1。
func major(s string) int {
	if m, ok := machine.Major(s); ok {
		return m
	}
	return -1
}

// ledgerRow 用一行推进台账：先把离开引晶、离开第一段等径写给上一行所属的晶棒；本行与上一行的炉次号/晶编号
// 不同时，给上一段补写结束（结束 = 上一行），再为新的一段插入开始；然后记录本行进入的工步。
// prevState 是上一行之后的状态，nil 表示这是这台炉处理的第一行。
// 返回要执行的语句，l 原地更新（调用方在语句执行成功后才保存）。
func (p *Processor) ledgerRow(tags tagInfo, l *ledgerState, prevState *machine.State, res machine.Result, r sourceRow) []ledgerOp {
	capture := r.captureText()
	// 处理的第一行就已经在某一炉、某一根晶中间（如上线时正在拉的那一根）：看不到它的开始，开始时间、
	// 工步时间点都不准，不写台账，从下一次换炉、换晶开始记录
	if prevState == nil {
		l.PrevTs, l.PrevCapture, l.PrevVals = r.ts, capture, r.vals
		return nil
	}
	prev := prevState.Result()
	cur := r.code()
	// 本行是不是一个真实工步：手动 0.0、空工步号不算进出引晶 / 等径；上一个工步同样穿透手动
	moved := cur != "" && cur != machine.Manual
	curStep, prevStep := major(cur), major(prevState.Effective())
	var out []ledgerOp

	crystal := p.cfg.Ledger.CrystalTable
	if crystal != "" && l.CrystalKey != 0 && moved {
		// 离开引晶：抄本行（跳转那一行）的值，引晶多次时后一次覆盖前一次
		if prevStep == neckStep && curStep != neckStep {
			if op, ok := p.valuesSQL(crystal, tags, l.CrystalKey, config.AtNeckExit, r.vals, nil, nil); ok {
				out = append(out, op)
			}
		}
		// 离开第一段等径：抄上一行（等径最后一行）的值
		if prevStep == bodyStep && curStep != bodyStep && !l.BodyDone {
			if op, ok := p.valuesSQL(crystal, tags, l.CrystalKey, config.AtBodyExit, l.PrevVals, nil, nil); ok {
				out = append(out, op)
			}
			l.BodyDone = true
		}
	}

	if t := p.cfg.Ledger.FurnaceTable; t != "" {
		if res.FurnaceNo != prev.FurnaceNo {
			if l.FurnaceKey != 0 {
				out = append(out, ledgerOp{sql: p.closeSQL(t, tags, l.FurnaceKey, l.PrevTs, l.PrevCapture,
					[]string{"is_calcination"}, []string{fmt.Sprint(boolInt(l.Calcined))})})
				l.FurnaceKey = 0
			}
			l.FurnaceMarks, l.Calcined = nil, false
			if res.FurnaceNo != "" {
				out = append(out, ledgerOp{sql: p.openSQL(t, tags, r.ts, capture,
					[]string{"inner_furnace_no"}, []string{quoteOrNull(res.FurnaceNo)})})
				l.FurnaceKey = r.ts
			}
		}
		if l.FurnaceKey != 0 && res.FurnaceNo != "" && curStep == calcStep {
			l.Calcined = true
		}
		if l.FurnaceKey != 0 && res.Initial {
			out = append(out, p.markMilestones(t, tags, l.FurnaceKey, &l.FurnaceMarks, furnaceMilestones, r)...)
		}
	}

	if crystal != "" {
		if res.CrystalNo != prev.CrystalNo {
			if l.CrystalKey != 0 {
				names, values := []string{"is_whole"}, []string{fmt.Sprint(boolInt(l.Tailed))}
				// 一直没进过等径就结束了：等径长度等离开等径时抄的列记 0（进过等径的在离开时已写）
				if !l.BodyDone && l.Marks["body_ts"] == 0 {
					for _, v := range p.crystalValues() {
						if v.At == config.AtBodyExit {
							names, values = append(names, v.Column), append(values, "0")
						}
					}
				}
				out = append(out, ledgerOp{sql: p.closeSQL(crystal, tags, l.CrystalKey, l.PrevTs, l.PrevCapture, names, values)})
				l.CrystalKey = 0
			}
			l.Marks, l.Tailed, l.BodyDone = nil, false, false
			if res.CrystalNo != "" {
				seq := "NULL"
				if res.Seq > 0 {
					seq = fmt.Sprint(res.Seq)
				}
				names := []string{"inner_furnace_no", "inner_crystal_no", "is_first", "crystal_seq"}
				values := []string{quoteOrNull(res.FurnaceNo), quoteOrNull(res.CrystalNo), fmt.Sprint(boolInt(res.IsFirst)), seq}
				vn, vv := p.valuesAt(config.AtCrystalStart, r.vals)
				out = append(out, ledgerOp{sql: p.openSQL(crystal, tags, r.ts, capture, append(names, vn...), append(values, vv...))})
				l.CrystalKey = r.ts
			}
		}
		if l.CrystalKey != 0 {
			if moved && machine.IsTail(cur) {
				l.Tailed = true
			}
			// 进入引晶：记时间、抄本行的值，引晶多次时后一次覆盖前一次
			if moved && curStep == neckStep && prevStep != neckStep {
				if op, ok := p.valuesSQL(crystal, tags, l.CrystalKey, config.AtNeckEnter, r.vals,
					[]string{neckColumn}, []string{fmt.Sprint(r.ts)}); ok {
					op.mark, op.at = &neckMilestone, r.ts
					out = append(out, op)
				}
			}
			out = append(out, p.markMilestones(crystal, tags, l.CrystalKey, &l.Marks, crystalMilestones, r)...)
		}
	}
	l.PrevTs, l.PrevCapture, l.PrevVals = r.ts, capture, r.vals
	return out
}

// valuesAt 返回 at 时刻要抄的台账列名和值（取自 vals，与 crystalValues 一一对应，缺的写 NULL）。
func (p *Processor) valuesAt(at string, vals []any) (names, values []string) {
	for i, v := range p.crystalValues() {
		if v.At != at {
			continue
		}
		var x any
		if i < len(vals) {
			x = vals[i]
		}
		names = append(names, v.Column)
		values = append(values, numberOrNull(x))
	}
	return names, values
}

// valuesSQL 把 at 时刻要抄的列（以及额外的列）补写进台账 key 那一行；什么都不用写时返回 false。
func (p *Processor) valuesSQL(ledger string, tags tagInfo, key int64, at string, vals []any, extraNames, extraValues []string) (ledgerOp, bool) {
	names, values := p.valuesAt(at, vals)
	names, values = append(extraNames, names...), append(extraValues, values...)
	if len(names) == 0 {
		return ledgerOp{}, false
	}
	for i, n := range names {
		names[i] = quote(n)
	}
	return ledgerOp{sql: fmt.Sprintf("INSERT INTO %s (ts, `device_ip`, %s) VALUES (%d, %s, %s)",
		p.ledger(ledger), strings.Join(names, ", "), key, quoteOrNull(tags.deviceIP), strings.Join(values, ", "))}, true
}

// markMilestones 本行进入某个大工步、而这一炉 / 这一根晶（台账行 key）还没记过这个时间点时，补写该列。
func (p *Processor) markMilestones(ledger string, tags tagInfo, key int64, marks *map[string]int64, ms []milestone, r sourceRow) []ledgerOp {
	step, ok := machine.Major(r.code())
	if !ok {
		return nil
	}
	var out []ledgerOp
	for i, m := range ms {
		if m.step != step || (*marks)[m.column] != 0 {
			continue
		}
		out = append(out, ledgerOp{
			sql: fmt.Sprintf("INSERT INTO %s (ts, `device_ip`, %s) VALUES (%d, %s, %d)",
				p.ledger(ledger), quote(m.column), key, quoteOrNull(tags.deviceIP), r.ts),
			mark: &ms[i],
			at:   r.ts,
		})
		next := maps.Clone(*marks)
		if next == nil {
			next = map[string]int64{}
		}
		next[m.column] = r.ts
		*marks = next
	}
	return out
}

// numberOrNull 把读出来的数值写成 SQL 字面量；不是数值（NULL、字符串等）写 NULL。
func numberOrNull(v any) string {
	var f float64
	switch x := v.(type) {
	case float32:
		f, _ = strconv.ParseFloat(strconv.FormatFloat(float64(x), 'g', -1, 32), 64)
	case float64:
		f = x
	case int64:
		f = float64(x)
	case int32:
		f = float64(x)
	case int16:
		f = float64(x)
	case int8:
		f = float64(x)
	case uint8:
		f = float64(x)
	case bool:
		f = float64(boolInt(x))
	default:
		return "NULL"
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "NULL"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// openSQL 插入一段的开始：ts = start_ts = 开始那一行的 ts。不写结束和之后才补写的列，重复处理不会冲掉已补写的值。
func (p *Processor) openSQL(ledger string, tags tagInfo, ts int64, capture string, names, values []string) string {
	names = append(names, "device_id", "start_ts", "start_capture_time")
	values = append(values, quoteOrNull(tags.deviceID), fmt.Sprint(ts), quoteOrNull(capture))
	for i, n := range names {
		names[i] = quote(n)
	}
	return fmt.Sprintf("INSERT INTO %s (ts, `device_ip`, %s) VALUES (%d, %s, %s)",
		p.ledger(ledger), strings.Join(names, ", "), ts, quoteOrNull(tags.deviceIP), strings.Join(values, ", "))
}

// closeSQL 补写一段的结束，以及结束时才确定的列（炉次 is_calcination；晶棒 is_whole、没进过等径时的等径长度 0）。
func (p *Processor) closeSQL(ledger string, tags tagInfo, key, endTs int64, endCapture string, names, values []string) string {
	cols := make([]string, len(names))
	for i, n := range names {
		cols[i] = ", " + quote(n)
	}
	return fmt.Sprintf("INSERT INTO %s (ts, `device_ip`, `end_ts`, `end_capture_time`%s) VALUES (%d, %s, %d, %s, %s)",
		p.ledger(ledger), strings.Join(cols, ""), key, quoteOrNull(tags.deviceIP), endTs, quoteOrNull(endCapture), strings.Join(values, ", "))
}

// execLedger 依次执行台账语句。同一个主键的开始、结束、工步时间点写的是不同的列，分开执行，
// 避免同一条语句里同主键的行互相覆盖。
func (p *Processor) execLedger(ctx context.Context, ops []ledgerOp) error {
	for _, op := range ops {
		if err := p.exec(ctx, op.sql); err != nil {
			return err
		}
	}
	return nil
}

// logMarks 记录写入成功（或试算算出）的工步时间点。
func (p *Processor) logMarks(table string, ops []ledgerOp) {
	for _, op := range ops {
		if op.mark != nil {
			p.log.Info(op.mark.label, "table", table, "time", p.format(op.at), "column", op.mark.column)
		}
	}
}

// recoverLedger 从台账表恢复当前炉次、晶棒对应的那一行：按炉台和号查找（台账可能比主表多写了一批，
// 最后一行不一定是它），end_ts 为空才算还没结束；以及这一炉 / 这一根晶已记录的工步时间点。台账表还没建时视为没有。
func (p *Processor) recoverLedger(ctx context.Context, deviceIP, furnaceNo, crystalNo string) (ledgerState, error) {
	var l ledgerState
	var err error
	if t := p.cfg.Ledger.FurnaceTable; t != "" && furnaceNo != "" {
		if l.FurnaceKey, l.FurnaceMarks, err = p.recoverOpen(ctx, t, "inner_furnace_no", deviceIP, furnaceNo, furnaceMilestones); err != nil {
			return l, fmt.Errorf("恢复炉次台账: %w", err)
		}
	}
	if t := p.cfg.Ledger.CrystalTable; t != "" && crystalNo != "" {
		if l.CrystalKey, l.Marks, err = p.recoverOpen(ctx, t, "inner_crystal_no", deviceIP, crystalNo, crystalMilestones); err != nil {
			return l, fmt.Errorf("恢复晶棒台账: %w", err)
		}
	}
	return l, nil
}

// recoverMarks 进度文件丢了时，用主表截至 cursor 的历史还原结束时要写的标记、等径是否已结束，
// 以及上一行的抄值源列：煅烧 = 本炉开始以来出现过 19.x；整棒 = 本晶开始以来经过收尾；
// 等径已结束 = 台账里这一根的等径长度已写。
func (p *Processor) recoverMarks(ctx context.Context, table string, cursor int64, l *ledgerState) error {
	state := quote(p.cfg.Columns.State)
	exists := func(from int64, cond string) (bool, error) {
		var hit sql.NullTime
		q := fmt.Sprintf("SELECT ts FROM %s WHERE ts >= %d AND ts <= %d AND %s%s LIMIT 1", p.child(table), from, cursor, cond, p.realtimeCond())
		switch err := p.queryRow(ctx, q, &hit); {
		case errors.Is(err, sql.ErrNoRows):
			return false, nil
		case err != nil:
			return false, err
		}
		return true, nil
	}
	var err error
	if l.FurnaceKey != 0 {
		if l.Calcined, err = exists(l.FurnaceKey, fmt.Sprintf("%s >= %.2f AND %s < %.2f", state, calcStep-0.05, state, calcStep+0.95)); err != nil {
			return fmt.Errorf("恢复煅烧标记: %w", err)
		}
	}
	if l.CrystalKey != 0 {
		if l.Tailed, err = exists(l.CrystalKey, codesCond(state, machine.TailSteps)); err != nil {
			return fmt.Errorf("恢复整棒标记: %w", err)
		}
		for _, v := range p.crystalValues() {
			if v.At != config.AtBodyExit {
				continue
			}
			var x any
			q := fmt.Sprintf("SELECT %s FROM %s WHERE ts = %d AND `device_ip` = %s",
				quote(v.Column), p.ledger(p.cfg.Ledger.CrystalTable), l.CrystalKey, quoteOrNull(p.tagsOf(table).deviceIP))
			if err := p.queryRow(ctx, q, &x); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("恢复等径标记: %w", err)
			}
			l.BodyDone = x != nil
			break
		}
	}
	if vals := p.crystalValues(); len(vals) > 0 {
		l.PrevVals = make([]any, len(vals))
		dest := make([]any, len(vals))
		for i := range dest {
			dest[i] = &l.PrevVals[i]
		}
		q := fmt.Sprintf("SELECT %s FROM %s WHERE ts = %d", p.valueColumnsSQL(), p.child(table), cursor)
		if err := p.queryRow(ctx, q, dest...); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("恢复上一行的值: %w", err)
		}
	}
	return nil
}

// recoverOpen 查一张台账里这个号对应、还没结束的那一行，返回它的 ts（0 表示没有）和已记录的工步时间点。
func (p *Processor) recoverOpen(ctx context.Context, ledger, noColumn, deviceIP, no string, ms []milestone) (int64, map[string]int64, error) {
	var key int64
	var end any
	vals := make([]sql.NullInt64, len(ms))
	dest := []any{&key, &end}
	cols := ""
	for i, m := range ms {
		cols += fmt.Sprintf(", CAST(%s AS BIGINT)", quote(m.column))
		dest = append(dest, &vals[i])
	}
	q := fmt.Sprintf("SELECT CAST(ts AS BIGINT), end_ts%s FROM %s WHERE `device_ip` = %s AND %s = %s ORDER BY ts DESC LIMIT 1",
		cols, p.ledger(ledger), quoteOrNull(deviceIP), quote(noColumn), quoteOrNull(no))
	err := p.queryRow(ctx, q, dest...)
	switch {
	case err != nil && !isNotExist(err):
		return 0, nil, err
	case err != nil || end != nil:
		return 0, nil, nil
	}
	var marks map[string]int64
	for i, m := range ms {
		if vals[i].Valid {
			if marks == nil {
				marks = map[string]int64{}
			}
			marks[m.column] = vals[i].Int64
		}
	}
	return key, marks, nil
}

// clearLedgers 重算模式：删掉台账里 start_from 之后开始的行（全部炉台；TDengine 的 DELETE 只能按时间范围删），
// 重算后重新写入。
func (p *Processor) clearLedgers(ctx context.Context) error {
	for name := range p.ledgerTables() {
		q := fmt.Sprintf("DELETE FROM %s WHERE ts > %d", p.ledger(name), p.startCursor)
		if err := p.exec(ctx, q); err != nil && !isNotExist(err) {
			return fmt.Errorf("清理台账 %s: %w", name, err)
		}
	}
	return nil
}

// isNotExist 判断是否为"表不存在"或"没有数据"的错误。
func isNotExist(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not exist") || strings.Contains(msg, "no row")
}
