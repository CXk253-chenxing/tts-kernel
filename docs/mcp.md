# MCP 服务（`tts-kernel mcp`）

内核自带一个 **MCP（Model Context Protocol）stdio 服务**，让支持 MCP 的客户端直接调用下载内核；
**插件仍然使用原来的 NDJSON `serve` 协议**，两条通道彼此独立，互不替换。

## 启动

```sh
tts-kernel mcp --state ~/.dsh/tts-kernel
```

stdin/stdout 上是行分隔的 JSON-RPC 2.0（MCP stdio transport）；stderr 只放诊断日志。
进程在 stdin EOF 时退出；`--resume` 启动时恢复暂停任务。

| 参数 | 说明 |
|---|---|
| `--state <目录>` | 状态目录（默认 `~/.dsh/tts-kernel`） |
| `--dir <目录>` | 默认下载目录（未传时为第一个 `--allow-dir` 或当前目录） |
| `--allow-dir <目录>` | 目录白名单（可重复；显式配置但全部为空/非法时启动失败） |
| `--allow-private` | 启用 SSRF 防护时显式允许访问内网/回环/链路本地地址（默认 false） |
| `--block-private` | 启用 SSRF 防护：阻止访问内网/回环/链路本地/云元数据地址（默认 false：默认允许） |
| `--allow-html` | 允许下载 HTML 响应（默认拒绝分享页/错误页 HTML） |
| `--resume` | 启动时自动恢复暂停的任务 |
| `--max-concurrent <n>` / `--global-rate <n>` / `--host-limit <n>` | 并发/全局限速/每主机连接上限 |
| `--mirror-prefix <前缀>` / `--overseas-host <后缀>` / `--extension <文件>` | 与 `serve` 相同的镜像/代理/扩展配置 |

> 与插件同时运行建议使用**不同的 `--state` 目录**：两个引擎各自在内存中维护任务并写状态文件，
> 共享同一状态目录可能互相覆盖。插件侧的任务仍通过插件自己的 NDJSON 通道管理。

## 协议方法

- `initialize`：返回 `protocolVersion`、`capabilities`（tools/resources/prompts/logging）、`serverInfo`（`tts-kernel` + 版本）；
  支持 `2024-10-07` / `2024-11-05` / `2025-03-26` / `2025-06-18`（会回显客户端请求的已知版本）。
- `notifications/initialized`、`notifications/cancelled`：通知，不返回响应。
- `ping`：`{}`。
- `tools/list`：列出工具；`tools/call`：调用工具（结果 `content[].text` + `structuredContent`，失败带 `isError:true`）。
- `resources/list`、`resources/templates/list`、`prompts/list`：当前返回空列表。
- 未知方法返回 JSON-RPC `-32601`；未知工具/参数错误返回 `-32602`；JSON 解析错误返回 `-32700`。

## 传输方式

- **stdio（默认）**：`tts-kernel mcp [选项]`，stdin/stdout 逐行 JSON-RPC。
- **HTTP/SSE**：`tts-kernel mcp --http 127.0.0.1:8090`（只允许回环监听，该传输没有鉴权）：
  - `GET /sse` 打开 SSE 流，先收到 `event: endpoint` + `data: /messages?sessionId=<id>`；
  - `POST /messages?sessionId=<id>` 发送 JSON-RPC（返回 202），响应通过 SSE `event: message` 发回；
  - `GET /health` 健康检查；`initialize` / `tools/list` / `tools/call` 与 stdio 行为一致。

## 工具

| 工具（别名） | 说明 |
|---|---|
| `download`（`chunk_download`） | 创建下载任务（HTTP/FTP/SFTP/Metalink/HLS/DASH/BT/ED2K；镜像、校验、解析器、递归、解压/分类/脚本/webhook、BT 做种）。支持 `url`/`urls`、`options` 对象或直接把 `engine.Options` 字段写在顶层（`dir`/`filename`/`connections`/`headers`/`resolver`/...）、`waitMs`（>0 等待完成） |
| `status`（`list` / `chunk_download_status`） | 任务列表；传 `id` 返回单个任务 |
| `wait`（`chunk_download_wait`） | 等待任务完成（含后处理），`timeoutMs` 默认 120s，上限 600s |
| `control`（`chunk_download_control`） | `pause` / `resume` / `cancel` / `retry` / `remove` / `limit` / `pauseAll` / `resumeAll` / `clear`；`limit` 可带 `id` 做任务级限速，否则全局；`remove` 只移除内核记录，不删磁盘文件 |
| `probe`（`chunk_download_probe`） | 协议/大小/Range/ETag/文件名/Content-Type/是否 HTML/实际 HTTP 协议（`httpProto`: `h1`/`h2`/`h3`）；支持 `headers`、`userAgent`、`httpMode`、`allowPrivateNetwork`、`blockPrivateNetwork` |
| `resolve`（`chunk_download_resolve`） | 只解析不下载（视频页/播放列表/网盘分享/FTP 目录树/递归网页）；返回 `items`、`sharePage` 提示；敏感请求头脱敏 |
| `bt`（`chunk_download_bt`） | BT 任务 tracker/peer/分片/流量/分享率统计；`detail=true` 附明细 |
| `verify`（`chunk_download_verify`） | 校验本地文件：`path` + `checksum`（裸 hex / `algo:hex` / SRI） |
| `extensions` | 扩展管理：`action=list`（默认，列出扩展与功能）/ `install`（`manifest` 持久化到 `<stateDir>/extensions.json`，下次启动自动加载）/ `uninstall`（`name`）/ `test`（校验 command 可执行）/ `validate`（仅校验不注册）；`manifest` 可为单扩展对象、数组或 `{extensions:[...]}` |
| `protocols` | 列出支持的协议及实现状态 |
| `config`（`settings` / `chunk_download_config`） | 运行时开关/默认值：`action` 为 `get`/`set`/`unset`/`toggle`/`reset`，`key` 为开关名，`value` 为 `set` 的值；持久化到 `stateDir/settings.json` |
| `rpc`（`chunk_download_rpc` / `aria2`） | 按需启动/查看/停止 aria2 JSON-RPC 兼容端点：`action` 为 `start`/`status`/`stop`（默认 `status`），`listen` 默认 `127.0.0.1:6800`，`secret` 为 aria2 `--rpc-secret` 风格令牌；**非回环监听必须提供 `secret`**（fail-closed），回执不回显 secret。端点与 MCP 共用同一个引擎与任务 |

工具名既支持短名（`download` 等），也支持与插件一致的 `chunk_download*` 别名，以及 `list`（等价 `status`）、`settings`（等价 `config`）、`aria2`（等价 `rpc`）。

## 运行时开关（`config`）

可切换的开关：

| key | 类型 | 说明 |
|---|---|---|
| `allowPrivateNetwork` | bool | 启用 SSRF 防护时显式允许内网/回环/链路本地地址（默认 false；未启用防护时无需设置） |
| `blockPrivateNetwork` | bool | 启用 SSRF 防护：阻止内网/回环/链路本地/云元数据（默认 false：默认允许） |
| `allowHTML` | bool | 全局允许 HTML 响应当文件下载（默认 false） |
| `maxConcurrent` | int | 同时下载任务数上限（0=不限；立即生效） |
| `globalRate` | int | 全局限速（字节/秒；立即生效） |
| `hostLimit` | int | 每 host 最大连接数（1~1024；立即生效并重置 host 信号量） |
| `connections` | int | 新任务默认并发连接数（1~64，默认 16） |
| `minSegmentSize` | int | 新任务默认最小分片字节（16KiB~1GiB，默认 512KiB） |
| `httpMode` | `auto`/`h1`/`h2`/`h3` | 新任务默认 HTTP 协议（`auto` 仅对 HTTPS 且 ≥32MiB 的文件做 H1/H2 小样本测速，同一 host 结论缓存复用；小文件直接跳过测速；`h3` 优先 HTTP/3/QUIC，仅 HTTPS、未配代理时启用，失败自动回退 h1/h2） |
| `muxMode` | `auto`/`purego`/`ffmpeg`/`none` | 新任务 DASH 合并默认模式 |
| `proxy` | string | 新任务默认代理（http/https URL） |
| `autoProxy` | bool | 新任务默认境外走代理、境内直连 |
| `resolver` | `auto`/`ytdlp`/`js`/`command`/`none` | 新任务默认解析器 |
| `jsRuntime` | `auto`/`goja`/`node` | 新任务默认 JS 解析运行环境 |
| `githubMirrorAuto` | bool | 新任务默认附加内置 GitHub 镜像候选 |
| `verifyResume` | bool | 新任务默认续传时按段 SHA-256 校验 |
| `fsync` | bool | 完成时对最终文件执行 fsync（默认 true；false 省一次全量刷盘，断电有丢数据风险） |
| `autoExtract` | bool | 新任务默认下载完成后自动解压（zip/7z/rar/tar*） |
| `autoClassify` | bool | 新任务默认按扩展名自动分类 |
| `autoSeed` | bool | 新任务默认完成后转后台做种 |
| `btUpload` | bool | BT 下载期间允许上传（互惠；默认 false 纯下载） |
| `ftpsInsecure` | bool | FTPS/FTPES 默认跳过证书校验（不推荐） |
| `autoMirror` | bool | 新任务默认自动生成镜像候选 |
| `githubMirror` | string | 新任务默认 GitHub 镜像前缀 |
| `category` | string | 新任务默认分类子目录 |

示例：

```json
{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"config","arguments":{"action":"get"}}}
{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"config","arguments":{"action":"set","key":"allowHTML","value":true}}}
{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"config","arguments":{"action":"toggle","key":"verifyResume"}}}
{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"config","arguments":{"action":"unset","key":"allowHTML"}}}
{"jsonrpc":"2.0","id":14,"method":"tools/call","params":{"name":"config","arguments":{"action":"reset"}}}
```

> 全局开关只作为**新任务的默认值**（任务显式给出的字段优先；布尔开关是 OR 语义，全局设为 true 后单任务无法再设 false，需要关闭时先 `unset`/`set false`）。
> `settings.json` 位于该实例的 `--state` 目录；CLI/MCP 必须使用与目标内核实例相同的 `--state` 才能共享设置。

## 示例

初始化：

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"my-client","version":"1.0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
```

创建下载并等待：

```json
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"download","arguments":{"url":"https://example.com/file.bin","dir":"/tmp/downloads","waitMs":60000}}}
```

查询 / 控制：

```json
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"status","arguments":{}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"control","arguments":{"action":"pause","id":"dl_xxx"}}}
```

按需启动 aria2 JSON-RPC（AriaNg 等客户端可连接；默认只监听回环，非回环监听必须带 secret）：

```json
{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"rpc","arguments":{"action":"start","listen":"127.0.0.1:6800","secret":"<your-secret>"}}}
{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"rpc","arguments":{"action":"status"}}}
{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"rpc","arguments":{"action":"stop","listen":"127.0.0.1:6800"}}}
```

`start` 回执返回 `server`（`listen`/`url`/`secretSet`/`started`）与 `servers` 列表；`listen` 支持 `127.0.0.1:0` 让系统选端口。

## 与插件的关系

- 插件：`tts-kernel serve` + NDJSON（`add/list/pause/...`），行为不变。
- MCP：`tts-kernel mcp` + JSON-RPC 2.0，独立进程/独立 `--state` 建议。
- 两者共用同一个 Go 内核引擎与状态文件格式；MCP 默认不启动 aria2 RPC，但可通过 `rpc` 工具按需启停（`tts-kernel rpc` 独立进程方式仍可用）；NDJSON 的字段/回执语义不变。
