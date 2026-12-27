# 下一版 Release 说明草稿（内核）

> 状态：本地准备，未推送、未打 tag、未发 Release；分支合并/发布留到发布时。  
> 当前本地版本：`0.6.0`（如发布时改为其它版本，替换标题/版本号即可）。

```markdown
# v0.6.0 · TTS Kernel：Resolver / 后处理 / MCP / 安全加固

## 新增
- Resolver 解析层：`auto|ytdlp|js|command|none`；支持视频页、播放列表、网盘分享、FTP 目录树、HTTP 递归；`resolve` op / `tts-kernel resolve` 只解析不下载。
- 内置 goja JS 沙箱：默认不依赖 Node；仅 console/process.argv/process.env.TTS_RESOLVER_URL/exit/stdout/stderr；独立子进程 + 超时/栈/输出/内存限制；Node API 返回 `NEED_NODE`。
- 扩展/功能注册通道：`extensions`/`register`/`unregister`、scheme resolver、`download.completed|failed` hooks、`--extension`/`TTS_EXTENSIONS`。
- 下载后处理：`autoExtract`、`extractDir`/`extractDelete`、`category`/`autoClassify`、`postScript`、`webhooks`。
- BT 增强：自定义 tracker、tracker 订阅、`autoSeed`/`seedOnly`、`btstats`。
- FTP 目录树 + FTPES；GitHub 镜像；DASH A/V muxer：`auto` 按输入大小自动选择（< 8MiB 纯 Go `mp4ff` 优先，≥ 8MiB Rust `dsh-dl-rs mux` 流式优先，只存 sample 元数据、峰值内存恒定约 3MB），失败回退另一条内置路径与 ffmpeg。
- Rust 工具 `dsh-dl-rs` 性能优化：`opt-level=3` + aarch64 启用 `sha2` asm（SHA-256 512MiB 172 → 1013 MB/s）+ AES 解密改整块 ILP（32MiB 分片 214 → 479 MB/s）。
- HLS 分片流式下载 / 流式 AES-128 解密：分片边下载边写盘；AES-128 统一 Go 流式解密（ARMv8 硬件 AES，4–48MiB 分片 507–574 MB/s；Rust `dsh-dl-rs decrypt` 优化后 230–479 MB/s 仍不及 Go，保留供显式/测试使用），不再把单段最多 64MiB 读入内存。
- **MCP stdio 服务**：`tts-kernel mcp`（JSON-RPC 2.0；`initialize`/`tools/list`/`tools/call`；工具 `download/status/wait/control/probe/resolve/bt/verify/extensions/protocols/config/rpc`，兼容 `chunk_download*` 别名）。
- **aria2 RPC 运行时启停**：MCP `rpc` 工具（别名 `aria2`/`chunk_download_rpc`）与 NDJSON `rpc-start`/`rpc-status`/`rpc-stop` 可按需启停 aria2 JSON-RPC 兼容端点（默认 `127.0.0.1:6800`，支持 `:0`）；非回环监听必须提供 `secret`（fail-closed），回执只回 `secretSet`；端点共享当前进程引擎与任务。独立 `tts-kernel rpc` 子命令保留。
- NDJSON `version` op（版本/协议 API 握手）。

## 新增 / 性能
- **CLI/MCP 运行时开关**：`tts-kernel config` 与 MCP `config` 工具（别名 `settings`/`chunk_download_config`）支持 get/set/unset/toggle/reset，持久化到 `stateDir/settings.json`（CLI 的 `--state` 可写在动作/参数前后任意位置）；覆盖 `allowPrivateNetwork`、`allowHTML`、`maxConcurrent`、`globalRate`、`hostLimit`、`connections`、`minSegmentSize`、`httpMode`、`muxMode`、`proxy`、`autoProxy`、`resolver`、`jsRuntime`、`githubMirrorAuto`、`verifyResume`、`fsync`、`autoExtract`、`autoClassify`、`autoSeed`、`btUpload`、`ftpsInsecure`、`autoMirror`、`githubMirror`、`category`。
- FTP 多连接分片下载：每 worker 独立控制连接 + `REST` 偏移，段进度持久化/可续传，`REST` 不支持回退单连接。
- HTTP 分片读路径：64KiB→256KiB 读缓冲、不限速令牌桶无锁快路径、进度批量落账（1MiB/100ms，完成同锁提交并按 SegmentTotal 截断），减少系统调用与锁竞争；默认 16 连接多占约 4MiB 读缓冲。
- HTTP 启动/连接：主源与镜像并发探测（最多 8 并发，Metalink/GitHub 镜像不再逐个累加 RTT）；client/Transport 按安全键跨任务复用；Transport ReadBufferSize 256KiB；H1/H2 采样按文件大小降至 32/64/128KiB；默认 minSegmentSize 512KiB。
- DASH：分片流式写盘（并发上限 16）；视频/音频双轨并行下载（3:1 连接拆分）；去掉中间文件 fsync。
- HLS：并发上限 16；AES-128 统一 Go 流式解密（ARMv8 硬件 AES 实测 4–48MiB 分片 507–574 MB/s；Rust `decrypt` 整块 ILP 优化后 230–479 MB/s，保留但不再用于大分片）。
- FTP/SFTP：1MiB 缓冲 + 批量进度；SFTP 使用 `File.WriteTo` 并发预读（最多 64 个在途请求）。
- BT/ED2K：BT 单种连接 80 / 半开 40 / 未验证缓冲 128MiB / 拨号 50/s；ED2K 会话连接 50 / peer 池 300 / 每秒连接 20。

## 修复 / 安全
- SSRF 防护：默认拒绝私网/回环/链路本地/云元数据/CGNAT；覆盖重定向、HLS/DASH 分片、Metalink 镜像；拨号按解析 IP 防 DNS 重绑定；`--allow-private` / `allowPrivateNetwork` 显式放行（回环源任务默认允许回环）。
- 分享页 HTML 防误下：已知网盘/视频分享页未解析出直链且返回 HTML 时任务失败并提示 yt-dlp/解析脚本；支持 Range 206 与 gzip HTML 识别；`allowHTML` 显式放行；`.html/.htm` 链接视为要网页。
- Content-Disposition：支持 `filename*=ISO-8859-1''...`（UTF-8/Latin-1/CP1252）与 MIME encoded-word。
- 单流 `Content-Encoding: gzip` 自动解压；Range+gzip 强制单流。
- `--allow-dir` fail-closed（显式配置但全空/非法时启动失败）。
- SFTP 默认校验 `~/.ssh/known_hosts`（缺失即拒绝，仅 `sshInsecureIgnoreHostKey` 跳过）。
- 解压安全：拒绝覆盖已有文件、符号链接祖先、Zip Slip、绝对/越界链接；条目上限 20000；tar 仅允许包内安全相对链接。
- 后处理 `postProcessing` 不算终态；`remove`/`saveState` 竞态、BT 完成落盘竞态、扩展清单原子加载、NDJSON 长操作并发上限 8、任务上限 20000。
- Android：CGO/bionic 二进制；goja 沙箱 `RLIMIT_AS` 按当前 VmSize+1GiB（固定 4GiB 会导致 `cannot allocate memory`）。
- aria2 RPC 加固：回环 Origin、非回环 Host 需 `--rpc-secret`、JSONP 回调名校验。
- goja 沙箱进程隔离；ED2K/路径符号链接检查；敏感头关键词统一匹配 + 跨域/降级剥离。

## 附件
| 附件 | 内容 |
| --- | --- |
| `tts-kernel-linux-arm64` / `tts-kernel-linux-amd64` / `tts-kernel-linux-386` | Linux 静态二进制 |
| `tts-kernel-darwin-arm64` / `tts-kernel-darwin-amd64` | macOS 二进制 |
| `tts-kernel-windows-amd64.exe` / `tts-kernel-windows-386.exe` | Windows 二进制 |
| `tts-kernel-android-arm64` | Android arm64（CGO/bionic DNS；供非 DSH 生态） |
| `SHA256SUMS` | 所有资产 SHA-256（插件强制校验；缺失/不匹配默认拒绝） |

## 验证
- `go vet ./...`、`go test -count=1 ./...` 全绿（含 e2e 16/16、MCP 用例；`TestE2EED2K` 需 `DSH_E2E_ED2K_LINK`）
- 插件 `npm test` 51 项（50 pass / 1 可选跳过）
- 安全攻击 `node scripts/security-attack.mjs` 24/24
- Android 内置二进制实测可响应 `version` / MCP `initialize` / `tools/list`

## 升级注意
- 默认开启 SSRF/HTML 拦截：局域网/NAS HTTP 源需 `--allow-private` 或 `allowPrivateNetwork: true`；下载网页需 `allowHTML: true` 或 `.html/.htm` 链接。
- SFTP 默认要求 `known_hosts`；旧环境无该文件时会失败，需配置 `sshHostKey`/`sshKnownHosts` 或显式 `sshInsecureIgnoreHostKey`。
- 插件仍走 NDJSON `serve`；MCP 是独立入口，不影响插件。
```
