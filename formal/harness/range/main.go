// Package main —— Content-Range 差分测试生成器。
//
// 本文件中的 parseContentRange / validateRange 逐行镜像自
// /root/tts-kernel/internal/engine/segment.go（ParseContentRange / ValidateRange）。
// 不修改 Go 内核源码；镜像仅用于差分测试，避免 internal 包导入限制。
//
// 输入：inputs.json（由 run_diff.py 生成）
// 输出：range_vectors.json，结构：
//
//	{"vectors":[{"input":"...","parse":{"ok":bool,"start":int64,"end":int64,"total":int64,"err":string|null},
//	            "validate":[{"reqStart":..,"reqEnd":..,"gotStart":..,"gotEnd":..,"gotTotal":..,"wantTotal":..,
//	                         "errKind":string|null}]}]}
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// ---- 镜像自 internal/engine/segment.go（ParseContentRange） ----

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

func parseContentRange(v string) (start, end, total int64, err error) {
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

// ---- 镜像自 internal/engine/segment.go:85-96 ----

func validateRange(reqStart, reqEnd int64, gotStart, gotEnd, gotTotal, wantTotal int64) error {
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

// ---- 差分数据结构 ----

type validateInput struct {
	ReqStart  int64 `json:"reqStart"`
	ReqEnd    int64 `json:"reqEnd"`
	GotStart  int64 `json:"gotStart"`
	GotEnd    int64 `json:"gotEnd"`
	GotTotal  int64 `json:"gotTotal"`
	WantTotal int64 `json:"wantTotal"`
}

type validateResult struct {
	ReqStart  int64   `json:"reqStart"`
	ReqEnd    int64   `json:"reqEnd"`
	GotStart  int64   `json:"gotStart"`
	GotEnd    int64   `json:"gotEnd"`
	GotTotal  int64   `json:"gotTotal"`
	WantTotal int64   `json:"wantTotal"`
	ErrKind   *string `json:"errKind"`
}

type parseResult struct {
	OK    bool    `json:"ok"`
	Start int64   `json:"start"`
	End   int64   `json:"end"`
	Total int64   `json:"total"`
	Err   *string `json:"err"`
}

type inputVector struct {
	Input    string          `json:"input"`
	Validate []validateInput `json:"validate"`
}

type outputVector struct {
	Input    string           `json:"input"`
	Parse    parseResult      `json:"parse"`
	Validate []validateResult `json:"validate"`
}

type outputDoc struct {
	Vectors []outputVector `json:"vectors"`
}

func errKind(e error) *string {
	if e == nil {
		return nil
	}
	msg := e.Error()
	var kind string
	switch {
	case strings.HasPrefix(msg, "invalid Content-Range start:"):
		kind = "invalid Content-Range start"
	case strings.HasPrefix(msg, "invalid Content-Range end:"):
		kind = "invalid Content-Range end"
	case strings.HasPrefix(msg, "invalid Content-Range total:"):
		kind = "invalid Content-Range total"
	case strings.HasPrefix(msg, "invalid Content-Range"):
		kind = "invalid Content-Range"
	case strings.HasPrefix(msg, "range start mismatch:"):
		kind = "range start mismatch"
	case strings.HasPrefix(msg, "range end mismatch:"):
		kind = "range end mismatch"
	case strings.HasPrefix(msg, "remote size changed:"):
		kind = "remote size changed"
	default:
		kind = "other"
	}
	return &kind
}

func main() {
	raw, err := os.ReadFile("inputs.json")
	if err != nil {
		fmt.Fprintln(os.Stderr, "read inputs.json:", err)
		os.Exit(1)
	}
	var inputs struct {
		Vectors []inputVector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &inputs); err != nil {
		fmt.Fprintln(os.Stderr, "parse inputs.json:", err)
		os.Exit(1)
	}
	out := outputDoc{Vectors: make([]outputVector, 0, len(inputs.Vectors))}
	for _, iv := range inputs.Vectors {
		s, e, t, perr := parseContentRange(iv.Input)
		pr := parseResult{OK: perr == nil, Start: s, End: e, Total: t, Err: errKind(perr)}
		ov := outputVector{Input: iv.Input, Parse: pr, Validate: make([]validateResult, 0, len(iv.Validate))}
		for _, vi := range iv.Validate {
			verr := validateRange(vi.ReqStart, vi.ReqEnd, vi.GotStart, vi.GotEnd, vi.GotTotal, vi.WantTotal)
			ov.Validate = append(ov.Validate, validateResult{
				ReqStart: vi.ReqStart, ReqEnd: vi.ReqEnd,
				GotStart: vi.GotStart, GotEnd: vi.GotEnd,
				GotTotal: vi.GotTotal, WantTotal: vi.WantTotal,
				ErrKind: errKind(verr),
			})
		}
		out.Vectors = append(out.Vectors, ov)
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "marshal:", err)
		os.Exit(1)
	}
	if err := os.WriteFile("range_vectors.json", data, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write range_vectors.json:", err)
		os.Exit(1)
	}
	fmt.Printf("generated %d vectors\n", len(out.Vectors))
}
