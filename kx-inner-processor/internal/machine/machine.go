// Package machine 是内部炉次号、内部晶编号、首棒标记的状态机：按工步号 STATE 逐行推进。
//   - 炉次：停炉（16.x）是一炉的终点；停炉段结束后到下一次开炉（冷启动 1.0~4.0）之间是空缺段，
//     炉次号、晶编号都不写；开炉时开新炉。停炉码缺失时：没有停炉就拆炉（35.0）当作停炉，
//     没有停炉就冷启动直接开新炉。
//   - 晶棒：以预热（7.x）为起点、结束段（收尾/取段/放断/停炉）为终点。结束段之后第一次进入生长工步
//     （7.x~13，正常是 7.x，取段、放断后常没有 7、直接从 8.0 开始）开下一根晶。
//     结束段之后、下一根晶之前的复投加料段（25.x/24.x/23.0 等）不属于任何晶棒，没有晶编号；
//     开炉到第一个 7 之间是本炉的初始熔料阶段，同样只有炉次号。
//     结束段缺失时以预热为界：这根晶已经进过引晶（10~13），没有结束段又回到预热（7.x / 8.0，
//     如引晶失败 10 → 25.1 → 7.2），从这一行起开下一根晶，中间的 25.x 仍属上一根。
//     还没进过引晶时回到预热（7.0/7.2 来回切换、9 → 8 回调、引晶前 25.1 重来）不切开。
//   - 首棒：开炉后的第一根晶整段标记为首棒，同一炉的下一根晶开始取消。
//   - 棒次：本炉第几根晶，开炉清零、每开一根晶加 1；看不到开炉的炉次（数据从一炉中途开始）不编棒次。
package machine

import (
	"math"
	"slices"
	"strconv"
	"strings"
)

// Manual 手动工步：中性，不换号也不改变结束段标记，判断"工步是否变化"时穿透它取上一个非手动工步。
const Manual = "0.0"

// Dismantle 自动拆炉：这一炉已经停了。正常都在停炉码之后（已在空缺段）；本炉出过晶棒、没有停炉码
// 直接拆炉时，当前炉次、晶棒到上一行为止，本行起进入空缺段。
const Dismantle = "35.0"

var (
	// StopSteps 停炉码：16.0 非取段停炉 / 16.1 取段停炉 / 16.2 异常停炉——一炉的终点。
	StopSteps = []string{"16.0", "16.1", "16.2"}

	// ColdSteps 冷启动码：1.0 初始化 / 2.0 抽空 / 3.0 检漏 / 4.0 压力化。停炉之后遇到其中第一个即为开炉；
	// 停炉码缺失时也一样：除了开炉后、第一根晶之前，遇到冷启动就开新炉。
	// 含 3.0：初始化/抽空常被手动 0.0 吞掉，检漏是能露出来的冷启动。
	ColdSteps = []string{"1.0", "2.0", "3.0", "4.0"}

	// EndingSteps 结束段：一根晶的收官标志。收尾段本身仍属正在结束的这根晶，离开结束段才开始下一根。
	//	收尾：14.0 循环收尾 / 14.1 完结收尾 / 15.0 快速收尾
	//	取段冷却：20.0 加料 / 20.1 调温 / 20.2 结晶
	//	放断：21.2 放断提出（等径中途断棒）
	//	停炉：16.0 / 16.1 / 16.2
	// 32.0 回熔、30.0 紧急安全保护是否也算结束待确认，暂不纳入。
	EndingSteps = []string{"14.0", "14.1", "15.0", "20.0", "20.1", "20.2", "21.2", "16.0", "16.1", "16.2"}

	// TailSteps 收尾：14.0 循环收尾 / 14.1 完结收尾 / 15.0 快速收尾。经过收尾的晶棒是整棒，其他结束方式
	// （等径后直接取段、停炉、放断等）都不是。
	TailSteps = []string{"14.0", "14.1", "15.0"}
)

// IsStop、IsCold、IsEnding、IsTail 判断工步号（已归一化）属于哪一类。
func IsStop(s string) bool   { return slices.Contains(StopSteps, s) }
func IsCold(s string) bool   { return slices.Contains(ColdSteps, s) }
func IsEnding(s string) bool { return slices.Contains(EndingSteps, s) }
func IsTail(s string) bool   { return slices.Contains(TailSteps, s) }

// Effective 是状态里上一个有效工步：上一行是手动 0.0 时取它之前最后一个非手动工步。
func (s State) Effective() string {
	if s.StateNo == Manual {
		return s.PreStateNo
	}
	return s.StateNo
}

// IsGrowth 生长工步：7.x 预热准备、8.0 预热/熔接、9.0 调温、10.0 引晶、11.0 放肩、12.0 转肩、13.0 等径。
// 结束段之后进入其中任一个即开下一根晶。
func IsGrowth(s string) bool {
	m, ok := Major(s)
	return ok && m >= 7 && m <= 13
}

// IsPreheat 预热：7.x 预热准备、8.0 预热/熔接（取段、放断后常没有 7，直接从 8.0 开始）。
func IsPreheat(s string) bool {
	m, ok := Major(s)
	return ok && (m == 7 || m == 8)
}

// ReachedNeck 引晶及之后的生长工步：10.0 引晶、11.0 放肩、12.0 转肩、13.0 等径。
func ReachedNeck(s string) bool {
	m, ok := Major(s)
	return ok && m >= 10 && m <= 13
}

// Major 返回工步号的大工步（整数部分），如 "7.2" -> 7；不是数字时返回 false。
func Major(s string) (int, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return int(math.Floor(f)), true
}

// State 是某台炉处理完上一行后的状态，保存在进度文件里，重启后接着推进。
type State struct {
	StateNo    string `json:"state_no"`     // 上一个有效工步号（空工步号的行不推进状态）
	PreStateNo string `json:"pre_state_no"` // 截至上一行的最后一个非手动工步号，用于穿透手动 0.0
	FurnaceNo  string `json:"furnace_no"`   // 当前内部炉次号（空缺段里保留停炉前的号，但不输出）
	CrystalNo  string `json:"crystal_no"`   // 当前内部晶编号（开炉后第一个 7 之前为空）
	IsFirst    bool   `json:"is_first"`     // 当前这根晶是否为本炉首棒
	Ending     bool   `json:"ending"`       // 上一根晶已结束（收尾/取段/放断/停炉之后，或刚开炉），等待下一个生长工步开新晶
	Fresh      bool   `json:"fresh"`        // 本炉还没开出晶棒：下一根晶是首棒
	Necked     bool   `json:"necked"`       // 当前这根晶已经进过引晶（10~13）：没有结束段又回到预热时开下一根
	Seq        int    `json:"seq"`          // 本炉已开出的晶棒数，当前这根的棒次（SeqOK 时有效）
	SeqOK      bool   `json:"seq_ok"`       // 看得到这一炉的开头，棒次可数；看不到开头的炉次不编棒次
	Stopped    bool   `json:"stopped"`      // 是否已停炉、等待下一次开炉
	Idle       bool   `json:"idle"`         // 是否处于停炉后的空缺段（不编号）
}

// Result 是一行的计算结果。空缺段的炉次号、晶编号为空，首棒为 false。
type Result struct {
	FurnaceNo string
	CrystalNo string
	IsFirst   bool
	Initial   bool // 本炉初始阶段：开炉到首棒结束（不回写，只用于炉次台账的工步时间点）
	Seq       int  // 棒次：这根晶是本炉第几根，从 1 起；0 表示没有晶编号或数不出来（不回写，写晶棒台账）
}

// Result 是这一状态下当前行的结果（空缺段为空）。
func (s State) Result() Result {
	if s.Idle {
		return Result{}
	}
	r := Result{FurnaceNo: s.FurnaceNo, CrystalNo: s.CrystalNo, IsFirst: s.IsFirst, Initial: s.Fresh || s.IsFirst}
	if s.SeqOK && s.CrystalNo != "" {
		r.Seq = s.Seq
	}
	return r
}

// Step 用一行的工步号推进状态，返回新状态和本行的结果。prev 为 nil 表示这台炉还没有任何状态（首行）。
// newID 生成新号（程序里用 UUID），kind 为 'F'（炉次）或 'C'（晶棒），便于测试里区分；同一行内每种 kind 至多调用一次。
func Step(prev *State, stateNo string, newID func(kind byte) string) (State, Result) {
	if prev == nil {
		// 首行：直接铸新炉次号。只有首行恰好是冷启动工步时才能确定是一炉的开头（之后的第一根晶才算首棒）。
		// 首行在生长、结束段或手动：属于某一根晶，给晶编号（看不到开头，不算首棒）；
		// 其他工步（加料、熔料等）：不在晶棒里，等下一个生长工步开新晶
		next := State{
			StateNo:   stateNo,
			FurnaceNo: newID('F'),
			Stopped:   IsStop(stateNo),
		}
		switch {
		case stateNo == Dismantle:
			next.Stopped, next.Idle = true, true
		case IsCold(stateNo):
			next.Ending, next.Fresh, next.SeqOK = true, true, true
		case IsGrowth(stateNo) || stateNo == Manual:
			next.CrystalNo = newID('C')
		case IsEnding(stateNo):
			next.CrystalNo = newID('C')
			next.Ending = true
		default:
			next.Ending = true
		}
		if stateNo != Manual {
			next.PreStateNo = stateNo
		}
		next.Necked = next.CrystalNo != "" && ReachedNeck(stateNo)
		return next, next.Result()
	}

	next := *prev
	// 本行没有工步号：沿用上一行的号，不推进状态，避免瞬时丢点污染状态
	if stateNo == "" {
		return next, next.Result()
	}

	// 有效的上一个工步号：上一行是手动 0.0 时穿透取它之前最后一个非手动工步
	pre := prev.StateNo
	if pre == Manual {
		pre = prev.PreStateNo
	}
	changed := pre == "" || stateNo != pre

	switch {
	case changed && IsCold(stateNo) && (prev.Stopped || !prev.Fresh):
		// 停炉后第一个冷启动：开炉，新炉次；晶编号等第一个 7 再开，那一根是首棒。
		// 停炉码缺失（没有停炉就冷启动，如断档期间停炉、等径中途手动停炉）也算开炉，上一炉、上一根晶到上一行为止；
		// 开炉后、第一根晶之前反复冷启动（Fresh）不算
		next.FurnaceNo = newID('F')
		next.CrystalNo = ""
		next.IsFirst = false
		next.Stopped, next.Idle = false, false
		next.Ending, next.Fresh = true, true
		next.Seq, next.SeqOK = 0, true
	case prev.Idle:
		// 空缺段：直到开炉都不编号（期间再出现停炉码、拆炉也一样）
	case stateNo == Dismantle && !prev.Fresh:
		// 已经出过晶棒、没有停炉码就拆炉：这一炉已经停了，本行起进入空缺段。
		// 开炉后、第一根晶之前的拆炉是开炉准备（停炉后常先 3.0/2.0 再拆炉、装料），不算
		next.Stopped, next.Idle, next.Ending = true, true, true
	case IsStop(stateNo):
		// 停炉段仍属当前炉、当前晶
		next.Stopped, next.Ending = true, true
	case prev.Stopped:
		// 停炉段结束（含手动 0.0）、还没开炉：进入空缺段
		next.Idle = true
	case stateNo == Manual:
		// 手动：中性
	case IsEnding(stateNo):
		// 进入/停留在结束段：仍算当前这根晶
		next.Ending = true
	case prev.Ending && IsGrowth(stateNo):
		// 结束之后第一次进入生长工步：下一根晶；本炉第一根是首棒
		next.CrystalNo = newID('C')
		next.IsFirst = prev.Fresh
		next.Ending, next.Fresh = false, false
		next.Necked = false
		next.Seq++
	case prev.Ending:
		// 结束之后的其他工步（复投加料 25.x/24.x/23.0、熔料 5.0 等）：这根晶到上一行为止，本行起没有晶编号
		next.CrystalNo = ""
		next.IsFirst = false
	case prev.Necked && IsPreheat(stateNo):
		// 结束段缺失、以预热为界：已经引过晶又回到预热（引晶失败 10 → 25.1 → 7.2 重来），开下一根晶
		next.CrystalNo = newID('C')
		next.IsFirst = false
		next.Necked = false
		next.Seq++
	default:
		// 晶棒生长中的其他工步（如引晶中途提出籽晶 25.1）：仍属这根晶
	}

	// 没有晶编号时清零；进入引晶及之后的工步时置位（重启升级时正在拉的晶，下一行也能补上）
	if next.CrystalNo == "" {
		next.Necked = false
	} else if ReachedNeck(stateNo) {
		next.Necked = true
	}

	next.StateNo = stateNo
	next.PreStateNo = pre
	if stateNo != Manual {
		next.PreStateNo = stateNo
	}
	return next, next.Result()
}

// Normalize 把工步号统一成一位小数的字符串（1 -> "1.0"，7.2 -> "7.2"），
// 无论库里是 FLOAT、DOUBLE、整数还是字符串，都能和 "1.0"/"16.1" 等常量比较。取不到值时返回空串。
func Normalize(v any) string {
	var f float64
	switch x := v.(type) {
	case nil:
		return ""
	case float64:
		f = x
	case float32:
		f = float64(x)
	case int64:
		f = float64(x)
	case int32:
		f = float64(x)
	case int16:
		f = float64(x)
	case int8:
		f = float64(x)
	case int:
		f = float64(x)
	case uint64:
		f = float64(x)
	case uint32:
		f = float64(x)
	case uint16:
		f = float64(x)
	case uint8:
		f = float64(x)
	case string:
		return normalizeText(x)
	case []byte:
		return normalizeText(string(x))
	default:
		return ""
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return ""
	}
	return strconv.FormatFloat(f, 'f', 1, 64)
}

func normalizeText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return s
}
