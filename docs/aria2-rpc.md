# aria2 JSON-RPC 兼容层（`tts-kernel rpc`）

> 为了兼容 aria2 客户端生态（AriaNg、aria2 脚本等），内核原生提供 aria2 JSON-RPC 兼容层。
> **与 NDJSON over stdio 完全分离**：只在 `tts-kernel rpc` 子命令启动；`tts-kernel serve` 不会启用它（插件始终走 NDJSON）。
> 按需求，本层不做额外的安全加固（不校验来源、允许 CORS `*`）；如需限制，用 `--listen 127.0.0.1:6800`（默认）或 `--secret`。

## 启动

```bash
tts-kernel rpc --listen 127.0.0.1:6800 --secret <可选> --state ~/.dsh/tts-kernel --max-concurrent 2 --global-rate 0
```

- 端点：`POST http://127.0.0.1:6800/jsonrpc`（JSON-RPC 2.0，支持批量数组；也支持 GET 查询参数与 `jsoncallback` JSONP）
- 鉴权：`--secret` 对应 aria2 的 `--rpc-secret`，每个请求第一个参数为 `token:<secret>`；不设则不校验
- 与 `serve` 互不干扰：两者是不同的子命令/进程；不要用同一个 `--state` 目录同时跑两个进程（状态文件会互相覆盖）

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
