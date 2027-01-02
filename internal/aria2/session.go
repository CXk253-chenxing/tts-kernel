package aria2

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"tts-kernel/internal/engine"
)

// saveSession 把当前未结束（active/waiting/paused）的任务写成 aria2 input-file 格式：
//
//	<url>
//	  dir=/path
//	  out=name
//	  split=4
//	  max-connection-per-server=4
//
// 这样 `tts-kernel rpc --input-file <file>` 可恢复队列；已完成/失败/取消的任务不写入
// （与 aria2 --save-session 语义一致）。文件原子写且 0600（URL 可能带凭据）。
func (s *Server) saveSession() error {
	path := strings.TrimSpace(s.cfg.SaveSession)
	if path == "" {
		return fmt.Errorf("未配置 save-session 文件路径（启动 rpc 时传 --save-session FILE）")
	}
	tasks := s.eng.List()
	var b strings.Builder
	b.WriteString("# tts-kernel aria2 session\n")
	n := 0
	for _, t := range tasks {
		switch t.Status {
		case engine.StatusCompleted, engine.StatusFailed, engine.StatusCanceled:
			continue
		}
		if strings.TrimSpace(t.URL) == "" {
			continue
		}
		b.WriteString(t.URL + "\n")
		writeOpt := func(k, v string) {
			if strings.TrimSpace(v) == "" {
				return
			}
			v = strings.ReplaceAll(v, "\n", " ")
			fmt.Fprintf(&b, "  %s=%s\n", k, v)
		}
		writeOpt("dir", t.Dir)
		writeOpt("out", t.Name)
		if t.Options.Connections > 0 {
			writeOpt("split", strconv.Itoa(t.Options.Connections))
			writeOpt("max-connection-per-server", strconv.Itoa(t.Options.Connections))
		}
		if t.Options.SpeedLimit > 0 {
			writeOpt("max-download-limit", strconv.FormatInt(t.Options.SpeedLimit, 10))
		}
		if t.Options.Checksum != "" {
			writeOpt("checksum", t.Options.Checksum)
		}
		if t.Options.Proxy != "" {
			writeOpt("all-proxy", t.Options.Proxy)
		}
		if t.Options.UserAgent != "" {
			writeOpt("user-agent", t.Options.UserAgent)
		}
		for k, v := range t.Options.Headers {
			if strings.EqualFold(k, "user-agent") {
				continue
			}
			writeOpt("header", k+": "+v)
		}
		n++
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".session-*")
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
	_ = n
	return nil
}

// SessionEntry 是 input-file 里的一条任务。
type SessionEntry struct {
	URL     string
	Dir     string
	Name    string
	Conns   int
	Options map[string]string
}

// ParseInputFile 解析 aria2 input-file 格式（URL 行 + 缩进 key=value 选项行；# 开头为注释）。
func ParseInputFile(path string) ([]SessionEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []SessionEntry
	var cur *SessionEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		raw := strings.TrimRight(sc.Text(), "\r")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if raw[0] == ' ' || raw[0] == '\t' {
			if cur == nil {
				continue // 选项前没有 URL：忽略
			}
			i := strings.IndexByte(trimmed, '=')
			if i <= 0 {
				continue
			}
			k := strings.TrimSpace(trimmed[:i])
			v := strings.TrimSpace(trimmed[i+1:])
			if k == "" {
				continue
			}
			cur.Options[k] = v
			continue
		}
		out = append(out, SessionEntry{URL: trimmed, Options: map[string]string{}})
		cur = &out[len(out)-1]
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("读取 input-file 失败: %w", err)
	}
	return out, nil
}

// LoadInputFile 把 input-file 里的任务导入引擎（等价 aria2 --input-file / --load-session）。
// 返回成功导入数；单条失败会汇总到 error 里但不阻止其它条目。
func LoadInputFile(eng *engine.Engine, path string) (int, error) {
	entries, err := ParseInputFile(path)
	if err != nil {
		return 0, err
	}
	ok := 0
	var errs []string
	for _, e := range entries {
		opts := engine.Options{Dir: e.Options["dir"], Name: e.Options["out"]}
		if s := e.Options["split"]; s != "" {
			if n, perr := strconv.Atoi(s); perr == nil && n > 0 {
				opts.Connections = n
			}
		}
		if s := e.Options["max-connection-per-server"]; s != "" {
			if n, perr := strconv.Atoi(s); perr == nil && n > 0 && (opts.Connections == 0 || n < opts.Connections) {
				opts.Connections = n
			}
		}
		if s := e.Options["max-download-limit"]; s != "" {
			if n, perr := strconv.ParseInt(s, 10, 64); perr == nil && n > 0 {
				opts.SpeedLimit = n
			}
		}
		if s := e.Options["all-proxy"]; s != "" {
			opts.Proxy = s
		}
		if s := e.Options["user-agent"]; s != "" {
			opts.UserAgent = s
		}
		if s := e.Options["checksum"]; s != "" {
			opts.Checksum = s
		}
		if h := e.Options["header"]; h != "" {
			if i := strings.IndexByte(h, ':'); i > 0 {
				if opts.Headers == nil {
					opts.Headers = map[string]string{}
				}
				opts.Headers[strings.TrimSpace(h[:i])] = strings.TrimSpace(h[i+1:])
			}
		}
		if _, aerr := eng.Add(e.URL, opts); aerr != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", e.URL, aerr))
			continue
		}
		ok++
	}
	if len(errs) > 0 {
		return ok, fmt.Errorf("%d 条任务导入失败: %s", len(errs), strings.Join(errs, " | "))
	}
	return ok, nil
}
