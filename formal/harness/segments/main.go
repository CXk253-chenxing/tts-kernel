// Command segments-check 是形式化证明的「实现对照」侧：
//
// 它把 Coq 证明 (formal/coq/Segments.v) 里陈述的不变式，直接在真实 Go 实现
// engine.PlanSegments 上做穷举/边界检验。两边性质一一对应：
//
//	Coq 定理                    本程序检查项
//	--------------------------  --------------------------------------------
//	plan_none                   case "total<=0 => len(segs)==0"
//	plan_count_pos              case "count>=1"
//	plan_count_le_conn          case "count<=clamp(conn)"
//	plan_count_le_total         case "count<=total"
//	plan_count_mul_minseg_le    case "count*minSeg<=total"
//	plan_base_ge1               case "base>=1"
//	plan_base_mul_le            case "count*base<=total"
//	plan_base_ge_minseg         case "total>=minSeg => base>=minSeg"
//	plan_tiles                  case "相邻首尾相接、末段到 total-1"
//	plan_length                 case "各段长度之和 == total"
//	plan_cover                  case "[0,total) 每个字节恰落一段"
//	plan_disjoint               case "任意两段不交叠"
//	plan_within                 case "每段非空且落在 [0,total)"
//	plan_last_segment           case "存在段终点 == total-1"
//
// 输出 JSON（便于 CI / diff 消费）：
//
//	{"cases":N,"checked":N,"violations":[],"vectors":[...]}
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"

	"tts-kernel/internal/engine"
)

// violation 记录一条与 Coq 定理矛盾的实现行为。
type violation struct {
	Case   string `json:"case"`
	Total  int64  `json:"total"`
	Conn   int    `json:"conn"`
	MinSeg int64  `json:"minseg"`
	Detail string `json:"detail"`
}

// vector 是本程序检查的核心性质集合（与 Coq 的对应关系见上表）。
type vector struct {
	Total  int64 `json:"total"`
	Conn   int   `json:"conn"`
	MinSeg int64 `json:"minseg"`
	Count  int   `json:"count"`
	Base   int64 `json:"base"`
	Sum    int64 `json:"sum"`
	Tiles  bool  `json:"tiles"`
	Cover  bool  `json:"cover"`
	Disj   bool  `json:"disjoint"`
	Within bool  `json:"within"`
	LastOK bool  `json:"lastok"`
}

// check 实现全部性质检查，返回 (向量, 违规列表)。
func check(total int64, conn int, minSeg int64) (vector, []violation) {
	segs := engine.PlanSegments(total, conn, minSeg)
	v := vector{Total: total, Conn: conn, MinSeg: minSeg, Count: len(segs)}
	var vs []violation

	// 钳位后的连接数与最小分片大小（与 Go 内联逻辑一致）。
	clampConn := conn
	if clampConn < 1 {
		clampConn = 1
	}
	if clampConn > 64 {
		clampConn = 64
	}
	clampMin := minSeg
	if clampMin < 1 {
		clampMin = 1
	}

	// plan_none：total <= 0 时不产生任何分片。
	if total <= 0 {
		if len(segs) != 0 {
			vs = append(vs, violation{"plan_none", total, conn, minSeg,
				fmt.Sprintf("total<=0 时返回了 %d 段", len(segs))})
		}
		return v, vs
	}

	// plan_count_pos / plan_count_le_conn / plan_count_le_total
	if len(segs) < 1 {
		vs = append(vs, violation{"plan_count_pos", total, conn, minSeg, "段数为 0"})
	}
	if len(segs) > clampConn {
		vs = append(vs, violation{"plan_count_le_conn", total, conn, minSeg,
			fmt.Sprintf("段数 %d > 钳位后连接数 %d", len(segs), clampConn)})
	}
	if int64(len(segs)) > total {
		vs = append(vs, violation{"plan_count_le_total", total, conn, minSeg,
			fmt.Sprintf("段数 %d > total %d", len(segs), total)})
	}

	// plan_count_mul_minseg_le：total >= minSeg 时 count*minSeg <= total。
	if clampMin <= total {
		if int64(len(segs))*clampMin > total {
			vs = append(vs, violation{"plan_count_mul_minseg_le", total, conn, minSeg,
				fmt.Sprintf("count*minSeg = %d > total %d", int64(len(segs))*clampMin, total)})
		}
	}

	// plan_base_ge1 / plan_base_mul_le / plan_base_ge_minseg
	base := int64(0)
	if len(segs) > 0 {
		base = segs[0].End - segs[0].Begin + 1
	}
	v.Base = base
	if base < 1 {
		vs = append(vs, violation{"plan_base_ge1", total, conn, minSeg,
			fmt.Sprintf("base = %d", base)})
	}
	if int64(len(segs))*base > total {
		vs = append(vs, violation{"plan_count_mul_minseg_le", total, conn, minSeg,
			fmt.Sprintf("count*base = %d > total %d", int64(len(segs))*base, total)})
	}
	if clampMin <= total && base < clampMin {
		vs = append(vs, violation{"plan_base_ge_minseg", total, conn, minSeg,
			fmt.Sprintf("base = %d < minSeg = %d", base, clampMin)})
	}

	// plan_tiles：首尾相接、无缝。
	tiles := true
	for i, s := range segs {
		if s.Begin > s.End {
			tiles = false
			vs = append(vs, violation{"plan_tiles", total, conn, minSeg,
				fmt.Sprintf("第 %d 段为空: [%d,%d]", i, s.Begin, s.End)})
			break
		}
		if i > 0 && s.Begin != segs[i-1].End+1 {
			tiles = false
			vs = append(vs, violation{"plan_tiles", total, conn, minSeg,
				fmt.Sprintf("第 %d 段起点 %d != 上段终点+1 %d", i, s.Begin, segs[i-1].End+1)})
			break
		}
	}
	if len(segs) > 0 {
		last := segs[len(segs)-1]
		if last.End != total-1 {
			tiles = false
			vs = append(vs, violation{"plan_tiles", total, conn, minSeg,
				fmt.Sprintf("末段终点 %d != total-1 %d", last.End, total-1)})
		}
	}
	v.Tiles = tiles

	// plan_length：各段长度之和 == total。
	var sum int64
	for _, s := range segs {
		sum += s.End - s.Begin + 1
	}
	v.Sum = sum
	if sum != total {
		vs = append(vs, violation{"plan_length", total, conn, minSeg,
			fmt.Sprintf("长度之和 %d != total %d", sum, total)})
	}

	// plan_within：每段非空且落在 [0,total) 内。
	within := true
	for i, s := range segs {
		if s.Begin < 0 || s.End >= total || s.Begin > s.End {
			within = false
			vs = append(vs, violation{"plan_within", total, conn, minSeg,
				fmt.Sprintf("第 %d 段 [%d,%d] 越界（total=%d）", i, s.Begin, s.End, total)})
			break
		}
	}
	v.Within = within

	// plan_cover：每个字节恰属于一段。
	// 用扫描线（sweep line）而非逐字节枚举：把每段看成区间 [Begin,End]，
	// 在 Begin 处 +1、在 End+1 处 -1，按坐标排序后逐段检查覆盖计数恒为 1，
	// 且覆盖区间恰为 [0, total)。
	cover := true
	{
		type ev struct {
			pos   int64
			delta int
		}
		evs := make([]ev, 0, 2*len(segs))
		for _, s := range segs {
			evs = append(evs, ev{s.Begin, +1}, ev{s.End + 1, -1})
		}
		sort.Slice(evs, func(i, j int) bool {
			if evs[i].pos != evs[j].pos {
				return evs[i].pos < evs[j].pos
			}
			return evs[i].delta < evs[j].delta
		})
		count := 0
		prev := int64(0)
		for _, e := range evs {
			// [prev, e.pos) 区间覆盖计数必须恒为 1（且 prev < e.pos）。
			if e.pos > prev {
				if count != 1 {
					cover = false
					vs = append(vs, violation{"plan_cover", total, conn, minSeg,
						fmt.Sprintf("区间 [%d,%d) 被覆盖 %d 次", prev, e.pos, count)})
					break
				}
				prev = e.pos
			}
			count += e.delta
		}
		if cover && (prev != total || count != 0) {
			cover = false
			vs = append(vs, violation{"plan_cover", total, conn, minSeg,
				fmt.Sprintf("覆盖末端为 %d（应为 %d），残余计数 %d", prev, total, count)})
		}
	}
	v.Cover = cover

	// plan_disjoint：任意两段不交叠。
	disj := true
	for i := range segs {
		for j := i + 1; j < len(segs); j++ {
			a, b := segs[i], segs[j]
			if a.Begin <= b.End && b.Begin <= a.End {
				disj = false
				vs = append(vs, violation{"plan_disjoint", total, conn, minSeg,
					fmt.Sprintf("段 %d [%d,%d] 与段 %d [%d,%d] 交叠",
						i, a.Begin, a.End, j, b.Begin, b.End)})
				break
			}
		}
		if !disj {
			break
		}
	}
	v.Disj = disj

	// plan_last_segment：存在段终点 == total-1。
	lastOK := false
	for _, s := range segs {
		if s.End == total-1 {
			lastOK = true
			break
		}
	}
	v.LastOK = lastOK
	if !lastOK {
		vs = append(vs, violation{"plan_last_segment", total, conn, minSeg,
			"不存在终点为 total-1 的段"})
	}

	return v, vs
}

func main() {
	type out struct {
		Cases       int         `json:"cases"`
		Checked     int         `json:"checked"`
		Violations  []violation `json:"violations"`
		VectorCount int         `json:"vectorCount"`
	}

	totals := []int64{0, 1, 2, 3, 5, 7, 8, 15, 16, 17, 31, 32, 33, 63, 64, 65,
		99, 100, 101, 127, 128, 255, 256, 999, 1000, 1023, 1024, 4095, 4096,
		1 << 16, 1<<16 + 1, 1 << 20, 1<<20 + 7, 1 << 24, 1 << 30}
	conns := []int{-5, 0, 1, 2, 3, 4, 7, 8, 15, 16, 17, 31, 32, 33, 63, 64, 65, 100, 1000, 1000000}
	minSegs := []int64{-1, 0, 1, 2, 3, 4, 7, 8, 16, 64, 100, 1024, 1 << 16, 1 << 20, 1 << 30}

	o := out{Violations: []violation{}}
	vecs := make([]vector, 0, len(totals)*len(conns)*len(minSegs))
	for _, t := range totals {
		for _, c := range conns {
			for _, m := range minSegs {
				o.Cases++
				v, vs := check(t, c, m)
				vecs = append(vecs, v)
				if len(vs) == 0 {
					o.Checked++
				}
				o.Violations = append(o.Violations, vs...)
			}
		}
	}
	o.VectorCount = len(vecs)

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(o); err != nil {
		fmt.Fprintln(os.Stderr, "encode:", err)
		os.Exit(2)
	}
	if len(o.Violations) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d 条性质被违反（%d/%d 通过）\n",
			len(o.Violations), o.Checked, o.Cases)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "OK: %d 组输入全部满足 Coq 证明的全部不变式\n", o.Cases)
}
