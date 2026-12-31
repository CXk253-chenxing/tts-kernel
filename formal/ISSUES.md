# tts-kernel 形式化验证——发现但未修的实现问题（待修清单）

> 来源：`formal/` 形式化验证套件（Coq / TLA+ / Go harness / 三方差分）
> 日期：2026-12-31
> 状态：全部已报告、未修复。每条附最小复现与建议修法。

---

## 1. ParseContentRange 接受区间倒置（start > end）

**严重程度**：低（不直接导致越界写入，但违反 HTTP 206 语义）

**源码**：`internal/engine/segment.go` `ParseContentRange`

**现象**：
```go
ParseContentRange("bytes 10-5/100")  // → (10, 5, 100, nil)，未报错
```

**原因**：解析只拆 "-" 并 ParseInt，不校验 start ≤ end。

**建议修法**：ParseInt 之后加 `if start > end { return fmt.Errorf("range start > end") }`。

---

## 2. ParseContentRange 接受负数 end / total

**严重程度**：低（下游 ValidateRange 会拦截大部分，但 total ≤ 0 未拦截）

**现象**：
```go
ParseContentRange("bytes 0--99/1000")  // → (0, -99, 1000, nil)
ParseContentRange("bytes 0-99/-1")     // → (0, 99, -1, nil)
ParseContentRange("bytes 0-99/0")      // → (0, 99, 0, nil)
```

**原因**：`strconv.ParseInt` 默认接受负号，且 `total` 未做 > 0 校验。

**建议修法**：ParseInt 之后对 end 和 total 分别加 `if end < 0 { ... }` / `if total < 0 { ... }`；total == 0 时也应报错（或按 HTTP 规范视为 "invalid range"）。

---

## 3. ParseContentRange 接受 end ≥ total

**严重程度**：中（违反 RFC 7233 的 end < total 不变量；但 ValidateRange 的 gotEnd ≤ reqEnd 已保证不会越界写入）

**现象**：
```go
ParseContentRange("bytes 0-99/50")  // → (0, 99, 50, nil)
```

**原因**：只拆 "-" 和 "/"，不校验 end < total。

**建议修法**：total > 0 时加 `if end >= total { return ... }`。

---

## 4. ParseContentRange 接受 "+" 前缀与前导零

**严重程度**：低（不影响正确性，只是不符合严格的 HTTP 语法）

**现象**：
```go
ParseContentRange("bytes +5-9/100")    // → (5, 9, 100, nil)
ParseContentRange("bytes 01-09/0100")  // → (1, 9, 100, nil)
```

**原因**：`strconv.ParseInt` 默认接受正号与前导零。

**建议修法**：如果要求严格 HTTP 语法，用 `strconv.ParseUint` 或在 ParseInt 前检查首个字节是否为 '-' 以外的数字。

---

## 5. `*` 区间与 total 归零后的区分缺失

**严重程度**：低（上游不会把 `*` 区间交给分段规划）

**现象**：
```go
ParseContentRange("bytes */1000")   // → (0, 0, 1000, nil)
ParseContentRange("bytes 0-99/*")   // → (0, 99, 0, nil)
```

`*` 区间与真实 `0-0` 在返回值上无法区分；`*` total 与 `total=0` 同理。

**建议修法**：如果调用方需要区分，可额外返回两个 bool（hasRange / hasTotal），或在返回值中用一个哨兵值标记 `*`。

---

## 6. jsoncallback 含裸分号时绕过 403-cb（无 XSS，但与直觉不符）

**严重程度**：低（返回体是纯 JSON 而非 JSONP 包装，不构成 XSS 注入；但「所有非法 jsoncallback 必 403」的审计直觉被打破）

**源码**：`internal/aria2/rpc.go:218` + Go 标准库 `net/url.ParseQuery`

**现象**：
```go
// secret 为空、Host=127.0.0.1:6800
GET /jsonrpc?method=aria2.getVersion&jsoncallback=alert(1)     // → 403 forbidden: invalid jsoncallback
GET /jsonrpc?method=aria2.getVersion&jsoncallback=alert(1)%3B  // → 403 forbidden: invalid jsoncallback
GET /jsonrpc?method=aria2.getVersion&jsoncallback=alert(1);    // → 200 application/json（G5 被跳过）
GET /jsonrpc?method=aria2.getVersion&jsoncallback=alert(1);x=1 // → 200 application/json（同上）
```

**原因**：Go 的 `url.ParseQuery`（`net/url/url.go:986-989`）遇到含裸 `;` 的 key=value 段时，整段丢弃并记录 error；`r.URL.Query()` 忽略该 error。因此 `r.URL.Query().Get("jsoncallback")` 得到 `""`，`if jsonp != ""` 不成立，G5 整段跳过。同一段中 `;` 后续的参数（如 `method=...`）也一并丢失。

**建议修法**：
- 方案 A：在 G5 之前加 `if raw := r.URL.RawQuery; strings.Contains(raw, ";") { reject }`；
- 方案 B：改用 `r.URL.Query()` 后检查 error 而非忽略；
- 方案 C：把 jsoncallback 的存在性判定改为检查 `r.URL.RawQuery` 是否含 `"jsoncallback="` 子串，而不依赖 `Query().Get()` 的解析结果。

---

## 7. rpc.go token 比较不是常量时间

**严重程度**：低（aria2 RPC 默认只监听回环；secret 校验在启动时 fail-closed；实际攻击面极小）

**源码**：`internal/aria2/rpc.go:315`

**现象**：token 校验用普通字符串 `!=`：
```go
if rawString(params[0]) != "token:"+s.cfg.Secret { ... }
```

**建议修法**：改用 `crypto/subtle.ConstantTimeCompare` 或 `subtle.ConstantTimeEq`。

---

## 附：已确认无问题的项（形式化验证中排查过）

| 项 | 结论 |
|---|---|
| PlanSegments 分片规划 | 覆盖完整、互斥、长度守恒、段数 ≤ min(conn,64)、末段到 total-1（Coq 36 条定理 + TLA+ 1281 states） |
| sanitizeName | 清洗后无分隔符/控制字符/非法字符/保留名，≤255 字节 |
| safeRelJoin / SafeSubDir | 成功 ⟹ 分量安全、在 base 内；失败 ⟺ 含 ".." |
| checkNoSymlinkChain | 符号链接逃逸必拒 |
| PathWithinRoot / CheckAllowedDir | 白名单非空 ⟹ dir 不在任何 root 内必拒 |
| ValidateRange | gotEnd > reqEnd 必拒（不越界写入） |
| finalizeFile | close 先于 rename；不存在 part 与 final 同时可见；失败可恢复 |
| NDJSON rid 回显 | rid 不串台、同 rid 只回一次、终态互斥且不可变 |
| aria2 RPC 鉴权 | cross-site 一律拒、非回环 Origin 一律拒、Host 只拦不放、fail-closed |

---

## 修复优先级建议

| 优先级 | 问题 | 理由 |
|---|---|---|
| P2 | #3 end ≥ total | 违反 HTTP 规范，虽然 ValidateRange 兜底 |
| P2 | #6 jsoncallback 分号 | 审计/策略拦截可能与直觉不符 |
| P3 | #1 区间倒置 | 语义不干净但不越界 |
| P3 | #2 负数 end/total | 同上 |
| P3 | #7 非常量时间 | 攻击面极小 |
| P4 | #4 +号/前导零、#5 * 区间区分 | 语法洁癖 |
