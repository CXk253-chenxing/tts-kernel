# HTTP/3（QUIC）支持

> 状态：内核原生支持，**默认不启用**；通过 `httpMode: "h3"` / `--http3` / `tts-kernel config set httpMode h3` 显式开启。
> 适用场景：**弱网/高丢包/高延迟链路**（移动网络、跨境、长肥管道）。在干净网络里 HTTP/1.1 或 HTTP/2 往往更快，是否开启应实测。

## 1. 为什么做

HTTP/3 跑在 QUIC（UDP）上，TLS 1.3 内置在握手层：

- 队头阻塞从 TCP 的“整条连接”缩小到 QUIC 的“单条 stream”，丢一个包不会卡住其它 Range 分片；
- 0-RTT / 会话恢复减少重连握手 RTT（同一 host 的连接与 TLS session 会跨任务复用）；
- 连接迁移：弱网下切换 Wi‑Fi/蜂窝时，QUIC 连接 ID 不变，连接有机会直接迁移而不是重建；
- 多路复用：一个 QUIC 连接上并行开多条 stream，正好承载分片下载的并发 Range 请求。

但它不是万能：UDP 可能被防火墙/运营商阻断；服务端不一定支持 HTTP/3；弱网下 QUIC 握手/丢包恢复也可能不如预期。所以**只作为显式选项**，并且失败时自动回退到 TCP 上的 HTTP/1.1/HTTP/2。

## 2. 开启条件（代码里如何判定）

`httpMode` 取值：

| 值 | 行为 |
|---|---|
| `auto`（默认） | 仅 HTTPS 且文件 ≥32MiB 时做 H1/H2 小样本测速；**不包含 h3** |
| `h1` | 强制 HTTP/1.1 |
| `h2` | 强制 HTTP/2 |
| `h3` | **优先 HTTP/3**；满足下面的回退条件时自动回退 h1/h2 |

启用 h3 需要同时满足：

1. **显式 `httpMode="h3"`**（CLI `--http3`、NDJSON/MCP/插件 `httpMode: "h3"`、`tts-kernel config set httpMode h3`）；`auto` 不会自动切到 h3，避免对不支持 QUIC 的网络默认增加握手开销。
2. **URL 是 `https://`**：QUIC 必须 TLS 1.3，`http://` 直接回退 h1/h2。
3. **未配置代理**（`Options.Proxy == ""`）：quic-go 的 `http3.Transport` 不支持 HTTP 代理，配了代理（包括 `autoProxy` 需要代理的场景）就整体走 h1/h2，避免请求绕过代理直连。
4. **服务端支持 HTTP/3**：客户端直接向 `host:443` 发起 QUIC 握手（不依赖 Alt-Svc 缓存）；握手失败即回退。
5. **多连接默认规则**：`h3` 模式下按 `h3Connections` 决定每 host 并行 QUIC 连接数——未设置/0 为自动 `min(4, connections)`；`1` 关闭多连接（保持单连接旧行为）；`2..16` 显式指定。所有连接共享一个 UDP socket/QUIC transport、TLS session cache 和 host 失败缓存，但各自拥有独立的 cwnd、丢包恢复与连接级流控窗口。服务端可能限制每 IP 连接数或按连接限速；小文件/服务端限制严格时可设 `h3Connections: 1`。

## 3. 回退规则（弱网/不支持时仍可下载）

`h3Transport.RoundTrip` 的顺序：

1. 非 `https` 或 URL 没有 host → 直接走回退传输（h1/h2）。
2. 该 host 在最近 5 分钟内 h3 失败过 → 直接走回退（每个 host 独立，避免 UDP 被封时每个分片都等一次握手超时）。
3. 尝试 h3；**HTTP 响应成功（包括 4xx/5xx 状态码）就算 h3 成功**，不回退。
4. h3 传输层失败时：
   - 请求上下文已取消/超时 → 直接返回错误，不回退（避免超时后重试扩大耗时）；
   - 请求有 body，或方法不是 GET/HEAD → 直接返回错误（非幂等请求不能安全重试；下载器只发 GET）；
   - 否则标记该 host h3 失败 5 分钟，并用**同一请求**走回退传输。
5. 回退传输的选择：`http2: true` 时回退 HTTP/2，否则回退 HTTP/1.1。
6. 回退也失败 → 返回带 h3 原因的错误（`http3: ...（回退 h1/h2 仍失败: ...）`）。

**记录实际协议**：h3 模式下探测请求实际使用的协议写入任务的 `appliedHttpMode`（`h3`/`h2`/`h1`）和 `probe` 结果的 `httpProto`。例如 `httpMode:"h3"` 但 UDP 被阻断时，`appliedHttpMode` 会是 `h1`（或 `h2`），可据此判断是否真的走成了 QUIC。

## 4. 安全条件

与 HTTP/1.1/2 共用同一套策略：

- **SSRF 防护**（`blockPrivateNetwork` / `allowPrivateNetwork`）：每个 h3 请求先做 `checkSSRFURL`；拨号时解析域名并**只连接通过校验的 IP**（防 DNS 重绑定）；SNI 仍为原始 host。回环源任务允许回环、公网任务重定向到回环仍被拒。
- **代理隔离**：配置代理时不启用 h3，避免绕过代理直连。
- **TLS**：使用系统根证书与默认校验，没有“跳过证书校验”的生产开关；TLS 1.3。
- **重定向**：沿用 `withRedirectPolicy`（最多 10 跳、跨 host / https→http 降级剥离敏感头）。
- **请求头**：沿用 `applyHeaders`（跨 host 不发送 Cookie/Authorization 等敏感头）。
- **只有 GET/HEAD 回退重试**，非幂等请求不会在另一条连接上重放。

## 5. 实现与依赖

- 依赖：`github.com/quic-go/quic-go v0.67.0`（纯 Go；`CGO_ENABLED=0` 的 Linux/Windows/Android 构建均可用）。
- 代码：`internal/engine/http3.go`（`h3Transport`：自定义 `Dial`、SSRF 校验、按 host 的失败缓存、回退）、`internal/engine/http.go`（`clientFor` 按 `httpMode` 选择 transport；`probe` 记录 `HTTPProto`）。
- **多连接池**：`h3Pool` 在同一个 host 上维护 `h3Connections` 个 `http3.Transport`（默认 `min(4, connections)`），共享一个 UDP socket / `quic.Transport`、TLS 配置（含 64 项 session cache）和 host 失败缓存；每个连接有独立 cwnd/丢包恢复/连接级流控窗口，请求按轮询分发。`h3Connections=1` 时退化为单连接（旧行为）。
- **调优参数（默认全部关闭）**：`h3CongestionControl`（空/`newreno` = 默认 NewReno；`prague` = 实验性 Prague，需要 ECN，不支持时 quic-go 会退回 NewReno；**quic-go v0.67 没有 BBR**）、`h3MaxStreamWindow`（0=quic-go 默认 6MiB）、`h3MaxConnWindow`（0=quic-go 默认 15MiB）。不设置这些字段时行为与默认完全一致。
- 握手空闲超时 5s；某 host 失败后 5 分钟内所有连接都不再尝试 h3（共享失败缓存）；TLS session cache 64 项用于会话恢复/0-RTT。
- `http3` 模式只影响 HTTP(S) 下载及其子请求（镜像探测、HLS/DASH 分片、解析器 HTTP 请求等）；FTP/SFTP/BT/ED2K/Webhook 不受影响。

## 6. 测试

- `internal/engine/http3_test.go`：
  - 真实本地 `http3.Server`：`httpMode:"h3"` 完成分片下载，`appliedHttpMode="h3"`，服务端确认 `ProtoMajor==3`；
  - 仅 TCP HTTPS 的服务端：h3 握手失败后回退 h1 完成下载；
  - `http://` URL：直接回退 h1；
  - 配置代理：`clientFor` 不返回 `h3Transport`；
  - SSRF：回环地址被 `RoundTrip` 与 `dial` 两层拒绝。
- `go test -count=1 ./internal/engine -run TestHTTP3`；全量 `go test -count=1 ./...`。

## 7. 已知限制

- 不支持 HTTP/3 代理（quic-go 的 `http3.Transport` 没有代理支持）。
- 不做 Alt-Svc 发现：按 URL 的 `host:port`（默认 443）直接发起 QUIC 握手；服务端只在 Alt-Svc 声明的其它端口提供 HTTP/3 时无法自动发现。
- 不使用 BBR：quic-go v0.67.0 的 QUIC 拥塞控制是 NewReno/Prague，不是 TCP BBR；`h3CongestionControl` 只能在这两者间切（Prague 实验性、需 ECN）。
- 客户端拥塞控制主要影响 ACK/上传；下载吞吐主要由服务端/CDN 的拥塞控制决定。`h3Max*Window` 只在客户端接收窗口成为瓶颈（高带宽×高 RTT）时有意义，低带宽弱网通常不是瓶颈。
- 多连接不是协议要求：默认 `min(4, connections)` 是为弱网/丢包隔离做的下载器策略；若服务端限制连接数/按连接计费/限速，设 `h3Connections: 1`。
- 不保证所有 CDN 都支持 HTTP/3；不支持时自动回退，首次尝试会付出一次握手超时（5s），之后该 host 5 分钟内直接回退。
- 镜像条带化（多镜像同时分片）仍未实现；h3 只是单个源的传输协议选择。

## 8. 本地弱网基准（用户态模拟）

命令：

```bash
TTS_H3_BENCH=1 go test -count=1 -run TestHTTP3WeakNetworkBenchmark -v -timeout 10m ./internal/engine
```

环境：2MiB 文件、`connections=4`、`minSegmentSize=128KiB`；同一源站同时监听 TCP（h1/h2）与 UDP（h3）。
容器内没有 `CAP_NET_ADMIN`/`tc`，用用户态模拟：

- **带宽**：源站所有响应体共享 500KB/s（4Mbps）限速器；
- **延迟**：TCP/UDP 代理每个方向增加 40ms（RTT≈80ms）；
- **丢包**：h3 在下行真实丢弃 1% UDP 包；TCP 无 raw socket 权限，用近似模型（按 1200B 段、1% 概率给该 TCP 连接加 100ms 重传停顿；h1 的 4 条连接独立，h2 的 4 条 stream 共用同一连接，会互相阻塞）。

最近一次结果（每格 3 次取中位数，wall 为任务总耗时；h3 的 `applied` 都是 `h3`）：

| 场景 | h1 | h2 | h3 单连接（`h3Connections:1`） | h3 四连接（默认，`connections=4`） |
|---|---:|---:|---:|---:|
| 基线（无延迟/限速/丢包） | 0.04s | 0.03s | 0.09s | 0.15s |
| RTT 80ms + 4Mbps | 4.48s | 4.50s | 4.79s | 4.81s |
| RTT 80ms + 4Mbps + 1% 丢包 | 4.51s | 6.39s | 8.99s | **4.79s** |

解读（重要，别过度外推）：

- **无丢包时**，h3 与 h1/h2 基本持平；小文件上 QUIC 握手开销明显（基线 h3 单连接 0.09s、四连接 0.15s，h1/h2 约 0.04s），所以 `httpMode: "h3"` 保持显式 opt-in 是合理的。
- **1% 丢包时，多连接是关键**：单 QUIC 连接 8.99s → 4 条 QUIC 连接 4.79s，接近 h1 的 4.51s，明显好于 h2 的 6.39s（h2 单 TCP 连接队头阻塞）。代价是小文件多几次握手（基线 0.15s）和更多服务端连接；服务端限制连接数时设 `h3Connections: 1`。
- h3 四连接在这个模拟里仍略慢于 h1 四连接（4.79s vs 4.51s）；h1 的 4 条独立 TCP 连接本身就能分摊丢包。h3 的优势主要体现在“同样单连接”时优于 h2 的队头阻塞，以及协议层面的 0-RTT/迁移等；真实移动网络/高丢包环境需要真机复测。
- TCP 丢包是近似模型（按 1200B 段、1% 概率给该 TCP 连接加 100ms 重传停顿；h1 的 4 条连接独立，h2 的 4 条 stream 共用同一连接 gate），h3 丢包是真实下行 UDP 丢包；**这不是真实内核 TCP 对比**。
- 拥塞控制/流控调优（`h3CongestionControl`/`h3MaxStreamWindow`/`h3MaxConnWindow`）默认全部关闭；本轮没有单独测它们的收益。客户端 CC 主要影响 ACK/上传，下载吞吐主要受服务端 CC 影响；quic-go v0.67 没有 BBR。
