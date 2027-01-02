package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Config 是引擎级配置（M1）。
type Config struct {
	MaxConcurrent  int      // 同时下载的任务数；<=0 表示不限制
	GlobalRate     int64    // 全局限速（字节/秒），0 不限
	HostLimit      int      // 每个 host 的最大连接数，<=0 用默认 32
	MirrorPrefixes []string // AutoMirror 的镜像前缀（如 https://gh-proxy.com/）
	OverseasHosts  []string // AutoProxy 模式下走代理的域名后缀（空 = DefaultOverseasHosts）
	ED2KServers    []string // 默认 ED2K 服务器列表
	DefaultDir     string   // 任务未指定 Dir 时的默认下载目录（空 = "."）
	// AllowPrivateNetwork 允许访问内网/回环地址（默认 false）。
	// 注意：SSRF 防护默认关闭（见 BlockPrivateNetwork）；本字段仅在启用防护时用于显式放行。
	AllowPrivateNetwork bool
	// BlockPrivateNetwork 启用 SSRF 防护：阻止访问内网/回环/链路本地/云元数据（默认 false：默认允许）。
	BlockPrivateNetwork bool
	// AllowedDirRoots 是下载目录白名单（空 = 不限制）。所有任务目录在创建与写入前都要按真实路径
	// （解析符号链接）确认位于这些根目录之内，防止目录内的符号链接把写入引到白名单之外。
	AllowedDirRoots []string
}

// Engine 是内核的入口：管理任务、事件与状态目录。
type Engine struct {
	mu                  sync.Mutex
	tasks               map[string]*taskState
	stateDir            string
	emit                func(Event)
	globalLim           *Limiter
	maxConcurrent       int
	hostLimit           int
	mirrorPrefixes      []string
	overseasHosts       []string
	ed2kServers         []string
	defaultDir          string
	btGlobal            *rate.Limiter
	maxTasks            int // 任务总数上限（防解析展开/批量 add 打爆内存），默认 20000
	allowPrivateNetwork bool
	blockPrivateNetwork bool

	// settingsMu 保护运行期可切换设置（settings / allowPrivateNetwork / hostLimit）
	settingsMu              sync.RWMutex
	settings                Settings
	baseAllowPrivateNetwork bool
	baseBlockPrivateNetwork bool
	baseMaxConcurrent       int
	baseGlobalRate          int64
	baseHostLimit           int

	hostSemMu sync.Mutex
	hostSems  map[string]chan struct{}

	clientMu sync.Mutex
	clients  map[string]*http.Client
	cookieMu sync.Mutex // SaveCookies 原子写串行化（同一引擎内并发任务不互相覆盖）

	// allowedDirRoots 是下载目录白名单（真实路径比较，见 checkAllowedDir）。
	allowedDirRoots []string
	// h2Prefs 缓存每个 host 的 H1/H2 测速结论（TTL 见 http2ProbeTTL），避免同一 host 重复测速。
	h2PrefMu sync.Mutex
	h2Prefs  map[string]h2Pref

	nameMu   sync.Mutex
	reserved map[string]string // targetPath → taskID（防止并发任务选到同一文件名）

	startTimerMu sync.Mutex
	startTimer   *time.Timer // 定时任务（Options.StartAtMs）的下一次调度

	schedMu      sync.Mutex
	schedRunMu   sync.Mutex // 串行化分时计划的应用（节拍/设置变更）
	schedStop    chan struct{}
	schedPaused  map[string]bool // 由暂停窗口暂停的任务（窗口结束后只恢复这些）
	schedPauseOn bool            // 当前是否处于暂停窗口（applyScheduleAt 维护）
}

type taskState struct {
	mu          sync.Mutex
	task        Task
	cancel      context.CancelFunc
	doneCh      chan struct{}
	limiter     *Limiter
	done        int64 // 访问需持有 mu
	paused      bool
	canceled    bool
	started     bool          // 是否已启动 goroutine（队列调度用）
	expandUntil time.Time     // 429 后暂停慢启动扩张的时间
	expand      chan struct{} // 慢启动：收到首批数据即触发扩张
	client      *http.Client
}

// New 创建引擎（无队列/限速配置），并加载历史任务。
func New(stateDir string, emit func(Event)) *Engine {
	return NewWithConfig(stateDir, Config{}, emit)
}

// NewWithConfig 创建带配置的引擎并加载历史任务（未完成任务恢复为 paused）。
func NewWithConfig(stateDir string, cfg Config, emit func(Event)) *Engine {
	if emit == nil {
		emit = func(Event) {}
	}
	e := &Engine{tasks: map[string]*taskState{}, stateDir: stateDir, emit: emit,
		maxConcurrent: cfg.MaxConcurrent, hostLimit: cfg.HostLimit, mirrorPrefixes: cfg.MirrorPrefixes,
		overseasHosts: cfg.OverseasHosts, ed2kServers: cfg.ED2KServers, defaultDir: cfg.DefaultDir,
		allowPrivateNetwork:     cfg.AllowPrivateNetwork,
		baseAllowPrivateNetwork: cfg.AllowPrivateNetwork,
		blockPrivateNetwork:     cfg.BlockPrivateNetwork,
		baseBlockPrivateNetwork: cfg.BlockPrivateNetwork,
		baseMaxConcurrent:       cfg.MaxConcurrent, baseGlobalRate: cfg.GlobalRate, baseHostLimit: cfg.HostLimit,
		allowedDirRoots: append([]string(nil), cfg.AllowedDirRoots...)}
	if e.hostLimit <= 0 {
		e.hostLimit = 32
	}
	if e.maxTasks <= 0 {
		e.maxTasks = 20000
	}
	e.hostSems = map[string]chan struct{}{}
	e.reserved = map[string]string{}
	e.globalLim = NewLimiter(cfg.GlobalRate)
	if cfg.GlobalRate > 0 {
		burst := cfg.GlobalRate / 4
		if burst < 64<<10 {
			burst = 64 << 10
		}
		e.btGlobal = rate.NewLimiter(rate.Limit(cfg.GlobalRate), int(burst))
	}
	_ = os.MkdirAll(e.stateDir, 0o755)
	e.loadSettingsFile()
	e.applyEngineRuntimeSettings()
	e.loadStates()
	return e
}

// HostLimit 返回每主机连接上限。
func (e *Engine) HostLimit() int {
	e.settingsMu.RLock()
	defer e.settingsMu.RUnlock()
	return e.hostLimit
}

// DefaultDir 返回任务未指定 Dir 时使用的默认下载目录。
func (e *Engine) DefaultDir() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.defaultDir
}

// SetDefaultDir 修改任务未指定 Dir 时使用的默认下载目录（空 = 沿用 "."）。
func (e *Engine) SetDefaultDir(dir string) {
	e.mu.Lock()
	e.defaultDir = dir
	e.mu.Unlock()
}

// SetHostLimit 修改每主机连接上限（1~1024）；已存在的 per-host 信号量会被重置，
// 新请求按新上限限流，已在途请求仍使用旧槽位正常释放。
func (e *Engine) SetHostLimit(n int) error {
	if n < 1 || n > 1024 {
		return fmt.Errorf("hostLimit 必须在 1~1024")
	}
	e.setHostLimitValue(n)
	return nil
}

func (e *Engine) setHostLimitValue(n int) {
	if n <= 0 {
		n = 32
	}
	e.settingsMu.Lock()
	if e.hostLimit == n {
		e.settingsMu.Unlock()
		return
	}
	e.hostLimit = n
	e.settingsMu.Unlock()
	e.hostSemMu.Lock()
	e.hostSems = map[string]chan struct{}{}
	e.hostSemMu.Unlock()
}

// GlobalLimiter 返回全局限速器。
func (e *Engine) GlobalLimiter() *Limiter { return e.globalLim }

func (e *Engine) taskFile(id string) string {
	return filepath.Join(e.stateDir, id+".json")
}

func (e *Engine) loadStates() {
	entries, err := os.ReadDir(e.stateDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() || filepath.Ext(ent.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(e.stateDir, ent.Name()))
		if err != nil {
			continue
		}
		var t Task
		if json.Unmarshal(raw, &t) != nil || t.ID == "" {
			continue
		}
		if t.Status == StatusDownloading || t.Status == StatusQueued || t.Status == StatusPaused {
			t.Status = StatusPaused
		}
		// 后台自动做种（AutoSeed）的 goroutine 随进程结束而消失：重启后把 seeding 复位，
		// 否则插件会一直显示「后台自动做种中」而实际上已经没有做种。
		if t.Seeding {
			t.Seeding = false
			t.SeedingDone = nil
			note := "内核重启，后台自动做种已停止"
			if t.PostStatus == "" {
				t.PostStatus = note
			} else {
				t.PostStatus += "；" + note
			}
		}
		done := int64(0)
		for _, s := range t.Segments {
			done += s.Done
		}
		if done == 0 && t.Downloaded > 0 {
			done = t.Downloaded
		}
		if done == 0 && t.Status == StatusCompleted {
			done = t.Total
		}
		e.tasks[t.ID] = &taskState{task: t, doneCh: make(chan struct{}), limiter: NewLimiter(t.Options.SpeedLimit), done: done}
	}
}

func (e *Engine) saveState(ts *taskState) {
	ts.mu.Lock()
	ts.task.Downloaded = ts.done
	t := ts.task
	ts.mu.Unlock()
	raw, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return
	}
	// 与 RemoveResult 的「删除任务 + 删状态文件」用同一把 e.mu 串行化：
	// 任务已被移除就不要再写回状态文件（否则内核重启后任务会复活）。
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.tasks[t.ID]; !ok {
		return
	}
	tmp := e.taskFile(t.ID) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, e.taskFile(t.ID))
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "dl_" + hex.EncodeToString(b)
}

func (e *Engine) get(id string) *taskState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tasks[id]
}

// List 返回任务快照。
func (e *Engine) List() []Task {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Task, 0, len(e.tasks))
	for _, ts := range e.tasks {
		ts.mu.Lock()
		out = append(out, ts.task)
		ts.mu.Unlock()
	}
	return out
}

func (e *Engine) emitEvent(ev Event) {
	e.emit(ev)
}

// Add 创建任务并立即开始下载。
func (e *Engine) Add(url string, opts Options) (*Task, error) {
	if url == "" {
		return nil, fmt.Errorf("empty url")
	}
	if opts.Dir == "" {
		opts.Dir = e.DefaultDir()
	}
	opts = e.applyDefaultOptions(opts)
	opts = normalizeOptions(opts)
	if err := validateTLSOptions(opts); err != nil {
		return nil, err
	}
	if opts.Netrc || opts.NetrcFile != "" {
		np := opts.NetrcFile
		if np == "" {
			np = defaultNetrcPath()
		}
		if np == "" {
			return nil, fmt.Errorf("netrc 已启用但找不到 netrc 文件（~/.netrc 或 $NETRC）")
		}
		if _, serr := os.Stat(np); serr != nil {
			return nil, fmt.Errorf("读取 netrc 文件失败: %w", serr)
		}
	}
	if err := e.CheckAllowedDir(opts.Dir); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.RelDir) != "" {
		sub, serr := SafeSubDir(opts.Dir, opts.RelDir)
		if serr != nil {
			return nil, fmt.Errorf("relDir 不合法: %w", serr)
		}
		if cerr := e.CheckAllowedDir(sub); cerr != nil {
			return nil, cerr
		}
	}
	// 记录任务主 URL 的 host：后续子请求（镜像/分片/重定向）跨 host 时据此剥离敏感请求头。
	// 必须写进任务 Options，下载各协议路径都会重新读取它（只在 download() 局部设置会漏给镜像）。
	if u, err := neturl.Parse(url); err == nil && u.Host != "" {
		opts.originHost = u.Host
		opts.originScheme = strings.ToLower(u.Scheme)
	}
	// 文件名只能是纯文件名：拒绝路径分隔符与 ..（防止写到 dir 之外）。
	if opts.Name != "" && sanitizeName(opts.Name) != opts.Name {
		return nil, fmt.Errorf("invalid file name %q: must be a plain file name (no path separators or ..)", opts.Name)
	}
	ts := &taskState{
		task: Task{
			ID: newID(), URL: url, Dir: opts.Dir, Name: opts.Name,
			Status: StatusQueued, Options: opts, CreatedAt: time.Now(),
		},
		doneCh:  make(chan struct{}),
		limiter: NewLimiter(opts.SpeedLimit),
	}
	e.mu.Lock()
	if e.maxTasks > 0 && len(e.tasks) >= e.maxTasks {
		e.mu.Unlock()
		return nil, fmt.Errorf("任务数已达上限（%d），请先清理已结束任务", e.maxTasks)
	}
	e.tasks[ts.task.ID] = ts
	e.mu.Unlock()
	if opts.StartAtMs > 0 && time.Now().UnixMilli() < opts.StartAtMs {
		// 定时任务：到点前保持 queued，由 schedule 里的定时器触发。
		e.schedule()
	} else if e.maxConcurrent > 0 || e.schedulePauseActive() {
		e.schedule()
	} else {
		e.startTask(ts)
	}
	t := ts.task
	return &t, nil
}

// schedule 按优先级从 queued 任务中启动，直到 MaxConcurrent；定时任务（StartAtMs 未到）
// 保持 queued 并登记下一次调度定时器。
func (e *Engine) schedule() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.schedulePauseActive() {
		// 暂停窗口内不启动排队任务；窗口结束后由 applyScheduleAt 重新调度。
		return
	}
	now := time.Now()
	running := 0
	var waiting []*taskState
	var earliest time.Time
	for _, ts := range e.tasks {
		ts.mu.Lock()
		if ts.started {
			running++
		} else if ts.task.Status == StatusQueued {
			if at := ts.task.Options.StartAtMs; at > 0 && time.UnixMilli(at).After(now) {
				t := time.UnixMilli(at)
				if earliest.IsZero() || t.Before(earliest) {
					earliest = t
				}
			} else {
				waiting = append(waiting, ts)
			}
		}
		ts.mu.Unlock()
	}
	if !earliest.IsZero() {
		e.armStartTimer(earliest)
	}
	if len(waiting) > 0 {
		sortTasks(waiting)
	}
	for _, ts := range waiting {
		if e.maxConcurrent > 0 && running >= e.maxConcurrent {
			break
		}
		ts.mu.Lock()
		if ts.started || ts.task.Status != StatusQueued {
			ts.mu.Unlock()
			continue
		}
		ts.started = true
		ts.mu.Unlock()
		running++
		e.startTask(ts)
	}
}

// armStartTimer 登记（或重置）下一次定时调度；到点后再调用 schedule 重新扫描。
func (e *Engine) armStartTimer(at time.Time) {
	delay := time.Until(at) + 20*time.Millisecond
	if delay < 20*time.Millisecond {
		delay = 20 * time.Millisecond
	}
	e.startTimerMu.Lock()
	if e.startTimer != nil {
		e.startTimer.Stop()
	}
	e.startTimer = time.AfterFunc(delay, func() { e.schedule() })
	e.startTimerMu.Unlock()
}

func sortTasks(list []*taskState) {
	sort.Slice(list, func(i, j int) bool {
		pi := list[i].task.Options.Priority
		pj := list[j].task.Options.Priority
		if pi != pj {
			return pi > pj
		}
		return list[i].task.CreatedAt.Before(list[j].task.CreatedAt)
	})
}

// startTask 启动一次运行；每次运行有独立的 doneCh。
func (e *Engine) startTask(ts *taskState) {
	ts.mu.Lock()
	ts.started = true
	doneCh := make(chan struct{})
	ts.doneCh = doneCh
	var ctx context.Context
	var cancel context.CancelFunc
	if ms := ts.task.Options.TimeoutMs; ms > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(ms)*time.Millisecond)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	ts.cancel = cancel
	ts.task.Status = StatusDownloading
	if ts.task.StartedAt == nil {
		now := time.Now()
		ts.task.StartedAt = &now
	}
	ts.mu.Unlock()
	go e.run(ts, ctx, cancel, doneCh)
}

func normalizeOptions(o Options) Options {
	if o.Connections <= 0 {
		o.Connections = 16
	}
	if o.Connections > 64 {
		o.Connections = 64
	}
	if o.MinSegmentSize <= 0 {
		o.MinSegmentSize = 512 << 10 // 512 KiB：中等文件也能用满默认 16 连接
	}
	if o.Retries < 0 {
		o.Retries = 0
	}
	if o.Dir == "" {
		o.Dir = "."
	}
	return o
}

func (e *Engine) run(ts *taskState, ctx context.Context, cancel context.CancelFunc, doneCh chan struct{}) {
	e.saveState(ts)

	err := e.download(ctx, ts)
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("timeout after %dms", ts.task.Options.TimeoutMs)
	}

	ts.mu.Lock()
	cancel()
	switch {
	case err == nil:
		ts.task.Status = StatusCompleted
		ts.task.Error = ""
	case ts.paused:
		ts.task.Status = StatusPaused
	case ts.canceled:
		ts.task.Status = StatusCanceled
	default:
		ts.task.Status = StatusFailed
		ts.task.Error = err.Error()
	}
	finished := time.Now()
	if ts.task.Status == StatusCompleted {
		ts.task.CompletedAt = &finished
	}
	id, status, errText := ts.task.ID, ts.task.Status, ts.task.Error
	cleanup := status == StatusFailed && ts.task.Options.CleanupOnFailure
	cleanupPath := filepath.Join(ts.task.Dir, ts.task.Name+".part")
	if cleanup {
		// 在 close(doneCh) 之前清理，避免 Wait 返回后还看得到 .part 的竞态
		_ = os.Remove(cleanupPath)
		ts.task.Segments = nil
		ts.task.Downloaded = 0
		ts.done = 0
	}
	// 下载成功后先跑后处理（自动解压/脚本/Webhook），再关闭 doneCh 并广播终态：
	// 这样 e.Wait 返回或插件收到 state=completed 时，解压/后处理结果已经落盘可见，没有「已完成但文件还在解压」竞态。
	if err == nil && ts.task.Status == StatusCompleted {
		taskSnap := ts.task
		if taskSnap.Options.AutoExtract || taskSnap.Options.PostScript != "" || len(taskSnap.Options.Webhooks) > 0 {
			// 后处理期间对外不算终态（见 Task.PostProcessing / Wait / 插件 waitTask）
			ts.task.PostProcessing = true
			ts.mu.Unlock()
			ctxPost, cancelPost := context.WithTimeout(context.Background(), 30*time.Minute)
			extraDir, postSummary, postErr := e.runPostProcess(ctxPost, &taskSnap)
			cancelPost()
			ts.mu.Lock()
			ts.task.PostProcessing = false
			ts.task.ExtractedDir = extraDir
			ts.task.ExtractedOwned = taskSnap.ExtractedOwned
			ts.task.PostStatus = postSummary
			if postErr != nil {
				// 下载本身已完成：后处理（解压/脚本/webhook）失败只记录在 postStatus，
				// 不能把任务标成 failed —— 否则 wait/status 报失败，retry 还会把已下好的文件重下一次（改名成 "name (1)"）。
				note := "后处理失败: " + postErr.Error()
				if ts.task.PostStatus == "" {
					ts.task.PostStatus = note
				} else if !strings.Contains(ts.task.PostStatus, note) {
					ts.task.PostStatus += "；" + note
				}
			}
			status = ts.task.Status
			errText = ts.task.Error
		}
	}
	ts.started = false
	hookSnap := ts.task
	ts.mu.Unlock()

	// 顺序很重要：先落盘状态、再广播终态事件、最后才 close(doneCh)。
	// 之前是 close(doneCh) 在前，Wait 返回后调用方可能立刻退出（CLI `--json` 就因此丢了终态事件），
	// 消费者也会在收到 done 之后才看到 state。
	e.saveState(ts)
	// 任务已被 remove 移除：不再广播终态事件（插件按事件会在列表里重新长出一条已移除的任务）
	if e.get(id) != nil {
		e.emitEvent(Event{Type: "state", ID: id, Status: status, Error: errText})
	}
	// 扩展钩子（生态注册通道）：异步触发，不阻塞任务完成
	if event := hookEventForStatus(status); event != "" {
		e.runExtensionHooks(event, hookSnap)
	}
	close(doneCh)
	go e.schedule()
}

// Pause 暂停任务（保留已下载数据）。已结束的任务返回错误；已暂停则幂等。
// 用户手动暂停会取消该任务的“分时窗口暂停”标记，窗口结束后不会被自动恢复。
func (e *Engine) Pause(id string) error {
	e.clearSchedPaused(id)
	return e.pauseTask(id)
}

func (e *Engine) pauseTask(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	switch ts.task.Status {
	case StatusCompleted, StatusFailed, StatusCanceled:
		st := ts.task.Status
		ts.mu.Unlock()
		return fmt.Errorf("task %s status is %s, cannot pause", id, st)
	case StatusPaused:
		ts.mu.Unlock()
		return nil
	case StatusQueued:
		// 排队中还没起 goroutine：直接记为暂停
		ts.paused = true
		ts.task.Status = StatusPaused
		ts.mu.Unlock()
		e.saveState(ts)
		e.emitEvent(Event{Type: "state", ID: id, Status: StatusPaused})
		return nil
	}
	ts.paused = true
	cancel := ts.cancel
	ts.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// Cancel 取消任务：保留 .part；已结束的任务返回错误；已暂停/排队中的直接置为已取消。
func (e *Engine) Cancel(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	switch ts.task.Status {
	case StatusCompleted, StatusFailed:
		st := ts.task.Status
		ts.mu.Unlock()
		return fmt.Errorf("task %s status is %s, cannot cancel", id, st)
	case StatusCanceled:
		ts.mu.Unlock()
		return nil
	case StatusPaused, StatusQueued:
		ts.canceled = true
		ts.paused = false
		ts.task.Status = StatusCanceled
		ts.mu.Unlock()
		e.saveState(ts)
		e.emitEvent(Event{Type: "state", ID: id, Status: StatusCanceled})
		go e.schedule()
		return nil
	}
	ts.canceled = true
	cancel := ts.cancel
	ts.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// Resume 从暂停处继续。用户手动恢复会清除“分时窗口暂停”标记。
func (e *Engine) Resume(id string) error {
	e.clearSchedPaused(id)
	return e.resumeTask(id)
}

func (e *Engine) resumeTask(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	if ts.task.Status != StatusPaused && ts.task.Status != StatusFailed && ts.task.Status != StatusQueued {
		ts.mu.Unlock()
		return fmt.Errorf("task %s status is %s", id, ts.task.Status)
	}
	ts.paused = false
	ts.canceled = false
	ts.task.Status = StatusQueued
	startAt := ts.task.Options.StartAtMs
	ts.mu.Unlock()
	if startAt > 0 && time.Now().UnixMilli() < startAt {
		e.schedule()
	} else if e.maxConcurrent > 0 || e.schedulePauseActive() {
		e.schedule()
	} else {
		e.startTask(ts)
	}
	return nil
}

// Wait 阻塞直到任务进入终态（或暂停）。队列里的任务会等待其开始；
// 因为每次运行都会换一个 doneCh，这里循环读取并轮询兜底。
func (e *Engine) Wait(ctx context.Context, id string) (*Task, error) {
	ts := e.get(id)
	if ts == nil {
		return nil, fmt.Errorf("task %s not found", id)
	}
	for {
		ts.mu.Lock()
		st := ts.task.Status
		posting := ts.task.PostProcessing
		doneCh := ts.doneCh
		t := ts.task
		ts.mu.Unlock()
		switch st {
		case StatusCompleted, StatusFailed, StatusCanceled, StatusPaused:
			// 后处理（解压/脚本/webhook）仍在进行时不算终态，继续等待
			if !(st == StatusCompleted && posting) {
				return &t, nil
			}
		}
		select {
		case <-doneCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// ResumeAll 恢复所有暂停的任务（serve --resume 用）。
func (e *Engine) ResumeAll() {
	e.mu.Lock()
	ids := make([]string, 0)
	for id, ts := range e.tasks {
		ts.mu.Lock()
		if ts.task.Status == StatusPaused || ts.task.Status == StatusQueued {
			ids = append(ids, id)
		}
		ts.mu.Unlock()
	}
	e.mu.Unlock()
	for _, id := range ids {
		_ = e.Resume(id)
	}
}

// acquireHostSlot 取得某个 host 的连接槽位（每主机连接上限）；返回的 release 必须在请求结束时调用。
func (e *Engine) acquireHostSlot(host string) func() {
	e.settingsMu.RLock()
	limit := e.hostLimit
	e.settingsMu.RUnlock()
	e.hostSemMu.Lock()
	ch, ok := e.hostSems[host]
	if !ok {
		ch = make(chan struct{}, limit)
		e.hostSems[host] = ch
	}
	e.hostSemMu.Unlock()
	ch <- struct{}{}
	return func() { <-ch }
}

// TaskView 是给列表接口用的：Task + 运行期进度。
type TaskView struct {
	Task
	Done int64 `json:"done"`
}

// ListViews 返回带运行期进度（done）的任务列表。
func (e *Engine) ListViews() []TaskView {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]TaskView, 0, len(e.tasks))
	for _, ts := range e.tasks {
		ts.mu.Lock()
		done := ts.done
		if done == 0 && ts.task.Status == StatusCompleted {
			done = ts.task.Total
		}
		out = append(out, TaskView{Task: ts.task, Done: done})
		ts.mu.Unlock()
	}
	return out
}

// Retry 把 failed/canceled/paused 的任务重新排队（清空错误）。
func (e *Engine) Retry(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	switch ts.task.Status {
	case StatusFailed, StatusCanceled, StatusPaused, StatusQueued:
	default:
		st := ts.task.Status
		ts.mu.Unlock()
		return fmt.Errorf("task %s status is %s", id, st)
	}
	ts.task.Status = StatusQueued
	ts.task.Error = ""
	ts.paused = false
	ts.canceled = false
	ts.mu.Unlock()
	e.clearSchedPaused(id)
	if e.maxConcurrent > 0 || e.schedulePauseActive() {
		e.schedule()
	} else {
		e.startTask(ts)
	}
	return nil
}

// reserveName 为任务保留一个不与已有文件/其它任务冲突的目标文件名。
func (e *Engine) reserveName(ts *taskState) string {
	base := sanitizeName(ts.task.Name)
	if base == "" {
		base = "download.bin"
	}
	e.nameMu.Lock()
	defer e.nameMu.Unlock()
	for i := 0; i < 2000; i++ {
		// 追加 " (n)" 后可能超过单文件名上限：先给后缀留空间再截断主干（保留扩展名）
		candidate := uniqueNameWithSuffix(base, i)
		if candidate == "" {
			continue
		}
		target := filepath.Join(ts.task.Dir, candidate)
		if owner, taken := e.reserved[target]; taken && owner != ts.task.ID {
			continue
		}
		if _, err := os.Stat(target); err == nil {
			continue
		}
		e.reserved[target] = ts.task.ID
		return candidate
	}
	return base
}

// releaseReserved 释放某个目标路径上的预留名（仅当占用者是 id 时才释放）。
func (e *Engine) releaseReserved(dir, name, id string) {
	if name == "" {
		return
	}
	target := filepath.Join(dir, name)
	e.nameMu.Lock()
	if owner, ok := e.reserved[target]; ok && owner == id {
		delete(e.reserved, target)
	}
	e.nameMu.Unlock()
}

// SetGlobalRate 同时更新 HTTP 系全局限速器与 BT 的全局 limiter。
// 该值成为基础全局限速（分时计划窗口外恢复到此值）。
func (e *Engine) SetGlobalRate(limit int64) {
	e.settingsMu.Lock()
	e.baseGlobalRate = limit
	e.settingsMu.Unlock()
	e.setGlobalRateRaw(limit)
}

// setGlobalRateRaw 只更新运行时限速器，不改变基础全局限速（分时计划/设置应用使用）。
func (e *Engine) setGlobalRateRaw(limit int64) {
	e.globalLim.SetRate(limit)
	e.mu.Lock()
	defer e.mu.Unlock()
	if limit <= 0 {
		e.btGlobal = nil
		return
	}
	burst := limit / 4
	if burst < 64<<10 {
		burst = 64 << 10
	}
	if e.btGlobal == nil {
		e.btGlobal = rate.NewLimiter(rate.Limit(limit), int(burst))
	} else {
		e.btGlobal.SetLimit(rate.Limit(limit))
		e.btGlobal.SetBurst(int(burst))
	}
}

// GlobalRate 返回当前全局限速（字节/秒，0 = 不限）。
func (e *Engine) GlobalRate() int64 { return e.globalLim.Rate() }

// MaxConcurrent 返回同时下载任务数上限（0 = 不限）。
func (e *Engine) MaxConcurrent() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.maxConcurrent
}

// SetMaxConcurrent 更新同时下载任务数（0 = 不限），并重新调度队列。
func (e *Engine) SetMaxConcurrent(n int) {
	if n < 0 {
		n = 0
	}
	e.mu.Lock()
	e.maxConcurrent = n
	e.mu.Unlock()
	if n > 0 || e.schedulePauseActive() {
		e.schedule()
	} else {
		// 不限并发：把排队中的任务全部启动
		for _, v := range e.ListViews() {
			if v.Status == StatusQueued {
				if ts := e.get(v.ID); ts != nil {
					e.startTask(ts)
				}
			}
		}
	}
}

// SetTaskRate 修改单任务限速（字节/秒；0 = 不限）。
func (e *Engine) SetTaskRate(id string, rate int64) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	ts.task.Options.SpeedLimit = rate
	lim := ts.limiter
	ts.mu.Unlock()
	if lim != nil {
		lim.SetRate(rate)
	}
	e.saveState(ts)
	return nil
}

// RemoveResult 从列表删除一个任务（含状态文件与保留名）；进行中的任务先取消。
func (e *Engine) RemoveResult(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	st := ts.task.Status
	ts.mu.Unlock()
	if st == StatusDownloading || st == StatusQueued || st == StatusPaused {
		if err := e.Cancel(id); err != nil {
			return err
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			ts.mu.Lock()
			st = ts.task.Status
			ts.mu.Unlock()
			if st == StatusCanceled || st == StatusFailed || st == StatusCompleted {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	e.mu.Lock()
	delete(e.tasks, id)
	// 在锁内删状态文件：与 saveState 的「检查存在 + 写入」互斥，避免并发写回导致任务复活
	_ = os.Remove(e.taskFile(id))
	e.mu.Unlock()
	// 清理 BT 运行时统计；若还在后台做种，一并停止做种并关闭 torrent client
	e.CleanupBTTask(id)
	e.nameMu.Lock()
	for target, owner := range e.reserved {
		if owner == id {
			delete(e.reserved, target)
		}
	}
	e.nameMu.Unlock()
	return nil
}

// PurgeResults 删除所有已结束（completed/failed/canceled）的任务，返回删除数量。
func (e *Engine) PurgeResults() int {
	n := 0
	for _, v := range e.ListViews() {
		if v.Status == StatusCompleted || v.Status == StatusFailed || v.Status == StatusCanceled {
			if e.RemoveResult(v.ID) == nil {
				n++
			}
		}
	}
	return n
}

// localPath 把 file:// 或本地绝对路径转成文件路径（用于本地 .torrent / .meta4，避免把二进制塞进 JSON）。
func localPath(raw string) (string, bool) {
	if strings.HasPrefix(raw, "file://") {
		return strings.TrimPrefix(raw, "file://"), true
	}
	if !strings.Contains(raw, "://") && filepath.IsAbs(raw) {
		return raw, true
	}
	return "", false
}
