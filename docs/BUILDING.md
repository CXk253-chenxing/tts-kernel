# 构建与接手说明（TTS Kernel）

> **入口**：本文档是 `tts-kernel` 的构建、验证和接手入口。先读 [0. 速查](#0-速查)，再按 [1](#1-分层总览) → [5](#5-构建矩阵) 构建；接口在 [6](#6-接口与命令)，踩坑在 [7](#7-踩过的坑)。
> 配套文档：[发布页](RELEASE_PAGE.md) · [HTTP/3](HTTP3.md) · [MCP](mcp.md) · [aria2 RPC](aria2-rpc.md) · [NDJSON 协议](ndjson-protocol.md) · 插件仓库 `docs/BUILDING.md`。
> 当前版本：`tts-kernel` 0.6.2（对应插件 0.6.2+）。

## 0. 速查

**运行时**：单二进制 `tts-kernel`；不需要 Go / Rust 工具链。Rust 工具 `dsh-dl-rs`、`ffmpeg`、`yt-dlp`、Node.js 都是可选外部工具（缺失时对应能力降级或提示）。

**从源码构建**需要：

| 工具 | 用途 |
| --- | --- |
| Go >= 1.26.12（go.mod） | 构建内核（module `tts-kernel`；HTTP/3 依赖纯 Go 的 `quic-go`，无需 CGO） |
| Android NDK | 仅 Android 版（CGO / bionic DNS） |
| Rust stable（可选） | 构建 `dsh-dl-rs`（probe/checksum/verify/mux/decrypt） |
| `ffmpeg`（可选） | DASH 合并的最后兜底；不安装时使用内置纯 Go/Rust mux |
| `yt-dlp` / Node.js（可选） | 解析器兜底；默认 JS 脚本走内置 goja 沙箱 |

常用命令（在 `tts-kernel` 仓库根目录执行）：

| 目标 | 命令 |
| --- | --- |
| 格式 / 静态检查 | `gofmt -l .`、`go vet ./...` |
| 全部测试 | `go test -count=1 ./...` |
| 构建当前平台 | `go build -trimpath -ldflags "-s -w" -o tts-kernel .` |
| 查看版本/协议 | `./tts-kernel version`、`./tts-kernel protocols` |
| 下载一个文件 | `./tts-kernel fetch <url> --dir ./downloads --conn 16` |
| NDJSON 服务 | `./tts-kernel serve --state ./state` |
| MCP 服务 | `./tts-kernel mcp --state ./state` |
| aria2 RPC | `./tts-kernel rpc --listen 127.0.0.1:6800 --state ./state` |

**先读哪些文件**：`main.go`（CLI / NDJSON serve / 启动契约）→ `mcp.go`（MCP）→ `internal/aria2/`（aria2 兼容层）→ `internal/engine/engine.go`（任务状态机）→ 各协议下载器（`http.go` / `hls.go` / `dash.go` / `ftp*.go` / `sftp.go` / `bt*.go` / `ed2k.go` / `metalink.go`）→ `docs/`。

## 1. 分层总览

```text
入口层（CLI / NDJSON serve / MCP stdio / aria2 HTTP）
        │
协议编排层（main.go、mcp.go、rpc_runtime.go、internal/aria2）
        │  参数白名单、rid、version、事件、鉴权/同源检查
引擎任务层（internal/engine：任务状态机、队列、并发/限速、状态持久化、事件广播）
        │
协议下载器（HTTP / HLS / DASH / FTP / SFTP / BT / ED2K / Metalink）
        │
共享安全 / 工具（SSRF、路径、校验、解压、postprocess、jsruntime、extensions、resolver）
        │
外部工具（Rust dsh-dl-rs、ffmpeg、yt-dlp、Node、goja 子进程、BT/ED2K 库）
```

| 层 | 位置 | 职责 | 不该做什么 |
| --- | --- | --- | --- |
| 入口层 | `main.go`、`mcp.go`、`internal/aria2/` | CLI 参数、NDJSON/MCP/RPC 编解码、`rid`、`version`、白名单 | 不把协议细节写进入口 |
| 引擎任务层 | `internal/engine/engine.go`、`types.go` | `Add`/`Wait`/`Pause`/`Cancel`/`Retry`/`Remove`、队列、限速、状态落盘 | 不依赖具体协议 |
| 协议下载器 | `internal/engine/http.go`、`hls*.go`、`dash.go`、`ftp*.go`、`sftp.go`、`bt*.go`、`ed2k.go`、`metalink.go` | 发现、分片、拼接、续传、校验 | 不改入口协议 |
| 共享安全/工具 | `ssrf.go`、`paths.go`、`checksum.go`、`postprocess.go`、`jsruntime.go`、`extensions.go`、`resolver.go` | SSRF、路径清洗、校验、解压、JS 沙箱、扩展、解析器 | 不单协议特化 |
| 外部工具 | `rust/`、ffmpeg、yt-dlp、Node、goja 子进程 | 协议探测/校验、DASH 流式 mux、HLS 解密、JS 解析兜底 | 不作为可信内核状态源 |

## 2. 第 0 层：仓库与版本

- 版本号在 `main.go` 的 `kernelVersion`（`tts-kernel version` 输出）；插件 `lib/kernel.js` 的 `DEFAULT_KERNEL_VERSION` 默认 pin 同一版本。
- NDJSON `version` 回执包含 `api` 与 `minPlugin`，插件据此做握手；改协议时同步 `KERNEL_NDJSON_API` 与插件兼容规则。
- 模块名 `tts-kernel`，Go 版本要求见 `go.mod`（`go 1.26.12`）。
- 发布资产命名：`tts-kernel-linux-{arm64,amd64,386}`、`tts-kernel-darwin-{arm64,amd64}`、`tts-kernel-windows-{amd64,386}.exe`、`tts-kernel-android-{arm64,amd64}`；插件 `kernelAssetName()` 映射。v0.6.0 起新 Release 只上传 `tts-kernel-*`，不再上传旧 `dsh-dl-*` 别名；历史 Release 保留旧别名。Rust 工具 `dsh-dl-rs` 保留原名。

## 3. 第 1 层：引擎与协议

引擎只负责任务生命周期与共享资源；协议下载器只负责各自协议。

- **任务状态**：`queued` → `downloading` → `completed` / `failed` / `canceled`；后处理期间 `postProcessing` 不算终态。
- **并发/限速**：`maxConcurrent`、`globalRate`、`hostLimit`、`connections`、`minSegmentSize` 可来自配置/选项；全局与任务级限速使用令牌桶。
- **状态持久化**：`stateDir/tasks/*.json`（原子写、节流）；重启可 `--resume` 恢复；`.part` 缺失/截断时整体重下。
- **协议入口**：HTTP 系（HTTP/HTTPS；可选 HTTP/3/QUIC，见 [HTTP3.md](HTTP3.md)）、HLS、DASH、FTP/FTPS/FTPES、SFTP、Metalink、BT、ED2K；协议探测在 `detect` / `ProbeURL*`。
- **共享工具**：SSRF（`ssrf.go`）、路径清洗/白名单（`paths.go`）、校验（`checksum.go`）、解压与后处理（`postprocess.go`）、JS 沙箱（`jsruntime.go`）、扩展（`extensions.go`）、解析器（`resolver.go`）。

## 4. 第 2 层：入口与外部工具

- **CLI**：`fetch`、`serve`、`rpc`、`mcp`、`detect`、`resolve`、`protocols`、`extensions`、`config`、`dir`、`version`（见 [6](#6-接口与命令)）。
- **NDJSON `serve`**：stdin 一行一条命令，stdout 一行一条事件；请求可带 `rid`，回执原样回显；长操作并发上限 8、任务上限 20000。
- **MCP**：`mcp.go` 提供 JSON-RPC 2.0 over stdio（`initialize`/`tools/list`/`tools/call`），工具见 [6.3](#63-mcp-工具)。
- **aria2 RPC**：`internal/aria2` 实现 HTTP `/jsonrpc`；可由 `tts-kernel rpc` 独立进程启动，也可由 MCP `rpc` 工具或 NDJSON `rpc-start`/`rpc-status`/`rpc-stop` 在运行中启停（`rpc_runtime.go`）。
- **Rust 工具**：`dsh-dl-rs`（`probe`/`checksum`/`verify`/`mux`/`decrypt`）；查找顺序 `TTS_RUST_TOOL` → `DSH_DL_RUST_TOOL` → 可执行文件同目录 → `PATH`。密钥/IV 走环境变量，probe headers 走 stdin。
- **ffmpeg**：DASH mux 的最后兜底；调用时使用临时文件 + `-nostdin` + `-protocol_whitelist file,pipe`。
- **yt-dlp / Node**：解析器可选后端；默认 JS 脚本走内置 goja 子进程沙箱（`__js-sandbox`，带超时/输出上限/RLIMIT_AS）。

## 5. 构建矩阵

### 5.1 当前平台与静态 Linux

```bash
go vet ./...
go test -count=1 ./...
go build -trimpath -ldflags "-s -w" -o tts-kernel .
./tts-kernel version
```

静态跨平台（非 Android 均为 `CGO_ENABLED=0`）：

```bash
for pair in linux/arm64 linux/amd64 linux/386 darwin/arm64 darwin/amd64 windows/amd64 windows/386; do
  os=${pair%/*}; arch=${pair#*/}; out="tts-kernel-$os-$arch"; [ "$os" = windows ] && out="$out.exe"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w" -o "$out" .
done
```

### 5.2 Android（CGO / bionic DNS）

```bash
./scripts/build-android.sh --abi arm64-v8a --out tts-kernel-android-arm64
```

- 脚本设置 `GOOS=android GOARCH=arm64 CGO_ENABLED=1`，并加 `-checklinkname=0`（`anacrolix/torrent` 的 `anet` 使用 `//go:linkname`）。
- 需要 Android NDK：`ANDROID_NDK_HOME`（或 `ANDROID_HOME/ndk/*`）；API 用 `GO_ANDROID_API`（默认 24）。
- 也支持 `armeabi-v7a` / `x86_64` / `x86`（对应 `GOARCH=arm|amd64|386`）。
- Android 没有 `/etc/resolv.conf`，必须用 CGO 的 bionic `getaddrinfo` 解析域名；C++ 运行时用 `-static-libstdc++`，产物依赖系统库 `libc/libm/libdl/liblog`。

### 5.3 校验与测试

```bash
gofmt -l .
go vet ./...
go test -count=1 ./...
# 可选：Rust 工具路径（mux/decrypt/checksum 路径测试需要）
TTS_RUST_TOOL=../dsh-chunk-download/bin/linux-arm64/dsh-dl-rs go test -count=1 ./...
# 可选：真实 ED2K 链接（未设置时 TestE2EED2K 跳过）
DSH_E2E_ED2K_LINK='ed2k://...' go test -count=1 -run TestE2EED2K ./...
```

- 全协议 e2e 用构建出的二进制分别走 NDJSON 与 aria2 RPC；BT seeder 使用临时端口（`ListenPort=0`）并等分片 `Marking=false` 再关闭。
- `go test -race` 在支持 race detector 的平台运行；沙箱不支持时以 `go vet`/常规测试为准。
- 测试依赖回环服务；SSRF 防护默认关闭（`blockPrivateNetwork` 默认 false），不需要额外环境变量。

## 6. 接口与命令

### 6.1 CLI

| 子命令 | 说明 |
| --- | --- |
| `fetch <url> [选项]` | 下载一个直链；`--dir/--name/--conn/--min-seg/--rate/--sha256/--checksum/--retries/--json/--proxy/--header/--user-agent/--priority/--timeout/--cleanup-on-failure/--mirror-auto/--mirror-prefix/--auto-proxy/--bt-files/--seed/--bt-upload/--tracker/--tracker-sub/--auto-seed/--resolver*/--playlist/--netdisk/--recursive/--max-depth/--max-files/--include/--exclude/--ftps-insecure/--github-mirror*/--mux-mode/--extension/--auto-extract/--extract-dir/--extract-delete/--category/--auto-classify/--post-script/--webhook/--allow-dir/--allow-private/--block-private/--allow-html` |
| `serve [选项]` | NDJSON over stdio；`--resume` 启动恢复；`--max-concurrent`、`--global-rate`、`--host-limit`、`--state`、`--allow-dir`、`--allow-private`、`--block-private` 等；运行中可 `rpc-start` |
| `mcp [选项]` | MCP stdio；与 `serve` 独立；可用 `rpc` 工具启停 aria2 RPC |
| `rpc [选项]` | aria2 JSON-RPC 兼容层；`--listen`（默认 `127.0.0.1:6800`）、`--secret`、`--state`、并发/限速参数 |
| `detect <url>` | 协议探测，打印 JSON（协议/大小/Range/ETag/文件名）；支持 `--state`、`--allow-private`、`--block-private`、`--proxy`、`--header`、`--user-agent` |
| `resolve <url> [选项]` | 只解析不下载；`--resolver`、`--resolver-path`、`--resolver-script`、`--resolver-command`、`--playlist`、`--netdisk`、`--recursive`、`--max-depth`、`--max-files`、`--include`、`--exclude`、`--allow-private`、`--block-private`、`--extension` |
| `protocols` | 列出协议支持状态 |
| `extensions` | 列出已注册扩展（`--extension` 加载清单） |
| `config [--state DIR] get/set/unset/toggle/reset [key] [value]` | 运行时开关/默认值，持久化到 `stateDir/settings.json` |
| `version` | 版本 |

`config` 常用 key：`allowPrivateNetwork`、`blockPrivateNetwork`、`allowHTML`、`maxConcurrent`、`globalRate`、`hostLimit`、`connections`、`minSegmentSize`、`httpMode`、`muxMode`、`proxy`、`autoProxy`、`resolver`、`jsRuntime`、`githubMirrorAuto`、`verifyResume`、`fsync`、`autoExtract`、`autoClassify`、`autoSeed`、`btUpload`、`ftpsInsecure`、`autoMirror`、`githubMirror`、`category`。

### 6.2 NDJSON `serve` op

`add`（`url`/`urls[]` + `options`）、`list`、`pause`、`resume`、`cancel`、`retry`、`remove`、`limit`、`resolve`、`getdir`、`setdir`、`version`、`btstats`、`extensions`、`register`、`unregister`、`rpc-start`、`rpc-status`、`rpc-stop`、`shutdown`。

事件：`progress`、`state`、`added`、`ok`、`error`、`resolved`、`version`、`rpc`。所有回执在请求带 `rid` 时回显 `rid`。字段白名单见 `docs/ndjson-protocol.md`。

### 6.3 MCP 工具

`download`、`status`、`wait`、`control`、`probe`、`resolve`、`bt`、`verify`、`extensions`、`protocols`、`config`、`rpc`；兼容 `chunk_download*` 别名，以及 `list`、`settings`、`aria2`。`control` 支持 `pause`/`resume`/`cancel`/`retry`/`remove`/`limit`/`pauseAll`/`resumeAll`/`clear`；`rpc` 支持 `start`/`status`/`stop`。详见 `docs/mcp.md`。

### 6.4 aria2 JSON-RPC 方法

`aria2.getVersion`、`addUri`、`addTorrent`、`addMetalink`、`tellStatus`、`tellActive`、`tellWaiting`、`tellStopped`、`getOption`、`changeOption`、`getGlobalOption`、`changeGlobalOption`、`getGlobalStat`、`pause`/`forcePause`、`unpause`、`pauseAll`/`forcePauseAll`、`unpauseAll`、`remove`/`forceRemove`、`removeDownloadResult`、`purgeDownloadResult`、`getUris`、`getFiles`、`changePosition`、`changeUri`、`getSessionInfo`、`saveSession`、`shutdown`/`forceShutdown`、`system.multicall`、`system.listMethods`、`system.listNotifications`。

安全：只允许回环 `Origin`；非回环 `Host` 且无 `secret` 拒绝；JSONP 回调名校验；CORS 不再 `*`。MCP/NDJSON 入口对非回环监听强制 `secret`（fail-closed），回执只回 `secretSet`。详见 `docs/aria2-rpc.md`。

### 6.5 解析器输出约定

`resolve` 的解析器 stdout 为 JSON：`{"url":"…","name":"…","headers":{},"mirrors":[]}`、`{"title":"…","entries":[…]}` 或数组；`yt-dlp` 使用 `--dump-json` 多行 JSON。只接受 `http/https/ftp/ftps/sftp` 结果进入任务；子进程禁 stdin、带超时与输出上限。

## 7. 踩过的坑

1. **Android 必须 CGO**：纯 Go 解析器在 Android 上无法读 `/etc/resolv.conf`；用 bionic `getaddrinfo`。交叉编译需 NDK clang，并加 `-checklinkname=0`。
2. **`PR_SET_PDEATHSIG` 的线程问题**：`PDEATHSIG` 绑定设置它的线程；设置前检查 `getppid()`，并用 `runtime.LockOSThread` 固定线程，避免父进程退出后留下孤儿内核进程。
3. **goja 沙箱内存**：沙箱改独立子进程（`__js-sandbox`）并设 `RLIMIT_AS`；Android CGO 预留约 12GB 虚拟地址，固定 4GiB 会失败，需按当前 VmSize+1GiB 设置。
4. **SSRF 防护默认关闭**：默认允许内网/回环（本地 NAS、split-DNS 域名、解析器返回的内网地址都能正常下载）；需要严格防护时启用 `blockPrivateNetwork`（设置 / `--block-private` / `TTS_BLOCK_PRIVATE_NETWORK=1`），启用后才阻止私网/回环/链路本地/云元数据/CGNAT 及重定向/子请求目标，并可用 `allowPrivateNetwork` / `--allow-private` / `TTS_ALLOW_PRIVATE_NETWORK=1` 显式放行（回环源任务默认允许回环）。
5. **HTML 误下**：分享页/错误页返回 HTML 时不能当文件完成；探测到 HTML 默认拒绝（`allowHTML` 放行；`.html/.htm` 链接视为明确要网页）；Range 206 与 gzip HTML 也要识别。
6. **SFTP 主机密钥**：默认校验 `~/.ssh/known_hosts`，缺失即拒绝；只有显式 `sshInsecureIgnoreHostKey` 跳过；测试不要依赖“默认不校验”。
7. **解压安全**：拒绝覆盖已有文件、拒绝 `extractDir`/分类目录的符号链接祖先、拒绝 Zip Slip/绝对或越界链接；条目数上限 20000；tar 仅允许包内安全相对链接。
8. **NDJSON 回执**：一次请求只回一行；`add` 部分失败把 `failed`/`errors` 并入 `added`；请求带 `rid` 回执必须回显；长操作并发上限 8，任务上限 20000。
9. **NDJSON 字段白名单**：新增选项必须同时进 `engine.Options`、`main.go` 的 `optionsAllowedFields`、MCP 工具参数与插件 `buildOptions`；漏一处会被拒绝。
10. **aria2 RPC 安全**：不能只监听回环就万事大吉；还要拒绝跨站 Origin、非回环 Host（无 secret 时）与非法 JSONP；MCP/NDJSON 启动非回环监听强制 secret。
11. **HLS 解密**：当前实现统一走 Go 流式（测试同时覆盖 Go 与 Rust 两条解密路径），Rust `decrypt` 保留显式/测试；换平台或换实现后先对比再调整。
12. **DASH mux 选择**：`auto` 下小文件纯 Go 更快（省进程启动），大文件 Rust 流式峰值内存更低（只保存 sample 元数据）；阈值见 `internal/engine/dash.go` 的 `muxRustMinBytes`。失败回退另一条内置路径，再回退 ffmpeg；`muxMode=ffmpeg` 不得误走内置合并。
13. **`sha2` asm 平台限制**：`sha2-asm` 对 Windows / 32 位 ARM 是 `compile_error!`；只给 aarch64 且非 Windows 启用 `asm`。
14. **BT 测试 seeder**：`ListenPort=0` 避免默认端口冲突；等 `PieceState.Marking=false` 再关闭 client，否则落盘竞态。
15. **`--allow-dir` fail-closed**：显式配置但全空/非法时启动失败，不能退化为“不限制”；插件 `allowedDirRoots` 同理。
16. **配置 CLI 的 `--state`**：`config` 的 `--state` 可写在动作/参数前后；新增子命令时保持同样的参数解析容错。
17. **ffmpeg 兜底**：使用临时文件 + `-nostdin` + `-protocol_whitelist file,pipe`，避免读取 stdin 或任意协议。
18. **Rust 工具查找**：`TTS_RUST_TOOL` / `DSH_DL_RUST_TOOL` → 可执行文件同目录 → `PATH`；工具缺失时 mux/decrypt/verify 要能回退或报明确错误，不能静默失败。
19. **NDJSON 行长度**：单行上限 4MiB；不要内联二进制（`.torrent`/`.meta4` 用文件路径或 `file://`）。
20. **状态目录并发**：不要用同一个 `--state` 目录同时跑 `serve` 与 `rpc` 两个进程，状态文件会互相覆盖。

## 8. 接手清单

- 先读 `README.md` → 本文档 → `RELEASE_PAGE.md` → `docs/mcp.md` / `docs/aria2-rpc.md` / `docs/ndjson-protocol.md`。
- 新增选项/命令时同步：`main.go` 参数与 `optionsAllowedFields`、`mcp.go` schema、`docs/ndjson-protocol.md` / `docs/mcp.md`、插件 `buildOptions` 与测试。
- 改协议/任务状态时检查：NDJSON 回执只一行、`rid`、`version` 握手、`postProcessing` 终态语义、状态文件原子写。
- 改外部工具调用时检查：参数是否进 argv（敏感信息走 stdin/环境变量）、超时、输出上限、失败回退。
- 改构建/平台时检查：`GOOS/GOARCH`、Android NDK、`-checklinkname=0`、资产命名与 `SHA256SUMS`。
- 发布前跑 `gofmt` / `go vet` / `go test -count=1 ./...`，并确认版本号与插件 pin 一致；不要提交构建产物与未发布文档。
