# NDJSON over stdio 协议（插件用）

> `tts-kernel serve` 的 stdin/stdout 协议。**插件始终走这条协议**；默认不开启任何 HTTP 服务，但可通过 `rpc-start`/`rpc-stop` 按需启停 aria2 JSON-RPC 兼容端点（`listen`/`secret` 字段，非回环监听必须带 secret）。

## 传输约定

- stdin：一行一条 JSON 命令；stdout：一行一条 JSON 事件/回执。UTF-8。
- 单行上限 **4 MiB**（超出会报错并结束读循环）。
- **只传控制信息**：URL、任务 id、选项、状态、数字等。
- **请求关联 id（`rid`，0.6.0+）**：命令可带 `rid`（≤128 字符），内核在对应回执里原样回显。
  客户端据此精确匹配回执，不再依赖「回执顺序 = 请求顺序」；不带 `rid` 的旧客户端仍按顺序匹配，
  内核也保证**一次请求只回一行**（`add` 批量部分失败时把 `failed`/`errors` 并入同一条 `added` 回执，不再额外多写一行 `error`）。
- 长操作 **并发**处理：`add`（最长约 100s，含 resolver/目录树展开）与 `resolve`（最长约 120s）在 goroutine 里执行，
  执行期间 `list`/`pause`/`resume`/`cancel`/`retry`/`remove`/`limit`/`btstats` 仍会立即处理并回执（不再串行阻塞）；
  因此**回执顺序不再等于请求顺序**，客户端必须按 `rid` 匹配（0.6.0+ 的插件已这样做；不带 `rid` 的旧客户端应避免在长操作在途时并发发请求）。
  `progress`/`state`/`log` 是主动事件，不占用回执匹配。

## 不做的事（防呆）

NDJSON 不是数据通道。以下内容**不允许**内联进 JSON（`serve` 会直接返回 error 事件）：

- 已下载文件的内容（想“流式把文件回传给宿主”）：请使用磁盘文件，或共享内存 / 文件描述符传递，不要走 JSON。
- BT 种子二进制：请传本地 `.torrent` 的**文件路径**（绝对路径或 `file://` URL）作为 `url`，或使用 http(s) URL。
- 校验用的原始哈希字节：用 hex / SRI 文本字符串（`sha256`/`checksum` 选项），量大时请走文件/二进制协议。

被拒绝的字段：`data`、`content`、`bytes`、`torrent`、`torrentBase64`、`sha256Bytes`。

## 命令（op）

| op | 参数 | 回执 |
| --- | --- | --- |
| `add` | `url` 或 `urls[]`（≤50），可选 `options`（`engine.Options`：`dir`/`name`/`connections`/`speedLimit`/`sha256`/`checksum`/`mirrors`/`headers`/`proxy`/`btFiles`… 及 0.6.0 新增见下） | `{"ev":"added","id":"dl_…","ids":[…],"failed":[…],"errors":[…]}`（全部失败时 `{"ev":"error","message":…,"failed":[…],"errors":[…]}`） |
| `list` | — | `{"ev":"list","tasks":[…]}` |
| `pause` / `resume` / `cancel` / `retry` | `id` | `{"ev":"ok","op":…,"id":…}` |
| `remove` | `id` | `{"ev":"ok","op":"remove","id":…}`；从内核彻底移除任务记录（进行中的先取消，**后台自动做种一并停止并关闭 torrent client**），只删记录与运行态，**不删磁盘文件** |
| `limit` | `rate`（字节/秒，0=不限） | `{"ev":"ok","op":"limit","rate":…}` |
| `getdir` | — | `{"ev":"dir","dir":"…","source":"flag|env|saved|platform|setdir"}`（当前默认下载目录） |
| `setdir` | `dir`（空串清除设置并恢复平台默认） | `{"ev":"ok","op":"setdir","dir":"…","source":"…"}`；受 `--allow-dir` 白名单约束 |
| `resolve` | `url`（或 `urls[0]`），可选 `options`（解析器/递归/过滤/超时） | `{"ev":"resolved","url":…,"count":N,"items":[{"url","name","headers","mirrors","relDir"}],"sharePage":false}`（只解析不下载；`relDir` 给出建议子目录；`sharePage=true` 表示这是网盘/视频分享页、当前没有解析出直链） |
| `version` | 无 | `{"ev":"version","version":"0.6.2","api":2,"protocol":"ndjson","minPlugin":"0.6.0"}`（插件启动时握手检查版本/协议兼容性） |
| `btstats` | 可选 `id`、`detail`（true 附 peer/分片明细） | `{"ev":"btstats","stats":[BTTaskInfo…]}`（不给 id 返回全部 BT 任务摘要） |
| `rpc-start` | 可选 `listen`（默认 `127.0.0.1:6800`，支持 `:0`）、`secret`（非回环监听必须） | `{"ev":"rpc","ok":true,"action":"start","server":{…},"servers":[…]}`；只回 `secretSet`，不回显 secret |
| `rpc-status` | — | `{"ev":"rpc","ok":true,"action":"status","servers":[…]}` |
| `rpc-stop` | 可选 `listen`（省略或 `all` 停止全部） | `{"ev":"rpc","ok":true,"action":"stop","servers":[…]}` |
| `shutdown` | — | `{"ev":"ok","op":"shutdown"}` 后退出（同时停止进程内的 RPC 端点） |

所有回执在请求带 `rid` 时都会带 `rid`。`add` 的时间预算：总 100s、每个 URL 最多 90s；预算耗尽后剩余 URL 不再尝试并计入 `failed`/`errors`。
`add` 里即使某个 URL 展开到一半出错，已创建的子任务 id 也会保留在 `ids` 里。

事件：`progress`（`id,total,done,speed`）、`state`（`id,status,error,elapsedMs`）、`error`（`message`）。

### 0.6.0 新增 options 字段

| 分组 | 字段 | 说明 |
| --- | --- | --- |
| 解析器 | `resolver`（`auto`/`ytdlp`/`js`/`command`/`none`）、`resolverPath`、`resolverScript`、`resolverCommand`、`resolverArgs[]`、`playlist`、`netdisk` | 视频页/播放列表/网盘解析；解析结果仍交给内核下载。`auto` 只对已知分享域名或 `playlist`/`netdisk=true` 才调 yt-dlp；未安装 yt-dlp 且最终探测到 HTML 分享页时，下载会明确失败并提示需要解析器（不会把网页当文件） |
| 安全 | `allowPrivateNetwork`（默认 false）、`blockPrivateNetwork`（默认 false）、`allowHTML`（默认 false） | SSRF 防护默认关闭（默认允许内网/回环）；`blockPrivateNetwork` 启用后阻止私网/回环/链路本地/云元数据及重定向/子请求目标，`allowPrivateNetwork` 在启用时显式放行；`allowHTML` 允许下载 HTML 响应（默认拒绝非 .html 的 HTML 页面） |
| 递归 / FTP 目录树 | `recursive`、`maxDepth`（默认 2，上限 5）、`maxFiles`（默认 200，上限 1000）、`includePattern`、`excludePattern`、`relDir`、`ftpsInsecure` | HTTP 页面递归（仅同 host）、FTP/FTPS/FTPES 目录树；`ftps://`、`ftpes://` 均为显式 AUTH TLS + PROT P |
| GitHub 镜像 | `githubMirror`、`githubMirrorAuto` | 为 github.com 下载链接生成镜像前缀候选并入 `mirrors` |
| BT 管理 | `trackers[]`、`trackerSubscriptions[]`、`autoSeed`、`seedOnly`、`seedName` | 自定义/订阅 tracker（文本/JSON/bencode）；`autoSeed=true` 下载完成后转后台做种，任务本身正常 completed，`task.seeding`/`task.seedingDone` 反映做种状态 |
| 后处理 | `autoExtract`、`extractDir`、`extractDelete`、`category`、`autoClassify`、`postScript`、`webhooks[]` | 解压 zip/7z/rar/tar*（防 Zip Slip/符号链接/超限）；分类目录；脚本（文件路径作 argv[1] + `TTS_*` 环境变量，不经 shell）；完成后 POST JSON |
| DASH 合并 | `muxMode`（`auto`/`purego`/`ffmpeg`/`none`） | `auto` 按输入大小自动选择纯 Go（mp4ff）或 Rust 流式 muxer（`dsh-dl-rs mux`，只保存 sample 元数据）；阈值见 `internal/engine/dash.go` 的 `muxRustMinBytes`；选定路径失败回退另一条内置路径，再回退外部 ffmpeg；`purego` 只用纯 Go；`none` 保留分离轨 |

任务新增字段：`files[]`、`extractedDir`、`postStatus`、`seeding`、`seedingDone`。0.6.1 起任务快照还返回 `probeMs`（最近一次运行 HTTP 探测/测速阶段耗时，毫秒）、`downloadMs`（最近一次运行纯传输阶段耗时，毫秒；不含探测、文件准备/续传校验、排队/暂停与后处理）与 `appliedHttpMode`（最近一次运行实际选用的协议 `h1`/`h2`/`h3`，仅展示；不会写回持久化的 `httpMode`；`httpMode: "h3"` 时记录探测请求实际使用的协议，QUIC 失败回退时为 `h1`/`h2`）。`httpMode` 可选 `auto`/`h1`/`h2`/`h3`（`h3` 仅 HTTPS 且未配代理时启用，失败自动回退 h1/h2；详见 docs/HTTP3.md）。`proxy` 支持 `http/https/socks5/socks5h`（socks5h 由代理解析 DNS；配代理时 h3 回退 h1/h2）。`stripeMirrors`（默认 false）：多源镜像条带化，Range 分片轮流分给多个镜像源并行下载，失败/慢源降权；条带化时镜像与主源都有 ETag 且不一致则该镜像会被剔除。`subtitles`（空=不下载；`all` 或逗号分隔语言码如 `zh,en`）：HLS/DASH 字幕轨保存为 `<name>.<lang>.vtt`；`audioLang`（DASH 音轨语言，空=最高码率）。`startAt`（Unix 毫秒；到点前保持 queued）为定时开始；`tlsCAFile`/`tlsClientCert`/`tlsClientKey`/`tlsInsecureSkipVerify` 为任务级 TLS 选项（自定义 CA、mTLS、显式跳过校验）；全局设置 `scheduleWindows`（本地时间窗数组 `[{start,end,days,rate,pause}]`，窗口内限速或暂停，窗口外恢复基础全局限速；由 `config set`/MCP `config`/`serve --schedule-windows` 设置）与 `globalRate` 配合；`netrc`/`netrcFile` 用 netrc 的 host 凭据做 Basic Auth（请求未自带 Authorization 时）；`digestAuth`（默认 false）在 401 + Digest challenge 时按 RFC 2617/7616 计算 Digest Authorization 重试一次（MD5/MD5-sess/SHA-256/SHA-256-sess，qop=auth 或无 qop；凭据来自 URL userinfo 或 netrc；仅 GET/HEAD）；`ntlmAuth`（默认 false）在服务器要求 NTLM/Negotiate 时自动完成 NTLMv2 握手（凭据来自 URL userinfo 或 netrc；仅 NTLMv2）。`cookies`（Netscape/curl 格式文件）读入任务私有 cookie jar，`saveCookies` 在任务结束时原子写回（0600）；跨 host 重定向按 cookie 域规则携带。非 Range 的清单/小文件请求自动协商解压 `gzip`/`br`/`zstd`；Range 分段仍强制 identity。`h3Connections`（默认自动 `min(4, connections)`；1=单连接）、`h3CongestionControl`（`newreno`/`prague`；默认 NewReno）、`h3MaxStreamWindow`/`h3MaxConnWindow`（默认 quic-go 6MiB/15MiB）为 HTTP/3 可选调优，全部不设置即关闭。BT 统计结构 `BTTaskInfo` 含 `trackers`、`peerCount`、`connectedPeers`、`uploadingPeers`、`downloadingPeers`、`pieceCount`、`completedPieces`、`partialPieces`、`pieceStates`、`downloaded`、`uploaded`、`ratio`、`seeding`，`detail=true` 时附 `piecesDetail[]`、`peersDetail[]`。

`resolve` 解析器输出 JSON 约定（stdout）：`{"url":"…","name":"…","headers":{},"mirrors":[]}`、`{"title":"…","entries":[…]}` 或数组 `[{...}]`；`yt-dlp` 用 `--dump-json` 多行 JSON。仅允许 `http/https/ftp/ftps/sftp` 结果进入任务。

## 本地文件

`url` 可以是本地 `.torrent` / `.meta4` 的绝对路径或 `file://` URL（内核直接读文件，不走 base64）。
