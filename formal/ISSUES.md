# tts-kernel 形式化验证——发现并已修复的实现问题

> 来源：`formal/` 形式化验证套件（Coq / TLA+ / Go harness / 三方差分）
> 发现日期：2026-12-31
> 修复日期：2027-01-01（本地 main，尚未发版）
> 状态：**7/7 已修复**，每条都有回归测试；`go test -count=1 ./...` 173 个测试全绿，
> `./formal/run-all.sh --strict` 11/11 PASS（Content-Range 差分 40 向量 / 760 项比对，0 mismatch）。

修复涉及：
- `internal/engine/segment.go`：`ParseContentRange` 严格化（#1–#5）
- `internal/aria2/rpc.go`：查询串解析错误检查与 JSONP 拒绝（#6）、token 常量时间比较（#7）
- 回归测试：`internal/engine/engine_test.go`、`internal/aria2/rpc_security_test.go`
- 形式化镜像同步：`formal/harness/range/main.go`、`formal/harness/range/ref.py`、`formal/harness/range/run_diff.py`（输入头 37→40，40 向量 / 760 项比对）
- 文档/模型注释：`docs/aria2-rpc.md`、`formal/tla/ARPCAuth.tla`

---

## 1. ParseContentRange 接受区间倒置（start > end）

**严重程度**：低（不直接导致越界写入，但违反 HTTP 206 语义）

**源码**：`internal/engine/segment.go` `ParseContentRange`

**现象（修复前）**：
```go
ParseContentRange("bytes 10-5/100")  // → (10, 5, 100, nil)，未报错
```

**原因**：解析只拆 "-" 并 ParseInt，不校验 start ≤ end。

**修复**：解析出 start/end 后校验 `start > end` 直接返回错误（`invalid Content-Range ...: start > end`）。
**回归**：`TestParseContentRange`（"bytes 10-5/100" 必须失败）；差分向量同项。

---

## 2. ParseContentRange 接受负数 end / total

**严重程度**：低（下游 ValidateRange 会拦截大部分，但 total ≤ 0 未拦截）

**现象（修复前）**：
```go
ParseContentRange("bytes 0--99/1000")  // → (0, -99, 1000, nil)
ParseContentRange("bytes 0-99/-1")     // → (0, 99, -1, nil)
ParseContentRange("bytes 0-99/0")      // → (0, 99, 0, nil)
```

**原因**：`strconv.ParseInt` 默认接受负号，且 `total` 未做 > 0 校验。

**修复**：新增 `parseRangeUint`（只接受 ASCII 数字，拒绝 `+`/`-`/空白/下划线/`0x`，溢出报错）。
end/total 不再是负数；`total == 0` 报错（合法 total 必 > 0）。`*` 总长单独走 total=0 分支（见 #5）。
**回归**：`TestParseContentRange`（`0--99/1000`、`0-99/-1`、`0-99/0`、`0-0/0` 必须失败）。

---

## 3. ParseContentRange 接受 end ≥ total

**严重程度**：中（违反 RFC 7233 的 end < total 不变量；但 ValidateRange 的 gotEnd ≤ reqEnd 已保证不会越界写入）

**现象（修复前）**：
```go
ParseContentRange("bytes 0-99/50")  // → (0, 99, 50, nil)
```

**原因**：只拆 "-" 和 "/"，不校验 end < total。

**修复**：`total > 0` 时校验 `end < total`，否则报错（`invalid Content-Range ...: end >= total`）。
`bytes 0-99/100` 仍合法（end == total-1）。
**回归**：`TestParseContentRange`（`0-99/50` 必须失败、`0-99/100` 必须成功）；差分向量同项。

---

## 4. ParseContentRange 接受 "+" 前缀与前导零

**严重程度**：低（不影响正确性，只是不符合严格的 HTTP 语法）

**现象（修复前）**：
```go
ParseContentRange("bytes +5-9/100")    // → (5, 9, 100, nil)
ParseContentRange("bytes 01-09/0100")  // → (1, 9, 100, nil)
```

**原因**：`strconv.ParseInt` 默认接受正号与前导零。

**修复**：改为只接受 ASCII 数字（拒绝 `+`、`-`、空白等所有非数字字符）。
**前导零保留为合法**：RFC 9110 的 `first-pos`/`last-pos`/`complete-length` 是 `1*DIGIT`，且规范要求接收方忽略合理的前导零（`01-09/0100` → `1-9/100`）。因此只拒绝 `+` 等符号，不拒绝前导零；已在 `ParseContentRange` 注释与差分向量注释中写明。
**回归**：`TestParseContentRange`（`+5-9/100`、`0-99/+5` 必须失败；`01-09/0100` 必须成功）；差分向量含 `01-09/0100`、`00-00/0001`。

---

## 5. `*` 区间与 total 归零后的区分缺失

**严重程度**：低（上游不会把 `*` 区间交给分段规划）

**现象（修复前）**：
```go
ParseContentRange("bytes */1000")   // → (0, 0, 1000, nil)
ParseContentRange("bytes 0-99/*")   // → (0, 99, 0, nil)
```

`*` 区间与真实 `0-0` 在返回值上无法区分；`*` total 与 `total=0` 同理。

**修复**（不改函数签名）：
- `bytes */total` 是 RFC 9110 的 **unsatisfied-range**（只用于 416 响应）；`ParseContentRange` 只服务 206 响应，
  因此直接报错（`invalid Content-Range ...: unsatisfied range */total is not a 206 range`），不再与真实 `0-0` 混淆。
  调用方（`probe` 与 `segmentOnce`）都只在 206 分支调用，416 分支不经过此解析。
- `bytes start-end/*` 仍合法，返回 `total = 0` 表示「未知总长」；由于修复 #2 后合法 total 必 > 0，
  `total == 0` 唯一表示 `*`，与真实 total=0 不再歧义（真实 total=0 会报错）。
- 两个调用方都只在 `Total > 0` 时启用分片；`Total == 0` 自动走单流，未知总长不会被交给分段规划。

**回归**：`TestParseContentRange`（`*/1000`、`*/*` 必须失败；`0-99/*` 返回 total=0）；差分向量同项。

---

## 6. jsoncallback 含裸分号时绕过 403-cb（无 XSS，但与直觉不符）

**严重程度**：低（返回体是纯 JSON 而非 JSONP 包装，不构成 XSS 注入；但「所有非法 jsoncallback 必 403」的审计直觉被打破）

**源码**：`internal/aria2/rpc.go` `handleHTTP` + Go 标准库 `net/url.ParseQuery`

**现象（修复前）**：
```go
// secret 为空、Host=127.0.0.1:6800
GET /jsonrpc?method=aria2.getVersion&jsoncallback=alert(1)     // → 403 forbidden: invalid jsoncallback
GET /jsonrpc?method=aria2.getVersion&jsoncallback=alert(1)%3B  // → 403 forbidden: invalid jsoncallback
GET /jsonrpc?method=aria2.getVersion&jsoncallback=alert(1);    // → 200 application/json（G5 被跳过）
GET /jsonrpc?method=aria2.getVersion&jsoncallback=alert(1);x=1 // → 200 application/json（同上）
```

**原因**：Go 的 `url.ParseQuery`（`net/url/url.go:986-989`）遇到含裸 `;` 的 key=value 段时，整段丢弃并记录 error；`r.URL.Query()` 忽略该 error。因此 `r.URL.Query().Get("jsoncallback")` 得到 `""`，`if jsonp != ""` 不成立，G5 整段跳过。同一段中 `;` 后续的参数（如 `method=...`）也一并丢失。

**修复**：`handleHTTP` 改为显式 `query, qerr := url.ParseQuery(r.URL.RawQuery)` 并检查 `qerr`，后续 `method`/`params`/`id`/`jsoncallback` 全部使用这一次解析结果：
- `qerr != nil` 且畸形 `&` 分段（含裸 `;` 或非法 `%` 转义）涉及 `jsoncallback` → **403 `forbidden: invalid jsoncallback`**；
- `qerr != nil` 且与 `jsoncallback` 无关 → **400 `bad request: invalid query`**；
- 解析成功时沿用原校验：回调名只允许 `[A-Za-z0-9_$.]`、长度 ≤ 64、来源必须回环，否则 403。

即 `jsoncallback=alert(1);`、`jsoncallback=alert(1);x=1`、`jsoncallback=leak;` 现在都 403；普通 `jsoncallback=leak` 仍 200 且为 `application/javascript`；无回调名的畸形查询返回 400、不派发。
**回归**：`TestJSONPCallbackQueryValidation`（覆盖 10 种查询串：非法字符、`%3B`、裸 `;`、`;x=1`、合法回调、无回调、无关畸形、混合畸形、空值）；`ARPCAuth.tla` 注释已同步（G5 在解析阶段拒绝畸形查询串）。

---

## 7. rpc.go token 比较不是常量时间

**严重程度**：低（aria2 RPC 默认只监听回环；secret 校验在启动时 fail-closed；实际攻击面极小）

**源码**：`internal/aria2/rpc.go` `dispatch`

**现象（修复前）**：
```go
if rawString(params[0]) != "token:"+s.cfg.Secret { ... }
```

**修复**：改用 `crypto/subtle.ConstantTimeCompare([]byte(got), []byte("token:"+s.cfg.Secret))`，
去掉了先 `HasPrefix("token:")` 再比较的分支（完整比较已隐含前缀要求）。长度不同时 `ConstantTimeCompare` 立即返回 0 属标准行为。
**回归**：`TestAria2SecretAuth` + `TestRPCSecretTokenExactMatch`（缺失、前缀不足、多后缀、无 `token:`、带尾随空格均 Unauthorized；正确 token 通过）。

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

## 修复优先级与结果

| 优先级 | 问题 | 修复 | 回归 |
|---|---|---|---|
| P2 | #3 end ≥ total | `ParseContentRange` 校验 `end < total` | `TestParseContentRange` + 差分 |
| P2 | #6 jsoncallback 分号 | 检查 `url.ParseQuery` 错误，畸形查询 403/400 | `TestJSONPCallbackQueryValidation` |
| P3 | #1 区间倒置 | `start > end` 报错 | `TestParseContentRange` + 差分 |
| P3 | #2 负数 end/total | 仅 ASCII 数字；total 必须 > 0 | `TestParseContentRange` + 差分 |
| P3 | #7 非常量时间 | `crypto/subtle.ConstantTimeCompare` | `TestAria2SecretAuth` + `TestRPCSecretTokenExactMatch` |
| P4 | #4 +号/前导零 | 拒绝 `+`/符号；按 RFC 保留前导零 | `TestParseContentRange` + 差分 |
| P4 | #5 * 区间区分 | `*/total` 报错（416 专用）；`*` 总长以 total=0 唯一表示 | `TestParseContentRange` + 差分 |
