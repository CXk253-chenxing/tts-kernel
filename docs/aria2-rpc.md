# aria2 JSON-RPC 兼容层（`tts-kernel rpc`）

> 为了兼容 aria2 客户端生态（AriaNg、aria2 脚本等），内核原生提供 aria2 JSON-RPC 兼容层。
> 可按需从三种入口启动（都使用同一套 `aria2.Server` 与同一引擎）：
> - `tts-kernel rpc`：独立进程（适合长期给 AriaNg 等客户端连接）；
> - `tts-kernel serve`：NDJSON op `rpc-start` / `rpc-status` / `rpc-stop`（插件用 `chunk_download_rpc` 工具）；
> - `tts-kernel mcp`：MCP 工具 `rpc`（`chunk_download_rpc` / `aria2` 别名）。
>
> 默认只监听 `127.0.0.1:6800`；**所有入口**（独立 `tts-kernel rpc`、MCP/NDJSON 按需启停）在启动阶段强制要求：
> 非回环监听必须提供 `secret`（fail-closed），空 secret 只允许回环监听。
> 安全加固：只允许回环 `Origin`、配置 secret 后**每个请求必须带 `token:<secret>`**（鉴权不依赖 `Host`，伪造
> `Host: 127.0.0.1` 也不能免 token）；未设 secret 的回环监听额外拒绝非回环 `Host` 与 `Sec-Fetch-Site: cross-site`
> （防浏览器 DNS rebinding 经无 `Origin` 的 GET/JSONP 调用本地接口并跨域读响应）；JSONP 回调名校验、CORS 不放开。
> 查询串解析失败（如含裸 `;` 导致 Go `url.ParseQuery` 静默丢段）会直接拒绝：涉及 `jsoncallback` 返回 403，其余 400，
> 不再把「带非法回调名」的请求当作普通 JSON 放行；token 使用常量时间比较。

## 启动

```bash
tts-kernel rpc --listen 127.0.0.1:6800 --secret <可选> --state ~/.dsh/tts-kernel --max-concurrent 2 --global-rate 0
```

- 端点：`POST http://127.0.0.1:6800/jsonrpc`（JSON-RPC 2.0，支持批量数组；也支持 GET 查询参数与 `jsoncallback` JSONP）
- WebSocket：`ws://127.0.0.1:6800/jsonrpc`（AriaNg 等可用；消息为 JSON-RPC 单条或批量数组；与 HTTP 共用 token 鉴权、非回环 Origin 拒绝、Sec-Fetch-Site cross-site 拒绝、空 secret 时非回环 Host 拒绝；通知不回复）
- XML-RPC：`POST http://127.0.0.1:6800/rpc`（`Content-Type: text/xml`）与 JSON-RPC 共用方法/鉴权/Origin/Sec-Fetch-Site/Host 闸门；支持 string/i4/int/boolean/double/base64/array/struct 参数与返回值；错误以 `<fault>` 返回
- 会话：`tts-kernel rpc --save-session FILE` 后 `aria2.saveSession` 把未结束（active/waiting/paused）任务写成 aria2 input-file 格式（原子写、0600）；`--input-file FILE` 启动时导入任务（支持 `dir`/`out`/`split`/`max-connection-per-server`/`max-download-limit`/`all-proxy`/`user-agent`/`checksum`/`header`）。`--resume` 仍用于恢复本内核 stateDir 里暂停的任务。
- 鉴权：`--secret` 对应 aria2 的 `--rpc-secret`，每个请求第一个参数为 `token:<secret>`；不设则不校验（仅允许回环监听；非回环监听 + 空 secret 会在启动时直接报错退出）
- 与 `serve` 互不干扰：两者是不同的子命令/进程；不要用同一个 `--state` 目录同时跑两个进程（状态文件会互相覆盖）

### 从 NDJSON serve 启动（插件）

```json
{"op":"rpc-start","rid":"r1","listen":"127.0.0.1:6800","secret":"<可选>"}
{"op":"rpc-status","rid":"r2"}
{"op":"rpc-stop","rid":"r3","listen":"127.0.0.1:6800"}
```

回执为 `{"ev":"rpc","ok":true,"action":"start|status|stop","server"?:{...},"servers":[...]}`；
`listen` 支持 `127.0.0.1:0` 让系统选端口；回执只含 `secretSet`，不回显 secret。
`rpc-stop` 省略 `listen`（或传 `all`）停止全部端点。

### 从 MCP 启动

```json
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"rpc","arguments":{"action":"start","listen":"127.0.0.1:6800","secret":"<可选>"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"rpc","arguments":{"action":"status"}}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"rpc","arguments":{"action":"stop","listen":"127.0.0.1:6800"}}}
```

插件侧对应工具：`chunk_download_rpc {action:"start"|"status"|"stop", listen?, secret?}`。

## 协议支持

`aria2.addUri` 与 `aria2.addTorrent` / `aria2.addMetalink` 走的是与 NDJSON 相同的引擎分发，**支持全部协议**：
HTTP/HTTPS、FTP/FTPS、SFTP、Metalink(.meta4)、HLS（VOD+直播）、DASH（音视频合并）、BitTorrent（.torrent/magnet）、ED2K。
（`.meta4` URL 会自动解析为多任务；本地 `.torrent` / `.meta4` 可以传绝对路径或 `file://` URL。）

## 已实现的方法

- 添加：`aria2.addUri`、`aria2.addTorrent`（base64 种子）、`aria2.addMetalink`（base64 清单）
- 查询：`aria2.tellStatus`、`aria2.tellActive`、`aria2.tellWaiting`、`aria2.tellStopped`、`aria2.getOption`、`aria2.getGlobalOption`、`aria2.getGlobalStat`、`aria2.getUris`、`aria2.getFiles`、`aria2.getVersion`、`aria2.getSessionInfo`
- 控制：`aria2.pause`、`aria2.forcePause`、`aria2.unpause`、`aria2.remove`、`aria2.forceRemove`、`aria2.pauseAll`、`aria2.forcePauseAll`、`aria2.unpauseAll`、`aria2.removeDownloadResult`、`aria2.purgeDownloadResult`、`aria2.changeOption`、`aria2.changeGlobalOption`、`aria2.changePosition`、`aria2.changeUri`、`aria2.saveSession`、`aria2.shutdown`、`aria2.forceShutdown`
- 系统：`system.multicall`、`system.listMethods`、`system.listNotifications`

## 选项映射（aria2 → 内核）

| aria2 选项 | 内核 Options |
| --- | --- |
| `dir` | `Dir` |
| `out` | `Name` |
| `split` / `max-connection-per-server` | `Connections`（取较小值） |
| `min-split-size`（如 `1M`） | `MinSegmentSize` |
| `max-download-limit`（如 `512K`） | `SpeedLimit` |
| `header[]` / `user-agent` / `referer` | `Headers` / `UserAgent` |
| `checksum`（`sha-256=<hex>`） | `Checksum` |
| `all-proxy` | `Proxy` |
| `pause=true` | 添加后立即暂停 |
| `seed-time`（分钟） | `BTSeed` + `BTSeedTimeMs` |

## 状态映射

内核 `downloading/queued/paused/completed/failed/canceled` → aria2 `active/waiting/paused/complete/error/removed`；
`gid` 是 16 位 hex（由内核任务 id 确定性派生，重启后保持不变）；`totalLength`/`completedLength`/`downloadSpeed` 为字符串。
