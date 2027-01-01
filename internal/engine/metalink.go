package engine

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// metalinkFile 是一个 Metalink 里的文件条目。
type metalinkFile struct {
	Name   string
	Size   int64
	Hashes map[string]string
	URLs   []string
}

type xmlMetalink struct {
	// RFC 5854 是 <metalink><files><file .../></files></metalink>；
	// 也兼容早期/非标准写法把 <file> 直接放在 <metalink> 下。
	Files     []xmlFile `xml:"file"`
	FilesWrap struct {
		Files []xmlFile `xml:"file"`
	} `xml:"files"`
}

type xmlFile struct {
	Name   string    `xml:"name,attr"`
	Size   int64     `xml:"size"`
	Hashes []xmlHash `xml:"hash"`
	URLs   []xmlURL  `xml:"url"`
}

type xmlHash struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type xmlURL struct {
	Priority int    `xml:"priority,attr"`
	Value    string `xml:",chardata"`
}

// ParseMetalink 解析 Metalink 4.0（RFC 5854）XML。
func ParseMetalink(data []byte) ([]metalinkFile, error) {
	var doc xmlMetalink
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("invalid metalink: %w", err)
	}
	rawFiles := make([]xmlFile, 0, len(doc.Files)+len(doc.FilesWrap.Files))
	rawFiles = append(rawFiles, doc.FilesWrap.Files...)
	rawFiles = append(rawFiles, doc.Files...)
	files := make([]metalinkFile, 0, len(rawFiles))
	for _, f := range rawFiles {
		mf := metalinkFile{Name: sanitizeName(strings.TrimSpace(f.Name)), Size: f.Size, Hashes: map[string]string{}}
		for _, h := range f.Hashes {
			kind := strings.ToLower(strings.TrimSpace(h.Type))
			val := strings.TrimSpace(h.Value)
			if kind != "" && val != "" {
				mf.Hashes[kind] = val
			}
		}
		type u struct {
			priority int
			url      string
		}
		var urls []u
		for _, x := range f.URLs {
			val := strings.TrimSpace(x.Value)
			if val == "" {
				continue
			}
			urls = append(urls, u{x.Priority, val})
		}
		sort.SliceStable(urls, func(i, j int) bool { return urls[i].priority < urls[j].priority })
		for _, x := range urls {
			if len(mf.URLs) >= 20 {
				break // 每个文件最多 20 个镜像
			}
			mf.URLs = append(mf.URLs, x.url)
		}
		if len(mf.URLs) == 0 {
			continue
		}
		if len(files) >= 100 {
			return nil, fmt.Errorf("metalink has too many files (limit 100)")
		}
		files = append(files, mf)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("metalink has no usable <file> entries")
	}
	return files, nil
}

// AddMetalink 拉取并解析 Metalink 文档，为其中每个文件建一个任务。
// 第一个 <url> 作主源，其余作镜像；优先使用 sha-256 校验。
func (e *Engine) AddMetalink(ctx context.Context, rawURL string, opts Options) ([]*Task, error) {
	var data []byte
	var err error
	if p, ok := localPath(rawURL); ok {
		// 本地 .meta4：文件路径直接读，不走 base64/JSON
		data, err = os.ReadFile(p)
	} else {
		if u, uerr := url.Parse(strings.TrimSpace(rawURL)); uerr == nil && u.Host != "" {
			if opts.originHost == "" {
				opts.originHost = u.Host
				opts.originScheme = strings.ToLower(u.Scheme)
			}
		}
		client, finishCookies, cerr := e.clientWithCookies(opts)
		if cerr != nil {
			return nil, cerr
		}
		defer finishCookies()
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if rerr != nil {
			return nil, rerr
		}
		applyHeaders(req, opts)
		resp, derr := client.Do(req)
		if derr != nil {
			return nil, fmt.Errorf("fetch metalink: %w", derr)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, &httpStatusError{status: resp.StatusCode, retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	}
	if err != nil {
		return nil, err
	}
	files, err := ParseMetalink(data)
	if err != nil {
		return nil, err
	}
	var tasks []*Task
	for _, f := range files {
		o := opts
		if o.Name == "" && len(files) == 1 {
			// 只有一个文件时允许调用方指定名字
		} else if n := sanitizeName(f.Name); n != "" {
			o.Name = n
		}
		if o.Name == "" && f.Name != "" {
			if n := sanitizeName(f.Name); n != "" {
				o.Name = n
			}
		}
		if o.SHA256 == "" {
			o.SHA256 = f.Hashes["sha-256"]
		}
		mirrors := make([]string, 0, len(f.URLs)-1+len(opts.Mirrors))
		mirrors = append(mirrors, f.URLs[1:]...)
		mirrors = append(mirrors, opts.Mirrors...)
		o.Mirrors = mirrors
		t, aerr := e.Add(f.URLs[0], o)
		if aerr != nil {
			return tasks, aerr
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

// AddAuto 按协议/特性自动创建任务：
// GitHub 镜像候选注入 → Metalink 展开 / Resolver 解析（视频页、播放列表、网盘）/ FTP 目录树 / HTTP 递归展开 → 单个或多个底层任务。
// 底层子任务通过 Add 创建（其 Options.Resolver 已被置为 none，避免二次解析）。
func (e *Engine) AddAuto(ctx context.Context, rawURL string, opts Options) ([]*Task, error) {
	opts = e.applyDefaultOptions(opts)
	ApplyGithubMirror(&opts)
	if DetectProtocol(rawURL) == ProtocolMetalink {
		return e.AddMetalink(ctx, rawURL, opts)
	}
	return e.ExpandAdd(ctx, rawURL, opts)
}

var _ = time.Second
