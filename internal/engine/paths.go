package engine

import (
	"fmt"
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
