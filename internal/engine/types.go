package engine

import "time"

// Status 是任务生命周期状态。
type Status string

const (
	StatusQueued      Status = "queued"
	StatusDownloading Status = "downloading"
	StatusPaused      Status = "paused"
	StatusCompleted   Status = "completed"
	StatusFailed      Status = "failed"
	StatusCanceled    Status = "canceled"
)

// Options 是创建任务时的参数（后续可通过 Patch 修改部分字段）。
type Options struct {
	Connections              int               `json:"connections"`
	MinSegmentSize           int64             `json:"minSegmentSize"`
	SpeedLimit               int64             `json:"speedLimit"` // 字节/秒，0 不限
	SHA256                   string            `json:"sha256,omitempty"`
	Retries                  int               `json:"retries"`
	Dir                      string            `json:"dir"`
	Name                     string            `json:"name,omitempty"`
	Headers                  map[string]string `json:"headers,omitempty"`
	Proxy                    string            `json:"proxy,omitempty"`
	UserAgent                string            `json:"userAgent,omitempty"`
	Priority                 int               `json:"priority,omitempty"`
	VerifyResume             bool              `json:"verifyResume,omitempty"`
	Mirrors                  []string          `json:"mirrors,omitempty"`
	Checksum                 string            `json:"checksum,omitempty"`  // 裸 hex / algo:hex / SRI（md5.sha1/sha256/sha512）
	TimeoutMs                int64             `json:"timeoutMs,omitempty"` // 单任务超时
	CleanupOnFailure         bool              `json:"cleanupOnFailure,omitempty"`
	AutoMirror               bool              `json:"autoMirror,omitempty"`
	BTPeers                  []string          `json:"btPeers,omitempty"`                  // 手动 peer "host:port"
	BTListenPort             int               `json:"btListenPort,omitempty"`             // 0 = 随机
	AutoProxy                bool              `json:"autoProxy,omitempty"`                // 境外走代理、境内直连
	BTFiles                  []int             `json:"btFiles,omitempty"`                  // 只下载这些文件（默认全部）
	BTSeed                   bool              `json:"btSeed,omitempty"`                   // 下载完成后做种
	BTSeedTimeMs             int64             `json:"btSeedTimeMs,omitempty"`             // 做种时长（0=不限，靠 ratio）
	BTSeedRatio              float64           `json:"btSeedRatio,omitempty"`              // 分享率达到即停（0=默认 1.0）
	BTUpload                 bool              `json:"btUpload,omitempty"`                 // BT 下载期间允许上传（互惠；默认 false 纯下载）
	ED2KServers              []string          `json:"ed2kServers,omitempty"`              // ED2K server 列表（空 = 默认）
	ED2KDHTNodes             []string          `json:"ed2kDhtNodes,omitempty"`             // ED2K DHT bootstrap 节点
	HTTP2                    bool              `json:"http2,omitempty"`                    // 允许 HTTP/2（默认 HTTP/1.1：并发 Range 更快）
	ED2KServerMetURL         string            `json:"ed2kServerMetURL,omitempty"`         // 默认 upd.emule-security.org/server.met
	ED2KNodesDatURL          string            `json:"ed2kNodesDatURL,omitempty"`          // 默认 upd.emule-security.org/nodes.dat
	MaxBandwidth             int64             `json:"maxBandwidth,omitempty"`             // HLS 选码率/DASH 选表示时的带宽上限（bps，0=最高）
	HTTPMode                 string            `json:"httpMode,omitempty"`                 // HTTP 协议：空/auto=按测速自动选 H1/H2，h2=强制 HTTP/2，h1=强制 HTTP/1.1，h3=优先 HTTP/3（QUIC，失败回退 h1/h2）
	H3Connections            int               `json:"h3Connections,omitempty"`            // HTTP/3 每 host 并行 QUIC 连接数：0=自动 min(4, connections)，1=单连接（关闭多连接），2..16=显式
	H3CongestionControl      string            `json:"h3CongestionControl,omitempty"`      // HTTP/3 拥塞控制（默认关闭=NewReno；可选 newreno / prague〔实验性，需 ECN〕；quic-go 无 BBR）
	H3MaxStreamWindow        int64             `json:"h3MaxStreamWindow,omitempty"`        // HTTP/3 最大 stream 接收窗口（字节；0=quic-go 默认 6MiB）
	H3MaxConnWindow          int64             `json:"h3MaxConnWindow,omitempty"`          // HTTP/3 最大连接接收窗口（字节；0=quic-go 默认 15MiB）
	StripeMirrors            bool              `json:"stripeMirrors,omitempty"`            // 多源镜像条带化：同一文件的 Range 分片轮流分给多个镜像源并行下载（默认 false=主源优先、失败才换镜像）
	Subtitles                string            `json:"subtitles,omitempty"`                // HLS/DASH 字幕：空=不下载；"all"=全部字幕轨；或逗号分隔语言码（如 "zh,en"）；保存为 <name>.<lang>.vtt
	AudioLang                string            `json:"audioLang,omitempty"`                // DASH 音轨语言（空=最高码率；如 zh/en；匹配 lang 或缺失 lang 的音频轨）
	TLSCAFile                string            `json:"tlsCAFile,omitempty"`                // 自定义 CA 证书 PEM（替代系统根证书；空=系统根证书）
	TLSClientCert            string            `json:"tlsClientCert,omitempty"`            // 客户端证书 PEM（mTLS；需与 TLSClientKey 同时提供）
	TLSClientKey             string            `json:"tlsClientKey,omitempty"`             // 客户端私钥 PEM
	TLSInsecureSkipVerify    bool              `json:"tlsInsecureSkipVerify,omitempty"`    // 显式跳过 TLS 证书校验（危险，仅测试/受控环境；默认 false）
	Netrc                    bool              `json:"netrc,omitempty"`                    // 使用 ~/.netrc（或 $NETRC）里的 host 凭据做 Basic Auth（请求未自带 Authorization 时）
	NetrcFile                string            `json:"netrcFile,omitempty"`                // 自定义 netrc 文件路径（空=~/.netrc / $NETRC）
	DigestAuth               bool              `json:"digestAuth,omitempty"`               // 收到 401 + WWW-Authenticate: Digest 时自动计算 Digest Authorization 重试（凭据来自 URL userinfo 或 netrc；不支持 NTLM）
	NTLMAuth                 bool              `json:"ntlmAuth,omitempty"`                 // 服务器要求 NTLM/Negotiate 时自动完成 NTLMv2 握手（凭据来自 URL userinfo 或 netrc；仅 NTLMv2）
	StartAtMs                int64             `json:"startAt,omitempty"`                  // 定时开始时间（Unix 毫秒；0=立即；到点前任务保持 queued）
	Cookies                  string            `json:"cookies,omitempty"`                  // Netscape/curl 格式 Cookie 文件（任务开始时读取到私有 cookie jar）
	SaveCookies              string            `json:"saveCookies,omitempty"`              // 任务结束时把本次见到的 Cookie 写回该文件（0600，Netscape 格式；空=不保存）
	SSHHostKey               string            `json:"sshHostKey,omitempty"`               // SFTP 主机公钥（authorized_keys 行 / SHA256 指纹）
	SSHKnownHosts            string            `json:"sshKnownHosts,omitempty"`            // known_hosts 路径（默认 ~/.ssh/known_hosts）
	SSHInsecureIgnoreHostKey bool              `json:"sshInsecureIgnoreHostKey,omitempty"` // 显式关闭 SFTP 主机密钥校验（不推荐，仅测试）

	// Resolver：视频页 / 播放列表 / 网盘分享解析（解析后仍交给现有内核下载）
	Resolver        string   `json:"resolver,omitempty"`        // auto（默认，仅非直链）| ytdlp | js | command | none
	ResolverPath    string   `json:"resolverPath,omitempty"`    // yt-dlp 可执行文件路径
	ResolverScript  string   `json:"resolverScript,omitempty"`  // JS 解析脚本路径（Node 执行）
	ResolverCommand string   `json:"resolverCommand,omitempty"` // 自定义解析命令（输出 JSON）
	ResolverArgs    []string `json:"resolverArgs,omitempty"`    // 传给 resolver 的额外参数
	JSRuntime       string   `json:"jsRuntime,omitempty"`       // JS 运行环境：auto（默认，goja 优先、node 兜底）| goja（内置沙箱）| node（外部 Node.js）
	NodePath        string   `json:"nodePath,omitempty"`        // 外部 node 可执行文件路径（空 = 从 PATH 找）
	Playlist        bool     `json:"playlist,omitempty"`        // 播放列表：true 解析整个列表，false 单条
	Netdisk         bool     `json:"netdisk,omitempty"`         // 显式标记为网盘分享解析

	// FTP 目录树 / FTPES / 递归下载
	Recursive      bool   `json:"recursive,omitempty"`      // 递归下载（HTTP 页面链接 / FTP 目录）
	MaxDepth       int    `json:"maxDepth,omitempty"`       // 最大递归深度（默认 2，上限 5）
	MaxFiles       int    `json:"maxFiles,omitempty"`       // 单次递归/目录树最多文件数（默认 200）
	IncludePattern string `json:"includePattern,omitempty"` // 文件名包含过滤（支持 * 通配符）
	ExcludePattern string `json:"excludePattern,omitempty"` // 文件名排除过滤
	RelDir         string `json:"relDir,omitempty"`         // 相对 Dir 的子目录（内部生成，自动校验防逃逸）
	FTPSInsecure   bool   `json:"ftpsInsecure,omitempty"`   // FTPS/FTPES 自签证书时跳过证书校验

	// BT 管理增强
	Trackers             []string `json:"trackers,omitempty"`             // 自定义 tracker URL
	TrackerSubscriptions []string `json:"trackerSubscriptions,omitempty"` // tracker 订阅 URL（文本/JSON/bencoded 列表）
	AutoSeed             bool     `json:"autoSeed,omitempty"`             // 下载完成后自动转为后台做种任务
	SeedOnly             bool     `json:"seedOnly,omitempty"`             // 校验已有本地文件后直接做种
	SeedName             string   `json:"seedName,omitempty"`             // 后台做种任务名称

	// 自动解压 / 分类 / 下载后脚本 / Webhook / GitHub 镜像
	AutoExtract      bool     `json:"autoExtract,omitempty"`      // 下完自动解压 zip/7z/rar/tar(.gz)/tgz
	ExtractDir       string   `json:"extractDir,omitempty"`       // 解压子目录（相对 Dir；空则按文件名建目录）
	ExtractDelete    bool     `json:"extractDelete,omitempty"`    // 解压成功后删除压缩包
	Category         string   `json:"category,omitempty"`         // 指定分类目录名
	AutoClassify     bool     `json:"autoClassify,omitempty"`     // 按扩展名自动归类（Images/Videos/Music/Archives/Documents/Software/Other）
	PostScript       string   `json:"postScript,omitempty"`       // 下载后脚本路径或命令（参数走环境变量，不经 shell 拼接文件名）
	Webhooks         []string `json:"webhooks,omitempty"`         // 下载完成/解压后 POST JSON 回调地址
	GithubMirror     string   `json:"githubMirror,omitempty"`     // GitHub 文件加速前缀（如 https://gh-proxy.com/，拼在 github.com 原 URL 前）
	GithubMirrorAuto bool     `json:"githubMirrorAuto,omitempty"` // github.com 下载自动附带内置镜像候选

	// DASH A/V 合并方式
	MuxMode string `json:"muxMode,omitempty"` // auto（默认：内置纯 Go muxer → ffmpeg）| purego | ffmpeg | none

	// AllowPrivateNetwork 在启用 SSRF 防护时显式允许访问内网/回环/链路本地地址（默认 false；
	// 回环源任务自己的子请求默认允许回环）。
	AllowPrivateNetwork bool `json:"allowPrivateNetwork,omitempty"`
	// BlockPrivateNetwork 启用 SSRF 防护：阻止访问内网/回环/链路本地/云元数据（默认 false：默认允许）。
	BlockPrivateNetwork bool `json:"blockPrivateNetwork,omitempty"`
	// AllowHTML 允许下载返回 text/html 的页面（默认：非 .html/.htm 的 HTML 响应会被拒绝，避免把分享页当文件）。
	AllowHTML bool `json:"allowHTML,omitempty"`

	originHost   string // 内部：任务主 URL 的 host（用于跨域时过滤敏感请求头，不序列化）
	originScheme string // 内部：任务主 URL 的 scheme（用于 https→http 降级时过滤敏感请求头）
	// sharePageHint：解析器自动回退时标记原 URL 是网盘/视频分享页，下载时若返回 HTML 则明确报错
	sharePageHint bool
}

// Segment 是一段连续的下载区间。Done 表示从 Begin 起已写入的字节数。
type Segment struct {
	Begin    int64  `json:"begin"`
	End      int64  `json:"end"`
	Done     int64  `json:"done"`
	Complete bool   `json:"complete"`
	Hash     string `json:"hash,omitempty"` // 该段 SHA-256（VerifyResume 时记录/校验）

	// 运行期字段（不持久化）
	worker    int       `json:"-"`
	startedAt time.Time `json:"-"`
	startDone int64     `json:"-"`
}

// SegmentTotal 返回该段总字节数。
func (s *Segment) SegmentTotal() int64 { return s.End - s.Begin + 1 }

// Remain 返回该段剩余字节数。
func (s *Segment) Remain() int64 { return s.End - (s.Begin + s.Done) + 1 }

// Task 是一个下载任务的全部持久化状态。
// 运行期字段（如速度）不在这里，见 Event / Snapshot。
type Task struct {
	ID            string     `json:"id"`
	URL           string     `json:"url"`
	Mirrors       []string   `json:"mirrors,omitempty"`
	Dir           string     `json:"dir"`
	Name          string     `json:"name"`
	Total         int64      `json:"total"`
	ETag          string     `json:"etag,omitempty"`
	LastModified  string     `json:"lastModified,omitempty"`
	SupportsRange bool       `json:"supportsRange"`
	Protocol      string     `json:"protocol,omitempty"`
	Files         []string   `json:"files,omitempty"` // 多文件输出（如 DASH 音视频分离）
	Downloaded    int64      `json:"downloaded,omitempty"`
	Segments      []Segment  `json:"segments,omitempty"`
	Status        Status     `json:"status"`
	Error         string     `json:"error,omitempty"`
	SHA256        string     `json:"sha256,omitempty"`
	Verified      *bool      `json:"verified,omitempty"`
	Options       Options    `json:"options"`
	CreatedAt     time.Time  `json:"createdAt"`
	StartedAt     *time.Time `json:"startedAt,omitempty"`
	CompletedAt   *time.Time `json:"completedAt,omitempty"`
	// ProbeMs：最近一次运行中 HTTP 探测阶段（主源/镜像探测 + H1/H2 测速）的耗时，单位毫秒；
	// 每次运行开始时清零，非 HTTP 协议为 0。
	ProbeMs int64 `json:"probeMs,omitempty"`
	// DownloadMs：最近一次运行的数据传输阶段耗时（毫秒），不含探测阶段、文件准备/续传校验、
	// 排队/暂停间隔与后处理。直接用它衡量“下载耗时”，不要用 CompletedAt-StartedAt 推算。
	DownloadMs int64 `json:"downloadMs,omitempty"`
	// AppliedHTTPMode：最近一次运行实际选用的 HTTP 协议（"h1"/"h2"/"h3"），仅展示用；
	// 不写回 Options.HTTPMode，避免把自动测速/回退结果持久化成显式选择、导致续传/重试永远不再自动选协议。
	// h3 模式下记录探测请求实际使用的协议（QUIC 失败回退时为 h1/h2）。
	AppliedHTTPMode string `json:"appliedHttpMode,omitempty"`
	ExtractedDir    string `json:"extractedDir,omitempty"` // 自动解压产物目录
	// ExtractedOwned：解压目录是否为本次解压新建（false = 复用预先存在的目录）。
	// 只有 owned 的目录才能在删除任务文件时整目录删除，避免误删用户原有文件。
	ExtractedOwned bool   `json:"extractedOwned,omitempty"`
	PostStatus     string `json:"postStatus,omitempty"` // 后处理（解压/脚本/webhook）结果摘要
	// PostProcessing：下载已完成但后处理（解压/脚本/webhook）仍在进行。
	// 期间任务对外不算终态（Wait / 插件 waitTask 继续等待），避免消费方拿到半成品。
	PostProcessing bool  `json:"postProcessing,omitempty"`
	Seeding        bool  `json:"seeding,omitempty"`     // 是否处于做种阶段（前台 BTSeed / 后台 AutoSeed）
	Seeded         bool  `json:"seeded,omitempty"`      // 下载已完整、已进入做种阶段（暂停后恢复时据此跳过重新下载）
	SeedingDone    *bool `json:"seedingDone,omitempty"` // 后台做种是否已结束
}

// BTTaskInfo 是 BT 任务的实时统计摘要（随任务列表/详情暴露）。
type BTTaskInfo struct {
	ID               string        `json:"id,omitempty"`
	Trackers         []string      `json:"trackers,omitempty"`
	PeerCount        int           `json:"peerCount"`      // 已发现的 peer 数
	ConnectedPeers   int           `json:"connectedPeers"` // 当前连接的 peer 数
	UploadingPeers   int           `json:"uploadingPeers,omitempty"`
	DownloadingPeers int           `json:"downloadingPeers,omitempty"`
	PieceCount       int           `json:"pieceCount"`              // 分片总数
	CompletedPieces  int           `json:"completedPieces"`         // 已完成分片数
	PartialPieces    int           `json:"partialPieces,omitempty"` // 部分完成分片数
	PieceStates      string        `json:"pieceStates,omitempty"`   // 紧凑分片状态串（每字符 0-9a-f 表示完成比例/状态，最多 1024 字符）
	Downloaded       int64         `json:"downloaded"`
	Uploaded         int64         `json:"uploaded"`
	Ratio            float64       `json:"ratio"`
	Seeding          bool          `json:"seeding"`
	PiecesDetail     []BTPieceInfo `json:"piecesDetail,omitempty"` // 详情接口按需返回
	PeersDetail      []BTPeerInfo  `json:"peersDetail,omitempty"`  // 详情接口按需返回
}

// BTPieceInfo 单个分片状态。
type BTPieceInfo struct {
	Index     int   `json:"index"`
	Size      int64 `json:"size"`
	Completed int64 `json:"completed"`
	Done      bool  `json:"done"`
	Priority  int   `json:"priority"`
}

// BTPeerInfo 单个 peer 信息。
type BTPeerInfo struct {
	Addr       string `json:"addr"`
	Client     string `json:"client,omitempty"`
	Downloaded int64  `json:"downloaded,omitempty"` // 从该 peer 下载的字节
	Uploaded   int64  `json:"uploaded,omitempty"`   // 向该 peer 上传的字节
	Connected  bool   `json:"connected"`
}

// Event 是内核推给外层的结构化事件（NDJSON 一行一条）。
type Event struct {
	Type      string  `json:"ev"` // progress | state | log | done
	ID        string  `json:"id"`
	Status    Status  `json:"status,omitempty"`
	Total     int64   `json:"total,omitempty"`
	Done      int64   `json:"done,omitempty"`
	Speed     float64 `json:"speed,omitempty"`
	Error     string  `json:"error,omitempty"`
	ElapsedMs int64   `json:"elapsedMs,omitempty"`
	Message   string  `json:"message,omitempty"`
}
