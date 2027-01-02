# v0.6.2 · TTS Kernel

**Tread The Sky** — 多协议下载内核（Go 单二进制；sidecar / NDJSON over stdio / MCP stdio+HTTP / aria2 JSON-RPC 兼容层）。为 [dsh-chunk-download](https://github.com/CXk253-chenxing/dsh-chunk-download) 提供下载能力，也可作为独立 CLI 或供其他生态调用。

> 本文档是发布页正文，可直接用于 GitHub Release。构建与接手见 [BUILDING.md](BUILDING.md)。

## 命名

- 仓库 / 可执行文件 / 发布资产：`tts-kernel` / `tts-kernel` / `tts-kernel-*`。
- Rust 辅助工具 `dsh-dl-rs` 保留原名（不是内核二进制）。
- 新 Release 只上传 `tts-kernel-*` 资产，不再上传旧 `dsh-dl-*` 别名。

## 本次更新（相对于 v0.6.1）

### HTTP/3（QUIC）

- 新增原生 HTTP/3：`httpMode: "h3"`（CLI `--http3`、插件/NDJSON/MCP 的 `httpMode`、`tts-kernel config set httpMode h3`）。`auto` 仍只在 H1/H2 间测速选择，不会默认走 QUIC。
- 每 host 多 QUIC 连接池：默认并行 `min(4, connections)` 条连接（`h3Connections: 1` 关闭多连接，`2..16` 显式指定）；共享 UDP socket、TLS 会话缓存与 host 失败缓存。
- 可选调优（默认关闭，不设置即 quic-go 默认）：`h3CongestionControl`（`newreno`/`prague`，无 BBR）、`h3MaxStreamWindow`、`h3MaxConnWindow`。
- 容错：仅 HTTPS 且未配置代理时启用；QUIC 握手/请求失败自动回退 h1/h2，并对该 host 缓存失败 5 分钟；`appliedHttpMode` / `probe.httpProto` 记录实际使用的协议。
- 弱网基准（RTT 80ms + 4Mbps + 1% 丢包，见 `docs/HTTP3.md`）：h1 4.51s / h2 6.39s / h3 单连接 8.99s / h3 4 连接 4.79s；多连接用于弱网丢包隔离。

### 代理 / 登录态 / 压缩

- `proxy` 支持 `socks5://` / `socks5h://`（含用户名/密码认证；`socks5h` 由代理解析 DNS）；配代理时 h3 自动回退 h1/h2。
- `cookies`（Netscape/curl 格式文件，任务私有 cookie jar）与 `saveCookies`（任务结束原子写回 0600）；重定向/子请求按 cookie 域规则携带，跨 host 不泄漏；覆盖 HTTP/HLS/DASH/Metalink/BT 种子拉取。
- 非 Range 请求自动协商解压 `gzip`/`br`/`zstd`（多层按列表顺序解码）；Range 分段仍强制 identity；单流下载遇到无视协商的压缩响应也会自动解压。

### TLS / 认证

- `tlsCAFile`（自定义 CA PEM，替代系统根证书）、`tlsClientCert`/`tlsClientKey`（mTLS）、`tlsInsecureSkipVerify`（显式跳过校验，危险，默认 false）；h3 复用任务级 TLS 配置。
- `netrc`/`netrcFile`：用 netrc 的 host 凭据做 Basic Auth（请求未自带 Authorization 时）。
- `digestAuth`：收到 401 + `WWW-Authenticate: Digest` 时按 RFC 2617/7616 计算 Authorization 重试一次（MD5/MD5-sess/SHA-256/SHA-256-sess，qop=auth 或无 qop；凭据来自 URL userinfo 或 netrc；仅 GET/HEAD）。
- `ntlmAuth`：服务器要求 NTLM/Negotiate 时自动完成 NTLMv2 握手（基于 `github.com/Azure/go-ntlmssp`；凭据来自 URL userinfo 或 netrc；仅 NTLMv2，不支持 NTLMv1/KeyExch）。

### 镜像 / 媒体

- `stripeMirrors`（默认 false）：多源镜像条带化——Range 分片按分片序号轮询分给多个镜像源并行下载，失败/慢源按 EWMA 吞吐与失败冷却降权；条带化时镜像与主源 ETag 不一致会被剔除。
- `subtitles`：HLS `EXT-X-MEDIA TYPE=SUBTITLES` 与 DASH 文本 AdaptationSet 按语言码（`all` 或逗号分隔）下载，保存为 `<name>.<lang>.vtt`（合并 WebVTT 分片只保留一个头；失败记 `postStatus` 不中断主下载）。
- `audioLang`：DASH 音轨语言选择（不存在语言回退最高码率）。
- HLS/DASH 拼接优化：`assembleSegmentsToFile` 先统计分片长度并 `Truncate` 预分配输出，再 8 并发 pwrite 到各自偏移；完成判断仍以全部分片复制成功为准，**不按文件大小**（预分配后大小会提前等于全长）。

### 远程控制 / 会话

- aria2 会话：`aria2.saveSession` 写 input-file 格式（0600 原子写）；`rpc --save-session FILE` / `--input-file FILE` 导入导出；导入支持 dir/out/split/max-connection-per-server/max-download-limit/all-proxy/user-agent/checksum/header。
- aria2 WebSocket：`ws://…/jsonrpc`（单条/批量、通知不回复、token/Origin/Sec-Fetch-Site/Host 闸门）。
- aria2 XML-RPC：`POST /rpc`（text/xml，string/i4/int/boolean/double/base64/array/struct，错误 `<fault>`；与 HTTP/WS 共用闸门）。
- MCP HTTP/SSE：`tts-kernel mcp --http 127.0.0.1:8090`（仅回环；`GET /sse` + `POST /messages?sessionId=` + `GET /health`）。
- MCP 扩展管理：`extensions` 工具支持 list/install/uninstall/test/validate；install 持久化 `<stateDir>/extensions.json`（0600），fetch/serve/mcp 启动自动加载。

### 调度

- `startAt`（Unix 毫秒；CLI `--start-at` 支持 Unix 秒/毫秒、RFC3339、`10m` 等时长）：到点前任务保持 `queued`，到点自动开始；Resume 同样遵守。
- `scheduleWindows` 全局设置（本地时间窗数组 `[{start,end,days,rate,pause}]`；`config set` / MCP `config` / `serve --schedule-windows`）：窗口内 `rate>0` 设置全局限速，`pause:true` 暂停下载（运行中任务暂停、排队任务不启动）；窗口外恢复基础全局限速（`globalRate` 或手动 `SetGlobalRate`）；跨午夜 `end<=start`、`days` 按开始日判断（1=周一…7=周日）；暂停窗口只恢复由调度器暂停的任务，用户手动暂停/取消不自动恢复。

### 修复

- **FTP 多连接续传校验 `.part`**：`.part` 会预分配到全长，文件大小不能代表已完成；但 `.part` 缺失/被截断（大小 < Total）时旧分片进度不可信，必须整体重下。补 `ftpPartResumeInvalid` 校验，避免取消/清理删除 `.part` 后重试时跳过“已完成”分片写出稀疏损坏文件；新增端到端回归测试。
- **NDJSON options 白名单**：补齐 `digestAuth`/`ntlmAuth`（此前通过 NDJSON 传会被 `unknown option` 拒绝）；新增反射测试比对 `engine.Options` 与 `optionsAllowedFields`，防止新增选项漏加。
- **XML-RPC 测试 flake**：`addUri` 后等待任务完成，消除 TempDir 清理 `directory not empty`。
- 静态检查清理：删除未使用 `dirWithinRoots`、`markSchedPaused`。

### 兼容性与升级注意

- NDJSON `api` 仍为 2、`minPlugin` 仍为 `0.6.0`；0.6.x 插件可继续使用 0.6.2 内核。
- 插件 0.6.2 默认 pin `v0.6.2`；新选项（`httpMode: h3`、`digestAuth`、`ntlmAuth`、`scheduleWindows`、`stripeMirrors`、`subtitles`、`audioLang`、`cookies` 等）需要 0.6.2 内核，旧内核会忽略/拒绝未知选项。
- 新增依赖：`github.com/Azure/go-ntlmssp v0.1.1`（NTLMv2）。

## 功能概览

- 协议：HTTP/HTTPS（H1/H2 自动择优，可选 H3）、FTP/FTPS/FTPES、SFTP、Metalink（`.meta4`）、HLS（VOD + 直播、AES-128、字幕、拼接优化）、DASH（SegmentTemplate/List/Base、`$Time$`、A/V 双轨、纯 Go/Rust/ffmpeg mux、字幕、`audioLang`、拼接优化）、BitTorrent（`.torrent`/magnet、选文件、做种、tracker 订阅）、ED2K。
- 分片与续传、多源镜像/条带化、任务级+全局限速、调度（`startAt`/`scheduleWindows`）、解析器（yt-dlp/js goja/command/递归/网盘）、下载后处理、BT 管理、运行时 `config`、MCP stdio/HTTP、aria2 HTTP/WS/XML-RPC。
- 安全：SSRF 防护（默认关闭，`blockPrivateNetwork` 启用）、HTML 拒绝、白名单真实路径校验、符号链接拒绝、解压安全、跨主机敏感头剥离、RPC 加固（token/Origin/Host/Sec-Fetch-Site）。

## 附件

| 附件 | 说明 |
| --- | --- |
| `tts-kernel-linux-arm64` | Linux arm64 |
| `tts-kernel-linux-amd64` | Linux amd64 |
| `tts-kernel-linux-386` | Linux 386 |
| `tts-kernel-darwin-arm64` | macOS arm64 |
| `tts-kernel-darwin-amd64` | macOS amd64 |
| `tts-kernel-windows-amd64.exe` | Windows amd64 |
| `tts-kernel-windows-386.exe` | Windows 386 |
| `tts-kernel-android-arm64` | Android arm64（CGO / bionic DNS） |
| `tts-kernel-android-amd64` | Android amd64 |
| `SHA256SUMS` | 上述 9 个资产的 SHA-256 校验和 |

## 验证

- 本地：`gofmt` / `go vet` / `staticcheck` / `deadcode` 0 项；`go test -count=1 ./...` **239 个 Test 全绿**（root / aria2 / engine）；`./formal/run-all.sh --strict` **11/11 PASS**。
- 插件（另一仓库）：61 tests（60 pass + 1 跳过 React）、安全回归 27/27、Rust 7/7。
- 资产：9 个平台构建 + `SHA256SUMS`，可运行平台 `version` = 0.6.2；`SHA256SUMS` 校验通过。
