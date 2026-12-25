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
| `--allow-private` | 允许访问内网/回环/链路本地/云元数据地址（默认拒绝，SSRF 防护） |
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

## 工具

| 工具（别名） | 说明 |
|---|---|
| `download`（`chunk_download`） | 创建下载任务（HTTP/FTP/SFTP/Metalink/HLS/DASH/BT/ED2K；镜像、校验、解析器、递归、解压/分类/脚本/webhook、BT 做种）。支持 `url`/`urls`、`options` 对象或直接把 `engine.Options` 字段写在顶层（`dir`/`filename`/`connections`/`headers`/`resolver`/...）、`waitMs`（>0 等待完成） |
| `status`（`list` / `chunk_download_status`） | 任务列表；传 `id` 返回单个任务 |
| `wait`（`chunk_download_wait`） | 等待任务完成（含后处理），`timeoutMs` 默认 120s，上限 600s |
| `control`（`chunk_download_control`） | `pause` / `resume` / `cancel` / `retry` / `remove` / `limit` / `pauseAll` / `resumeAll` / `clear`；`limit` 可带 `id` 做任务级限速，否则全局；`remove` 只移除内核记录，不删磁盘文件 |
| `probe`（`chunk_download_probe`） | 协议/大小/Range/ETag/文件名/Content-Type/是否 HTML；支持 `headers`、`userAgent`、`allowPrivateNetwork` |
| `resolve`（`chunk_download_resolve`） | 只解析不下载（视频页/播放列表/网盘分享/FTP 目录树/递归网页）；返回 `items`、`sharePage` 提示；敏感请求头脱敏 |
| `bt`（`chunk_download_bt`） | BT 任务 tracker/peer/分片/流量/分享率统计；`detail=true` 附明细 |
| `verify`（`chunk_download_verify`） | 校验本地文件：`path` + `checksum`（裸 hex / `algo:hex` / SRI） |
| `extensions` | 列出已注册扩展与功能 |
| `protocols` | 列出支持的协议及实现状态 |

工具名既支持短名（`download` 等），也支持与插件一致的 `chunk_download*` 别名，以及 `list`（等价 `status`）。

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

## 与插件的关系

- 插件：`tts-kernel serve` + NDJSON（`add/list/pause/...`），行为不变。
- MCP：`tts-kernel mcp` + JSON-RPC 2.0，独立进程/独立 `--state` 建议。
- 两者共用同一个 Go 内核引擎与状态文件格式；MCP 不启用 aria2 RPC，也不改变 NDJSON 的字段/回执语义。
