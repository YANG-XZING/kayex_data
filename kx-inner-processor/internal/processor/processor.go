// Package processor 轮询网关写入 TDengine 的数据，按工步号推进状态机，
// 把内部炉次号、内部晶编号、是否首棒三列回写到原行上：
//
//	每 poll_interval 一轮 → 每张子表读进度之后的实时行（按 ts 升序）→ 逐行推进状态机
//	→ 与库里已有值不同的行，同一时间戳只写三列（TDengine 部分列更新，其余列不动）→ 推进进度
//
// 进度和状态机状态保存在进度文件里；进度文件丢了就从库里本程序回写过的最后一行恢复。
// 新号与网关一致，用 UUID（uuid.NewString）。重复处理（中断后整批重算）会重新开号，但主表那一批的行和
// 台账那一行（主键是开始时间 + 炉台 IP，与号无关）都会用新号重写，两边始终一致。
package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	// 注册 taosWS 驱动（WebSocket，经 taosAdapter 6041 端口，无需安装 TDengine 原生库）
	_ "github.com/taosdata/driver-go/v3/taosWS"

	"kx-inner-processor/internal/config"
	"kx-inner-processor/internal/machine"
)

const (
	opTimeout   = 30 * time.Second
	retryDelay  = 5 * time.Second
	maxSQLBytes = 512 * 1024 // 单条 INSERT 上限
	lateWindow  = time.Hour  // 检查进度之前多长时间内有没有漏处理的行
)

// tableState 是一张子表的处理进度。
type tableState struct {
	Cursor int64          `json:"cursor"` // 已处理到的 ts（库精度的整数）
	State  *machine.State `json:"state,omitempty"`
	Ledger ledgerState    `json:"ledger"` // 台账里还没结束的炉次、晶棒
}

type stateFile struct {
	Tables map[string]*tableState `json:"tables"`
}

// Processor 是处理器。
type Processor struct {
	cfg         *config.Config
	db          *sql.DB
	log         *slog.Logger
	database    string
	stable      string // 库名.`超级表`
	precision   string
	columns     map[string]bool // 超级表现有的普通列
	startCursor int64
	opts        Options

	mu     sync.Mutex
	states map[string]*tableState // 每张子表同一时刻只由一个协程处理，map 本身用 mu 保护
	dirty  atomic.Bool

	tables   []string
	tags     map[string]tagInfo // 子表 -> 标签；只在 cycle 开始时更新，处理协程只读
	tablesAt time.Time
	lateAt   time.Time
}

// Options 是命令行开关。
type Options struct {
	// Rebuild 忽略进度文件和库里的处理记录，全部子表从 start_from 起重算
	Rebuild bool
	// DryRun 只读试算：从 start_from 起算到最新数据，日志里列出换炉、换晶，不加列、不回写、不存进度，算完退出
	DryRun bool
}

// New 创建处理器。
func New(cfg *config.Config, log *slog.Logger, opts Options) (*Processor, error) {
	db, err := sql.Open("taosWS", cfg.TDengine.DSN)
	if err != nil {
		return nil, fmt.Errorf("打开 TDengine 连接: %w", err)
	}
	db.SetMaxOpenConns(cfg.Processor.Workers + 2)
	db.SetMaxIdleConns(cfg.Processor.Workers + 2)
	database := cfg.TDengine.Database()
	return &Processor{
		cfg:      cfg,
		db:       db,
		log:      log,
		database: database,
		stable:   database + "." + quote(cfg.TDengine.SuperTable),
		opts:     opts,
		states:   map[string]*tableState{},
	}, nil
}

// Run 一直运行到 ctx 取消。TDengine 不可用时原地等待，不退出。
func (p *Processor) Run(ctx context.Context) error {
	defer p.db.Close()
	for {
		err := p.ping(ctx)
		if err == nil {
			break
		}
		p.log.Warn("TDengine 暂不可用，稍后重试", "address", p.cfg.TDengine.Address(), "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retryDelay):
		}
	}
	if err := p.prepare(ctx); err != nil {
		return err
	}
	switch start, _ := p.cfg.Processor.StartTime(); {
	case p.cfg.Processor.StartNow():
		// 用 TD 服务器的当前时间，不用本机时钟：写入方打 ts 用的时钟与 TD 所在机器一致
		if err := p.queryRow(ctx, "SELECT CAST(NOW() AS BIGINT)", &p.startCursor); err != nil {
			return fmt.Errorf("查询 TDengine 当前时间: %w", err)
		}
		p.log.Info("没有处理记录的子表只处理此刻之后写入的数据", "since", p.format(p.startCursor))
	case !start.IsZero():
		p.startCursor = p.fromTime(start) - 1
	}
	switch {
	case p.opts.DryRun:
		p.log.Warn("试算模式：只读，不加列、不回写、不存进度，算到最新数据后退出", "start_from", p.cfg.Processor.StartFrom)
	case p.opts.Rebuild:
		p.log.Warn("重算模式：忽略已有进度，全部子表从 start_from 起重算，先清掉台账里此后开始的行", "start_from", p.cfg.Processor.StartFrom)
		if err := p.clearLedgers(ctx); err != nil {
			return err
		}
	default:
		if err := p.loadStates(); err != nil {
			return err
		}
	}
	p.log.Info("开始处理", "address", p.cfg.TDengine.Address(), "stable", p.stable, "precision", p.precision,
		"state_column", p.cfg.Columns.State, "tables_in_state_file", len(p.states))

	ticker := time.NewTicker(p.cfg.Processor.PollInterval)
	defer ticker.Stop()
	for {
		caughtUp := p.cycle(ctx)
		if p.opts.DryRun && caughtUp && ctx.Err() == nil {
			p.summary()
			return nil
		}
		select {
		case <-ctx.Done():
			p.saveStates()
			p.log.Info("已停止")
			return nil
		case <-ticker.C:
		}
	}
}

// cycle 处理一轮：刷新子表清单，所有子表并发处理，最后保存进度。
// 返回是否全部子表都已追平最新数据（列出了子表，没有子表因为读满本轮批数而留到下一轮，也没有失败）。
func (p *Processor) cycle(ctx context.Context) bool {
	pc := p.cfg.Processor
	if time.Since(p.tablesAt) >= pc.TableRefreshInterval {
		tables, tags, err := p.listTables(ctx)
		if err != nil {
			p.log.Warn("刷新子表清单失败", "error", err)
		} else {
			if len(tables) != len(p.tables) {
				p.log.Info("子表清单", "count", len(tables))
			}
			p.tables, p.tags, p.tablesAt = tables, tags, time.Now()
		}
	}

	start := time.Now()
	var read, written, failed, behind atomic.Int64
	var firstErr atomic.Value
	sem := make(chan struct{}, pc.Workers)
	var wg sync.WaitGroup
	for _, table := range p.tables {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			r, w, err := p.processTable(ctx, table)
			read.Add(int64(r))
			written.Add(int64(w))
			if r >= pc.MaxBatchesPerCycle*pc.BatchSize {
				behind.Add(1)
			}
			if err != nil && ctx.Err() == nil {
				failed.Add(1)
				firstErr.CompareAndSwap(nil, fmt.Sprintf("%s: %v", table, err))
			}
		}()
	}
	wg.Wait()

	if n := failed.Load(); n > 0 {
		p.log.Warn("本轮有子表处理失败，下一轮重试", "failed", n, "first_error", firstErr.Load())
	}
	if read.Load() > 0 {
		p.log.Info("本轮处理完成", "rows", read.Load(), "written", written.Load(), "elapsed", time.Since(start).Round(time.Millisecond))
	}
	if p.dirty.Swap(false) {
		p.saveStates()
	}
	if pc.LateCheckInterval > 0 && time.Since(p.lateAt) >= pc.LateCheckInterval && ctx.Err() == nil && !p.opts.DryRun {
		p.lateAt = time.Now()
		p.checkLate(ctx)
	}
	return len(p.tables) > 0 && behind.Load() == 0 && failed.Load() == 0
}

// summary 试算结束时列出每张子表最后的状态。
func (p *Processor) summary() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, table := range p.tables {
		ts := p.states[table]
		if ts == nil || ts.State == nil {
			p.log.Info("试算结果：没有数据", "table", table)
			continue
		}
		s := ts.State
		p.log.Info("试算结果", "table", table, "last", p.format(ts.Cursor), "state", s.StateNo,
			"furnace", s.FurnaceNo, "crystal", s.CrystalNo, "is_first", s.IsFirst, "ending", s.Ending, "stopped", s.Stopped)
	}
}

// processTable 处理一张子表：从进度之后逐批读取、推进状态机、回写三列和台账，都写成功才推进进度。
func (p *Processor) processTable(ctx context.Context, table string) (read, written int, err error) {
	ts, err := p.tableState(ctx, table)
	if err != nil {
		return 0, 0, err
	}
	for range p.cfg.Processor.MaxBatchesPerCycle {
		rows, err := p.fetch(ctx, table, ts.Cursor)
		if err != nil {
			return read, written, fmt.Errorf("读取: %w", err)
		}
		if len(rows) == 0 {
			return read, written, nil
		}

		state := ts.State
		ledger := ts.Ledger
		var out []output
		var events []event
		var ledgerOps []ledgerOp
		for _, r := range rows {
			prevState := state
			next, res := machine.Step(state, r.code(), newID)
			if e, ok := boundary(state, &next, r.ts); ok {
				events = append(events, e)
			}
			state = &next
			if !r.matches(res) {
				out = append(out, output{ts: r.ts, res: res})
			}
			ledgerOps = append(ledgerOps, p.ledgerRow(p.tagsOf(table), &ledger, prevState, res, r)...)
		}
		// 先写台账、后写主表：重启时按主表里回写到哪一行恢复进度，
		// 两者之间中断的话主表这一批还没写，整批会重算；台账语句重复执行结果不变
		if !p.opts.DryRun {
			if err := p.execLedger(ctx, ledgerOps); err != nil {
				return read, written, fmt.Errorf("写台账: %w", err)
			}
			if err := p.write(ctx, table, out); err != nil {
				return read, written, fmt.Errorf("回写: %w", err)
			}
		}
		p.logMarks(table, ledgerOps)
		for _, e := range events {
			p.logEvent(table, e)
		}
		ts.Cursor = rows[len(rows)-1].ts
		ts.State = state
		ts.Ledger = ledger
		p.dirty.Store(true)
		read += len(rows)
		written += len(out)
		if len(rows) < p.cfg.Processor.BatchSize {
			return read, written, nil
		}
	}
	return read, written, nil
}

// tableState 取子表的进度；第一次处理时从库里恢复，或从 start_from 开始。
func (p *Processor) tableState(ctx context.Context, table string) (*tableState, error) {
	p.mu.Lock()
	ts := p.states[table]
	p.mu.Unlock()
	if ts != nil {
		return ts, nil
	}
	switch {
	case p.opts.DryRun:
		ts = &tableState{Cursor: p.startCursor}
	case p.opts.Rebuild:
		ts = &tableState{Cursor: p.startCursor}
	default:
		var err error
		if ts, err = p.recoverState(ctx, table); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	p.states[table] = ts
	p.mu.Unlock()
	p.dirty.Store(true)
	return ts, nil
}

// tagsOf 取子表的标签；没有 device_ip 时用子表名代替（台账的 device_ip 是主键，不能为空）。
func (p *Processor) tagsOf(table string) tagInfo {
	t := p.tags[table]
	if t.deviceIP == "" {
		t.deviceIP = table
	}
	return t
}

// newID 生成新号：与网关一样用 UUID，炉次号、晶编号不区分种类。
func newID(byte) string { return uuid.NewString() }

// event 是换炉、换晶事件，回写成功后记日志。
type event struct {
	ts      int64
	first   bool // 该子表的第一行
	idle    bool // 进入停炉后的空缺段
	furnace bool // 换炉
	state   machine.State
}

func boundary(prev, next *machine.State, ts int64) (event, bool) {
	switch {
	case prev == nil:
		return event{ts: ts, first: true, state: *next}, true
	case next.Idle && !prev.Idle:
		return event{ts: ts, idle: true, state: *next}, true
	case next.FurnaceNo != prev.FurnaceNo:
		return event{ts: ts, furnace: true, state: *next}, true
	case next.CrystalNo != prev.CrystalNo:
		return event{ts: ts, state: *next}, true
	}
	return event{}, false
}

func (p *Processor) logEvent(table string, e event) {
	msg := "新晶棒"
	switch {
	case e.first:
		msg = "首行，开始编号"
	case !e.furnace && e.state.CrystalNo == "":
		p.log.Info("晶棒结束，进入加料段（不编晶编号）", "table", table, "time", p.format(e.ts), "state", e.state.StateNo,
			"furnace", e.state.FurnaceNo)
		return
	case e.idle:
		p.log.Info("停炉后空缺，暂停编号直到开炉", "table", table, "time", p.format(e.ts), "state", e.state.StateNo,
			"last_furnace", e.state.FurnaceNo, "last_crystal", e.state.CrystalNo)
		return
	case e.furnace:
		msg = "新炉次"
	}
	p.log.Info(msg, "table", table, "time", p.format(e.ts), "state", e.state.StateNo,
		"furnace", e.state.FurnaceNo, "crystal", e.state.CrystalNo, "is_first", e.state.IsFirst)
}

// checkLate 检查进度之前一小时内有没有没处理到的实时行（网关所在机器时钟回拨时会出现），只告警不处理：
// 这些行的顺序已经乱了，硬塞进状态机反而会算错。
func (p *Processor) checkLate(ctx context.Context) {
	window := p.fromTime(time.Unix(0, 0).Add(lateWindow)) - p.fromTime(time.Unix(0, 0))
	p.mu.Lock()
	cursors := make(map[string]int64, len(p.states))
	for table, ts := range p.states {
		cursors[table] = ts.Cursor
	}
	p.mu.Unlock()
	for table, cursor := range cursors {
		if ctx.Err() != nil {
			return
		}
		if cursor <= p.startCursor {
			continue
		}
		n, err := p.countLate(ctx, table, max(p.startCursor, cursor-window), cursor)
		if err != nil {
			p.log.Warn("检查漏处理的行失败", "table", table, "error", err)
			continue
		}
		if n > 0 {
			p.log.Warn("进度之前有没处理到的行（网关时钟回拨？），这些行的三列保持为空", "table", table, "rows", n, "cursor", p.format(cursor))
		}
	}
}

func (p *Processor) loadStates() error {
	raw, err := os.ReadFile(p.cfg.Processor.StateFile)
	if errors.Is(err, os.ErrNotExist) {
		p.log.Info("没有进度文件，各子表从库里恢复进度", "file", p.cfg.Processor.StateFile)
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取进度文件: %w", err)
	}
	var f stateFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("解析进度文件 %s（损坏可删除，重启后从库里恢复）: %w", p.cfg.Processor.StateFile, err)
	}
	for table, ts := range f.Tables {
		if ts != nil {
			p.states[table] = ts
		}
	}
	return nil
}

// saveStates 先写临时文件再改名，避免写一半断电留下坏文件。
func (p *Processor) saveStates() {
	if p.opts.DryRun {
		return
	}
	p.mu.Lock()
	raw, err := json.MarshalIndent(stateFile{Tables: p.states}, "", "  ")
	p.mu.Unlock()
	if err != nil {
		p.log.Error("序列化进度失败", "error", err)
		return
	}
	path := p.cfg.Processor.StateFile
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.log.Error("保存进度失败", "error", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		p.log.Error("保存进度失败", "error", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		p.log.Error("保存进度失败", "error", err)
	}
}
