package processor

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"kx-inner-processor/internal/config"
	"kx-inner-processor/internal/machine"
)

func TestLedgerRow(t *testing.T) {
	p := &Processor{
		cfg: &config.Config{Ledger: config.Ledger{FurnaceTable: "inner_furnace_info", CrystalTable: "inner_crystal_info",
			Values: []config.LedgerValue{
				{Source: "MAIN_POWER_SP", Column: "neck_power_sp", At: config.AtNeckEnter},
				{Source: "Neck_LATE_AVG_PULL_SPEED", Column: "neck_late_speed", At: config.AtNeckExit},
				{Source: "DB48DBD180", Column: "target_diameter", At: config.AtCrystalStart},
				{Source: "CRYSTAL_LENGTH", Column: "body_length", At: config.AtBodyExit},
			}}},
		database: "kx_opc",
	}
	tags := tagInfo{deviceID: "BB004", deviceIP: "10.65.111.4"}

	// 第 i 行的 ts = 1000+i；源列：功率设定 = 50+i，后段拉速 = 300+i，目标直径 = 282，晶体长度 = 10*i
	states := []string{
		"16.0", "0.0", // 1000 首行（看不到开头，不写），1001 进入空缺
		"1.0", "5.0", "24.1", // 1002 开炉，1003 熔料
		"7.1", "8.0", "10.0", "25.1", // 1005 首棒开始；1007 第一次引晶，1008 引晶失败提出籽晶
		"7.2", "10.0", "0.0", "11.0", // 1009 回到预热：第二根开始；1010 引晶，1011 手动，1012 放肩（离开引晶，取这一行的拉速）
		"13.0", "13.0", "0.0", "14.0", // 1013 等径，1015 手动，1016 收尾（第一段等径结束，取上一行 1015 的长度）
		"20.0", "25.1", "24.1", // 1018 离开结束段：第二根结束，整棒
		"7.2", "10.0", "11.0", "13.0", "20.1", // 1020 第三根；1024 等径后直接取段：不是整棒
		"10.0", "11.0", // 1025 取段之后直接进生长工步（引晶）：第四根开始，同一行进入引晶
		"16.1", "35.0", // 1027 停炉，1028 空缺：炉次、晶棒结束
		"3.0", "4.0", "19.0", "16.0", "0.0", // 1029 开炉，1031 煅烧，1033 空缺：这一炉是煅烧炉次
	}
	var (
		state  *machine.State
		ledger ledgerState
		got    []string
	)
	for i, s := range states {
		ts := int64(1000 + i)
		prevState := state
		next, res := machine.Step(state, s, func(kind byte) string { return fmt.Sprintf("%c%d", kind, ts) })
		state = &next
		r := sourceRow{ts: ts, state: s, capture: fmt.Sprintf("t%d", i),
			vals: []any{float32(50 + i), float32(300 + i), float32(282), float32(10 * i)}}
		for _, op := range p.ledgerRow(tags, &ledger, prevState, res, r) {
			got = append(got, fmt.Sprintf("%d %s", ts, summarize(op.sql)))
		}
	}

	want := []string{
		"1002 炉次 1002 开始 inner_furnace_no=F1002",
		"1003 炉次 1002 melt_ts=1003",
		"1005 炉次 1002 preheat_prep_ts=1005",
		"1005 晶棒 1005 开始 inner_furnace_no=F1002 inner_crystal_no=C1005 is_first=1 crystal_seq=1 target_diameter=282",
		"1006 炉次 1002 preheat_dip_ts=1006",
		"1007 晶棒 1005 neck_ts=1007 neck_power_sp=57",           // 第一次引晶
		"1008 晶棒 1005 neck_late_speed=308",                     // 引晶失败离开：先记一次
		"1009 晶棒 1005 结束 end_ts=1008 is_whole=0 body_length=0", // 回到预热：失败的这一根到上一行为止
		"1009 晶棒 1009 开始 inner_furnace_no=F1002 inner_crystal_no=C1009 is_first=0 crystal_seq=2 target_diameter=282",
		"1010 晶棒 1009 neck_ts=1010 neck_power_sp=60", // 第二根自己的引晶，不覆盖第一根
		"1012 晶棒 1009 neck_late_speed=312",           // 手动之后进放肩：取放肩这一行
		"1013 晶棒 1009 body_ts=1013",                  // 第一次进入等径
		"1016 晶棒 1009 body_length=150",               // 离开等径：取上一行（1015）的长度
		"1018 晶棒 1009 结束 end_ts=1017 is_whole=1",     // 经过收尾：整棒
		"1020 晶棒 1020 开始 inner_furnace_no=F1002 inner_crystal_no=C1020 is_first=0 crystal_seq=3 target_diameter=282",
		"1021 晶棒 1020 neck_ts=1021 neck_power_sp=71",
		"1022 晶棒 1020 neck_late_speed=322",
		"1023 晶棒 1020 body_ts=1023",
		"1024 晶棒 1020 body_length=230",           // 离开等径直接取段：取上一行（1023）的长度
		"1025 晶棒 1020 结束 end_ts=1024 is_whole=0", // 没有收尾：不是整棒
		"1025 晶棒 1025 开始 inner_furnace_no=F1002 inner_crystal_no=C1025 is_first=0 crystal_seq=4 target_diameter=282",
		"1025 晶棒 1025 neck_ts=1025 neck_power_sp=75", // 开始的同一行进入引晶
		"1026 晶棒 1025 neck_late_speed=326",
		"1028 炉次 1002 结束 end_ts=1027 is_calcination=0",
		"1028 晶棒 1025 结束 end_ts=1027 is_whole=0 body_length=0", // 一直没进等径：等径长度记 0
		"1029 炉次 1029 开始 inner_furnace_no=F1029",
		"1033 炉次 1029 结束 end_ts=1032 is_calcination=1", // 开炉后出现过 19：煅烧炉次
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("得到：\n%s\n期望：\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if ledger.FurnaceKey != 0 || ledger.CrystalKey != 0 || ledger.Calcined || ledger.Tailed || ledger.BodyDone {
		t.Fatalf("最后的台账状态 %+v", ledger)
	}
}

var insertRE = regexp.MustCompile("^INSERT INTO kx_opc\\.`(\\w+)` \\(ts, `device_ip`, (.*)\\) VALUES \\((\\d+), '([^']*)', (.*)\\)$")

// summarize 把台账语句写成"表 主键 [开始/结束] 列=值 …"；主键里的 device_ip 必须是本炉台的 IP。
func summarize(q string) string {
	m := insertRE.FindStringSubmatch(q)
	if m == nil || m[4] != "10.65.111.4" {
		return "看不懂的语句：" + q
	}
	table := map[string]string{"inner_furnace_info": "炉次", "inner_crystal_info": "晶棒"}[m[1]]
	cols := strings.Split(m[2], ", ")
	vals := strings.Split(m[5], ", ")
	out := []string{table, m[3]}
	switch {
	case strings.Contains(m[2], "`start_ts`"):
		out = append(out, "开始")
	case strings.Contains(m[2], "`end_ts`"):
		out = append(out, "结束")
	}
	for i, c := range cols {
		c = strings.Trim(c, "`")
		switch c {
		case "device_id", "start_ts", "start_capture_time", "end_capture_time":
			continue
		}
		out = append(out, c+"="+strings.Trim(vals[i], "'"))
	}
	return strings.Join(out, " ")
}
