package engine

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"

	"github.com/jlaffaye/ftp"
)

// matchNameFilter 按 IncludePattern / ExcludePattern 过滤文件名。
// 支持逗号分隔的多个模式；每个模式支持 filepath.Match 通配符（忽略大小写）或纯子串包含匹配（忽略大小写）。
func matchNameFilter(name, include, exclude string) bool {
	low := strings.ToLower(name)
	matchOne := func(pat string) bool {
		p := strings.ToLower(strings.TrimSpace(pat))
		if p == "" {
			return false
		}
		if ok, err := filepath.Match(p, low); err == nil && ok {
			return true
		}
		return strings.Contains(low, p)
	}
	matchAny := func(list string) bool {
		for _, pat := range strings.Split(list, ",") {
			if matchOne(pat) {
				return true
			}
		}
		return false
	}
	if strings.TrimSpace(include) != "" && !matchAny(include) {
		return false
	}
	if strings.TrimSpace(exclude) != "" && matchAny(exclude) {
		return false
	}
	return true
}

func clampFTPDepth(v int) int {
	if v <= 0 {
		return 2
	}
	if v > 5 {
		return 5
	}
	return v
}

func clampMaxFiles(v int) int {
	if v <= 0 {
		return 200
	}
	if v > 1000 {
		return 1000
	}
	return v
}

// safeRelDirFromPath 把远端/URL 相对目录转换成安全的本地相对子目录（逐段清洗，拒绝 .. 与绝对路径）。
func safeRelDirFromPath(rel string) string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	parts := strings.Split(rel, "/")
	var clean []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." || p == ".." {
			continue
		}
		n := sanitizeName(p)
		if n == "" || n == "." || n == ".." {
			continue
		}
		clean = append(clean, n)
	}
	return filepath.Join(clean...)
}

// NormalizeSubDir 校验并拼接 baseDir + rel，确保结果不逃逸 baseDir。
// 拒绝绝对路径、盘符、以 .. 开头的相对段；返回拼接后的目录路径。
func NormalizeSubDir(baseDir, rel string) (string, error) {
	base := strings.TrimSpace(baseDir)
	if base == "" {
		base = "."
	}
	rel = strings.TrimSpace(rel)
	if rel == "" || rel == "." {
		return filepath.Clean(base), nil
	}
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return "", fmt.Errorf("子目录不能是绝对路径：%q", rel)
	}
	normRel := strings.ReplaceAll(rel, "\\", "/")
	for _, seg := range strings.Split(normRel, "/") {
		if seg == ".." {
			return "", fmt.Errorf("子目录不能包含 ..：%q", rel)
		}
	}
	cleanRel := filepath.Clean(filepath.FromSlash(normRel))
	if cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("子目录逃逸 baseDir：%q", rel)
	}
	target := filepath.Join(base, cleanRel)
	// 用绝对路径再复核一次 Rel，确保任何符号/嵌套 .. 都不会逃逸
	absBase, err1 := filepath.Abs(base)
	absTarget, err2 := filepath.Abs(target)
	if err1 != nil || err2 != nil {
		return "", fmt.Errorf("无法解析子目录绝对路径：base=%q rel=%q", base, rel)
	}
	r, err := filepath.Rel(absBase, absTarget)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("子目录 %q 逃逸出目录 %q", rel, base)
	}
	return target, nil
}

// ftpTreeEntry 是目录树展开时的内部条目（附带相对子目录信息）。
type ftpTreeEntry struct {
	item   ResolvedItem
	relDir string // 相对起始目录的安全子目录（"" 表示就在根目录）
}

// dialFTPTree 复用 ftp.go 的 dialFTPWithTLS（支持 FTPES / FTPS 与 FTPSInsecure）。
func dialFTPTree(ctx context.Context, u *url.URL, insecure bool, allowPrivate, allowLoopback bool) (*ftp.ServerConn, error) {
	return dialFTPWithTLS(ctx, u, insecure, allowPrivate, allowLoopback)
}

// probeFTPDirKind 判断 remotePath 是目录还是单个文件。
// 优先用 MLST（GetEntry）精确判断，不支持 MLST 时结合尾斜杠与 LIST 结果判断。
func probeFTPDirKind(conn *ftp.ServerConn, remotePath string) (bool, []*ftp.Entry, error) {
	trimmed := strings.TrimRight(remotePath, "/")
	if trimmed == "" {
		trimmed = "/"
	}
	if e, err := conn.GetEntry(trimmed); err == nil && e != nil {
		switch e.Type {
		case ftp.EntryTypeFolder:
			return true, nil, nil
		case ftp.EntryTypeFile:
			return false, nil, nil
		}
	}
	if strings.HasSuffix(remotePath, "/") {
		entries, err := conn.List(trimmed)
		return true, entries, err
	}
	entries, err := conn.List(trimmed)
	if err != nil {
		return false, nil, err
	}
	base := path.Base(trimmed)
	for _, e := range entries {
		if e.Name == base && e.Type == ftp.EntryTypeFile {
			return false, entries, nil
		}
	}
	// LIST 返回的是目录内容（多条记录或名字不等于目录本身）
	return true, entries, nil
}

// resolveFTPTreeEntries 实际执行 FTP 目录树遍历并保留每个文件的相对子目录。
// eng 为 nil 时按 opts/env 判断 SSRF（导出 ResolveFTPTree 独立调用）；非 nil 时继承引擎的
// blockPrivateNetwork / allowPrivateNetwork（含 serve --block-private 等引擎级配置）。
func resolveFTPTreeEntries(ctx context.Context, rawURL string, opts Options, eng *Engine) ([]ftpTreeEntry, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("FTP URL 解析失败: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "ftp" && scheme != "ftps" && scheme != "ftpes" {
		return nil, fmt.Errorf("ResolveFTPTree 仅支持 ftp/ftps URL，收到：%s", u.Scheme)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("FTP URL 缺少主机名")
	}
	allowPrivate := allowPrivateNetwork(eng, opts)
	conn, err := dialFTPTree(ctx, u, opts.FTPSInsecure, allowPrivate, allowPrivate || originLoopback(opts.originHost))
	if err != nil {
		return nil, fmt.Errorf("连接 FTP 失败: %w", err)
	}
	defer func() { _ = conn.Quit() }()

	rootPath := u.Path
	if rootPath == "" {
		rootPath = "/"
	}
	maxDepth := clampFTPDepth(opts.MaxDepth)
	maxFiles := clampMaxFiles(opts.MaxFiles)

	isDir, rootList, err := probeFTPDirKind(conn, rootPath)
	if err != nil {
		return nil, fmt.Errorf("读取 FTP 路径 %s 失败: %w", rootPath, err)
	}

	makeItem := func(fullPath string) (ResolvedItem, bool) {
		name := sanitizeName(path.Base(fullPath))
		if name == "" || name == "." || name == ".." {
			return ResolvedItem{}, false
		}
		if !matchNameFilter(name, opts.IncludePattern, opts.ExcludePattern) {
			return ResolvedItem{}, false
		}
		fu := &url.URL{
			Scheme:   u.Scheme,
			Host:     u.Host,
			Path:     fullPath,
			RawPath:  "",
			User:     u.User,
			RawQuery: u.RawQuery,
		}
		return ResolvedItem{URL: fu.String(), Name: name}, true
	}

	cleanRoot := path.Clean(rootPath)
	if cleanRoot == "." {
		cleanRoot = "/"
	}
	rootRelDir := "" // 下载文件相对于 opts.Dir 的子目录前缀（起始目录本身不额外建一层同名目录）
	if opts.RelDir != "" {
		joined, jerr := NormalizeSubDir("", opts.RelDir)
		if jerr != nil {
			return nil, jerr
		}
		rootRelDir = safeRelDirFromPath(filepath.ToSlash(joined))
	}

	var results []ftpTreeEntry
	if !isDir {
		it, ok := makeItem(cleanRoot)
		if !ok {
			return nil, nil
		}
		results = append(results, ftpTreeEntry{item: it, relDir: rootRelDir})
		return results, nil
	}

	type dirJob struct {
		remote string
		depth  int // 起始目录深度为 0
	}
	queue := []dirJob{{remote: cleanRoot, depth: 0}}
	visited := map[string]bool{cleanRoot: true}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(results) >= maxFiles {
			break
		}
		job := queue[0]
		queue = queue[1:]
		var entries []*ftp.Entry
		if job.depth == 0 && rootList != nil {
			entries = rootList
		} else {
			entries, err = conn.List(job.remote)
			if err != nil {
				// 单个子目录读取失败不中止整个目录树（权限受限目录常见）
				continue
			}
		}
		// 子目录排在后面统一入队，先收当前层文件
		var subDirs []string
		for _, e := range entries {
			if e == nil || e.Name == "" || e.Name == "." || e.Name == ".." {
				continue
			}
			if strings.ContainsAny(e.Name, "/\\\x00") {
				continue
			}
			full := path.Join(job.remote, e.Name)
			switch e.Type {
			case ftp.EntryTypeLink:
				continue // 跳过符号链接，防死循环与越界
			case ftp.EntryTypeFolder:
				if job.depth+1 > maxDepth || job.depth+1 > 10 {
					continue
				}
				if !visited[full] {
					visited[full] = true
					subDirs = append(subDirs, full)
				}
			default:
				// 包括 EntryTypeFile 及未明确标注类型但非目录非链接的条目
				if len(results) >= maxFiles {
					break
				}
				it, ok := makeItem(full)
				if !ok {
					continue
				}
				rel, rerr := filepath.Rel(cleanRoot, full)
				if rerr != nil {
					continue
				}
				subRel := filepath.ToSlash(filepath.Dir(rel))
				relDir := rootRelDir
				if subRel != "." && subRel != "" && subRel != "/" {
					if safeSub := safeRelDirFromPath(subRel); safeSub != "" {
						if rootRelDir != "" {
							relDir = filepath.Join(rootRelDir, safeSub)
						} else {
							relDir = safeSub
						}
					}
				}
				results = append(results, ftpTreeEntry{item: it, relDir: relDir})
			}
		}
		for _, sd := range subDirs {
			queue = append(queue, dirJob{remote: sd, depth: job.depth + 1})
		}
	}
	return results, nil
}

// ResolveFTPTree 展开 FTP / FTPS 目录树（或单个 FTP 文件），返回文件下载条目列表。
// 支持 user:pass 认证（保留在返回的 URL 中）、深度限制（默认 2 上限 5，遍历硬上限 10）、
// 文件数上限（默认 200 上限 1000）与 IncludePattern / ExcludePattern 过滤。
func ResolveFTPTree(ctx context.Context, rawURL string, opts Options) ([]ResolvedItem, error) {
	entries, err := resolveFTPTreeEntries(ctx, rawURL, opts, nil)
	if err != nil {
		return nil, err
	}
	out := make([]ResolvedItem, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.item)
	}
	return out, nil
}
