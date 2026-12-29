# v0.6.1 · TTS Kernel

**Tread The Sky** — 多协议下载内核（Go 单二进制；sidecar / NDJSON over stdio / MCP stdio / aria2 JSON-RPC 兼容层）。为 [dsh-chunk-download](https://github.com/CXk253-chenxing/dsh-chunk-download) 提供下载能力，也可作为独立 CLI 或供其他生态调用。

> 本文档是发布页正文，可直接用于 GitHub Release。构建与接手见 [BUILDING.md](BUILDING.md)。

## 命名

- 仓库 / 可执行文件 / 发布资产：`tts-kernel` / `tts-kernel` / `tts-kernel-*`。
- Rust 辅助工具 `dsh-dl-rs` 保留原名（不是内核二进制）。
- **v0.6.0 起新 Release 只上传 `tts-kernel-*` 资产，不再上传旧 `dsh-dl-*` 别名**；v0.5.5 及之前的历史 Release 保留旧别名，旧插件仍可下载。

## 本次更新（相对于 v0.6.0）

### 测速与计时

- **小文件不再被 H1/H2 测速拖慢**：自动测速只对 HTTPS 且 ≥32MiB（`http2ProbeMinSize`）的冷缓存文件执行；同一 host 的结论缓存 30 分钟（`http2ProbeTTL`），小文件在已有缓存结论时复用、否则直接跳过测速。
- **测速结论不再被固化**：自动选择结果只写入展示字段 `AppliedHTTPMode`（任务快照的 `appliedHttpMode`），不再写回持久化的 `Options.HTTPMode`；Retry / Resume / 重启后会重新判断。
- **两路测速都失败时不固化**：`decided=false` 时本轮沿用默认 H1 但不缓存、不写死；`h2Prefs` 缓存严格不超过 256 项（过期清理后仍满时淘汰最旧项）。
- **重定向后的 HTTPS 测速**：`http://` 经 302 跳转到 `https://` 的大文件按跟随重定向后的最终 URL 测速。
- **计时拆分**：`probeMs` 记录最近一次运行的 HTTP 探测/测速阶段耗时；`downloadMs` 由内核直接计时纯传输阶段（不含探测、文件准备/续传哈希校验、排队/暂停间隔与后处理）；每次运行清零，非 HTTP 协议下正确归零。任务快照新增 `probeMs`、`downloadMs`、`appliedHttpMode`。

### 安全

- **`relDir` 白名单绕过修复**：`Options.RelDir` 拼出的子目录在 `add` 阶段与 FTP 落盘前都会执行 `SafeSubDir` + `CheckAllowedDir`（真实路径白名单）+ `checkNoSymlinkChain` 校验，先检查再 `MkdirAll`，不能再通过 `relDir` 写出 `--allow-dir` 白名单之外的文件。
- **解析阶段继承 SSRF 开关**：FTP 目录树与 HTTP 递归解析传入当前引擎实例，`serve --block-private` 下 `resolve` 不再丢失引擎级 `blockPrivateNetwork` 配置去连接内网 FTP/HTTP。
- **后处理策略一致**：导出的 `RunPostProcess` 读取任务 `Options.BlockPrivateNetwork` 决定 Webhook/脚本 URL 策略。
- **Webhook 请求加固**：Transport 改为克隆 `DefaultTransport`（保留环境代理、超时与 HTTP/2 默认值）并在结束后 `CloseIdleConnections`，消除每次新建裸 Transport 造成的连接/goroutine 泄漏；`allowLoopback` 仅在 `allowPrivate` 时开启，回环源任务不能再拿任意本地端口当回调跳板。
- **aria2 RPC**：未设 secret 的回环监听拒绝非回环 `Host` 与 `Sec-Fetch-Site: cross-site`（防浏览器 DNS rebinding 经无 `Origin` 的 GET/JSONP 执行并跨域读结果）；配置 secret 时鉴权只认 token、与 `Host` 无关；`rpcListenIsLoopback` 统一大小写、IPv6 zone 与空值处理。
- **`setdir`**：先按白名单校验真实路径再创建目录；空 `dir` 重置默认目录同样校验白名单，拒绝时不改 saved 配置与运行状态。
- **`RealPath`**：对符号链接环（`ELOOP`）等非 `NotExist` 错误 fail-closed 拒绝。

### 修复与兼容性

- `h2Prefs` 缓存容量严格封顶 256（过期清理后仍满则淘汰最旧项）。
- NDJSON 协议 `api` 仍为 2、`minPlugin` 仍为 `0.6.0`；0.6.0 插件可继续使用 0.6.1 内核；插件 0.6.1 默认 pin `v0.6.1`（同 0.6 系列、不低于 `v0.6.1` 的内核都接受）。
- 补充 `relDir` 逃逸、引擎级 FTP 树 SSRF、`RunPostProcess` 开关、DNS rebinding、`setdir` 副作用、符号链接环、测速结论不固化、302 测速、双路失败不缓存等回归测试。

## 功能概览（v0.6.0 引入，v0.6.1 沿用）

- **MCP stdio 服务**：`tts-kernel mcp` 提供 MCP（JSON-RPC 2.0 over stdio），`initialize` / `tools/list` / `tools/call`；工具 `download`、`status`、`wait`、`control`、`probe`、`resolve`、`bt`、`verify`、`extensions`、`protocols`、`config`、`rpc`；兼容 `chunk_download*` 别名。与插件使用的 NDJSON `serve` 相互独立。
- **aria2 JSON-RPC 按需启停**：MCP `rpc` 工具与 NDJSON `rpc-start` / `rpc-status` / `rpc-stop` 可在运行中启动/停止 aria2 兼容端点（默认 `127.0.0.1:6800`，`listen` 支持 `:0`）；非回环监听强制要求 `secret`，回执只回 `secretSet`；端点共享当前进程的引擎与任务。独立 `tts-kernel rpc` 子命令保留。
- **Resolver 解析接口**：`resolver: auto|ytdlp|js|command|none`，配合 `resolverPath` / `resolverScript` / `resolverCommand` / `resolverArgs`；支持视频页、播放列表（`playlist`）、网盘分享（`netdisk`）、FTP 目录树、HTTP 同 host 递归。JS 解析脚本默认由内置 **goja** 沙箱执行（不需要外部 Node.js；仅 `console` 与极简 `process.argv` / `process.env.TTS_RESOLVER_URL`，无 require/fs/网络/定时器，带超时与输出上限）；`jsRuntime: auto|goja|node` 可选。`tts-kernel resolve` 与 NDJSON `resolve` 可只解析不下载。
- **下载后处理**：`autoExtract`（zip/7z/rar/tar/tar.gz/tgz/tar.bz2/tar.xz/gz，防 Zip Slip / 符号链接 / 覆盖已有文件 / 条目数上限）、`extractDir` / `extractDelete`、`category` / `autoClassify`、`postScript`（文件路径作 argv[1] + `TTS_*` 环境变量，不经 shell）、`webhooks[]`（完成后 POST JSON）；任务新增 `extractedDir` / `postStatus` / `seeding` / `seedingDone`。
- **BT 管理**：`trackers[]` 自定义 tracker、`trackerSubscriptions[]`（文本/JSON/bencode 自动拉取合并）、`autoSeed`（完成后转后台做种）、`seedOnly`、`seedName`、`btUpload`；`BTTaskInfo`（tracker/peer/分片/流量/分享率/做种状态）与 NDJSON `btstats` op（`detail=true` 附明细）。
- **FTP / FTPES / SFTP 增强**：FTP 多连接分片（每 worker 独立控制连接 + `REST` 偏移，段进度持久化可续传；不支持 `REST` 回退单连接）；FTP 目录树 + `ftps://` / `ftpes://`（显式 AUTH TLS + PROT P，`ftpsInsecure` 跳过证书校验）；SFTP 默认校验主机密钥（`~/.ssh/known_hosts`，缺失即拒绝，仅 `sshInsecureIgnoreHostKey` 跳过）；SFTP `File.WriteTo` 并发预读。
- **DASH**：分片流式写盘、并发上限 16；视频/音频双轨并行（连接按 3:1 拆分）；`muxMode`（`auto`/`purego`/`ffmpeg`/`none`），`auto` 按输入大小自动选择纯 Go `mp4ff` 或 Rust `dsh-dl-rs mux`（只保存 sample 元数据，峰值内存更低），失败回退另一条内置路径，最后回退外部 ffmpeg；`purego` 只用纯 Go。
- **HLS**：VOD 与直播分片边下载边写入磁盘，不再整段（最多 64MiB）读入内存；AES-128 分片统一用 Go 流式解密（128KiB 缓冲）；Rust `dsh-dl-rs decrypt` 保留显式/测试使用；分片并发上限 16。
- **HTTP 高速路径**：256KiB 读缓冲、不限速令牌桶无锁快路径、进度按 1MiB/100ms 批量落账；主源/镜像并发探测（最多 8 个）、client/Transport 跨任务复用；默认 16 连接 / 512KiB 分片。
- **安全加固**：SSRF 防护（**默认关闭**，`blockPrivateNetwork` / `--block-private` 启用后阻止私网/回环/链路本地/云元数据/CGNAT，覆盖重定向/子请求/镜像，拨号按解析 IP 防 DNS 重绑定；启用后 `--allow-private` / `allowPrivateNetwork` 显式放行）；分享页/错误页 HTML 默认拒绝（`allowHTML` 显式放行；`.html/.htm` 链接视为明确要网页）；`--allow-dir` / `allowedDirRoots` fail-closed；文件名/路径清洗、写入前拒绝符号链接；跨主机子请求不发送敏感头、重定向上限并跨域剥离；HLS/DASH 分片数/大小/并发上限；ffmpeg 使用临时文件 + `-nostdin` + `-protocol_whitelist file,pipe`；aria2 RPC 拒绝跨站 Origin、无 secret 时拒绝非回环 Host 与跨站 `Sec-Fetch-Site`、非法 JSONP。
- **NDJSON 交互加固**：请求可带 `rid`，回执原样回显；一次请求只回一行（`add` 部分失败把 `failed`/`errors` 并入 `added`）；新增 `remove` op（彻底移除任务记录并停止后台自动做种，不删磁盘文件）；`version` op（`api`/`minPlugin`）供插件握手；`add` 每 URL 独立 90s 预算、总 100s；`--allow-dir` 全空/非法时启动失败。
- **协议与运行时**：HTTP/HTTPS（HTTP/1.1 与 HTTP/2 自动择优）、FTP/FTPS/FTPES、SFTP、Metalink（`.meta4`）、HLS、DASH、BitTorrent（`.torrent`/magnet）、ED2K（server.met + KAD）；`config` 运行时开关（get/set/unset/toggle/reset，持久化到 `stateDir/settings.json`）；扩展/功能注册通道（`extensions` / `register` / `unregister`、scheme resolver、`download.completed|failed` hooks）。

## 接口与命令

### CLI

```bash
tts-kernel fetch <url> [选项]          # 下载一个直链
tts-kernel serve [选项]                # NDJSON over stdio（插件使用；可按需 rpc-start）
tts-kernel mcp [选项]                  # MCP stdio（独立入口；可用 rpc 工具启停 aria2 RPC）
tts-kernel rpc [选项]                  # aria2 JSON-RPC 兼容层（HTTP /jsonrpc；独立进程）
tts-kernel detect <url>                # 协议探测（JSON：协议/大小/Range/ETag/文件名）
tts-kernel resolve <url> [选项]        # 只解析（yt-dlp / JS / 命令 / FTP 目录树 / 网页递归）
tts-kernel protocols                   # 列出协议支持状态
tts-kernel extensions                  # 列出已注册扩展（--extension 加载清单）
tts-kernel config [--state DIR] <get|set|unset|toggle|reset> [key] [value]
tts-kernel dir [目录]                  # 查看/设置默认下载目录（Android 默认 /storage/emulated/0/Download）
tts-kernel version
```

`fetch` 常用选项：`--dir`、`--name`、`--conn`（默认 16）、`--min-seg`（默认 512KiB）、`--rate`、`--sha256`、`--checksum`（裸 hex / `algo:hex` / SRI；md5/sha1/sha256/sha512）、`--retries`、`--state`、`--json`、`--proxy`、`--header`、`--user-agent`、`--priority`、`--max-concurrent`、`--global-rate`、`--host-limit`、`--resume`、`--verify-resume`、`--timeout`、`--cleanup-on-failure`、`--mirror-auto`、`--mirror-prefix`、`--auto-proxy`、`--bt-files`、`--seed`、`--seed-ratio`、`--seed-time`、`--bt-upload`、`--tracker`、`--tracker-sub`、`--auto-seed`、`--resolver*`、`--playlist`、`--netdisk`、`--recursive`、`--max-depth`、`--max-files`、`--include`、`--exclude`、`--ftps-insecure`、`--github-mirror`、`--github-mirror-auto`、`--mux-mode`、`--extension`、`--auto-extract`、`--extract-dir`、`--extract-delete`、`--category`、`--auto-classify`、`--post-script`、`--webhook`、`--allow-dir`、`--allow-private`、`--block-private`、`--allow-html`。

### NDJSON `serve` op

`add`、`list`、`pause`、`resume`、`cancel`、`retry`、`remove`、`limit`、`resolve`、`getdir`、`setdir`、`version`、`btstats`、`extensions`、`register`、`unregister`、`rpc-start`、`rpc-status`、`rpc-stop`、`shutdown`。

事件：`progress`、`state`、`added`、`ok`、`error`、`resolved`、`version`、`rpc`。回执在请求带 `rid` 时回显 `rid`。字段白名单与 options 白名单见 `docs/ndjson-protocol.md`。

### MCP 工具

`download`、`status`、`wait`、`control`、`probe`、`resolve`、`bt`、`verify`、`extensions`、`protocols`、`config`、`rpc`；别名 `chunk_download*`、`list`、`settings`、`aria2`。

### aria2 JSON-RPC

`aria2.getVersion`、`addUri`、`addTorrent`、`addMetalink`、`tellStatus`、`tellActive`、`tellWaiting`、`tellStopped`、`getOption`、`changeOption`、`getGlobalOption`、`changeGlobalOption`、`getGlobalStat`、`pause`/`forcePause`、`unpause`、`pauseAll`/`forcePauseAll`、`unpauseAll`、`remove`/`forceRemove`、`removeDownloadResult`、`purgeDownloadResult`、`getUris`、`getFiles`、`changePosition`、`changeUri`、`getSessionInfo`、`saveSession`、`shutdown`/`forceShutdown`、`system.multicall`、`system.listMethods`、`system.listNotifications`。

### 配置 key

`allowPrivateNetwork`、`blockPrivateNetwork`、`allowHTML`、`maxConcurrent`、`globalRate`、`hostLimit`、`connections`、`minSegmentSize`、`httpMode`、`muxMode`、`proxy`、`autoProxy`、`resolver`、`jsRuntime`、`githubMirrorAuto`、`verifyResume`、`fsync`、`autoExtract`、`autoClassify`、`autoSeed`、`btUpload`、`ftpsInsecure`、`autoMirror`、`githubMirror`、`category`。

## 安全

- **SSRF**：防护默认关闭（默认允许内网/回环）；`blockPrivateNetwork` / `--block-private` 启用后拒绝私网/回环/链路本地/云元数据/CGNAT 及重定向/子请求目标，拨号按解析 IP 校验；启用后 `--allow-private` / `allowPrivateNetwork` 显式放行；回环源任务默认允许回环。
- **HTML / 分享页**：默认拒绝非 `.html/.htm` 的 HTML 响应；`allowHTML` 显式放行；Range 206 与 gzip HTML 也能识别。
- **路径**：文件名只接受纯文件名；目录白名单 fail-closed 且按真实路径校验（解析目标目录及所有已存在父目录的符号链接）；`relDir` 子目录在创建前校验；写入前拒绝符号链接；`setdir` 先校验再创建目录；解压拒绝覆盖已有文件/符号链接祖先/Zip Slip/越界链接，条目数上限 20000。
- **请求与子进程**：请求头拒绝危险头与 CR/LF；跨主机子请求剥离敏感头；重定向上限 10 跳；yt-dlp/扩展拒绝 `-` 开头 URL；goja 沙箱独立子进程 + RLIMIT_AS；ffmpeg 临时文件 + 协议白名单 + `-nostdin`；Webhook Transport 复用默认配置并在结束后关闭空闲连接。
- **aria2 RPC**：回环 Origin、非回环 Host 无 secret 拒绝、无 secret 回环端点拒绝非回环 `Host` 与 `Sec-Fetch-Site: cross-site`（防 DNS rebinding）、JSONP 回调名校验、CORS 不再 `*`；MCP/NDJSON 非回环监听强制 secret。
- **状态与持久化**：状态文件 0600；原子写；后处理完成前不算终态；`remove`/`saveState` 串行化避免任务复活。

## 验证结果（2026-12-30，aarch64 Linux / Android proot）

```bash
gofmt -l .
go vet ./...
TTS_RUST_TOOL=../dsh-chunk-download/bin/linux-arm64/dsh-dl-rs go test -count=1 ./...
# 可选：真实 ED2K 链接（未设置时 TestE2EED2K 跳过）
DSH_E2E_ED2K_LINK='ed2k://...' go test -count=1 -run TestE2EED2K ./...
```

| 项目 | 结果 |
| --- | --- |
| `gofmt -l .` / `go vet ./...` | 通过（无输出 / 0 项） |
| `go test -count=1 ./...` | **171** 个测试全部通过（`tts-kernel` / `internal/aria2` / `internal/engine`） |
| 全协议 e2e | **16/16**（HTTP / Metalink / HLS / DASH / FTP / SFTP / BT / Magnet × NDJSON + aria2 RPC） |
| Rust 工具（插件仓库） | `cargo test --release` **7/7**；`cargo clippy --release` 0 warning |
| 平台构建 | 9 个 `tts-kernel-*` 资产；`linux-arm64` / `android-arm64` 直接 `version` = 0.6.1，`linux-amd64` / `linux-386` 经 qemu = 0.6.1，`android-amd64` / darwin / windows 通过 `file` 类型校验（本机无对应运行环境） |
| 附件校验 | `SHA256SUMS` 9/9 通过 |

- 全协议 e2e 用构建出的二进制分别走 NDJSON 与 aria2 RPC；BT seeder 使用临时端口并等待分片落盘后再关闭。
- 测试结果随环境变化；发布前以当前仓库输出为准。
- 本次 Release 只上传上表 9 个 `tts-kernel-*` 资产与 `SHA256SUMS`，不再上传旧 `dsh-dl-*` 别名。

## 附件

- `tts-kernel-linux-{arm64,amd64,386}`、`tts-kernel-darwin-{arm64,amd64}`、`tts-kernel-windows-{amd64,386}.exe`、`tts-kernel-android-{arm64,amd64}`
- `SHA256SUMS` — 所有内核资产的 SHA-256

## 升级注意

- 插件 0.6.1 默认 pin `v0.6.1`；0.6.0 插件可继续使用 0.6.1 内核（NDJSON `api` 仍为 2）。
- 自动测速结果只写入 `appliedHttpMode` 展示字段，不再持久化 `httpMode`；如依赖旧行为（自动测速被固化），请显式设置 `httpMode`。
- `relDir` 与 `setdir` 现在严格受 `--allow-dir` 真实路径白名单约束，此前可通过它们写到白名单之外的配置会失败。
- `serve --block-private` 下 `resolve` 的 FTP 目录树 / HTTP 递归现在也会阻止内网目标。
- 未设 secret 的回环 aria2 RPC 端点会拒绝非回环 `Host` 与跨站 `Sec-Fetch-Site` 请求；需要被远程访问请设置 `secret` 并监听非回环地址（必须带 secret）。

## 许可

**MIT**（见 `LICENSE`）。第三方库保持各自许可：`goed2k`（MIT）、`jlaffaye/ftp`（BSD）、`pkg/sftp`（BSD）、`anacrolix/torrent`（MPL-2.0，库依赖）、`golang.org/x/*`（BSD）。

## 参考与致谢

- [YunX（云析）](https://github.com/CYQawa/YunX) — 最初的灵感来源
- [Gopeed](https://github.com/GopeedLab/gopeed) / [goed2k](https://github.com/monkeyWie/goed2k) — ED2K 客户端
- [anacrolix/torrent](https://github.com/anacrolix/torrent) — BitTorrent
- [jlaffaye/ftp](https://github.com/jlaffaye/ftp)、[pkg/sftp](https://github.com/pkg/sftp) — FTP / SFTP
- [reqwest](https://github.com/seanmonstar/reqwest)、RustCrypto（md-5 / sha1 / sha2）— Rust 工具
- DEEPSEEK_HARNESS / DSH — 插件机制与运行环境
