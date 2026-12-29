package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// SafeSubDir 把 rel 安全拼到 baseDir 下：拒绝绝对路径、盘符与 .. 逃逸，返回绝对路径。
func SafeSubDir(baseDir, rel string) (string, error) {
	baseAbs, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	rel = strings.TrimSpace(rel)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || rel == "." {
		return baseAbs, nil
	}
	// Windows 盘符与反斜杠统一检查
	clean := filepath.Clean(filepath.FromSlash(strings.ReplaceAll(rel, "\\", "/")))
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" || strings.HasPrefix(clean, "..") || strings.Contains(clean, string(filepath.Separator)+"..") {
		return "", fmt.Errorf("非法相对目录 %q：不能包含 .. 或绝对路径", rel)
	}
	target := filepath.Join(baseAbs, clean)
	r, err := filepath.Rel(baseAbs, target)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("相对目录逃逸: %q", rel)
	}
	return target, nil
}

// applyCategoryToDir 根据 opts.Category / opts.AutoClassify 计算下载子目录（纯路径计算，不创建目录）。
// Category 支持多级相对目录（如 "Videos/4K"）：逐段清洗并拒绝 .. / 绝对路径 / 盘符；
// 不合法时退回单段 sanitizeName，再不行就保持原目录（不静默改写用户目录）。
func applyCategoryToDir(dir string, opts Options, filename string) string {
	if cat := strings.TrimSpace(opts.Category); cat != "" {
		if sub, ok := safeRelJoin(dir, cat); ok {
			return sub
		}
		if s := sanitizeName(cat); s != "" && s != "." && s != ".." {
			return filepath.Join(dir, s)
		}
		return dir
	}
	if opts.AutoClassify {
		cat := ClassifyCategory(filename)
		if cat != "" {
			return filepath.Join(dir, cat)
		}
	}
	return dir
}

// safeRelJoin 把 rel（可含多级）安全拼到 dir 下，保持 dir 原有形态（相对/绝对都不变）；
// 拒绝绝对路径、盘符、.. 段与空段。返回 (拼接结果, 是否合法)。
func safeRelJoin(dir, rel string) (string, bool) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || rel == "." {
		return dir, true
	}
	if filepath.VolumeName(filepath.FromSlash(rel)) != "" {
		return "", false
	}
	parts := strings.Split(rel, "/")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", false
		}
		// 每段按文件名规则清洗（去控制字符/Windows 非法字符/保留名），清洗后为空则视为非法
		s := sanitizeName(p)
		if s == "" || s == "." || s == ".." {
			return "", false
		}
		clean = append(clean, s)
	}
	if len(clean) == 0 {
		return dir, true
	}
	return filepath.Join(append([]string{dir}, clean...)...), true
}

// checkNoSymlinkChain 检查 target 在 root 之下的每一级「已存在」目录都不是符号链接，
// 且 target 必须位于 root 内。用于解压 / 分类目录 / 脚本输出等落盘路径，防止预先放置的
// 符号链接目录把写入引到 root 之外（例如 dest/sub -> /outside）。
func checkNoSymlinkChain(root, target string) error {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("路径不在目标目录内: %s", target)
	}
	parts := strings.Split(rel, string(filepath.Separator))
	cur := rootAbs
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "" || parts[i] == "." {
			continue
		}
		cur = filepath.Join(cur, parts[i])
		fi, lerr := os.Lstat(cur)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				break // 后续目录将由 MkdirAll 新建
			}
			return lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("路径包含符号链接目录，拒绝写入: %s", cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("路径包含非目录组件: %s", cur)
		}
	}
	return nil
}

// RealPath 返回 p 解析符号链接后的真实路径：已存在的部分用 EvalSymlinks 解析，
// 尚不存在的尾部按词法拼接（与 os.MkdirAll 的创建语义一致）。用于目录白名单判断。
func RealPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		// 只对“路径尚不存在”做祖先回退；符号链接环（ELOOP）、非目录组件等错误一律向上返回（fail-closed），
		// 避免异常路径被当成普通词法路径在白名单内通过检查。
		return "", err
	}
	// 逐级向上找最近的存在祖先，解析其真实路径后拼回不存在的尾部
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{real}, tail...)...), nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
}

// PathWithinRoot 判断 target 的真实路径（解析符号链接）是否位于 root 之内。
func PathWithinRoot(target, root string) bool {
	t, err := RealPath(target)
	if err != nil {
		return false
	}
	r, err := RealPath(root)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// CheckAllowedDir 校验 dir 的真实路径是否落在 AllowedDirRoots 之内（未配置白名单时不限制）。
// 与纯词法判断不同：/allowed/downloads -> /outside 这类符号链接目录会被真实路径解析后拒绝。
func (e *Engine) CheckAllowedDir(dir string) error {
	if len(e.allowedDirRoots) == 0 {
		return nil
	}
	for _, root := range e.allowedDirRoots {
		if PathWithinRoot(dir, root) {
			return nil
		}
	}
	return fmt.Errorf("目录不在允许的 allow-dir 范围内（按真实路径校验）: %s", dir)
}
