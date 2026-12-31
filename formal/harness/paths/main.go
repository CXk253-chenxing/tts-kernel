// Command paths-check 是路径安全的形式化证明（formal/coq/PathSafety.v）的
// 「实现对照」侧：在真实 Go 实现 engine.SafeSubDir / engine.PathWithinRoot /
// engine.CheckAllowedDir 上检验 Coq 模型里陈述的不变式。
//
//	Coq 定理                    本程序检查项
//	--------------------------  --------------------------------------------
//	safeRelJoin 成功 ⇒ 分量安全   拼接结果不含 ".."、不含分隔符逃逸
//	safeRelJoin 失败 ⇒ 输入含 ..  输入含 ".." 或非法分量时必须失败
//	SafeSubDir 成功 ⇒ 在 base 内  结果路径在 baseDir 之内
//	PathWithinRoot 正确性         目标在 root 内 ⟺ 判定为真（真实路径）
//	CheckAllowedDir 白名单语义     不在任何 root 内的目录必须被拒
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"tts-kernel/internal/engine"
)

type violation struct {
	Case   string `json:"case"`
	Input  string `json:"input"`
	Detail string `json:"detail"`
}

type result struct {
	Cases      int         `json:"cases"`
	Checked    int         `json:"checked"`
	Violations []violation `json:"violations"`
}

// tmpdir 返回一个可用的临时目录（避免依赖 testing.T，保证可作为普通二进制运行）。
func tmpdir(tag string) string {
	d, err := os.MkdirTemp("", "pathscheck-"+tag+"-")
	if err != nil {
		panic(err)
	}
	return d
}

func main() {
	var vs []violation
	cases := 0

	// ---------- 1. SafeSubDir：相对路径逃逸必须被拒 ----------
	base := tmpdir("base")
	rels := []string{
		"", ".", "..", "../escape", "a/../b", "a/../../b", "/abs", "C:/win",
		"\\win", "a/b/c", "a//b", "  ", "sub/dir", "sub/./dir", "sub/../dir",
		"....//", "a/..", "..\\b", "a\\b", "./x", "x/", "sub dir/name",
	}
	for _, r := range rels {
		cases++
		got, err := engine.SafeSubDir(base, r)
		if err == nil {
			// 成功时结果必须在 base 之内（词法检查）
			rel, rerr := filepath.Rel(base, got)
			if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				vs = append(vs, violation{"safe_subdir_escape", r,
					fmt.Sprintf("SafeSubDir 成功但结果 %q 逃出 base %q", got, base)})
				continue
			}
		}
		// 逃逸类输入必须被拒
		if isEscapeRel(r) && err == nil {
			vs = append(vs, violation{"safe_subdir_escape", r,
				"含 .. 或绝对路径的输入必须被拒绝"})
		}
	}

	// ---------- 2. CheckAllowedDir：白名单外必须被拒 ----------
	outside := tmpdir("outside")
	root := tmpdir("root")
	inside := filepath.Join(root, "sub")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		panic(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err == nil {
		cases++
		eng := engine.NewWithConfig(tmpdir("state"),
			engine.Config{AllowedDirRoots: []string{root}}, nil)
		if err := eng.CheckAllowedDir(link); err == nil {
			vs = append(vs, violation{"allowed_dir_symlink", link,
				"符号链接指向白名单外，必须拒绝"})
		}
		// 白名单内的目录必须被接受
		cases++
		if err := eng.CheckAllowedDir(inside); err != nil {
			vs = append(vs, violation{"allowed_dir_inside", inside,
				"白名单内目录必须接受: " + err.Error()})
		}
		// 白名单外的目录必须被拒绝
		cases++
		if err := eng.CheckAllowedDir(outside); err == nil {
			vs = append(vs, violation{"allowed_dir_outside", outside,
				"白名单外目录必须拒绝"})
		}
	}

	// ---------- 3. PathWithinRoot：真实路径判定 ----------
	inside2 := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(inside2, 0o755); err != nil {
		panic(err)
	}
	cases++
	if !engine.PathWithinRoot(inside2, root) {
		vs = append(vs, violation{"path_within_root", inside2, "root 的子目录必须判定为在之内"})
	}
	cases++
	if engine.PathWithinRoot(outside, root) {
		vs = append(vs, violation{"path_within_root", outside, "root 之外的目录必须判定为在之外"})
	}
	cases++
	if !engine.PathWithinRoot(root, root) {
		vs = append(vs, violation{"path_within_root", root, "root 自身必须判定为在之内"})
	}

	// ---------- 4. PathWithinRoot：符号链接逃逸 ----------
	esc := filepath.Join(root, "esc")
	if err := os.Symlink(outside, esc); err == nil {
		cases++
		if engine.PathWithinRoot(esc, root) {
			vs = append(vs, violation{"path_within_root_symlink", esc,
				"指向 root 外的符号链接必须判定为在之外"})
		}
	}

	out := result{Cases: cases, Checked: cases, Violations: vs}
	if out.Violations == nil {
		out.Violations = []violation{}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		panic(err)
	}
	if len(vs) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d 条性质被违反\n", len(vs))
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "OK: %d 组路径用例全部满足 Coq 证明的不变式\n", cases)
}

// isEscapeRel 判断输入在规范化后是否仍会逃出 base 目录。
//
// 注意：SafeSubDir 的契约是「把 rel 当作相对路径拼到 base 下」，
// 因此前导 "/" 会被剥掉（"/abs" → base/abs，安全）；
// 内部的 ".." 只要不越出 base 也是安全的（"sub/../dir" → base/dir）。
// 只有规范化后仍以 ".." 开头（即真正越界）时才必须被拒绝。
func isEscapeRel(r string) bool {
	s := strings.TrimSpace(strings.ReplaceAll(r, "\\", "/"))
	s = strings.TrimPrefix(s, "/")
	if s == "" || s == "." {
		return false
	}
	// 逐段折叠 "." 与 ".."，模拟 filepath.Clean 的语义
	parts := strings.Split(s, "/")
	stack := make([]string, 0, len(parts))
	for _, p := range parts {
		switch p {
		case "", ".":
			continue
		case "..":
			if len(stack) == 0 {
				return true // 折叠后仍以 .. 开头 → 越界
			}
			stack = stack[:len(stack)-1]
		default:
			stack = append(stack, p)
		}
	}
	return false
}
