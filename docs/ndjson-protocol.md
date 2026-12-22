# NDJSON over stdio 协议（插件用）

> `tts-kernel serve` 的 stdin/stdout 协议。**插件始终走这条协议**；它不开启任何 HTTP 服务（包括 aria2 JSON-RPC）。

## 传输约定

- stdin：一行一条 JSON 命令；stdout：一行一条 JSON 事件/回执。UTF-8。
- 单行上限 **4 MiB**（超出会报错并结束读循环）。
- **只传控制信息**：URL、任务 id、选项、状态、数字等。

## 不做的事（防呆）

NDJSON 不是数据通道。以下内容**不允许**内联进 JSON（`serve` 会直接返回 error 事件）：

- 已下载文件的内容（想“流式把文件回传给宿主”）：请使用磁盘文件，或共享内存 / 文件描述符传递，不要走 JSON。
- BT 种子二进制：请传本地 `.torrent` 的**文件路径**（绝对路径或 `file://` URL）作为 `url`，或使用 http(s) URL。
- 校验用的原始哈希字节：用 hex / SRI 文本字符串（`sha256`/`checksum` 选项），量大时请走文件/二进制协议。

被拒绝的字段：`data`、`content`、`bytes`、`torrent`、`torrentBase64`、`sha256Bytes`。

## 命令（op）

| op | 参数 | 回执 |
| --- | --- | --- |
| `add` | `url` 或 `urls[]`（≤50），可选 `options`（`engine.Options`：`dir`/`name`/`connections`/`speedLimit`/`sha256`/`checksum`/`mirrors`/`headers`/`proxy`/`btFiles`…） | `{"ev":"added","id":"dl_…","ids":[…]} ` |
| `list` | — | `{"ev":"list","tasks":[…]}` |
| `pause` / `resume` / `cancel` / `retry` | `id` | `{"ev":"ok","op":…,"id":…}` |
| `limit` | `rate`（字节/秒，0=不限） | `{"ev":"ok","op":"limit","rate":…}` |
| `shutdown` | — | `{"ev":"ok","op":"shutdown"}` 后退出 |

事件：`progress`（`id,total,done,speed`）、`state`（`id,status,error,elapsedMs`）、`error`（`message`）。

## 本地文件

`url` 可以是本地 `.torrent` / `.meta4` 的绝对路径或 `file://` URL（内核直接读文件，不走 base64）。
