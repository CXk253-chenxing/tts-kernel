package engine

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Settings 是可通过 CLI/MCP 在运行期切换的全局默认/开关（持久化到 <stateDir>/settings.json）。
// 指针字段用于区分「未设置」与「显式设为 false/0」；未设置的项回退到引擎/代码默认值。
type Settings struct {
	AllowPrivateNetwork *bool            `json:"allowPrivateNetwork,omitempty"`
	BlockPrivateNetwork *bool            `json:"blockPrivateNetwork,omitempty"`
	AllowHTML           *bool            `json:"allowHTML,omitempty"`
	MaxConcurrent       *int             `json:"maxConcurrent,omitempty"`
	GlobalRate          *int64           `json:"globalRate,omitempty"`
	HostLimit           *int             `json:"hostLimit,omitempty"`
	Connections         *int             `json:"connections,omitempty"`
	MinSegmentSize      *int64           `json:"minSegmentSize,omitempty"`
	HTTPMode            *string          `json:"httpMode,omitempty"`
	MuxMode             *string          `json:"muxMode,omitempty"`
	Proxy               *string          `json:"proxy,omitempty"`
	AutoProxy           *bool            `json:"autoProxy,omitempty"`
	Resolver            *string          `json:"resolver,omitempty"`
	JSRuntime           *string          `json:"jsRuntime,omitempty"`
	GitHubMirrorAuto    *bool            `json:"githubMirrorAuto,omitempty"`
	VerifyResume        *bool            `json:"verifyResume,omitempty"`
	Fsync               *bool            `json:"fsync,omitempty"`
	AutoExtract         *bool            `json:"autoExtract,omitempty"`
	AutoClassify        *bool            `json:"autoClassify,omitempty"`
	AutoSeed            *bool            `json:"autoSeed,omitempty"`
	BTUpload            *bool            `json:"btUpload,omitempty"`
	FTPSInsecure        *bool            `json:"ftpsInsecure,omitempty"`
	AutoMirror          *bool            `json:"autoMirror,omitempty"`
	GithubMirror        *string          `json:"githubMirror,omitempty"`
	Category            *string          `json:"category,omitempty"`
	ScheduleWindows     []ScheduleWindow `json:"scheduleWindows,omitempty"`
}

// SettingSpec 描述一个可切换开关的类型和合法值（给 CLI/MCP 的提示信息）。
type SettingSpec struct {
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Values      []string `json:"values,omitempty"`
}

// SupportedSettings 返回可切换开关的清单（按 key 排序由 map 顺序不保证；调用方可自行排序）。
func SupportedSettings() map[string]SettingSpec {
	return map[string]SettingSpec{
		"allowPrivateNetwork": {Type: "bool", Description: "启用 SSRF 防护时显式允许访问内网/回环/链路本地地址（默认 false；未启用防护时无需设置）"},
		"blockPrivateNetwork": {Type: "bool", Description: "启用 SSRF 防护：阻止访问内网/回环/链路本地/云元数据（默认 false：默认允许）"},
		"allowHTML":           {Type: "bool", Description: "全局允许把 HTML 响应当文件下载（默认 false，防分享页误下）"},
		"maxConcurrent":       {Type: "int", Description: "同时下载任务数上限（0=不限）"},
		"globalRate":          {Type: "int", Description: "全局限速（字节/秒，0=不限）"},
		"hostLimit":           {Type: "int", Description: "每个 host 的最大连接数（默认 32）"},
		"connections":         {Type: "int", Description: "新任务默认并发连接数（1~64，默认 16）"},
		"minSegmentSize":      {Type: "int", Description: "新任务默认最小分片字节（默认 512KiB）"},
		"httpMode":            {Type: "string", Description: "新任务默认 HTTP 协议（h3=优先 HTTP/3，失败回退 h1/h2）", Values: []string{"auto", "h1", "h2", "h3"}},
		"muxMode":             {Type: "string", Description: "新任务默认 DASH 合并模式", Values: []string{"auto", "purego", "ffmpeg", "none"}},
		"proxy":               {Type: "string", Description: "新任务默认代理 URL（http/https/socks5/socks5h）"},
		"autoProxy":           {Type: "bool", Description: "新任务默认境外走代理、境内直连"},
		"resolver":            {Type: "string", Description: "新任务默认解析器", Values: []string{"auto", "ytdlp", "js", "command", "none"}},
		"jsRuntime":           {Type: "string", Description: "新任务默认 JS 解析运行环境", Values: []string{"auto", "goja", "node"}},
		"githubMirrorAuto":    {Type: "bool", Description: "新任务默认附加内置 GitHub 镜像候选"},
		"verifyResume":        {Type: "bool", Description: "新任务默认续传时按段 SHA-256 校验"},
		"fsync":               {Type: "bool", Description: "完成时对最终文件执行 fsync（默认 true；false 可省一次全量刷盘，但断电丢数据风险由用户承担）"},
		"autoExtract":         {Type: "bool", Description: "新任务默认下载完成后自动解压（zip/7z/rar/tar*）"},
		"autoClassify":        {Type: "bool", Description: "新任务默认按扩展名自动分类到子目录"},
		"autoSeed":            {Type: "bool", Description: "新任务默认下载完成后转后台做种"},
		"btUpload":            {Type: "bool", Description: "BT 下载期间允许上传（互惠，默认 false 纯下载；不改变 Seed/AutoSeed 的做种语义）"},
		"ftpsInsecure":        {Type: "bool", Description: "FTPS/FTPES 默认跳过证书校验（自签证书；不推荐）"},
		"autoMirror":          {Type: "bool", Description: "新任务默认按 mirror-prefix 生成镜像候选"},
		"githubMirror":        {Type: "string", Description: "新任务默认 GitHub 镜像前缀（如 https://gh-proxy.com/）"},
		"category":            {Type: "string", Description: "新任务默认分类子目录（留空不分类）"},
		"scheduleWindows":     {Type: "windows", Description: "分时计划（本地时间窗数组）：[{start:\"HH:MM\",end:\"HH:MM\",days:[1..7],rate:字节/秒,pause:bool}]；窗口内限速或暂停（暂停时排队任务不启动），窗口外恢复基础全局限速；跨午夜 End<=Start，days 按开始日判断；最多 64 条"},
	}
}

func settingsPath(stateDir string) string {
	return filepath.Join(stateDir, "settings.json")
}

func (e *Engine) loadSettingsFile() {
	raw, err := os.ReadFile(settingsPath(e.stateDir))
	if err != nil {
		return
	}
	var s Settings
	if json.Unmarshal(raw, &s) != nil {
		return
	}
	// 只接受合法值；不合法项忽略，避免手工改坏文件后引擎起不来
	normalized := Settings{}
	for key, spec := range SupportedSettings() {
		if v, ok := settingValueFromSettings(&s, key); ok {
			if nv, err := normalizeSettingValue(key, v, spec); err == nil {
				settingValueToSettings(&normalized, key, nv)
			}
		}
	}
	e.settingsMu.Lock()
	e.settings = normalized
	e.settingsMu.Unlock()
}

func settingValueFromSettings(s *Settings, key string) (any, bool) {
	switch key {
	case "allowPrivateNetwork":
		if s.AllowPrivateNetwork != nil {
			return *s.AllowPrivateNetwork, true
		}
	case "blockPrivateNetwork":
		if s.BlockPrivateNetwork != nil {
			return *s.BlockPrivateNetwork, true
		}
	case "allowHTML":
		if s.AllowHTML != nil {
			return *s.AllowHTML, true
		}
	case "maxConcurrent":
		if s.MaxConcurrent != nil {
			return float64(*s.MaxConcurrent), true
		}
	case "globalRate":
		if s.GlobalRate != nil {
			return float64(*s.GlobalRate), true
		}
	case "hostLimit":
		if s.HostLimit != nil {
			return float64(*s.HostLimit), true
		}
	case "connections":
		if s.Connections != nil {
			return float64(*s.Connections), true
		}
	case "minSegmentSize":
		if s.MinSegmentSize != nil {
			return float64(*s.MinSegmentSize), true
		}
	case "httpMode":
		if s.HTTPMode != nil {
			return *s.HTTPMode, true
		}
	case "muxMode":
		if s.MuxMode != nil {
			return *s.MuxMode, true
		}
	case "proxy":
		if s.Proxy != nil {
			return *s.Proxy, true
		}
	case "autoProxy":
		if s.AutoProxy != nil {
			return *s.AutoProxy, true
		}
	case "resolver":
		if s.Resolver != nil {
			return *s.Resolver, true
		}
	case "jsRuntime":
		if s.JSRuntime != nil {
			return *s.JSRuntime, true
		}
	case "githubMirrorAuto":
		if s.GitHubMirrorAuto != nil {
			return *s.GitHubMirrorAuto, true
		}
	case "verifyResume":
		if s.VerifyResume != nil {
			return *s.VerifyResume, true
		}
	case "fsync":
		if s.Fsync != nil {
			return *s.Fsync, true
		}
	case "autoExtract":
		if s.AutoExtract != nil {
			return *s.AutoExtract, true
		}
	case "autoClassify":
		if s.AutoClassify != nil {
			return *s.AutoClassify, true
		}
	case "autoSeed":
		if s.AutoSeed != nil {
			return *s.AutoSeed, true
		}
	case "btUpload":
		if s.BTUpload != nil {
			return *s.BTUpload, true
		}
	case "ftpsInsecure":
		if s.FTPSInsecure != nil {
			return *s.FTPSInsecure, true
		}
	case "autoMirror":
		if s.AutoMirror != nil {
			return *s.AutoMirror, true
		}
	case "githubMirror":
		if s.GithubMirror != nil {
			return *s.GithubMirror, true
		}
	case "category":
		if s.Category != nil {
			return *s.Category, true
		}
	case "scheduleWindows":
		if s.ScheduleWindows != nil {
			return s.ScheduleWindows, true
		}
	}
	return nil, false
}

func settingValueToSettings(s *Settings, key string, value any) {
	switch key {
	case "allowPrivateNetwork":
		v := value.(bool)
		s.AllowPrivateNetwork = &v
	case "blockPrivateNetwork":
		v := value.(bool)
		s.BlockPrivateNetwork = &v
	case "allowHTML":
		v := value.(bool)
		s.AllowHTML = &v
	case "maxConcurrent":
		v := int(value.(int64))
		s.MaxConcurrent = &v
	case "globalRate":
		v := value.(int64)
		s.GlobalRate = &v
	case "hostLimit":
		v := int(value.(int64))
		s.HostLimit = &v
	case "connections":
		v := int(value.(int64))
		s.Connections = &v
	case "minSegmentSize":
		v := value.(int64)
		s.MinSegmentSize = &v
	case "httpMode":
		v := value.(string)
		s.HTTPMode = &v
	case "muxMode":
		v := value.(string)
		s.MuxMode = &v
	case "proxy":
		v := value.(string)
		s.Proxy = &v
	case "autoProxy":
		v := value.(bool)
		s.AutoProxy = &v
	case "resolver":
		v := value.(string)
		s.Resolver = &v
	case "jsRuntime":
		v := value.(string)
		s.JSRuntime = &v
	case "githubMirrorAuto":
		v := value.(bool)
		s.GitHubMirrorAuto = &v
	case "verifyResume":
		v := value.(bool)
		s.VerifyResume = &v
	case "fsync":
		v := value.(bool)
		s.Fsync = &v
	case "autoExtract":
		v := value.(bool)
		s.AutoExtract = &v
	case "autoClassify":
		v := value.(bool)
		s.AutoClassify = &v
	case "autoSeed":
		v := value.(bool)
		s.AutoSeed = &v
	case "btUpload":
		v := value.(bool)
		s.BTUpload = &v
	case "ftpsInsecure":
		v := value.(bool)
		s.FTPSInsecure = &v
	case "autoMirror":
		v := value.(bool)
		s.AutoMirror = &v
	case "githubMirror":
		v := value.(string)
		s.GithubMirror = &v
	case "category":
		v := value.(string)
		s.Category = &v
	case "scheduleWindows":
		v := value.([]ScheduleWindow)
		s.ScheduleWindows = v
	}
}

func parseBoolSetting(v any) (bool, bool) {
	switch t := v.(type) {
	case bool:
		return t, true
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "1", "on", "yes", "enable", "enabled":
			return true, true
		case "false", "0", "off", "no", "disable", "disabled":
			return false, true
		}
	case float64:
		if t == 0 || t == 1 {
			return t == 1, true
		}
	case json.Number:
		if i, err := t.Int64(); err == nil && (i == 0 || i == 1) {
			return i == 1, true
		}
	}
	return false, false
}

func parseIntSetting(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		if t == float64(int64(t)) {
			return int64(t), true
		}
	case int:
		return int64(t), true
	case int64:
		return t, true
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i, true
		}
	case string:
		var i int64
		if _, err := fmt.Sscan(strings.TrimSpace(t), &i); err == nil {
			return i, true
		}
	}
	return 0, false
}

// normalizeSettingValue 校验并规范化单个开关值。
func normalizeSettingValue(key string, value any, spec SettingSpec) (any, error) {
	switch spec.Type {
	case "bool":
		b, ok := parseBoolSetting(value)
		if !ok {
			return nil, fmt.Errorf("%s 需要布尔值（true/false）", key)
		}
		return b, nil
	case "int":
		n, ok := parseIntSetting(value)
		if !ok {
			return nil, fmt.Errorf("%s 需要整数", key)
		}
		switch key {
		case "maxConcurrent":
			if n < 0 {
				return nil, fmt.Errorf("%s 必须 >= 0", key)
			}
		case "globalRate":
			if n < 0 {
				return nil, fmt.Errorf("%s 必须 >= 0", key)
			}
		case "hostLimit":
			if n < 1 || n > 1024 {
				return nil, fmt.Errorf("%s 必须在 1~1024", key)
			}
		case "connections":
			if n < 1 || n > 64 {
				return nil, fmt.Errorf("%s 必须在 1~64", key)
			}
		case "minSegmentSize":
			if n < 16<<10 || n > 1<<30 {
				return nil, fmt.Errorf("%s 必须在 16KiB~1GiB", key)
			}
		}
		return n, nil
	case "windows":
		return normalizeScheduleWindows(value)
	case "string":
		s, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("%s 需要字符串", key)
		}
		s = strings.TrimSpace(s)
		if len(spec.Values) > 0 {
			lower := strings.ToLower(s)
			matched := ""
			for _, allowed := range spec.Values {
				if lower == allowed {
					matched = allowed
					break
				}
			}
			if matched == "" {
				return nil, fmt.Errorf("%s 只能是 %s", key, strings.Join(spec.Values, " / "))
			}
			return matched, nil
		}
		if key == "proxy" && s != "" {
			u, err := url.Parse(s)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") || u.Hostname() == "" {
				return nil, fmt.Errorf("proxy 必须是 http://、https://、socks5:// 或 socks5h:// URL")
			}
		}
		return s, nil
	default:
		return nil, fmt.Errorf("不支持的开关 %s", key)
	}
}

// applyEngineRuntimeSettings 把当前 settings 中的引擎级开关应用到运行中的 Engine。
// 构造后首次调用与 SetSetting/UnsetSetting 都会走这里。
func (e *Engine) applyEngineRuntimeSettings() {
	e.settingsMu.Lock()
	s := e.settings
	e.settingsMu.Unlock()
	// allowPrivateNetwork：构造参数 true 优先；否则跟随 settings
	allowPrivate := e.baseAllowPrivateNetwork
	if !allowPrivate && s.AllowPrivateNetwork != nil {
		allowPrivate = *s.AllowPrivateNetwork
	}
	// blockPrivateNetwork：构造参数 true 优先；否则跟随 settings（默认 false：SSRF 防护默认关闭）
	blockPrivate := e.baseBlockPrivateNetwork
	if !blockPrivate && s.BlockPrivateNetwork != nil {
		blockPrivate = *s.BlockPrivateNetwork
	}
	e.settingsMu.Lock()
	e.allowPrivateNetwork = allowPrivate
	e.blockPrivateNetwork = blockPrivate
	e.settingsMu.Unlock()
	maxConc := e.baseMaxConcurrent
	if maxConc == 0 && s.MaxConcurrent != nil {
		maxConc = *s.MaxConcurrent
	}
	globalRate := e.baseGlobalRate
	if globalRate == 0 && s.GlobalRate != nil {
		globalRate = *s.GlobalRate
	}
	hostLimit := e.baseHostLimit
	if e.baseHostLimit == 0 && s.HostLimit != nil {
		hostLimit = *s.HostLimit
	}
	// 构造期/首次设置时不调度；运行期改 maxConcurrent 时让 SetMaxConcurrent 调度队列
	e.SetMaxConcurrent(maxConc)
	e.setGlobalRateRaw(globalRate)
	e.setHostLimitValue(hostLimit)
	// 应用分时计划（窗口内限速/暂停，窗口外恢复上面的基础限速）并维护后台节拍。
	e.applyScheduleAt(time.Now())
	e.startScheduleLoop()
}

// SettingsView 返回当前设置、生效值和可切换开关说明。
func (e *Engine) SettingsView() map[string]any {
	e.settingsMu.RLock()
	s := e.settings
	allowPrivate := e.allowPrivateNetwork
	e.settingsMu.RUnlock()
	raw := map[string]any{}
	for key := range SupportedSettings() {
		if v, ok := settingValueFromSettings(&s, key); ok {
			if nv, err := normalizeSettingValue(key, v, SupportedSettings()[key]); err == nil {
				if spec := SupportedSettings()[key]; spec.Type == "int" {
					if i, ok := nv.(int64); ok {
						nv = i
					}
				}
				raw[key] = nv
			}
		}
	}
	blockPrivate := e.blockPrivateNetworkEnabled()
	effective := map[string]any{
		"allowPrivateNetwork":  allowPrivate || envTruthy(envAllowPrivateNetwork) || !blockPrivate,
		"blockPrivateNetwork":  blockPrivate,
		"allowHTML":            s.AllowHTML != nil && *s.AllowHTML,
		"maxConcurrent":        e.MaxConcurrent(),
		"globalRate":           e.GlobalRate(),
		"hostLimit":            e.HostLimit(),
		"connections":          e.defaultConnections(),
		"minSegmentSize":       e.defaultMinSegmentSize(),
		"httpMode":             e.defaultHTTPMode(),
		"muxMode":              e.defaultMuxMode(),
		"proxy":                e.defaultProxy(),
		"autoProxy":            s.AutoProxy != nil && *s.AutoProxy,
		"resolver":             e.defaultResolver(),
		"jsRuntime":            e.defaultJSRuntime(),
		"githubMirrorAuto":     s.GitHubMirrorAuto != nil && *s.GitHubMirrorAuto,
		"verifyResume":         s.VerifyResume != nil && *s.VerifyResume,
		"fsync":                e.fsyncEnabled(),
		"autoExtract":          s.AutoExtract != nil && *s.AutoExtract,
		"autoClassify":         s.AutoClassify != nil && *s.AutoClassify,
		"autoSeed":             s.AutoSeed != nil && *s.AutoSeed,
		"btUpload":             s.BTUpload != nil && *s.BTUpload,
		"ftpsInsecure":         s.FTPSInsecure != nil && *s.FTPSInsecure,
		"autoMirror":           s.AutoMirror != nil && *s.AutoMirror,
		"githubMirror":         strVal(s.GithubMirror),
		"category":             strVal(s.Category),
		"scheduleWindows":      s.ScheduleWindows,
		"activeScheduleWindow": activeScheduleWindow(s.ScheduleWindows, time.Now()),
	}
	return map[string]any{"settings": raw, "effective": effective, "supported": SupportedSettings()}
}

// SetSetting 设置一个全局开关（持久化到 stateDir/settings.json，并立即作用于引擎）。
func (e *Engine) SetSetting(key string, value any) error {
	specs := SupportedSettings()
	spec, ok := specs[key]
	if !ok {
		return fmt.Errorf("不支持的开关 %q（可用：%s）", key, supportedSettingNames())
	}
	nv, err := normalizeSettingValue(key, value, spec)
	if err != nil {
		return err
	}
	e.settingsMu.Lock()
	next := e.settings
	e.settingsMu.Unlock()
	// 布尔开关的字符串归一化
	switch spec.Type {
	case "int":
		v := nv.(int64)
		switch key {
		case "maxConcurrent":
			x := int(v)
			next.MaxConcurrent = &x
		case "globalRate":
			next.GlobalRate = &v
		case "hostLimit":
			x := int(v)
			next.HostLimit = &x
		case "connections":
			x := int(v)
			next.Connections = &x
		case "minSegmentSize":
			next.MinSegmentSize = &v
		}
	case "bool":
		v := nv.(bool)
		switch key {
		case "allowPrivateNetwork":
			next.AllowPrivateNetwork = &v
		case "blockPrivateNetwork":
			next.BlockPrivateNetwork = &v
		case "allowHTML":
			next.AllowHTML = &v
		case "autoProxy":
			next.AutoProxy = &v
		case "githubMirrorAuto":
			next.GitHubMirrorAuto = &v
		case "verifyResume":
			next.VerifyResume = &v
		case "fsync":
			next.Fsync = &v
		case "autoExtract":
			next.AutoExtract = &v
		case "autoClassify":
			next.AutoClassify = &v
		case "autoSeed":
			next.AutoSeed = &v
		case "btUpload":
			next.BTUpload = &v
		case "ftpsInsecure":
			next.FTPSInsecure = &v
		case "autoMirror":
			next.AutoMirror = &v
		}
	case "string":
		v := nv.(string)
		switch key {
		case "httpMode":
			next.HTTPMode = &v
		case "muxMode":
			next.MuxMode = &v
		case "proxy":
			next.Proxy = &v
		case "resolver":
			next.Resolver = &v
		case "jsRuntime":
			next.JSRuntime = &v
		case "githubMirror":
			next.GithubMirror = &v
		case "category":
			next.Category = &v
		}
	case "windows":
		next.ScheduleWindows = nv.([]ScheduleWindow)
	}
	return e.replaceSettings(next)
}

// UnsetSetting 删除一个全局开关，使其回退到代码/构造配置默认值。
func (e *Engine) UnsetSetting(key string) error {
	if _, ok := SupportedSettings()[key]; !ok {
		return fmt.Errorf("不支持的开关 %q（可用：%s）", key, supportedSettingNames())
	}
	e.settingsMu.Lock()
	next := e.settings
	switch key {
	case "allowPrivateNetwork":
		next.AllowPrivateNetwork = nil
	case "blockPrivateNetwork":
		next.BlockPrivateNetwork = nil
	case "allowHTML":
		next.AllowHTML = nil
	case "maxConcurrent":
		next.MaxConcurrent = nil
	case "globalRate":
		next.GlobalRate = nil
	case "hostLimit":
		next.HostLimit = nil
	case "connections":
		next.Connections = nil
	case "minSegmentSize":
		next.MinSegmentSize = nil
	case "httpMode":
		next.HTTPMode = nil
	case "muxMode":
		next.MuxMode = nil
	case "proxy":
		next.Proxy = nil
	case "autoProxy":
		next.AutoProxy = nil
	case "resolver":
		next.Resolver = nil
	case "jsRuntime":
		next.JSRuntime = nil
	case "githubMirrorAuto":
		next.GitHubMirrorAuto = nil
	case "verifyResume":
		next.VerifyResume = nil
	case "fsync":
		next.Fsync = nil
	case "autoExtract":
		next.AutoExtract = nil
	case "autoClassify":
		next.AutoClassify = nil
	case "autoSeed":
		next.AutoSeed = nil
	case "btUpload":
		next.BTUpload = nil
	case "ftpsInsecure":
		next.FTPSInsecure = nil
	case "autoMirror":
		next.AutoMirror = nil
	case "githubMirror":
		next.GithubMirror = nil
	case "category":
		next.Category = nil
	case "scheduleWindows":
		next.ScheduleWindows = nil
	}
	e.settingsMu.Unlock()
	return e.replaceSettings(next)
}

// ResetSettings 清空所有全局开关。
func (e *Engine) ResetSettings() error {
	return e.replaceSettings(Settings{})
}

func supportedSettingNames() string {
	names := make([]string, 0, len(SupportedSettings()))
	for k := range SupportedSettings() {
		names = append(names, k)
	}
	// 固定顺序，方便提示信息稳定
	sortSettingNames(names)
	return strings.Join(names, ", ")
}

func sortSettingNames(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

// replaceSettings 持久化新设置，成功后替换内存设置并应用到引擎。
func (e *Engine) replaceSettings(next Settings) error {
	if err := e.persistSettings(next); err != nil {
		return err
	}
	e.settingsMu.Lock()
	e.settings = next
	e.settingsMu.Unlock()
	e.applyEngineRuntimeSettings()
	return nil
}

func (e *Engine) persistSettings(s Settings) error {
	if strings.TrimSpace(e.stateDir) == "" {
		return fmt.Errorf("stateDir 为空，无法持久化设置")
	}
	if err := os.MkdirAll(e.stateDir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := settingsPath(e.stateDir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, settingsPath(e.stateDir)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ---- 默认值读取/应用 ----

func (e *Engine) settingSnapshot() Settings {
	if e == nil {
		return Settings{}
	}
	e.settingsMu.RLock()
	defer e.settingsMu.RUnlock()
	return e.settings
}

func (e *Engine) allowHTMLEnabled() bool {
	if e == nil {
		return false
	}
	s := e.settingSnapshot()
	return s.AllowHTML != nil && *s.AllowHTML
}

func (e *Engine) defaultConnections() int {
	s := e.settingSnapshot()
	if s.Connections != nil {
		return *s.Connections
	}
	return 16
}

func (e *Engine) defaultMinSegmentSize() int64 {
	s := e.settingSnapshot()
	if s.MinSegmentSize != nil {
		return *s.MinSegmentSize
	}
	return 512 << 10
}

func (e *Engine) defaultHTTPMode() string {
	s := e.settingSnapshot()
	if s.HTTPMode != nil {
		return *s.HTTPMode
	}
	return "auto"
}

func (e *Engine) defaultMuxMode() string {
	s := e.settingSnapshot()
	if s.MuxMode != nil {
		return *s.MuxMode
	}
	return "auto"
}

func (e *Engine) defaultProxy() string {
	s := e.settingSnapshot()
	if s.Proxy != nil {
		return *s.Proxy
	}
	return ""
}

func (e *Engine) defaultResolver() string {
	s := e.settingSnapshot()
	if s.Resolver != nil {
		return *s.Resolver
	}
	return "auto"
}

func (e *Engine) defaultJSRuntime() string {
	s := e.settingSnapshot()
	if s.JSRuntime != nil {
		return *s.JSRuntime
	}
	return "goja"
}

// applyDefaultOptions 把全局开关/默认值填进新任务 Options（任务显式给出的值优先）。
func (e *Engine) applyDefaultOptions(o Options) Options {
	s := e.settingSnapshot()
	if s.AllowHTML != nil && *s.AllowHTML {
		o.AllowHTML = true
	}
	if o.Connections <= 0 && s.Connections != nil && *s.Connections > 0 {
		o.Connections = *s.Connections
	}
	if o.MinSegmentSize <= 0 && s.MinSegmentSize != nil && *s.MinSegmentSize > 0 {
		o.MinSegmentSize = *s.MinSegmentSize
	}
	if o.HTTPMode == "" && s.HTTPMode != nil && *s.HTTPMode != "" {
		o.HTTPMode = *s.HTTPMode
	}
	if o.MuxMode == "" && s.MuxMode != nil && *s.MuxMode != "" {
		o.MuxMode = *s.MuxMode
	}
	if o.Proxy == "" && s.Proxy != nil && *s.Proxy != "" {
		o.Proxy = *s.Proxy
	}
	if s.AutoProxy != nil && *s.AutoProxy {
		o.AutoProxy = true
	}
	if o.Resolver == "" && s.Resolver != nil && *s.Resolver != "" {
		o.Resolver = *s.Resolver
	}
	if o.JSRuntime == "" && s.JSRuntime != nil && *s.JSRuntime != "" {
		o.JSRuntime = *s.JSRuntime
	}
	if s.GitHubMirrorAuto != nil && *s.GitHubMirrorAuto {
		o.GithubMirrorAuto = true
	}
	if s.VerifyResume != nil && *s.VerifyResume {
		o.VerifyResume = true
	}
	if s.AutoExtract != nil && *s.AutoExtract {
		o.AutoExtract = true
	}
	if s.AutoClassify != nil && *s.AutoClassify {
		o.AutoClassify = true
	}
	if s.AutoSeed != nil && *s.AutoSeed {
		o.AutoSeed = true
	}
	if s.BTUpload != nil && *s.BTUpload {
		o.BTUpload = true
	}
	if s.FTPSInsecure != nil && *s.FTPSInsecure {
		o.FTPSInsecure = true
	}
	if s.AutoMirror != nil && *s.AutoMirror {
		o.AutoMirror = true
	}
	if o.GithubMirror == "" && s.GithubMirror != nil {
		o.GithubMirror = *s.GithubMirror
	}
	if o.Category == "" && s.Category != nil {
		o.Category = *s.Category
	}
	return o
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// allowPrivateNetworkEnabled 返回引擎级 SSRF 放行开关（读取需持锁，供 ssrf.go 使用）。
func (e *Engine) allowPrivateNetworkEnabled() bool {
	if e == nil {
		return false
	}
	e.settingsMu.RLock()
	defer e.settingsMu.RUnlock()
	return e.allowPrivateNetwork
}

// blockPrivateNetworkEnabled 返回是否启用 SSRF 防护（默认 false：默认允许内网/回环）。
func (e *Engine) blockPrivateNetworkEnabled() bool {
	if e == nil {
		return false
	}
	e.settingsMu.RLock()
	defer e.settingsMu.RUnlock()
	return e.blockPrivateNetwork
}

// fsyncEnabled 返回完成时是否对最终文件执行 fsync（默认 true）。
func (e *Engine) fsyncEnabled() bool {
	s := e.settingSnapshot()
	if s.Fsync != nil {
		return *s.Fsync
	}
	return true
}
