package machine

import (
	"fmt"
	"testing"
)

type want struct {
	state   string
	furnace string
	crystal string
	first   bool
}

// run 依次推进，新号用"种类+行号"表示，便于看出是哪一行开的号。
func run(t *testing.T, rows []want) {
	t.Helper()
	var prev *State
	for i, w := range rows {
		next, res := Step(prev, w.state, func(kind byte) string { return fmt.Sprintf("%c%d", kind, i) })
		if res.FurnaceNo != w.furnace || res.CrystalNo != w.crystal || res.IsFirst != w.first {
			t.Fatalf("第 %d 行 工步 %q：得到 (%q, %q, %v)，期望 (%q, %q, %v)",
				i, w.state, res.FurnaceNo, res.CrystalNo, res.IsFirst, w.furnace, w.crystal, w.first)
		}
		prev = &next
	}
}

func TestFurnaceCycle(t *testing.T) {
	run(t, []want{
		{"16.0", "F0", "C0", false}, // 首行是停炉：不知道这一炉从哪开始，不算首棒
		{"0.0", "", "", false},      // 停炉段结束：空缺，不编号
		{"1.0", "F2", "", false},    // 停炉后首个冷启动：开炉，新炉次；晶编号等第一个 7
		{"2.0", "F2", "", false},
		{"3.0", "F2", "", false},
		{"0.0", "F2", "", false},
		{"1.0", "F2", "", false}, // 开机段 1,2,3,0,1 反复：同一炉
		{"5.0", "F2", "", false}, // 初始熔料、加料：还没有晶
		{"24.1", "F2", "", false},
		{"23.0", "F2", "", false},
		{"7.0", "F2", "C10", true}, // 第一个 7：首棒开始
		{"0.0", "F2", "C10", true},
		{"7.0", "F2", "C10", true}, // 手动穿透，不算变化
		{"8.0", "F2", "C10", true},
		{"9.0", "F2", "C10", true},
		{"8.0", "F2", "C10", true}, // 9 → 8 回调：同一根晶
		{"10.0", "F2", "C10", true},
		{"25.1", "F2", "C10", true}, // 提出籽晶：还没回到预热，仍是这根晶
		{"25.0", "F2", "C10", true},
		{"8.0", "F2", "C19", false}, // 引过晶又回到预热、没有结束段：下一根晶，不再是首棒
		{"13.0", "F2", "C19", false},
		{"14.0", "F2", "C19", false}, // 收尾仍属这根晶
		{"20.0", "F2", "C19", false},
		{"0.0", "F2", "C19", false}, // 手动中性：仍属这根晶
		{"25.1", "F2", "", false},   // 结束之后的复投加料：不属于任何晶棒
		{"24.1", "F2", "", false},
		{"0.0", "F2", "", false},
		{"23.0", "F2", "", false},
		{"7.0", "F2", "C28", false}, // 下一个 7：第二根晶，不是首棒
		{"13.0", "F2", "C28", false},
		{"21.2", "F2", "C28", false}, // 放断
		{"25.0", "F2", "", false},
		{"8.0", "F2", "C32", false}, // 放断后没有 7、直接 8：也开新晶
		{"20.1", "F2", "C32", false},
		{"7.2", "F2", "C34", false},  // 取段后直接 7.2
		{"16.1", "F2", "C34", false}, // 停炉段仍属当前炉、当前晶
		{"", "F2", "C34", false},     // 空工步号：不推进
		{"16.0", "F2", "C34", false},
		{"35.0", "", "", false}, // 停炉后的检修等工步：空缺
		{"0.0", "", "", false},
		{"16.0", "", "", false}, // 空缺段里再出现停炉码：仍空缺
		{"28.0", "", "", false},
		{"3.0", "F42", "", false}, // 开炉
		{"4.0", "F42", "", false},
	})
}

func TestPreheatBoundary(t *testing.T) {
	// BB008 11-06 的真实序列：引晶失败，手动、复位后重新预热，没有结束段
	run(t, []want{
		{"1.0", "F0", "", false},
		{"7.2", "F0", "C1", true},
		{"8.0", "F0", "C1", true},
		{"9.0", "F0", "C1", true},
		{"10.0", "F0", "C1", true},
		{"0.0", "F0", "C1", true},
		{"25.1", "F0", "C1", true}, // 复位段属于失败的这一根
		{"7.2", "F0", "C7", false}, // 回到预热：下一根晶
		{"8.0", "F0", "C7", false},
		{"9.0", "F0", "C7", false},
		{"10.0", "F0", "C7", false},
		{"11.0", "F0", "C7", false},
		{"13.0", "F0", "C7", false},
		{"20.0", "F0", "C7", false},
	})
	// A-012 11-07：第二次预热后没引晶又复位重来，只切一次，不产生没有引晶的空晶棒
	run(t, []want{
		{"1.0", "F0", "", false},
		{"7.2", "F0", "C1", true},
		{"9.0", "F0", "C1", true},
		{"10.0", "F0", "C1", true},
		{"25.1", "F0", "C1", true},
		{"7.2", "F0", "C5", false},
		{"8.0", "F0", "C5", false},
		{"9.0", "F0", "C5", false},
		{"25.1", "F0", "C5", false},
		{"7.2", "F0", "C5", false},
		{"8.0", "F0", "C5", false},
		{"9.0", "F0", "C5", false},
		{"10.0", "F0", "C5", false},
	})
	// 引晶前来回切换、回调，引晶后回到调温：都不切开
	run(t, []want{
		{"1.0", "F0", "", false},
		{"7.0", "F0", "C1", true},
		{"7.2", "F0", "C1", true},
		{"7.0", "F0", "C1", true},
		{"8.0", "F0", "C1", true},
		{"9.0", "F0", "C1", true},
		{"8.0", "F0", "C1", true},
		{"10.0", "F0", "C1", true},
		{"9.0", "F0", "C1", true},
		{"10.0", "F0", "C1", true},
		{"0.0", "F0", "C1", true},
		{"10.0", "F0", "C1", true},
	})
	// 手动穿插、放肩后失败同样以预热为界；有结束段时走结束段规则，不会多切
	run(t, []want{
		{"1.0", "F0", "", false},
		{"7.0", "F0", "C1", true},
		{"10.0", "F0", "C1", true},
		{"11.0", "F0", "C1", true},
		{"0.0", "F0", "C1", true},
		{"7.2", "F0", "C5", false},
		{"10.0", "F0", "C5", false},
		{"20.1", "F0", "C5", false},
		{"8.0", "F0", "C8", false},
	})
}

func TestMissingStop(t *testing.T) {
	// 没有停炉码：断档期间停炉，取段之后直接冷启动 → 开新炉
	run(t, []want{
		{"1.0", "F0", "", false},
		{"7.0", "F0", "C1", true},
		{"20.0", "F0", "C1", true},
		{"0.0", "F0", "C1", true},
		{"3.0", "F4", "", false},
		{"4.0", "F4", "", false},
		{"5.0", "F4", "", false},
		{"7.0", "F4", "C7", true},
	})
	// 等径中途手动停炉：没有停炉码就冷启动 → 开新炉；之后的拆炉、装料、再冷启动都是这一炉的开炉准备
	run(t, []want{
		{"1.0", "F0", "", false},
		{"7.0", "F0", "C1", true},
		{"13.0", "F0", "C1", true},
		{"0.0", "F0", "C1", true},
		{"3.0", "F4", "", false},
		{"2.0", "F4", "", false},
		{"35.0", "F4", "", false},
		{"28.0", "F4", "", false},
		{"1.0", "F4", "", false},
		{"5.0", "F4", "", false},
		{"7.0", "F4", "C10", true},
	})
	// 停炉后先 3.0/2.0 再拆炉：开炉准备，同一炉
	run(t, []want{
		{"7.0", "F0", "C0", false},
		{"16.1", "F0", "C0", false},
		{"0.0", "", "", false},
		{"3.0", "F3", "", false},
		{"35.0", "F3", "", false},
		{"4.0", "F3", "", false},
		{"5.0", "F3", "", false},
	})
	// 没有停炉码直接拆炉：本行起空缺
	run(t, []want{
		{"7.0", "F0", "C0", false},
		{"13.0", "F0", "C0", false},
		{"35.0", "", "", false},
		{"0.0", "", "", false},
		{"3.0", "F4", "", false},
	})
	// 开炉后第一根晶之前反复冷启动：同一炉
	run(t, []want{
		{"16.0", "F0", "C0", false},
		{"0.0", "", "", false},
		{"1.0", "F2", "", false},
		{"5.0", "F2", "", false},
		{"3.0", "F2", "", false},
	})
}

func TestCalcinationOnly(t *testing.T) {
	// 只煅烧、没出晶棒的一炉（104.57 06-18）：照样是一个炉次，没有晶编号
	run(t, []want{
		{"16.0", "F0", "C0", false},
		{"0.0", "", "", false},
		{"3.0", "F2", "", false},
		{"4.0", "F2", "", false},
		{"19.0", "F2", "", false}, // 煅烧
		{"16.0", "F2", "", false},
		{"0.0", "", "", false},
		{"35.0", "", "", false},
		{"1.0", "F8", "", false}, // 下一炉
		{"5.0", "F8", "", false},
		{"7.0", "F8", "C10", true},
	})
}

func TestSeq(t *testing.T) {
	steps := func(first *State, codes ...string) []int {
		var out []int
		st := first
		for i, c := range codes {
			next, res := Step(st, c, func(kind byte) string { return fmt.Sprintf("%c%d", kind, i) })
			out = append(out, res.Seq)
			st = &next
		}
		return out
	}
	check := func(got []int, want ...int) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("棒次 %v，期望 %v", got, want)
		}
	}
	// 看不到开炉：不编棒次；停炉后开炉：从 1 数起，加料段、空缺段为 0
	check(steps(nil, "13.0", "20.0", "7.0", "16.1", "0.0", "1.0", "5.0", "7.0", "13.0", "20.0", "24.1", "8.0", "21.2", "7.2"),
		0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 0, 2, 2, 3)
	// 停炉码缺失的冷启动也重新数
	check(steps(nil, "1.0", "7.0", "20.0", "3.0", "5.0", "7.0"), 0, 1, 1, 0, 0, 1)
	// 引晶失败以预热为界：棒次加 1
	check(steps(nil, "1.0", "7.2", "10.0", "25.1", "7.2", "10.0", "13.0"), 0, 1, 1, 1, 2, 2, 2)
}

func TestFirstRowColdStart(t *testing.T) {
	run(t, []want{
		{"1.0", "F0", "", false},
		{"2.0", "F0", "", false},
		{"7.0", "F0", "C2", true},
		{"14.1", "F0", "C2", true},
		{"6.0", "F0", "", false},
		{"7.2", "F0", "C5", false},
	})
}

func TestFirstRowMidFurnace(t *testing.T) {
	// 首行在加料段：不在晶棒里，下一个生长工步开新晶
	run(t, []want{
		{"24.1", "F0", "", false},
		{"23.0", "F0", "", false},
		{"7.0", "F0", "C2", false},
	})
	// 首行在收尾：属于一根看不到开头的晶，离开收尾后不再编号
	run(t, []want{
		{"14.0", "F0", "C0", false},
		{"25.1", "F0", "", false},
		{"8.0", "F0", "C2", false},
	})
	// 首行在生长中（含手动）：就是这一根晶，后面的生长工步不换号
	run(t, []want{
		{"0.0", "F0", "C0", false},
		{"9.0", "F0", "C0", false},
		{"13.0", "F0", "C0", false},
		{"14.0", "F0", "C0", false},
		{"8.0", "F0", "C4", false},
	})
}

func TestNormalize(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{nil, ""},
		{float32(16.1), "16.1"},
		{float32(7.2), "7.2"},
		{float64(1), "1.0"},
		{int64(10), "10.0"},
		{uint8(3), "3.0"},
		{" 7.20 ", "7.2"},
		{[]byte("21.2"), "21.2"},
		{"", ""},
	}
	for _, c := range cases {
		if got := Normalize(c.in); got != c.want {
			t.Errorf("Normalize(%#v) = %q，期望 %q", c.in, got, c.want)
		}
	}
}
