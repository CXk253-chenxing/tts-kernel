[English](README.en.md) | 简体中文

# TTS Kernel

> **Tread The Sky** — 多协议下载内核（Go 单二进制；sidecar / NDJSON over stdio / MCP stdio / aria2 JSON-RPC 兼容层）。
> 当前版本 **v0.6.2**（对应插件 0.6.2+）。为 [dsh-chunk-download](https://github.com/CXk253-chenxing/dsh-chunk-download) 提供下载能力，也可作为独立 CLI 或供其他生态调用。

> **文档入口**：[构建与接手](docs/BUILDING.md) · [发布页](docs/RELEASE_PAGE.md) · [MCP](docs/mcp.md) · [aria2 RPC](docs/aria2-rpc.md) · [NDJSON 协议](docs/ndjson-protocol.md) · [插件仓库](https://github.com/CXk253-chenxing/dsh-chunk-download)

> **更名说明**：项目由 `dsh-dl-kernel` 更名为 **TTS Kernel**（仓库 `tts-kernel`，可执行文件 `tts-kernel`，发布资产 `tts-kernel-*`）；v0.6.0 起新 Release 只使用 `tts-kernel-*`，历史 Release（v0.5.5 及之前）保留旧 `dsh-dl-*` 别名。Rust 工具 `dsh-dl-rs` 是独立工具名，保留不变。

## 功能

- **协议**：HTTP/HTTPS（HTTP/1.1 与 HTTP/2 小样本测速自动择优；可选 **HTTP/3（QUIC）**，`httpMode: "h3"` / `--http3`，弱网优先、失败自动回退 h1/h2）、FTP/FTPS/FTPES、SFTP、Metalink（`.meta4`）、HLS（VOD + 直播、AES-128 分片流式解密、码率选择、字幕轨下载、拼接预分配 + 分片并发 pwrite）、DASH（SegmentTemplate/List/Base、`$Time$`、音视频双轨并行、按大小自动选择纯 Go/Rust 流式合并、ffmpeg 兜底、字幕轨下载、拼接预分配 + 分片并发 pwrite）、BitTorrent（`.torrent`/magnet、选文件、做种、tracker 订阅）、ED2K（server.met + KAD）。
- **分片与续传**：默认 16 连接（1–64 可调）、工作窃取、断点续传、可选按段 SHA-256 校验（`verifyResume`）；FTP 多连接分段（REST 不支持时回退单连接）。
- **多源镜像**：探测延迟排序 + 故障切换；`stripeMirrors` 条带化（Range 分片轮流分给多个镜像源并行下载，失败/慢源降权；条带化时 ETag 不一致的镜像会被剔除）；`autoMirror` 按前缀生成；`githubMirror`/`githubMirrorAuto`；Metalink 首源失败回退。
- **限速与队列**：任务级 + 全局（HTTP 系 / HLS / DASH / BT），运行中可热改；批量最多 50 条；优先级；超时/重试/失败清理。
- **TLS/认证**：`tlsCAFile`（自定义 CA PEM，替代系统根证书）、`tlsClientCert`/`tlsClientKey`（mTLS 客户端证书）、`tlsInsecureSkipVerify`（显式跳过校验，危险，默认 false）；`netrc`/`netrcFile`（`~/.netrc` 或自定义 netrc 的 host 凭据做 Basic Auth，请求未自带 Authorization 时生效）；`digestAuth`（收到 401 + `WWW-Authenticate: Digest` 时按 RFC 2617/7616 计算 Digest Authorization 重试一次，支持 MD5/MD5-sess/SHA-256/SHA-256-sess 与 qop=auth；凭据取自 URL userinfo 或 netrc；仅 GET/HEAD）；`ntlmAuth`（服务器要求 NTLM/Negotiate 时自动完成 NTLMv2 握手，凭据来自 URL userinfo 或 netrc；仅 NTLMv2）。HSTS/OCSP 暂未做。
- **代理**：HTTP/HTTPS 与 **SOCKS5/SOCKS5H**（含用户名/密码认证；`socks5h` 由代理解析 DNS）。配置代理时 HTTP/3 自动回退 h1/h2；代理目标 SSRF 策略与 HTTP 代理一致。
- **Cookie / 登录态**：`cookies`（Netscape/curl 格式文件，任务开始时读入**任务私有** cookie jar）与 `saveCookies`（任务结束时把本次见到的 Cookie 原子写回，0600）；重定向/子请求按 cookie 域规则自动携带，跨 host 不泄漏；浏览器 Cookie 导入由插件/宿主侧完成，内核不读取浏览器数据库。
- **压缩编码**：非 Range 的文本/清单/小文件请求自动协商并解压 `gzip`/`br`/`zstd`（多层编码按列表顺序解码）；Range 分段仍强制 identity；单流下载遇到无视协商的压缩响应也会自动解压（总大小以解压后为准）。
- **解析器**：`resolver: auto|ytdlp|js|command|none`；支持视频页、播放列表（`playlist`）、网盘分享（`netdisk`）、FTP 目录树、HTTP 同 host 递归；JS 解析脚本默认由内置 **goja** 沙箱执行（不需要外部 Node.js），`jsRuntime: auto|goja|node` 可选。
- **下载后处理**：`autoExtract`（zip/7z/rar/tar*，防 Zip Slip/符号链接）、`extractDir`/`extractDelete`、`category`/`autoClassify`、`postScript`（文件路径作 argv[1] + `TTS_*` 环境变量，不经 shell）、`webhooks`。
- **BT 管理**：`trackers[]`、`trackerSubscriptions[]`、`autoSeed`、`seedOnly`、`seedName`、`btUpload`；`BTTaskInfo` 与 NDJSON `btstats` op（`detail=true` 附 peer/分片明细）。
- **运行时开关**：`tts-kernel config` 与 MCP `config` 支持 `get/set/unset/toggle/reset`，持久化到 `stateDir/settings.json`。
- **安全**：SSRF 防护（**默认关闭**，`blockPrivateNetwork` / `--block-private` 可启用：阻止内网/回环/链路本地/云元数据，覆盖 HTTP 重定向、HLS/DASH 分片、Metalink 镜像、FTP/FTPS/SFTP 目标与 Webhook 回调及其重定向；启用后 `allowPrivateNetwork` / `--allow-private` 显式放行）、HTML/分享页拒绝、路径/文件名清洗、白名单 fail-closed 且按**真实路径**校验（解析目标目录及所有已存在父目录的符号链接）、符号链接拒绝、解压安全、跨主机敏感头剥离、aria2 RPC 加固（非回环监听必须 secret，不再用 Host 头做访问控制）。使用代理时最终目标由代理解析，本地 SSRF 检查不能保证代理侧解析结果，严格模式请自行确认代理可信。
- **入口**：CLI、NDJSON `serve`、MCP stdio、aria2 JSON-RPC 兼容层；MCP/NDJSON 可按需启停 aria2 端点。

## HTTP/3（QUIC）

- **显式开启**：`httpMode: "h3"`（CLI `--http3`、插件/NDJSON/MCP 的 `httpMode`、`tts-kernel config set httpMode h3`）；`auto` 仍只在 H1/H2 间测速选择，不会默认走 QUIC。
- **适用条件**：仅 `https://`、未配置代理、服务端支持 HTTP/3；否则自动回退 HTTP/1.1（`http2: true` 时回退 HTTP/2）。
- **多连接**：`h3` 模式下默认每 host 并行 `min(4, connections)` 条 QUIC 连接（独立 cwnd/丢包恢复/流控窗口，共享 UDP socket 与失败缓存）；`h3Connections: 1` 关闭多连接，`2..16` 显式指定。多连接用于弱网丢包隔离，代价是握手与服务端连接数。
- **调优默认关闭**：`h3CongestionControl`（`newreno`/`prague`，quic-go 无 BBR）、`h3MaxStreamWindow`、`h3MaxConnWindow` 不设置即为默认（NewReno + quic-go 默认 6MiB/15MiB 窗口）；下载吞吐主要由服务端拥塞控制决定。
- **弱网容错**：某 host 的 QUIC 握手/请求失败后 5 分钟内直接走 TCP 回退，不再每个分片都等握手超时；`appliedHttpMode` / `probe.httpProto` 记录实际使用的协议（`h3`/`h2`/`h1`），可据此判断是否真的走成 QUIC。
- **安全**：与 H1/H2 共用 SSRF 策略（逐请求检查 + 拨号时只连校验通过的 IP，防 DNS 重绑定）；配置代理时不启用 h3（避免绕过代理直连）；TLS 1.3 + 系统根证书默认校验。
- 详见 [docs/HTTP3.md](docs/HTTP3.md)。

## v0.6.2 更新摘要

- **HTTP/3（QUIC）**：`httpMode: "h3"` / `--http3`；每 host 多 QUIC 连接池（默认 `min(4, connections)`，`h3Connections` 可调 1–16）、可选拥塞控制/流控窗口调优（默认关闭）；QUIC 失败自动回退 h1/h2 并缓存 host 失败 5 分钟；HTTPS-only、配代理不启用；`appliedHttpMode`/`probe.httpProto` 显示实际协议。详见 [docs/HTTP3.md](docs/HTTP3.md)。
- **代理 / 登录态 / 压缩**：`proxy` 支持 SOCKS5/SOCKS5H（含认证）；`cookies`/`saveCookies`（Netscape 文件、任务私有 jar、0600 原子写回）；非 Range 自动协商解压 `gzip`/`br`/`zstd`（多层按列表顺序）。
- **TLS / 认证**：`tlsCAFile`、`tlsClientCert`/`tlsClientKey`（mTLS）、`tlsInsecureSkipVerify`、`netrc`/`netrcFile`；`digestAuth`（401 Digest challenge 自动重试，MD5/MD5-sess/SHA-256/SHA-256-sess，qop=auth）；`ntlmAuth`（NTLMv2 握手，基于 go-ntlmssp，仅 NTLMv2）。
- **镜像 / 媒体**：`stripeMirrors` 多源条带化（分片轮询 + EWMA 吞吐/失败降权 + ETag 不一致剔除）；`subtitles`（HLS/DASH 字幕 → `<name>.<lang>.vtt`）；`audioLang`（DASH 音轨语言）；HLS/DASH 拼接改为预分配输出 + 分片并发 pwrite（完成判断仍按分片不按大小）。
- **远程控制 / 会话**：aria2 `saveSession`/`--save-session`/`--input-file`（input-file 格式往返）；aria2 WebSocket `ws://…/jsonrpc`；aria2 XML-RPC `POST /rpc`（string/i4/int/boolean/double/base64/array/struct、`<fault>`）；MCP HTTP/SSE（`mcp --http`，`/sse` + `/messages` + `/health`，仅回环）；MCP `extensions` 工具（list/install/uninstall/test/validate，持久化 `<stateDir>/extensions.json`，启动自动加载）。
- **调度**：`startAt` 定时开始；`scheduleWindows` 分时计划（本地时间窗 `[{start,end,days,rate,pause}]`，窗口内限速或暂停、窗口外恢复基础全局限速，跨午夜按开始日判断，手动暂停/取消优先）；`serve --schedule-windows`、MCP `config`、插件配置接入。
- **修复**：FTP 多连接续传校验 `.part` 缺失/截断（预分配后不能按大小判完成，避免跳过已完成分片写出稀疏损坏文件）；NDJSON `optionsAllowedFields` 补齐 `digestAuth`/`ntlmAuth` 并加反射漂移测试；XML-RPC `addUri` 测试等待任务完成消除 TempDir 清理 flake。
- 兼容性：NDJSON `api` 仍为 2、`minPlugin` 仍为 `0.6.0`；插件 0.6.2 默认 pin `v0.6.2`。完整说明见 [发布页](docs/RELEASE_PAGE.md)。

## v0.6.1 更新摘要（历史）

- **测速与计时**：H1/H2 自动测速仅对 HTTPS 且 ≥32MiB 的冷缓存文件执行，同一 host 结论缓存 30 分钟（上限 256 项）；小文件跳过测速（有缓存结论时复用）；`http→https` 302 大文件按跟随重定向后的最终 URL 测速；自动选择只写 `appliedHttpMode`，不再持久化 `httpMode`；两路测速都失败时跳过而非固化回退 H1；计时拆分为 `probeMs`（HTTP 探测/测速）与 `downloadMs`（内核直接计时的纯传输阶段），每次运行清零并在非 HTTP 协议下正确归零。
- **安全**：`relDir` 拼出的子目录在 `add` 与 FTP 落盘前做真实路径白名单 + 无符号链接链校验（堵住绕过 `--allow-dir` 写出文件）；FTP 目录树与 HTTP 递归解析继承引擎级 SSRF 开关；`RunPostProcess` 尊重任务 `blockPrivateNetwork`；Webhook Transport 克隆 `DefaultTransport`（保留环境代理）并在结束后关闭空闲连接，`allowLoopback` 仅在 `allowPrivate` 时开启；未设 secret 的回环 aria2 RPC 拒绝非回环 `Host` 与 `Sec-Fetch-Site: cross-site`（防浏览器 DNS rebinding），配置 secret 后鉴权只认 token；`setdir` 先校验白名单再建目录，空 `dir` 重置同样校验；`RealPath` 对 `ELOOP` 等非 `NotExist` 错误 fail-closed。
- **修复**：`h2Prefs` 缓存严格不超过 256 项（过期清理后仍满则淘汰最旧）；`Task.ProbeMs` / `Task.DownloadMs` / `Task.AppliedHTTPMode` 随任务快照返回；完整说明见 [发布页](docs/RELEASE_PAGE.md)。
- v0.6.0 引入的 MCP stdio、aria2 RPC 按需启停、Resolver（含 goja 沙箱）、下载后处理、DASH/HLS 流式、BT 管理、`config` 运行时开关等能力保持不变，接口兼容 0.6.0 插件。

## 接口与命令

```bash
tts-kernel fetch <url> [选项]          # 下载一个直链
tts-kernel serve [选项]                # NDJSON over stdio（插件使用；可按需 rpc-start）
tts-kernel mcp [选项]                  # MCP stdio（独立入口；--http 127.0.0.1:8090 可走 HTTP/SSE；可用 rpc 工具启停 aria2 RPC）
tts-kernel rpc [选项]                  # aria2 JSON-RPC 兼容层（HTTP /jsonrpc；--save-session/--input-file 会话）
tts-kernel detect <url> [--http-mode auto|h1|h2|h3]  # 协议探测（JSON：协议/大小/Range/ETag/文件名/httpProto）
tts-kernel resolve <url> [选项]        # 只解析（yt-dlp / JS / 命令 / FTP 目录树 / 网页递归）
tts-kernel protocols                   # 列出协议支持状态
tts-kernel extensions                  # 列出已注册扩展（--extension 加载清单）
tts-kernel config [--state DIR] <get|set|unset|toggle|reset> [key] [value]
tts-kernel dir [目录]                  # 查看/设置默认下载目录（Android 默认 /storage/emulated/0/Download）
tts-kernel version
```

- **NDJSON `serve` op**：`add`、`list`、`pause`、`resume`、`cancel`、`retry`、`remove`、`limit`、`resolve`、`getdir`、`setdir`、`version`、`btstats`、`extensions`、`register`、`unregister`、`rpc-start`、`rpc-status`、`rpc-stop`、`shutdown`；事件 `progress`/`state`/`added`/`ok`/`error`/`resolved`/`version`/`rpc`；请求带 `rid` 时回执回显。
- **MCP 工具**：`download`、`status`、`wait`、`control`、`probe`、`resolve`、`bt`、`verify`、`extensions`（list/install/uninstall/test/validate，安装持久化到 `<stateDir>/extensions.json`）、`protocols`、`config`、`rpc`；别名 `chunk_download*`、`list`、`settings`、`aria2`。
- **aria2 JSON-RPC**：支持 HTTP、**WebSocket**（`ws://…/jsonrpc`）与 **XML-RPC**（`POST /rpc`）；`addUri`/`addTorrent`/`addMetalink`/`tellStatus`/`tellActive`/`tellWaiting`/`tellStopped`/`pause`/`unpause`/`remove`/`getGlobalStat`/`changeGlobalOption`/`system.multicall` 等；默认 `127.0.0.1:6800/jsonrpc`。
- **定时开始**：`startAt`（Unix 毫秒；CLI `--start-at` 支持 Unix 秒/毫秒、RFC3339 或 `10m` 这类时长）：到点前任务保持 `queued`，到点自动开始；`--resume`/手动 resume 也遵守该时间。
- **分时计划**：`scheduleWindows` 设置（本地时间窗数组 `[{start,end,days,rate,pause}]`；`config set scheduleWindows '[...]'`、MCP `config` 或 `serve --schedule-windows`）：窗口内限速或暂停（暂停时排队任务不启动、运行中任务暂停），窗口外恢复基础全局限速；跨午夜 `end <= start`、`days` 按开始日判断；用户手动暂停/取消不会被窗口结束自动恢复。
- **DASH 音轨**：`audioLang`（空=最高码率；如 `zh`/`en`，前缀匹配 `zh-Hans`）；不存在的语言回退最高码率。
- **字幕**：HLS/DASH 传 `subtitles`（`all` 或逗号分隔语言码如 `zh,en`）下载字幕轨到 `<name>.<lang>.vtt`（合并 WebVTT 分片、只保留一个 WEBVTT 头；失败记录到 `postStatus` 不中断主下载）。
- **配置 key**：`allowPrivateNetwork`、`blockPrivateNetwork`、`allowHTML`、`maxConcurrent`、`globalRate`、`hostLimit`、`connections`、`minSegmentSize`、`httpMode`、`muxMode`、`proxy`（http/https/socks5/socks5h）、`autoProxy`、`resolver`、`jsRuntime`、`githubMirrorAuto`、`verifyResume`、`fsync`、`autoExtract`、`autoClassify`、`autoSeed`、`btUpload`、`ftpsInsecure`、`autoMirror`、`githubMirror`、`category`。

完整接口与选项见 [BUILDING.md](docs/BUILDING.md)、[mcp.md](docs/mcp.md)、[aria2-rpc.md](docs/aria2-rpc.md)、[ndjson-protocol.md](docs/ndjson-protocol.md)。

## 构建 / 运行

```bash
go build -trimpath -ldflags "-s -w" -o tts-kernel .
./tts-kernel version && ./tts-kernel protocols
./tts-kernel fetch "https://example.com/file.zip" --dir ./downloads --conn 16
```

Android（CGO / bionic DNS；需要 Android NDK）：

```bash
./scripts/build-android.sh --abi arm64-v8a --out tts-kernel-android-arm64
```

也支持 `--abi armeabi-v7a|x86_64|x86`（对应 `GOARCH=arm|amd64|386`；`x86_64` 输出 `tts-kernel-android-amd64`）。

### 默认下载目录与修改接口

- **Android 版默认下载目录**：`/storage/emulated/0/Download/`（其它平台仍为当前目录 `.`）。
- 修改默认下载位置（优先级从高到低）：
  1. 单次参数：`tts-kernel fetch <url> --dir <目录>`；`tts-kernel serve --dir <目录>`（之后未指定 `options.dir` 的任务都用它）
  2. 环境变量：`TTS_DIR=<目录>`（兼容旧 `DSH_DL_DIR`）（fetch / serve 都生效）
  3. 持久化配置：`tts-kernel dir <目录>`（写入 `<stateDir>/config.json`；可用 `TTS_CONFIG=<文件>` 指定配置路径（兼容旧 `DSH_DL_CONFIG`））
     - `tts-kernel dir`：查看当前默认下载目录；`tts-kernel dir --json` 输出 `{"dir":"...","source":"..."}`
     - `tts-kernel dir --set <目录>`：同上（等价于 `tts-kernel dir <目录>`）
     - `tts-kernel dir --reset`：清除已保存的设置，恢复平台默认目录
  4. 平台默认：Android → `/storage/emulated/0/Download/`；其它平台 → `.`
- **目录白名单约束（供宿主插件调用）**：`serve --allow-dir <目录>`（可重复）会把 `serve` 的默认目录、`setdir` 以及未显式指定 `options.dir` 的 `add` 限制在这些目录内（词法路径与 realpath 都必须在白名单内）。不传 `--allow-dir` 时独立运行模式不受限。插件 `dsh-chunk-download` 会自动传入 `--dir` / `--allow-dir`（可用配置 `passAllowDir: false` 关闭 allow-dir）。
- **NDJSON serve 接口**（供其他生态/宿主程序调用）：
  - `{"op":"getdir"}` → `{"ev":"dir","dir":"...","source":"..."}`
  - `{"op":"setdir","dir":"/path"}` → 设置并持久化默认下载目录，之后未带 `options.dir` 的 `add` 使用它；
    `{"op":"setdir","dir":""}` 清除设置并恢复平台默认
- **Go 库接口**：`engine.Config{DefaultDir: "..."}`；运行时可用 `eng.SetDefaultDir(dir)` / `eng.DefaultDir()`。
- Android 上若 `HOME` 未设置或为 `/`（如 adb shell），状态/配置目录回退到 `/sdcard/.dsh/tts-kernel`。

完整分层构建、平台矩阵、踩过的坑见 [BUILDING.md](docs/BUILDING.md)。

## 预编译二进制（GitHub Releases）

除 Android 版使用 CGO 解析器外，其余为 `CGO_ENABLED=0` 静态二进制，`-trimpath -s -w`：

| 平台 | 资产 |
| --- | --- |
| Linux arm64 / amd64 | `tts-kernel-linux-arm64` / `tts-kernel-linux-amd64` |
| Linux 386 / x86 | `tts-kernel-linux-386` |
| macOS arm64 / amd64 | `tts-kernel-darwin-arm64` / `tts-kernel-darwin-amd64` |
| Windows amd64 | `tts-kernel-windows-amd64.exe` |
| Windows 386 / x86 | `tts-kernel-windows-386.exe` |
| Android arm64-v8a | `tts-kernel-android-arm64` |
| Android x86_64（`GOOS=android GOARCH=amd64`，CGO/bionic 解析器；供模拟器/非 DSH 生态使用） | `tts-kernel-android-amd64` |

下载地址形如 `https://github.com/CXk253-chenxing/tts-kernel/releases/latest/download/tts-kernel-linux-amd64`。配套插件会自动下载并缓存到 `~/.dsh/chunk-download/bin/<platform>/tts-kernel`；也可手动放到 `PATH` 或配置 `kernel` / `TTS_KERNEL`。

## 测试

```bash
gofmt -l .
go vet ./...
go test -count=1 ./...
# 可选：Rust 工具路径
TTS_RUST_TOOL=../dsh-chunk-download/bin/linux-arm64/dsh-dl-rs go test -count=1 ./...
# 可选：真实 ED2K 链接（未设置时 TestE2EED2K 跳过）
DSH_E2E_ED2K_LINK='ed2k://...' go test -count=1 -run TestE2EED2K ./...
```

本次发布验证（2026-12-30）：`go test -count=1 ./...` **171** 个测试全绿，全协议 e2e **16/16**，`gofmt` / `go vet` 通过；9 个 `tts-kernel-*` 资产全部构建并通过 `SHA256SUMS` 校验。详见 [发布页](docs/RELEASE_PAGE.md)。

## 参考与致谢

- [YunX（云析）](https://github.com/CYQawa/YunX) — 最初的灵感来源
- [Gopeed](https://github.com/GopeedLab/gopeed) / [goed2k](https://github.com/monkeyWie/goed2k)（MIT）— ED2K 客户端
- [anacrolix/torrent](https://github.com/anacrolix/torrent)（MPL-2.0）— BitTorrent
- [jlaffaye/ftp](https://github.com/jlaffaye/ftp)、[pkg/sftp](https://github.com/pkg/sftp) — FTP / SFTP
- [reqwest](https://github.com/seanmonstar/reqwest)、RustCrypto（md-5 / sha1 / sha2）— Rust 工具
- DEEPSEEK_HARNESS / DSH — 插件机制与运行环境

## 许可

**MIT**（见 `LICENSE`）。第三方库保持各自许可：`goed2k`（MIT）、`jlaffaye/ftp`（BSD）、`pkg/sftp`（BSD）、`anacrolix/torrent`（MPL-2.0，库依赖）、`golang.org/x/*`（BSD）。
