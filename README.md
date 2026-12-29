[English](README.en.md) | 简体中文

# TTS Kernel

> **Tread The Sky** — 多协议下载内核（Go 单二进制；sidecar / NDJSON over stdio / MCP stdio / aria2 JSON-RPC 兼容层）。
> 当前版本 **v0.6.0**（对应插件 0.6.0+）。为 [dsh-chunk-download](https://github.com/CXk253-chenxing/dsh-chunk-download) 提供下载能力，也可作为独立 CLI 或供其他生态调用。

> **文档入口**：[构建与接手](docs/BUILDING.md) · [发布页](docs/RELEASE_PAGE.md) · [MCP](docs/mcp.md) · [aria2 RPC](docs/aria2-rpc.md) · [NDJSON 协议](docs/ndjson-protocol.md) · [插件仓库](https://github.com/CXk253-chenxing/dsh-chunk-download)

> **更名说明**：项目由 `dsh-dl-kernel` 更名为 **TTS Kernel**（仓库 `tts-kernel`，可执行文件 `tts-kernel`，发布资产 `tts-kernel-*`）；v0.6.0 起新 Release 只使用 `tts-kernel-*`，历史 Release（v0.5.5 及之前）保留旧 `dsh-dl-*` 别名。Rust 工具 `dsh-dl-rs` 是独立工具名，保留不变。

## 功能

- **协议**：HTTP/HTTPS（HTTP/1.1 与 HTTP/2 小样本测速自动择优）、FTP/FTPS/FTPES、SFTP、Metalink（`.meta4`）、HLS（VOD + 直播、AES-128 分片流式解密、码率选择）、DASH（SegmentTemplate/List/Base、`$Time$`、音视频双轨并行、按大小自动选择纯 Go/Rust 流式合并、ffmpeg 兜底）、BitTorrent（`.torrent`/magnet、选文件、做种、tracker 订阅）、ED2K（server.met + KAD）。
- **分片与续传**：默认 16 连接（1–64 可调）、工作窃取、断点续传、可选按段 SHA-256 校验（`verifyResume`）；FTP 多连接分段（REST 不支持时回退单连接）。
- **多源镜像**：探测延迟排序 + 故障切换；`autoMirror` 按前缀生成；`githubMirror`/`githubMirrorAuto`；Metalink 首源失败回退。
- **限速与队列**：任务级 + 全局（HTTP 系 / HLS / DASH / BT），运行中可热改；批量最多 50 条；优先级；超时/重试/失败清理。
- **解析器**：`resolver: auto|ytdlp|js|command|none`；支持视频页、播放列表（`playlist`）、网盘分享（`netdisk`）、FTP 目录树、HTTP 同 host 递归；JS 解析脚本默认由内置 **goja** 沙箱执行（不需要外部 Node.js），`jsRuntime: auto|goja|node` 可选。
- **下载后处理**：`autoExtract`（zip/7z/rar/tar*，防 Zip Slip/符号链接）、`extractDir`/`extractDelete`、`category`/`autoClassify`、`postScript`（文件路径作 argv[1] + `TTS_*` 环境变量，不经 shell）、`webhooks`。
- **BT 管理**：`trackers[]`、`trackerSubscriptions[]`、`autoSeed`、`seedOnly`、`seedName`、`btUpload`；`BTTaskInfo` 与 NDJSON `btstats` op（`detail=true` 附 peer/分片明细）。
- **运行时开关**：`tts-kernel config` 与 MCP `config` 支持 `get/set/unset/toggle/reset`，持久化到 `stateDir/settings.json`。
- **安全**：SSRF 防护（**默认关闭**，`blockPrivateNetwork` / `--block-private` 可启用：阻止内网/回环/链路本地/云元数据，覆盖 HTTP 重定向、HLS/DASH 分片、Metalink 镜像、FTP/FTPS/SFTP 目标与 Webhook 回调及其重定向；启用后 `allowPrivateNetwork` / `--allow-private` 显式放行）、HTML/分享页拒绝、路径/文件名清洗、白名单 fail-closed 且按**真实路径**校验（解析目标目录及所有已存在父目录的符号链接）、符号链接拒绝、解压安全、跨主机敏感头剥离、aria2 RPC 加固（非回环监听必须 secret，不再用 Host 头做访问控制）。使用代理时最终目标由代理解析，本地 SSRF 检查不能保证代理侧解析结果，严格模式请自行确认代理可信。
- **入口**：CLI、NDJSON `serve`、MCP stdio、aria2 JSON-RPC 兼容层；MCP/NDJSON 可按需启停 aria2 端点。

## v0.6.0 新功能摘要

- **MCP stdio 服务**：`tts-kernel mcp`（JSON-RPC 2.0 over stdio；`initialize`/`tools/list`/`tools/call`）；工具 `download`、`status`、`wait`、`control`、`probe`、`resolve`、`bt`、`verify`、`extensions`、`protocols`、`config`、`rpc`；兼容 `chunk_download*` 别名。与插件使用的 NDJSON `serve` 相互独立。
- **aria2 JSON-RPC 按需启停**：MCP `rpc` 工具与 NDJSON `rpc-start`/`rpc-status`/`rpc-stop` 可在运行中启动/停止 aria2 兼容端点（默认 `127.0.0.1:6800`，`listen` 支持 `:0`）；非回环监听强制要求 `secret`，回执只回 `secretSet`；端点共享当前进程的引擎与任务；独立 `tts-kernel rpc` 子命令保留。
- **Resolver 解析接口**：`resolver` + `resolverPath`/`resolverScript`/`resolverCommand`/`resolverArgs`；JS 默认 goja 沙箱；`tts-kernel resolve` 与 NDJSON `resolve` 可只解析不下载。
- **下载后处理**：解压/分类/脚本/webhook；任务新增 `extractedDir`/`postStatus`/`seeding`/`seedingDone`。
- **DASH**：分片流式写盘、A/V 双轨并行、`muxMode` 按输入大小自动选择纯 Go/Rust 流式合并（失败回退另一条内置路径，最后 ffmpeg）。
- **HLS**：分片流式落盘；AES-128 统一 Go 流式解密（128KiB 缓冲）；Rust `decrypt` 保留显式/测试使用。
- **HTTP 高速路径**：256KiB 读缓冲、无锁令牌桶快路径、进度批量落账、主源/镜像并发探测、client/Transport 跨任务复用、H1/H2 小样本测速（冷缓存仅 HTTPS 且 ≥32MiB 的文件测速，同一 host 结论缓存 30 分钟复用，小文件有缓存结论时也复用；http→https 302 大文件按最终 HTTPS 地址测速；自动选择结果只写 `appliedHttpMode` 不持久化 `httpMode`；内核直接计时 `downloadMs` 为纯传输阶段耗时，`probeMs` 单列 HTTP 探测耗时，探测时间不计入下载时间）、默认 16 连接 / 512KiB 分片。
- **安全加固**：SSRF（默认关闭，`blockPrivateNetwork` 启用）、HTML/分享页、`--allow-dir` fail-closed、SFTP 主机密钥、解压安全、跨主机敏感头剥离、aria2 RPC 加固、goja 子进程沙箱。
- **NDJSON 交互加固**：`rid` 回显、一次一答、`remove` op、`version` op、字段/options 白名单、长操作并发上限、任务上限。
- **协议与运行时**：FTP 目录树/FTPES、GitHub 镜像、扩展/功能注册通道、`config` 运行时开关。

完整说明见 [发布页](docs/RELEASE_PAGE.md)。

## 接口与命令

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

- **NDJSON `serve` op**：`add`、`list`、`pause`、`resume`、`cancel`、`retry`、`remove`、`limit`、`resolve`、`getdir`、`setdir`、`version`、`btstats`、`extensions`、`register`、`unregister`、`rpc-start`、`rpc-status`、`rpc-stop`、`shutdown`；事件 `progress`/`state`/`added`/`ok`/`error`/`resolved`/`version`/`rpc`；请求带 `rid` 时回执回显。
- **MCP 工具**：`download`、`status`、`wait`、`control`、`probe`、`resolve`、`bt`、`verify`、`extensions`、`protocols`、`config`、`rpc`；别名 `chunk_download*`、`list`、`settings`、`aria2`。
- **aria2 JSON-RPC**：`addUri`/`addTorrent`/`addMetalink`/`tellStatus`/`tellActive`/`tellWaiting`/`tellStopped`/`pause`/`unpause`/`remove`/`getGlobalStat`/`changeGlobalOption`/`system.multicall` 等；默认 `127.0.0.1:6800/jsonrpc`。
- **配置 key**：`allowPrivateNetwork`、`blockPrivateNetwork`、`allowHTML`、`maxConcurrent`、`globalRate`、`hostLimit`、`connections`、`minSegmentSize`、`httpMode`、`muxMode`、`proxy`、`autoProxy`、`resolver`、`jsRuntime`、`githubMirrorAuto`、`verifyResume`、`fsync`、`autoExtract`、`autoClassify`、`autoSeed`、`btUpload`、`ftpsInsecure`、`autoMirror`、`githubMirror`、`category`。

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

本次发布验证（2026-12-29）：`go test -count=1 ./...` **151** 个测试全绿，全协议 e2e **16/16**，`gofmt` / `go vet` 通过；9 个 `tts-kernel-*` 资产全部构建并通过 `SHA256SUMS` 校验。详见 [发布页](docs/RELEASE_PAGE.md)。

## 参考与致谢

- [YunX（云析）](https://github.com/CYQawa/YunX) — 最初的灵感来源
- [Gopeed](https://github.com/GopeedLab/gopeed) / [goed2k](https://github.com/monkeyWie/goed2k)（MIT）— ED2K 客户端
- [anacrolix/torrent](https://github.com/anacrolix/torrent)（MPL-2.0）— BitTorrent
- [jlaffaye/ftp](https://github.com/jlaffaye/ftp)、[pkg/sftp](https://github.com/pkg/sftp) — FTP / SFTP
- [reqwest](https://github.com/seanmonstar/reqwest)、RustCrypto（md-5 / sha1 / sha2）— Rust 工具
- DEEPSEEK_HARNESS / DSH — 插件机制与运行环境

## 许可

**MIT**（见 `LICENSE`）。第三方库保持各自许可：`goed2k`（MIT）、`jlaffaye/ftp`（BSD）、`pkg/sftp`（BSD）、`anacrolix/torrent`（MPL-2.0，库依赖）、`golang.org/x/*`（BSD）。
