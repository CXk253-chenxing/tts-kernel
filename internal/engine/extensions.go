package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Extension 描述一个通过外部命令接入内核的扩展（生态扩展通道）。
// 内置功能（HTTP/FTP/BT/HLS/DASH/Resolver 等）不走这个注册表，保持原生实现。
//
// 能力：
//   - Schemes：声明自定义 URL scheme（如 "myproto"），该 scheme 的 URL 会被交给本扩展的
//     Command 解析（stdout 输出与 resolver 相同的 JSON：{"url":...} / {"entries":[...]} / 数组）；
//   - Resolver：也可通过 resolver: "ext:<name>" 显式选择本扩展作为解析器；
//   - Hooks：在任务终态时收到回调（"download.completed" / "download.failed"），
//     Command 以事件名作为最后一个参数、stdin 传入 JSON 任务快照。
type Extension struct {
	Name        string   `json:"name"`
	Version     string   `json:"version,omitempty"`
	Description string   `json:"description,omitempty"`
	Command     string   `json:"command"`
	Args        []string `json:"args,omitempty"`
	Schemes     []string `json:"schemes,omitempty"`
	Hooks       []string `json:"hooks,omitempty"`
	TimeoutMs   int      `json:"timeoutMs,omitempty"`
}

// Feature 是可注册的功能声明（供 extensions 列表展示，便于生态声明自己提供的能力）。
type Feature struct {
	Name        string `json:"name"`
	Version     string `json:"version,omitempty"`
	Description string `json:"description,omitempty"`
}

var (
	extNameRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	extSchemeRe  = regexp.MustCompile(`^[a-z][a-z0-9+.-]{1,31}$`)
	extFeatureRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

	// 内置 scheme 不允许被扩展占用（防止劫持 http/ftp/magnet 等）
	reservedSchemes = map[string]bool{
		"http": true, "https": true, "ftp": true, "ftps": true, "ftpes": true, "sftp": true,
		"file": true, "data": true, "javascript": true, "mailto": true,
		"magnet": true, "ed2k": true, "ws": true, "wss": true,
	}

	allowedExtensionHooks = map[string]bool{
		"download.completed": true,
		"download.failed":    true,
	}
)

type extensionRegistry struct {
	mu         sync.RWMutex
	extensions []Extension
	features   []Feature
}

var extRegistry = &extensionRegistry{}

// ValidateExtension 校验扩展描述并返回规范化后的副本。
func ValidateExtension(ext Extension) (Extension, error) {
	ext.Name = strings.TrimSpace(ext.Name)
	ext.Command = strings.TrimSpace(ext.Command)
	if !extNameRe.MatchString(ext.Name) {
		return ext, fmt.Errorf("扩展名不合法：%q（小写字母/数字开头，可含 . _ -，≤64 字符）", ext.Name)
	}
	if ext.Command == "" {
		return ext, errors.New("扩展缺少 command（可执行文件路径）")
	}
	if !filepath.IsAbs(ext.Command) {
		return ext, fmt.Errorf("扩展 command 必须是绝对路径：%q", ext.Command)
	}
	st, err := os.Stat(ext.Command)
	if err != nil || st.IsDir() {
		return ext, fmt.Errorf("扩展 command 不存在或不可执行：%s", ext.Command)
	}
	if ext.TimeoutMs <= 0 {
		ext.TimeoutMs = 30000
	}
	if ext.TimeoutMs < 100 {
		ext.TimeoutMs = 100
	}
	if ext.TimeoutMs > 120000 {
		ext.TimeoutMs = 120000
	}
	seen := map[string]bool{}
	schemes := make([]string, 0, len(ext.Schemes))
	for _, s := range ext.Schemes {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if !extSchemeRe.MatchString(s) {
			return ext, fmt.Errorf("扩展 %s 的 scheme 不合法：%q", ext.Name, s)
		}
		if reservedSchemes[s] {
			return ext, fmt.Errorf("扩展 %s 不能占用内置 scheme：%q", ext.Name, s)
		}
		if seen[s] {
			continue
		}
		seen[s] = true
		schemes = append(schemes, s)
	}
	ext.Schemes = schemes
	hooks := make([]string, 0, len(ext.Hooks))
	seenHook := map[string]bool{}
	for _, h := range ext.Hooks {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if !allowedExtensionHooks[h] {
			return ext, fmt.Errorf("扩展 %s 的 hook 不支持：%q（可用 download.completed / download.failed）", ext.Name, h)
		}
		if seenHook[h] {
			continue
		}
		seenHook[h] = true
		hooks = append(hooks, h)
	}
	ext.Hooks = hooks
	args := make([]string, 0, len(ext.Args))
	for _, a := range ext.Args {
		if len(a) > 4096 {
			return ext, fmt.Errorf("扩展 %s 的参数过长", ext.Name)
		}
		args = append(args, a)
	}
	ext.Args = args
	if len(ext.Version) > 64 {
		ext.Version = ext.Version[:64]
	}
	if len(ext.Description) > 512 {
		ext.Description = ext.Description[:512]
	}
	return ext, nil
}

// RegisterExtension 注册（或替换同名）扩展。
func RegisterExtension(ext Extension) error {
	norm, err := ValidateExtension(ext)
	if err != nil {
		return err
	}
	extRegistry.mu.Lock()
	defer extRegistry.mu.Unlock()
	// scheme 冲突：不允许两个扩展声明同一个 scheme
	for _, existing := range extRegistry.extensions {
		if existing.Name == norm.Name {
			continue
		}
		for _, s := range existing.Schemes {
			for _, ns := range norm.Schemes {
				if s == ns {
					return fmt.Errorf("scheme %q 已被扩展 %s 占用", ns, existing.Name)
				}
			}
		}
	}
	for i := range extRegistry.extensions {
		if extRegistry.extensions[i].Name == norm.Name {
			extRegistry.extensions[i] = norm
			return nil
		}
	}
	extRegistry.extensions = append(extRegistry.extensions, norm)
	return nil
}

// UnregisterExtension 注销扩展；返回是否存在。
func UnregisterExtension(name string) bool {
	name = strings.TrimSpace(name)
	extRegistry.mu.Lock()
	defer extRegistry.mu.Unlock()
	for i := range extRegistry.extensions {
		if extRegistry.extensions[i].Name == name {
			extRegistry.extensions = append(extRegistry.extensions[:i], extRegistry.extensions[i+1:]...)
			return true
		}
	}
	return false
}

// ListExtensions 返回已注册扩展的副本。
func ListExtensions() []Extension {
	extRegistry.mu.RLock()
	defer extRegistry.mu.RUnlock()
	out := make([]Extension, len(extRegistry.extensions))
	copy(out, extRegistry.extensions)
	return out
}

// RegisterFeature 注册（或替换同名）功能声明。
func RegisterFeature(f Feature) error {
	f.Name = strings.TrimSpace(f.Name)
	if !extFeatureRe.MatchString(f.Name) {
		return fmt.Errorf("功能名不合法：%q", f.Name)
	}
	if len(f.Version) > 64 {
		f.Version = f.Version[:64]
	}
	if len(f.Description) > 512 {
		f.Description = f.Description[:512]
	}
	extRegistry.mu.Lock()
	defer extRegistry.mu.Unlock()
	for i := range extRegistry.features {
		if extRegistry.features[i].Name == f.Name {
			extRegistry.features[i] = f
			return nil
		}
	}
	extRegistry.features = append(extRegistry.features, f)
	return nil
}

// ListFeatures 返回已注册功能的副本。
func ListFeatures() []Feature {
	extRegistry.mu.RLock()
	defer extRegistry.mu.RUnlock()
	out := make([]Feature, len(extRegistry.features))
	copy(out, extRegistry.features)
	return out
}

// ClearExtensions 清空扩展与功能注册（测试用）。
func ClearExtensions() {
	extRegistry.mu.Lock()
	defer extRegistry.mu.Unlock()
	extRegistry.extensions = nil
	extRegistry.features = nil
}

// LoadExtensionManifest 读取扩展清单 JSON：
//   - 顶层为数组：扩展列表；
//   - 顶层为对象：{"extensions":[...], "features":[...]}。
//
// 清单里的每个扩展都会被校验并注册；返回成功注册的扩展数。
func LoadExtensionManifest(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("读取扩展清单失败：%w", err)
	}
	defer f.Close()
	if st, serr := f.Stat(); serr == nil && st.Size() > 4<<20 {
		return 0, errors.New("扩展清单过大（上限 4MB）")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4<<20+1))
	if err != nil {
		return 0, fmt.Errorf("读取扩展清单失败：%w", err)
	}
	if len(raw) > 4<<20 {
		return 0, errors.New("扩展清单过大（上限 4MB）")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, errors.New("扩展清单为空")
	}
	type manifest struct {
		Extensions []Extension `json:"extensions"`
		Features   []Feature   `json:"features"`
	}
	var m manifest
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &m.Extensions); err != nil {
			return 0, fmt.Errorf("扩展清单不是有效 JSON 数组：%w", err)
		}
	} else {
		if err := json.Unmarshal(trimmed, &m); err != nil {
			return 0, fmt.Errorf("扩展清单不是有效 JSON 对象：%w", err)
		}
	}
	// 两阶段：先全部校验（含相互之间的 scheme 冲突），全部通过后再注册，避免「注册了一半」。
	normalized := make([]Extension, 0, len(m.Extensions))
	seenSchemes := map[string]string{}
	for _, ext := range m.Extensions {
		norm, err := ValidateExtension(ext)
		if err != nil {
			return 0, err
		}
		for _, sc := range norm.Schemes {
			if owner, dup := seenSchemes[sc]; dup {
				return 0, fmt.Errorf("清单内 scheme %q 重复声明（扩展 %s 与 %s）", sc, owner, norm.Name)
			}
			seenSchemes[sc] = norm.Name
		}
		normalized = append(normalized, norm)
	}
	// 与已注册扩展的 scheme 冲突检查
	extRegistry.mu.RLock()
	for _, existing := range extRegistry.extensions {
		for _, sc := range existing.Schemes {
			if owner, dup := seenSchemes[sc]; dup && owner != existing.Name {
				extRegistry.mu.RUnlock()
				return 0, fmt.Errorf("scheme %q 已被扩展 %s 占用（清单中的 %s）", sc, existing.Name, owner)
			}
		}
	}
	extRegistry.mu.RUnlock()
	for _, f := range m.Features {
		if !extFeatureRe.MatchString(strings.TrimSpace(f.Name)) {
			return 0, fmt.Errorf("功能名不合法：%q", f.Name)
		}
	}
	for _, ext := range normalized {
		if err := RegisterExtension(ext); err != nil {
			return 0, err
		}
	}
	for _, f := range m.Features {
		if err := RegisterFeature(f); err != nil {
			return 0, err
		}
	}
	return len(normalized), nil
}

func extensionByName(name string) *Extension {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	extRegistry.mu.RLock()
	defer extRegistry.mu.RUnlock()
	for i := range extRegistry.extensions {
		if extRegistry.extensions[i].Name == name {
			cp := extRegistry.extensions[i]
			return &cp
		}
	}
	return nil
}

func extensionByScheme(scheme string) *Extension {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if scheme == "" {
		return nil
	}
	extRegistry.mu.RLock()
	defer extRegistry.mu.RUnlock()
	for i := range extRegistry.extensions {
		for _, s := range extRegistry.extensions[i].Schemes {
			if s == scheme {
				cp := extRegistry.extensions[i]
				return &cp
			}
		}
	}
	return nil
}

func extensionsForHook(event string) []Extension {
	event = strings.ToLower(strings.TrimSpace(event))
	extRegistry.mu.RLock()
	defer extRegistry.mu.RUnlock()
	var out []Extension
	for _, ext := range extRegistry.extensions {
		for _, h := range ext.Hooks {
			if h == event {
				out = append(out, ext)
				break
			}
		}
	}
	return out
}

// ResolveWithExtension 运行扩展的解析命令（stdout 输出 resolver JSON），返回解析结果。
func ResolveWithExtension(ctx context.Context, ext Extension, rawURL string, opts Options) ([]ResolvedItem, error) {
	timeout := resolverTimeout(opts)
	if ext.TimeoutMs > 0 && time.Duration(ext.TimeoutMs)*time.Millisecond < timeout {
		timeout = time.Duration(ext.TimeoutMs) * time.Millisecond
	}
	if strings.HasPrefix(rawURL, "-") {
		return nil, fmt.Errorf("非法 URL：不能以 - 开头（防止选项注入）")
	}
	args := make([]string, 0, len(ext.Args)+1)
	args = append(args, ext.Args...)
	args = append(args, rawURL)
	out, err := runResolverCommand(ctx, ext.Command, args, []string{"TTS_RESOLVER_URL=" + rawURL, "TTS_EXTENSION=" + ext.Name}, timeout)
	if err != nil {
		return nil, fmt.Errorf("扩展 %s 解析失败: %w", ext.Name, err)
	}
	items, err := parseResolverJSON(out)
	if err != nil {
		return nil, fmt.Errorf("扩展 %s 输出无法解析: %w", ext.Name, err)
	}
	return items, nil
}

// hookSem 限制扩展钩子的并发数（防止大量任务终态同时触发钩子打爆进程）。
var hookSem = make(chan struct{}, 4)

// safeExtensionEnv 构造给扩展子进程的环境变量：不继承宿主完整环境（避免泄露凭据），
// 只保留 PATH/HOME/TMPDIR/LANG/LC_ALL 等运行必需项与 TTS_* 标记。
func safeExtensionEnv(extra ...string) []string {
	keep := []string{"PATH", "HOME", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "TZ", "SystemRoot", "ComSpec", "PATHEXT"}
	env := make([]string, 0, len(keep)+len(extra))
	for _, k := range keep {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return append(env, extra...)
}

// runExtensionHook 以外部命令执行扩展钩子：参数末尾追加事件名，stdin 传 JSON 任务快照。
// 禁止 shell 拼接；stdin/stdout/stderr 都有上限；失败只返回错误（由调用方记日志）。
func runExtensionHook(ctx context.Context, ext Extension, event string, payload []byte) error {
	select {
	case hookSem <- struct{}{}:
		defer func() { <-hookSem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	timeout := time.Duration(ext.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if timeout > 120*time.Second {
		timeout = 120 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := make([]string, 0, len(ext.Args)+1)
	args = append(args, ext.Args...)
	args = append(args, event)
	cmd := exec.CommandContext(cctx, ext.Command, args...)
	cmd.Env = safeExtensionEnv("TTS_EVENT="+event, "TTS_EXTENSION="+ext.Name)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout limitedBuffer
	stdout.max = 4096
	var stderr limitedBuffer
	stderr.max = 4096
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if cctx.Err() != nil {
			return fmt.Errorf("扩展 %s 钩子 %s 超时/被取消: %w", ext.Name, event, cctx.Err())
		}
		return fmt.Errorf("扩展 %s 钩子 %s 执行失败: %v%s", ext.Name, event, err, stderr.suffix())
	}
	return nil
}

// runExtensionHooks 异步触发某事件的扩展钩子；失败通过 log 事件告知（不阻塞任务终态）。
func (e *Engine) runExtensionHooks(event string, task Task) {
	exts := extensionsForHook(event)
	if len(exts) == 0 {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"event":      event,
		"taskId":     task.ID,
		"url":        task.URL,
		"dir":        task.Dir,
		"name":       task.Name,
		"path":       filepath.Join(task.Dir, task.Name),
		"status":     string(task.Status),
		"error":      task.Error,
		"total":      task.Total,
		"downloaded": task.Downloaded,
		"files":      task.Files,
		"at":         time.Now().Format(time.RFC3339),
	})
	if err != nil {
		return
	}
	for _, ext := range exts {
		ext := ext
		go func() {
			if herr := runExtensionHook(context.Background(), ext, event, payload); herr != nil {
				e.emitEvent(Event{Type: "log", ID: task.ID, Message: herr.Error()})
			}
		}()
	}
}

// hookEventForStatus 把任务终态映射为扩展钩子事件名（非终态返回空）。
func hookEventForStatus(status Status) string {
	switch status {
	case StatusCompleted:
		return "download.completed"
	case StatusFailed:
		return "download.failed"
	}
	return ""
}

// resolveViaExtension 按名称（resolver: "ext:<name>"）用扩展解析 URL。
func resolveViaExtension(ctx context.Context, rawURL string, opts Options, name string) ([]ResolvedItem, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("resolver 为 ext 但未指定扩展名（应为 ext:<name>）")
	}
	ext := extensionByName(name)
	if ext == nil {
		return nil, fmt.Errorf("未注册的扩展解析器：%s", name)
	}
	items, err := ResolveWithExtension(ctx, *ext, rawURL, opts)
	if err != nil {
		return nil, err
	}
	return filterResolvedItems(items)
}

// resolveViaExtensionScheme 按 URL scheme 查找扩展并解析（无匹配返回 ok=false）。
func resolveViaExtensionScheme(ctx context.Context, rawURL string, opts Options) (items []ResolvedItem, ok bool, err error) {
	scheme := ""
	if i := strings.Index(rawURL, "://"); i > 0 {
		scheme = strings.ToLower(rawURL[:i])
	}
	if scheme == "" {
		return nil, false, nil
	}
	ext := extensionByScheme(scheme)
	if ext == nil {
		return nil, false, nil
	}
	items, err = ResolveWithExtension(ctx, *ext, rawURL, opts)
	if err != nil {
		return nil, true, err
	}
	items, err = filterResolvedItems(items)
	return items, true, err
}

// filterResolvedItems 二次过滤解析结果：只保留允许下载的协议。
func filterResolvedItems(items []ResolvedItem) ([]ResolvedItem, error) {
	out := make([]ResolvedItem, 0, len(items))
	for _, it := range items {
		if validateResolvedURL(it.URL) == nil {
			out = append(out, it)
		}
	}
	if len(out) == 0 && len(items) > 0 {
		return nil, errors.New("解析结果全部为不允许的 URL 协议（仅允许 http/https/ftp/ftps/sftp）")
	}
	return out, nil
}
