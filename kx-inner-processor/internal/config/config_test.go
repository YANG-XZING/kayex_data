package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOldNeckValuesStillLoad(t *testing.T) {
	// 现场旧版 config.yaml 只有 neck_values：和默认的 values 合并后不应重名报错
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "tdengine:\n  dsn: root:taosdata@ws(127.0.0.1:6041)/kx_opc\n" +
		"ledger:\n  neck_values:\n    - { source: MAIN_POWER, column: neck_main_power }\n" +
		"    - { source: MAIN_POWER_SP, column: neck_power_sp }\n    - { source: X_EXTRA, column: neck_extra }\n"
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range cfg.Ledger.CrystalValues() {
		got[v.Column] = v.At
	}
	want := map[string]string{
		"neck_main_power": AtNeckEnter, "neck_power_sp": AtNeckEnter, "neck_late_speed": AtNeckExit,
		"target_diameter": AtCrystalStart, "body_length": AtBodyExit, "neck_extra": AtNeckEnter,
	}
	if len(got) != len(want) {
		t.Fatalf("得到 %v，期望 %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s: 得到 %q，期望 %q", k, got[k], v)
		}
	}
}

func TestBadValueAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "tdengine:\n  dsn: root:taosdata@ws(127.0.0.1:6041)/kx_opc\n" +
		"ledger:\n  values:\n    - { source: A, column: a, at: somewhere }\n"
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("at 写错应该报错")
	}
}
