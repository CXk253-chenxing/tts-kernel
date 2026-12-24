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
func applyCategoryToDir(dir string, opts Options, filename string) string {
	if strings.TrimSpace(opts.Category) != "" {
		cat := sanitizeName(opts.Category)
		if cat != "" && cat != "." && cat != ".." {
			return filepath.Join(dir, cat)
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
