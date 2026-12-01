// Package config 加载并校验 config.yaml。
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Location 是现场时区，用于解析 start_from 和生成可读的号。
var Location = time.FixedZone("CST", 8*3600)

const timeLayout = "2006-01-02 15:04:05"

var identifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// Config 对应 config.yaml。
type Config struct {
	TDengine  TDengine  `yaml:"tdengine"`
	Columns   Columns   `yaml:"columns"`
	Ledger    Ledger    `yaml:"ledger"`
	Processor Processor `yaml:"processor"`
	Log       Log       `yaml:"log"`
}

// TDengine 是网关写入的数据所在的库。
type TDengine struct {
	// DSN 使用 driver-go 的 taosWS 格式，如 root:taosdata@ws(10.65.104.171:6041)/kayex_data
	DSN string `yaml:"dsn"`
	// SuperTable 网关写入的超级表
	SuperTable string `yaml:"super_table"`
	// TablePrefix 只处理以此为前缀的子表
	TablePrefix string `yaml:"table_prefix"`
}

// Columns 是读取和回写的列名。
type Columns struct {
	State     string `yaml:"state"`      // 工步号
	Queue     string `yaml:"queue"`      // 数据来源（1 实时 / 0 补发），只处理实时行；为空则不区分
	FurnaceNo string `yaml:"furnace_no"` // 回写：内部炉次号
	CrystalNo string `yaml:"crystal_no"` // 回写：内部晶编号
	IsFirst   string `yaml:"is_first"`   // 回写：是否首棒（0/1）
	// CaptureTime 上位机时间，写进台账的 start_capture_time / end_capture_time；为空或列不存在时写 NULL
	CaptureTime string `yaml:"capture_time"`
}

// Ledger 是炉次台账、晶棒台账：每一炉、每一根晶一行，记录开始和结束。
type Ledger struct {
	FurnaceTable string `yaml:"furnace_table"` // 炉次台账超级表，为空则不写
	CrystalTable string `yaml:"crystal_table"` // 晶棒台账超级表，为空则不写
	// Values 在晶棒的某个时刻把主表这些列的值抄进晶棒台账（DOUBLE 列，不存在时自动添加）；源列不存在时写 NULL
	Values []LedgerValue `yaml:"values"`
	// NeckValues 旧写法，等同于 at 为 neck_enter 的 Values，仍然兼容
	NeckValues []LedgerValue `yaml:"neck_values"`
}

// 抄值的时刻（LedgerValue.At）。引晶、等径的判断都穿透手动 0.0。
const (
	AtCrystalStart = "crystal_start" // 晶棒开始那一行
	AtNeckEnter    = "neck_enter"    // 每次进入引晶（10）那一行，引晶多次时以最后一次为准
	AtNeckExit     = "neck_exit"     // 每次从引晶跳到其他工步（不算 0）那一行，引晶多次时以最后一次为准
	AtBodyExit     = "body_exit"     // 第一段等径（13）的最后一行，离开等径时写
)

// LedgerValue 是抄进晶棒台账的一列：在 At 时刻，主表的 Source 列 → 晶棒台账的 Column 列。
type LedgerValue struct {
	Source string `yaml:"source"`
	Column string `yaml:"column"`
	At     string `yaml:"at"`
}

// CrystalValues 返回全部抄值配置（含旧写法 neck_values；与 values 同名的列以 values 为准，
// 这样只写了旧写法的现场配置和默认的 values 合在一起也不冲突）。
func (l Ledger) CrystalValues() []LedgerValue {
	out := append([]LedgerValue(nil), l.Values...)
	for _, v := range l.NeckValues {
		if slices.ContainsFunc(out, func(x LedgerValue) bool { return x.Column == v.Column }) {
			continue
		}
		v.At = AtNeckEnter
		out = append(out, v)
	}
	return out
}

// Processor 是处理参数。
type Processor struct {
	// PollInterval 轮询新数据的周期
	PollInterval time.Duration `yaml:"poll_interval"`
	// BatchSize 每张子表一次读取的行数
	BatchSize int `yaml:"batch_size"`
	// MaxBatchesPerCycle 每轮每张子表最多读几批，补历史数据时避免一张表占满一轮
	MaxBatchesPerCycle int `yaml:"max_batches_per_cycle"`
	// Workers 同时处理的子表数
	Workers int `yaml:"workers"`
	// StartFrom 没有处理记录的子表从这个时间开始处理：now = 程序启动时刻（之前的数据不处理）；
	// 也可以写具体时间（如 2026-10-01 00:00:00）；为空则从最早的数据开始
	StartFrom string `yaml:"start_from"`
	// StateFile 进度文件，记录每张子表处理到的位置和状态机状态
	StateFile string `yaml:"state_file"`
	// TableRefreshInterval 重新列出子表的周期，新炉台自动加入
	TableRefreshInterval time.Duration `yaml:"table_refresh_interval"`
	// LateCheckInterval 检查"落在进度之前、没处理到的行"的周期，0 表示不检查
	LateCheckInterval time.Duration `yaml:"late_check_interval"`
}

// Log 是日志配置。
type Log struct {
	Level string `yaml:"level"` // debug / info / warn / error
	File  string `yaml:"file"`  // 为空则只输出到控制台（journald）
}

func defaults() Config {
	return Config{
		TDengine: TDengine{SuperTable: "opc_data", TablePrefix: "opc_"},
		Columns: Columns{
			State:       "STATE",
			FurnaceNo:   "inner_furnace_no",
			CrystalNo:   "inner_crystal_no",
			IsFirst:     "is_first",
			CaptureTime: "HEART_DATETIME",
		},
		Ledger: Ledger{FurnaceTable: "inner_furnace_info", CrystalTable: "inner_crystal_info",
			Values: []LedgerValue{
				{"MAIN_POWER", "neck_main_power", AtNeckEnter},
				{"MAIN_POWER_SP", "neck_power_sp", AtNeckEnter},
				{"Neck_LATE_AVG_PULL_SPEED", "neck_late_speed", AtNeckExit},
				{"DB48DBD180", "target_diameter", AtCrystalStart},
				{"CRYSTAL_LENGTH", "body_length", AtBodyExit},
			}},
		Processor: Processor{
			PollInterval:         5 * time.Second,
			BatchSize:            5000,
			MaxBatchesPerCycle:   20,
			Workers:              8,
			StartFrom:            "now",
			StateFile:            "state.json",
			TableRefreshInterval: time.Minute,
			LateCheckInterval:    5 * time.Minute,
		},
		Log: Log{Level: "info", File: "logs/kx-inner-processor.log"},
	}
}

// Load 读取 config.yaml。进度文件、日志路径如为相对路径，转换为基于配置文件目录的绝对路径。
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件: %w", err)
	}
	cfg := defaults()
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析配置文件 %s: %w", path, err)
	}
	dir := filepath.Dir(path)
	cfg.Processor.StateFile = resolve(dir, cfg.Processor.StateFile)
	if cfg.Log.File != "" {
		cfg.Log.File = resolve(dir, cfg.Log.File)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("配置文件 %s:\n%w", path, err)
	}
	return &cfg, nil
}

// Database 从 DSN 中解析库名。
func (t TDengine) Database() string {
	dsn, _, _ := strings.Cut(t.DSN, "?")
	if i := strings.LastIndexByte(dsn, '/'); i >= 0 {
		return dsn[i+1:]
	}
	return ""
}

// Address 从 DSN 中解析 TDengine 地址（host:port），用于日志，不含用户名密码。
func (t TDengine) Address() string {
	_, rest, ok := strings.Cut(t.DSN, "(")
	if !ok {
		return ""
	}
	address, _, _ := strings.Cut(rest, ")")
	return address
}

// StartNow 判断 start_from 是否为 now（从程序启动时刻开始）。
func (p Processor) StartNow() bool { return strings.EqualFold(p.StartFrom, "now") }

// StartTime 解析 start_from 里的具体时间，为空或 now 时返回零值。
func (p Processor) StartTime() (time.Time, error) {
	if p.StartFrom == "" || p.StartNow() {
		return time.Time{}, nil
	}
	return time.ParseInLocation(timeLayout, p.StartFrom, Location)
}

// ValidIdentifier 判断是否为合法的 TDengine 表名/列名。
func ValidIdentifier(s string) bool { return identifierPattern.MatchString(s) }

func (c Config) validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}

	t := c.TDengine
	check(t.DSN != "", "tdengine.dsn 不能为空")
	check(ValidIdentifier(t.Database()), "tdengine.dsn 中必须包含合法的库名，如 .../kayex_data，当前: %q", t.Database())
	check(ValidIdentifier(t.SuperTable), "tdengine.super_table 不合法: %q", t.SuperTable)
	check(t.TablePrefix == "" || ValidIdentifier(t.TablePrefix), "tdengine.table_prefix 不合法: %q", t.TablePrefix)

	col := c.Columns
	for _, f := range []struct{ key, value string }{
		{"state", col.State}, {"furnace_no", col.FurnaceNo}, {"crystal_no", col.CrystalNo}, {"is_first", col.IsFirst},
	} {
		check(ValidIdentifier(f.value), "columns.%s 不合法: %q", f.key, f.value)
	}
	check(col.Queue == "" || ValidIdentifier(col.Queue), "columns.queue 不合法: %q", col.Queue)
	check(col.FurnaceNo != col.CrystalNo && col.FurnaceNo != col.IsFirst && col.CrystalNo != col.IsFirst,
		"columns.furnace_no、crystal_no、is_first 不能重名")
	check(col.CaptureTime == "" || ValidIdentifier(col.CaptureTime), "columns.capture_time 不合法: %q", col.CaptureTime)

	l := c.Ledger
	for _, f := range []struct{ key, value string }{{"furnace_table", l.FurnaceTable}, {"crystal_table", l.CrystalTable}} {
		check(f.value == "" || ValidIdentifier(f.value) && f.value != t.SuperTable, "ledger.%s 不合法或与 super_table 重名: %q", f.key, f.value)
	}
	check(l.FurnaceTable == "" || l.FurnaceTable != l.CrystalTable, "ledger.furnace_table 与 crystal_table 不能重名")
	seen := map[string]bool{}
	for _, v := range l.CrystalValues() {
		check(ValidIdentifier(v.Source) && ValidIdentifier(v.Column), "ledger.values 列名不合法: %q -> %q", v.Source, v.Column)
		check(slices.Contains([]string{AtCrystalStart, AtNeckEnter, AtNeckExit, AtBodyExit}, v.At),
			"ledger.values 的 at 必须是 crystal_start / neck_enter / neck_exit / body_exit，当前: %q（%s）", v.At, v.Column)
		check(!seen[v.Column], "ledger.values 的 column 重名: %q", v.Column)
		seen[v.Column] = true
	}

	p := c.Processor
	check(p.PollInterval >= time.Second, "processor.poll_interval 不能小于 1s")
	check(p.BatchSize >= 1 && p.BatchSize <= 100_000, "processor.batch_size 必须在 1~100000 之间")
	check(p.MaxBatchesPerCycle >= 1, "processor.max_batches_per_cycle 不能小于 1")
	check(p.Workers >= 1 && p.Workers <= 64, "processor.workers 必须在 1~64 之间")
	_, err := p.StartTime()
	check(err == nil, "processor.start_from 应为 now、空或 %q 格式的时间，当前: %q", timeLayout, p.StartFrom)
	check(p.StateFile != "", "processor.state_file 不能为空")
	check(p.TableRefreshInterval >= 10*time.Second, "processor.table_refresh_interval 不能小于 10s")
	check(p.LateCheckInterval >= 0, "processor.late_check_interval 不能为负")

	return errors.Join(errs...)
}

func resolve(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}
