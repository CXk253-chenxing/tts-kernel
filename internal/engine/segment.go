package engine

import (
	"fmt"
	"strconv"
	"strings"
)

// PlanSegments 把 total 字节切成若干段。段数不超过连接数，段长不小于 minSeg。
func PlanSegments(total int64, connections int, minSeg int64) []Segment {
	if total <= 0 {
		return nil
	}
	if connections < 1 {
		connections = 1
	}
	if connections > 64 {
		connections = 64 // 上限 64：避免超大连接数导致分段规划 OOM
	}
	connCount := int64(connections)
	if minSeg < 1 {
		minSeg = 1
	}
	maxBySize := total / minSeg
	if maxBySize < 1 {
		maxBySize = 1
	}
	count := connCount
	if count > maxBySize {
		count = maxBySize
	}
	if count < 1 {
		count = 1
	}
	segs := make([]Segment, 0, count)
	base := total / count
	for i := int64(0); i < count; i++ {
		begin := base * i
		end := begin + base - 1
		if i == count-1 {
			end = total - 1
		}
		segs = append(segs, Segment{Begin: begin, End: end})
	}
	return segs
}

// parseRangeUint 解析 Content-Range 里的十进制非负整数：只接受 ASCII 数字。
// 不接受 '+'、'-'、空白、下划线、0x 等（strconv.ParseInt 会接受 '+' 与符号），
// 前导零按 RFC 9110 的 1*DIGIT 语法允许；溢出 int64 视为非法。
func parseRangeUint(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ParseContentRange 解析 206 响应的 "bytes start-end/total"（total 可为 *）。
//
// 校验规则（RFC 9110 §14.4）：
//   - 起始/结束/总长均为十进制非负整数，仅 ASCII 数字（拒绝 '+'、'-' 等符号）；
//   - 必须 start <= end；
//   - total 为 * 时返回 0（合法 total 必 > 0，因此 0 唯一表示「未知总长」）；
//   - total 不是 * 时必须 > 0，且 end < total；
//   - "bytes */total"（unsatisfied-range，仅用于 416）不是 206 的部分区间，直接报错，
//     避免与真实的 "bytes 0-0/total" 混淆。
func ParseContentRange(v string) (start, end, total int64, err error) {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "bytes ") {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range %q", v)
	}
	v = strings.TrimSpace(strings.TrimPrefix(v, "bytes "))
	parts := strings.SplitN(v, "/", 2)
	if len(parts) != 2 {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range %q", v)
	}
	rangePart := parts[0]
	totalPart := parts[1]
	if rangePart == "*" {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range %q: unsatisfied range */total is not a 206 range", v)
	}
	ab := strings.SplitN(rangePart, "-", 2)
	if len(ab) != 2 {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range %q", v)
	}
	start, ok := parseRangeUint(ab[0])
	if !ok {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range start: %q", ab[0])
	}
	end, ok = parseRangeUint(ab[1])
	if !ok {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range end: %q", ab[1])
	}
	if start > end {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range %q: start > end", v)
	}
	if totalPart == "*" {
		// 未知总长：用 total == 0 表示；合法的 total 必 > 0，不会与真实 0 混淆。
		return start, end, 0, nil
	}
	total, ok = parseRangeUint(totalPart)
	if !ok {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range total: %q", totalPart)
	}
	if total <= 0 {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range total: %q must be > 0", totalPart)
	}
	if end >= total {
		return 0, 0, 0, fmt.Errorf("invalid Content-Range %q: end >= total", v)
	}
	return start, end, total, nil
}

// ValidateRange 校验 206 响应的区间是否与请求一致。
func ValidateRange(reqStart, reqEnd int64, gotStart, gotEnd, gotTotal, wantTotal int64) error {
	if gotStart != reqStart {
		return fmt.Errorf("range start mismatch: requested %d, got %d", reqStart, gotStart)
	}
	if gotEnd > reqEnd {
		return fmt.Errorf("range end mismatch: requested %d, got %d", reqEnd, gotEnd)
	}
	if wantTotal > 0 && gotTotal > 0 && gotTotal != wantTotal {
		return fmt.Errorf("remote size changed: want %d, got %d", wantTotal, gotTotal)
	}
	return nil
}
