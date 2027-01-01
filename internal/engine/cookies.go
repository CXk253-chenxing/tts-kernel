package engine

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
)

// cookieRecord 是 Netscape cookie 文件里的一行（也用于把 jar 中的 Set-Cookie 导回文件）。
// 只记录本任务/本 client 实际见到的 Cookie；不主动读取浏览器数据库。
type cookieRecord struct {
	domain   string
	hostOnly bool
	path     string
	secure   bool
	httpOnly bool
	expires  time.Time
	name     string
	value    string
}

// recordingJar 包一层标准 cookiejar：既能按域名/路径自动带 Cookie，也能枚举保存。
// 标准库 cookiejar 不支持枚举全部 cookie，所以这里在 SetCookies 时额外记录一份。
type recordingJar struct {
	mu      sync.Mutex
	jar     *cookiejar.Jar
	records map[string]cookieRecord
}

func (j *recordingJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	j.jar.SetCookies(u, cookies)
	now := time.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.records == nil {
		j.records = map[string]cookieRecord{}
	}
	host := strings.ToLower(u.Hostname())
	for _, c := range cookies {
		if c == nil || c.Name == "" {
			continue
		}
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		hostOnly := false
		if domain == "" {
			domain = host
			hostOnly = true
		}
		path := c.Path
		if path == "" {
			path = defaultCookiePath(u.Path)
		}
		exp := c.Expires
		if c.MaxAge > 0 {
			exp = now.Add(time.Duration(c.MaxAge) * time.Second)
		}
		if c.MaxAge < 0 {
			continue
		}
		if !exp.IsZero() && exp.Before(now) {
			continue
		}
		key := domain + "\x00" + path + "\x00" + c.Name
		j.records[key] = cookieRecord{
			domain: domain, hostOnly: hostOnly, path: path,
			secure: c.Secure, httpOnly: c.HttpOnly, expires: exp,
			name: c.Name, value: c.Value,
		}
	}
}

func (j *recordingJar) Cookies(u *url.URL) []*http.Cookie { return j.jar.Cookies(u) }

func defaultCookiePath(p string) string {
	if p == "" || p[0] != '/' {
		return "/"
	}
	idx := strings.LastIndex(p, "/")
	if idx <= 0 {
		return "/"
	}
	return p[:idx]
}

func (j *recordingJar) export() []cookieRecord {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	out := make([]cookieRecord, 0, len(j.records))
	for _, r := range j.records {
		if !r.expires.IsZero() && r.expires.Before(now) {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, k int) bool {
		if out[i].domain != out[k].domain {
			return out[i].domain < out[k].domain
		}
		if out[i].path != out[k].path {
			return out[i].path < out[k].path
		}
		return out[i].name < out[k].name
	})
	return out
}

func newRecordingJar() (*recordingJar, error) {
	jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return nil, err
	}
	return &recordingJar{jar: jar, records: map[string]cookieRecord{}}, nil
}

// loadNetscapeCookies 解析 Netscape/curl 风格的 cookie 文件并写入 jar。
// 支持 #HttpOnly_ 前缀、TAB 分隔的 7 列、0 表示 session cookie；过期条目忽略。
func (j *recordingJar) loadNetscape(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("读取 cookies 文件失败: %w", err)
	}
	defer f.Close()
	now := time.Now()
	sc := bufio.NewScanner(io.LimitReader(f, 8<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSuffix(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		httpOnly := false
		if strings.HasPrefix(line, "#HttpOnly_") {
			httpOnly = true
			line = strings.TrimPrefix(line, "#HttpOnly_")
		} else if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 7 {
			continue
		}
		domainRaw := strings.TrimSpace(fields[0])
		if domainRaw == "" {
			continue
		}
		includeSub := strings.EqualFold(strings.TrimSpace(fields[1]), "TRUE")
		if strings.HasPrefix(domainRaw, ".") {
			includeSub = true
		}
		domain := strings.ToLower(strings.TrimPrefix(domainRaw, "."))
		path := strings.TrimSpace(fields[2])
		if path == "" {
			path = "/"
		}
		secure := strings.EqualFold(strings.TrimSpace(fields[3]), "TRUE")
		var exp time.Time
		if sec, perr := parseInt64Field(fields[4]); perr == nil && sec > 0 {
			exp = time.Unix(sec, 0)
			if exp.Before(now) {
				continue
			}
		}
		name := fields[5]
		if name == "" {
			continue
		}
		c := &http.Cookie{
			Name: name, Value: fields[6], Path: path,
			Secure: secure, HttpOnly: httpOnly,
		}
		if includeSub {
			c.Domain = domain
		}
		if !exp.IsZero() {
			c.Expires = exp
		}
		scheme := "http"
		if secure {
			scheme = "https"
		}
		u := &url.URL{Scheme: scheme, Host: domain, Path: "/"}
		j.SetCookies(u, []*http.Cookie{c})
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("读取 cookies 文件失败: %w", err)
	}
	_ = lineNo
	return nil
}

func parseInt64Field(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	var n int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("bad int")
		}
		n = n*10 + int64(s[i]-'0')
		if n > 1<<62 {
			return 0, fmt.Errorf("overflow")
		}
	}
	return n, nil
}

func (j *recordingJar) saveNetscape(path string) error {
	recs := j.export()
	var b strings.Builder
	b.WriteString("# Netscape HTTP Cookie File\n")
	b.WriteString("# This file was generated by tts-kernel. Do not edit while a task is running.\n\n")
	for _, r := range recs {
		domainField := r.domain
		flag := "FALSE"
		if !r.hostOnly {
			domainField = "." + r.domain
			flag = "TRUE"
		}
		secure := "FALSE"
		if r.secure {
			secure = "TRUE"
		}
		exp := int64(0)
		if !r.expires.IsZero() {
			exp = r.expires.Unix()
		}
		prefix := ""
		if r.httpOnly {
			prefix = "#HttpOnly_"
		}
		name := strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(r.name)
		value := strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(r.value)
		fmt.Fprintf(&b, "%s%s\t%s\t%s\t%s\t%d\t%s\t%s\n", prefix, domainField, flag, r.path, secure, exp, name, value)
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".cookies-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.WriteString(b.String())
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmpName, 0o600)
	}
	if werr == nil {
		werr = os.Rename(tmpName, path)
	}
	if werr != nil {
		_ = os.Remove(tmpName)
		return werr
	}
	return nil
}

func loadCookieJar(path string) (*recordingJar, error) {
	j, err := newRecordingJar()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(path) != "" {
		if err := j.loadNetscape(path); err != nil {
			return nil, err
		}
	}
	return j, nil
}

// clientWithCookies 为单个任务构造带 Cookie jar 的 client。Cookie 文件只在任务开始时
// 读一次；下载结束（无论成功/失败）把本次见到的 Cookie 写回 SaveCookies（若设置）。
// 不共享 jar，避免不同任务之间通过 Cookie 串状态。
func (e *Engine) clientWithCookies(opts Options) (*http.Client, func(), error) {
	base := e.clientFor(opts)
	if strings.TrimSpace(opts.Cookies) == "" && strings.TrimSpace(opts.SaveCookies) == "" {
		return base, func() {}, nil
	}
	jar, err := loadCookieJar(opts.Cookies)
	if err != nil {
		return nil, nil, err
	}
	c := *base
	c.Jar = jar
	finish := func() {
		if strings.TrimSpace(opts.SaveCookies) == "" {
			return
		}
		e.cookieMu.Lock()
		defer e.cookieMu.Unlock()
		// 保存失败不覆盖下载成功状态；下次构建/日志可暴露（保持与 fsync 等 best-effort 一致）。
		_ = jar.saveNetscape(opts.SaveCookies)
	}
	return &c, finish, nil
}
