package engine

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var reAnchorHref = regexp.MustCompile(`<a\s+[^>]*href\s*=\s*["']([^"']+)["']`)

const httpRecursiveMaxBody = 4 << 20 // 4MB HTML 页面读取上限

type httpTreeRow struct {
	item   ResolvedItem
	relDir string
}

// isHTMLLikeExt 判断 URL 路径扩展名是否是网页/脚本而非可下载文件。
func isHTMLLikeExt(p string) bool {
	ext := strings.ToLower(path.Ext(p))
	switch ext {
	case "", ".html", ".htm", ".php", ".asp", ".aspx", ".jsp", ".shtml", ".cgi", ".pl":
		return true
	}
	return false
}

// looksLikeHTML 粗检响应体开头是否像 HTML 文档。
func looksLikeHTML(body []byte) bool {
	b := bytes.TrimLeft(body, " \t\r\n")
	b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
	b = bytes.TrimLeft(b, " \t\r\n")
	if len(b) == 0 {
		return false
	}
	low := bytes.ToLower(b)
	if len(low) > 512 {
		low = low[:512]
	}
	return bytes.HasPrefix(low, []byte("<!doctype")) || bytes.HasPrefix(low, []byte("<html")) ||
		bytes.Contains(low, []byte("<a ")) || bytes.Contains(low, []byte("<head"))
}

func joinRelParts(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if p != "" && p != "." {
			nonEmpty = append(nonEmpty, p)
		}
	}
	if len(nonEmpty) == 0 {
		return ""
	}
	return filepath.Join(nonEmpty...)
}

// ResolveHTTPRecursive 抓取 HTTP(S) 页面并递归收集同 host 下的文件链接。
// 安全约束：响应体 ≤4MB、仅同 host（防爬爆/防 SSRF 扩散）、MaxDepth/MaxFiles 上限。
func ResolveHTTPRecursive(ctx context.Context, rawURL string, opts Options) ([]ResolvedItem, error) {
	rows, err := resolveHTTPRecursiveWithRel(ctx, rawURL, opts, nil)
	if err != nil {
		return nil, err
	}
	out := make([]ResolvedItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.item)
	}
	return out, nil
}

// resolveHTTPRecursiveWithRel 与 ResolveHTTPRecursive 相同，但额外保留每个文件的相对子目录。
func resolveHTTPRecursiveWithRel(ctx context.Context, rawURL string, opts Options, eng *Engine) ([]httpTreeRow, error) {
	u0, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("HTTP URL 解析失败: %w", err)
	}
	if u0.Scheme != "http" && u0.Scheme != "https" {
		return nil, fmt.Errorf("ResolveHTTPRecursive 仅支持 http/https，收到：%s", u0.Scheme)
	}
	if u0.Hostname() == "" {
		return nil, fmt.Errorf("HTTP URL 缺少主机名")
	}
	maxDepth := clampFTPDepth(opts.MaxDepth)
	maxFiles := clampMaxFiles(opts.MaxFiles)
	if opts.originHost == "" {
		opts.originHost = u0.Host
		opts.originScheme = strings.ToLower(u0.Scheme)
	}
	if eng == nil {
		eng = &Engine{}
	}
	// 复用引擎的 clientFor（继承引擎级 blockPrivateNetwork/allowPrivateNetwork 与连接池缓存），
	// 避免裸 Engine{} 在 serve --block-private 下递归抓取时丢失 SSRF 策略。
	client := eng.clientFor(opts)

	type pageJob struct {
		u     *url.URL
		depth int
	}
	normStart := *u0
	normStart.Fragment = ""
	startPath := normStart.Path
	if startPath == "" {
		startPath = "/"
	}
	startDirBase := path.Dir(strings.TrimRight(startPath, "/"))
	if strings.HasSuffix(startPath, "/") {
		startDirBase = strings.TrimRight(startPath, "/")
		if startDirBase == "" {
			startDirBase = "/"
		}
	}
	startSub := ""
	if opts.RelDir != "" {
		cleanOptsRel, nerr := NormalizeSubDir("", opts.RelDir)
		if nerr != nil {
			return nil, nerr
		}
		startSub = safeRelDirFromPath(filepath.ToSlash(cleanOptsRel))
	}

	queue := []pageJob{{u: &normStart, depth: 0}}
	visited := map[string]bool{normStart.String(): true}
	var out []httpTreeRow

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(out) >= maxFiles {
			break
		}
		job := queue[0]
		queue = queue[1:]
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, job.u.String(), nil)
		if rerr != nil {
			continue
		}
		o := opts
		o.originHost = u0.Host
		applyHeaders(req, o)
		resp, derr := client.Do(req)
		if derr != nil {
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			continue
		}
		ctype := strings.ToLower(resp.Header.Get("Content-Type"))
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, httpRecursiveMaxBody))
		_ = resp.Body.Close()
		if rerr != nil {
			continue
		}
		if !strings.Contains(ctype, "text/html") && !looksLikeHTML(data) {
			// 入口 URL 本身已是文件而非 HTML
			it := ResolvedItem{URL: resp.Request.URL.String(), Name: nameFromURL(resp.Request.URL.String())}
			if matchNameFilter(it.Name, opts.IncludePattern, opts.ExcludePattern) {
				out = append(out, httpTreeRow{item: it, relDir: startSub})
			}
			continue
		}

		matches := reAnchorHref.FindAllSubmatch(data, -1)
		for _, m := range matches {
			if len(out) >= maxFiles {
				break
			}
			href := html.UnescapeString(strings.TrimSpace(string(m[1])))
			if href == "" || strings.HasPrefix(href, "#") {
				continue
			}
			lowHref := strings.ToLower(href)
			if strings.HasPrefix(lowHref, "mailto:") || strings.HasPrefix(lowHref, "javascript:") ||
				strings.HasPrefix(lowHref, "tel:") || strings.HasPrefix(lowHref, "data:") || strings.HasPrefix(lowHref, "ftp:") {
				continue
			}
			ref, perr := url.Parse(href)
			if perr != nil {
				continue
			}
			abs := job.u.ResolveReference(ref)
			abs.Fragment = ""
			if abs.Scheme != "http" && abs.Scheme != "https" {
				continue
			}
			// 仅同 host（含端口一致），绝不跨主机递归
			if !strings.EqualFold(abs.Host, u0.Host) {
				continue
			}
			if abs.Path == "" {
				abs.Path = "/"
			}
			isDirLink := strings.HasSuffix(abs.Path, "/") || isHTMLLikeExt(abs.Path)
			if isDirLink {
				if job.depth >= maxDepth {
					continue
				}
				key := abs.String()
				if visited[key] {
					continue
				}
				visited[key] = true
				queue = append(queue, pageJob{u: abs, depth: job.depth + 1})
				continue
			}
			fname := nameFromURL(abs.String())
			if !matchNameFilter(fname, opts.IncludePattern, opts.ExcludePattern) {
				continue
			}
			relFile, rerr2 := filepath.Rel(filepath.FromSlash(startDirBase), filepath.FromSlash(abs.Path))
			sub := startSub
			if rerr2 == nil && relFile != ".." && !strings.HasPrefix(relFile, ".."+string(filepath.Separator)) {
				d := filepath.Dir(relFile)
				if d != "." && d != "/" {
					sub = joinRelParts(startSub, safeRelDirFromPath(filepath.ToSlash(d)))
				}
			}
			out = append(out, httpTreeRow{item: ResolvedItem{URL: abs.String(), Name: fname}, relDir: sub})
		}
	}
	return out, nil
}

// resolveRecursiveOnly 只解析递归/目录树（FTP 目录树、HTTP 同 host 递归），返回带 RelDir 的条目。
// handled=false 表示这个 URL 不需要递归展开，调用方继续走解析器/直链逻辑。
// 规则与 ExpandAdd 保持一致：FTP 以 "/" 结尾或 recursive=true 都按目录树展开；HTTP 仅 recursive=true。
func resolveRecursiveOnly(ctx context.Context, rawURL string, opts Options, eng *Engine) (items []ResolvedItem, handled bool, err error) {
	u, _ := url.Parse(strings.TrimSpace(rawURL))
	if u == nil {
		return nil, false, nil
	}
	scheme := strings.ToLower(u.Scheme)
	var rows []httpTreeRow
	switch scheme {
	case "ftp", "ftps", "ftpes":
		if !opts.Recursive && !strings.HasSuffix(u.Path, "/") {
			return nil, false, nil
		}
		entries, eerr := resolveFTPTreeEntries(ctx, rawURL, opts, eng)
		if eerr != nil {
			return nil, true, eerr
		}
		for _, ent := range entries {
			rows = append(rows, httpTreeRow(ent))
		}
	case "http", "https":
		if !opts.Recursive {
			return nil, false, nil
		}
		r, rerr := resolveHTTPRecursiveWithRel(ctx, rawURL, opts, eng)
		if rerr != nil {
			return nil, true, rerr
		}
		rows = r
	default:
		return nil, false, nil
	}

	out := make([]ResolvedItem, 0, len(rows))
	for _, r := range rows {
		if validateResolvedURL(r.item.URL) != nil {
			continue
		}
		it := r.item
		it.RelDir = r.relDir
		out = append(out, it)
	}
	if len(out) == 0 && len(rows) > 0 {
		return nil, true, fmt.Errorf("解析结果全部为不允许的 URL 协议（仅允许 http/https/ftp/ftps/sftp）")
	}
	return out, true, nil
}

// ExpandAdd 是递归 / 目录树 / 解析器展开的统一入口（由 Lead 在 AddAuto 中接线调用）。
func (e *Engine) ExpandAdd(ctx context.Context, rawURL string, opts Options) ([]*Task, error) {
	opts = e.applyDefaultOptions(opts)
	u, _ := url.Parse(strings.TrimSpace(rawURL))
	scheme := ""
	if u != nil {
		scheme = strings.ToLower(u.Scheme)
	}

	// GitHub 镜像候选：把镜像地址合并进 Mirrors（主源 probe 失败时 http.go 会依次尝试 Mirrors）
	o := opts
	o.Mirrors = dedupeResolverStrings(append(githubMirrorsForURL(rawURL, opts), opts.Mirrors...))

	baseDir := o.Dir
	if baseDir == "" {
		baseDir = "."
	}

	// 1) FTP / FTPS 目录树 / 递归展开
	if scheme == "ftp" || scheme == "ftps" || scheme == "ftpes" {
		wantFTPExpand := opts.Recursive || (u != nil && strings.HasSuffix(u.Path, "/"))
		if opts.Resolver != "" && !strings.EqualFold(opts.Resolver, "none") && !strings.EqualFold(opts.Resolver, "auto") {
			return e.AddResolved(ctx, rawURL, o)
		}
		if wantFTPExpand {
			entries, err := resolveFTPTreeEntries(ctx, rawURL, o, e)
			if err != nil {
				return nil, err
			}
			if len(entries) == 0 {
				return nil, fmt.Errorf("FTP 目录下没有符合条件的文件：%s", rawURL)
			}
			var tasks []*Task
			for _, ent := range entries {
				dirTarget, derr := NormalizeSubDir(baseDir, ent.relDir)
				if derr != nil {
					continue
				}
				subOpts := o
				subOpts.Resolver = "none"
				subOpts.Recursive = false
				subOpts.RelDir = "" // 已通过 subOpts.Dir 落到子目录，置空防重复叠加
				subOpts.Dir = dirTarget
				subOpts.Name = ""
				if o.Name != "" && len(entries) == 1 {
					subOpts.Name = sanitizeName(o.Name)
				}
				t, aerr := e.Add(ent.item.URL, subOpts)
				if aerr != nil {
					return tasks, aerr
				}
				tasks = append(tasks, t)
			}
			return tasks, nil
		}
		return e.AddResolved(ctx, rawURL, o)
	}

	// 2) HTTP(S) 递归或解析
	if scheme == "http" || scheme == "https" {
		if opts.Recursive {
			if opts.Resolver != "" && !strings.EqualFold(opts.Resolver, "none") && !strings.EqualFold(opts.Resolver, "auto") {
				return e.AddResolved(ctx, rawURL, o)
			}
			rows, err := resolveHTTPRecursiveWithRel(ctx, rawURL, o, e)
			if err != nil {
				return nil, err
			}
			var tasks []*Task
			for _, r := range rows {
				dirTarget, derr := NormalizeSubDir(baseDir, r.relDir)
				if derr != nil {
					continue
				}
				subOpts := o
				subOpts.Resolver = "none"
				subOpts.Recursive = false
				subOpts.RelDir = ""
				subOpts.Dir = dirTarget
				subOpts.Name = ""
				if o.Name != "" && len(rows) == 1 {
					subOpts.Name = sanitizeName(o.Name)
				}
				t, aerr := e.Add(r.item.URL, subOpts)
				if aerr != nil {
					return tasks, aerr
				}
				tasks = append(tasks, t)
			}
			return tasks, nil
		}
		if DetectProtocol(rawURL) == ProtocolMetalink {
			return e.AddMetalink(ctx, rawURL, o)
		}
		return e.AddResolved(ctx, rawURL, o)
	}

	// 3) 其他协议：Metalink 展开或 Resolver 解析或普通 Add
	if DetectProtocol(rawURL) == ProtocolMetalink {
		return e.AddMetalink(ctx, rawURL, o)
	}
	return e.AddResolved(ctx, rawURL, o)
}
