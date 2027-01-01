---- MODULE ARPCAuth ----
(***************************************************************************)
(* ARPCAuth —— tts-kernel 内嵌 aria2 兼容 JSON-RPC 端点的「鉴权决策表」。   *)
(*                                                                        *)
(* 对应 Go 源码（/root/tts-kernel/internal/aria2/rpc.go）：                 *)
(*   * handleHTTP          rpc.go:201-331   —— 请求流水线（六道闸 + 派发）   *)
(*   * validateListener    rpc.go:182-187   —— 启动期 fail-closed           *)
(*   * isLoopbackHostport  rpc.go:126-141   —— Host 回环判定                *)
(*   * isLoopbackOrigin    rpc.go:143-151   —— Origin 回环判定              *)
(*   * isLoopbackRemote    rpc.go:153-168   —— TCP 来源回环判定            *)
(*   * listenerIsLoopback  rpc.go:170-180   —— 监听地址回环判定            *)
(*   * dispatch            rpc.go:332-360   —— token 校验（params[0]）      *)
(*   * Handler             rpc.go:118-123   —— /jsonrpc 与 / 共用同一 handler *)
(*                                                                        *)
(* 处理顺序（严格按源码行号递增，先到先拒 / first-deny-wins）：            *)
(*   G1 rpc.go:203-210  Origin 非空且非回环            → 403 cross-origin   *)
(*   G2 rpc.go:219-222  Sec-Fetch-Site: cross-site      → 403 cross-site     *)
(*   G3 rpc.go:223-226  secret=="" 且 Host 非空非回环   → 403 non-loopback   *)
(*   G4 rpc.go:227-230  OPTIONS                        → 204（不派发）      *)
(*   G5 rpc.go:231-258  查询串畸形 / jsoncallback 非法或来源非回环 → 403/400 *)
(*   G6 rpc.go:336-350  secret!="" 且 token 不精确匹配  → JSON-RPC Unauthorized *)
(*   否则                                                → dispatch（派发）   *)
(*                                                                        *)
(* 建模行为：                                                            *)
(*   把一次请求摘要为记录 req = [method, origin, site, host, remote, cb,   *)
(*   tok]，把服务配置摘要为 cfg = [secret, listener]。Decide() 按上面的    *)
(*   顺序实现「第一道失败的闸决定结果」，Expect() 是按规格文字独立重写的  *)
(*   判定表，InvTableAgreement 断言两者一致（防转写笔误）。                 *)
(*   状态机：Start 模拟 validateListener 的 fail-closed；Handle 枚举全部   *)
(*   请求组合并调用 Decide，从而把「到达派发」变成可达状态上的性质。     *)
(*                                                                        *)
(* 验证的不变式（见文件末尾 Inv 汇总与 ARPCAuth.cfg）：                    *)
(*   TypeOK                        类型正确                                *)
(*   InvNoSecretLoopbackOnly       无 secret ⇒ 只允许回环放行              *)
(*   InvNoSecretAllowsLoopback     无 secret 且请求干净 ⇒ 确实放行（非空真）*)
(*   InvCrossSiteAlwaysDenied      cross-site 一律拒绝（即使配了 secret）   *)
(*   InvNonLoopbackOriginDenied    非回环 Origin 一律拒绝                   *)
(*   InvHostOnlyBlocks             Host 只拦不放（非回环 Host + 无 secret）  *)
(*   InvForgedHostNoBypass         伪造回环 Host 不能免 token              *)
(*   InvCbInjectionGuard           jsoncallback 注入防护                   *)
(*   InvTokenExact                 配置非空 secret ⇒ token 必须精确匹配     *)
(*   InvTokenWrongNeverDispatches  token 错误/缺失 ⇒ 永不到达派发           *)
(*   InvTokenIrrelevantWithoutSecret secret 为空 ⇒ token 检查被跳过         *)
(*   InvListenerFailClosed         启动期：secret 空 ⇒ 监听必须回环          *)
(*   InvListenerRejectsUnsafe      空 secret + 非回环监听 ⇒ 服务不运行      *)
(*   InvFailClosed                 到达派发 ⇒ 满足全部放行条件              *)
(*   InvDenyNeverDispatches        所有拒绝路径都到不了派发动作            *)
(*   InvOrderFirstDenyWins        闸门优先级与源码顺序一致                *)
(*   InvTableAgreement             Decide 与独立判定表 Expect 一致         *)
(*                                                                        *)
(* 抽象边界（重要的「没建模什么」）：                                    *)
(*   A1 回环判定被抽象成有限枚举：Origin/Host/Remote 各取一个回环样本与   *)
(*      一个非回环样本（样本串与 Go 差分测试用的是同一批字面量）。         *)
(*      isLoopbackHostport/isLoopbackOrigin/isLoopbackRemote 的真实判定    *)
(*      正确性由 Go 侧差分测试保证，而不是由 TLA+ 保证。                   *)
(*   A2 secret 抽象成有限集合 SecretSet = {"", "s3cr3t"}；空/非空两态即可  *)
(*      覆盖「有无 secret」的全部分支（dispatch 只区分 cfg.Secret==""）。  *)
(*   A3 jsoncallback 抽象成 {无, 合法, 非法字符} 三态；长度上限 64 与字符  *)
(*      集合在 Go 侧逐字符判定，模型只区分「合法/非法」。                  *)
(*   A4 token 抽象成 {正确, 错误, 缺失} 三态（相对当前 secret）；源码用    *)
(*      crypto/subtle.ConstantTimeCompare 做常量时间比较。                  *)
(*   A5 不建模并发/竞态、不建模 HTTP 解析细节、不建模 dispatch 之后的    *)
(*      具体方法（addUri/remove/shutdown 等）的业务语义。                  *)
(*   A6 不建模 TLS：rpc.go 的 handler 跑在明文 HTTP 上，回环监听场景下   *)
(*      依赖 loopback 网络命名空间的可达性。                              *)
(*                                                                        *)
(* 验证结论（TLC 2026.12.27：Model checking completed. No error has been  *)
(* found.；4381 distinct states / 6386055 states generated）：           *)
(*   全部 17 条不变式（Inv 汇总 + 逐条声明于 ARPCAuth.cfg）均成立。        *)
(*   下列判定表由 Decide()/Expect() 交叉校验，并与 Go 真实 handleHTTP   *)
(*   的 2916 组 (secret × 7 字段，非法 cb 样本为 "bad(cb)") 差分测试     *)
(*   逐一吻合。查询串畸形（如含裸 ";" 导致 url.ParseQuery 失败）时，     *)
(*   G5 在解析阶段直接拒绝：涉及 jsoncallback 为 403，否则 400；该分支    *)
(*   不在本模型的 cb 三态抽象内，见文末「实现说明」。                     *)
(*   优先级 G1→G6→allow 自上而下（先到先拒）；行内「任意」表示不参与       *)
(*   该闸判定，且前序闸门均已通过。「回环/非回环」指样本是否指向回环。     *)
(*                                                                        *)
(*   字段域：secret∈{空, 非空(s3cr3t)}；origin∈{空, 回环, 非回环}；       *)
(*     fetchSite∈{无, same-origin, cross-site}；                          *)
(*     host∈{空, 回环, 非回环}；remote∈{回环, 非回环}；                  *)
(*     jsoncallback∈{无(absent), 合法(valid), 非法(含非法字符)}；          *)
(*     token∈{正确(correct), 错误(wrong), 无(none)}。                    *)
(*   注：method=OPTIONS 在第 4 闸返回 204-preflight；以下各行的默认 method *)
(*     为 POST/GET（非 OPTIONS）。                                         *)
(*                                                                        *)
(*   [G1] origin=非回环                                                   *)
(*        secret=任意 | site=任意 | host=任意 | remote=任意 | cb=任意      *)
(*        | token=任意  ⇒ 403  `403-origin`  (forbidden: cross-origin      *)
(*                        request)                                        *)
(*   [G2] origin∈{空,回环} 且 site=cross-site                             *)
(*        secret=任意 | host=任意 | remote=任意 | cb=任意 | token=任意     *)
(*        ⇒ 403  `403-site`                                               *)
(*        (forbidden: cross-site request requires --rpc-secret)           *)
(*   [G3] secret=空 且 host=非回环                                        *)
(*        origin∈{空,回环} | site≠cross-site | remote=任意 | cb=任意       *)
(*        | token=任意 ⇒ 403  `403-host`                                  *)
(*        (forbidden: non-loopback Host requires --rpc-secret)            *)
(*   [G4] method=OPTIONS（且 G1..G3 通过）                                *)
(*        origin∈{空,回环} | site≠cross-site                              *)
(*        | host∈{空,回环} ∪ {非回环(仅 secret 非空)}                     *)
(*        | remote=任意 | cb=任意 | token=任意                            *)
(*        ⇒ 204  `204-preflight` (No Content，不进入派发)                  *)
(*   [G5] cb≠无 且 (cb=非法 或 remote=非回环)                             *)
(*        secret=任意 | origin∈{空,回环} | site≠cross-site                *)
(*        | host∈{空,回环} ∪ {非回环(仅 secret 非空)} | token=任意         *)
(*        ⇒ 403  `403-cb` (forbidden: invalid jsoncallback)               *)
(*   [G6] secret=非空 且 token≠正确                                       *)
(*        origin∈{空,回环} | site≠cross-site | host=任意                  *)
(*        | remote=任意 | cb∈{无,合法}                                    *)
(*        ⇒ 200  `unauthorized` (JSON-RPC error 1: Unauthorized)          *)
(*   [allow] 以上全通过                                                    *)
(*        origin∈{空,回环} | site≠cross-site                              *)
(*        | host∈{空,回环} ∪ {非回环(仅 secret 非空)}                     *)
(*        | remote=任意 | cb∈{无,合法}                                    *)
(*        | token=正确(仅 secret 非空) / 任意(secret 空)                   *)
(*        ⇒ 200  `dispatch` (进入 dispatch())                             *)
(*                                                                        *)
(*   简洁判定式（G1..G5 全通过且 method≠OPTIONS 的前提下）：               *)
(*     allow ⇔ (secret = "" ∨ token = "correct")                          *)
(*          ∧ (secret ≠ "" ∨ Host 空/回环)                                *)
(*          ∧ (cb 无 ∨ (cb 合法 ∧ remote 回环))                            *)
(*   其中 Origin 空/回环 与 Sec-Fetch-Site≠cross-site 是无条件前提。      *)
(*                                                                        *)
(*   实现说明（与模型的对应关系）：                                        *)
(*     1) handleHTTP 用 url.ParseQuery 解析查询串并检查 error；畸形查询串  *)
(*        在 G5 直接拒绝（jsoncallback 相关 → 403，其余 → 400），不再     *)
(*        静默丢段，因此不会出现「带非法回调名却返回 200 纯 JSON」。       *)
(*     2) dispatch 用 crypto/subtle.ConstantTimeCompare 比较 "token:"+secret， *)
(*        行为与模型的 token 三态一致（比较耗时不是模型属性）。            *)
(***************************************************************************)

EXTENDS Naturals, Sequences, TLC, FiniteSets

(***************************************************************************)
(* 1. 有限抽象域（不依赖 TLC CONSTANTS，任何 .cfg 都能跑）                  *)
(***************************************************************************)

\* 服务端 secret：空 / 非空两种抽象（对应 cfg.Secret == "" 的唯一分支）
SecretSet == { "", "s3cr3t" }

\* 监听地址（rpc.go:182-187 validateListener 用 ln.Addr() 判定）
ListenerSet == { "127.0.0.1:6800", "0.0.0.0:6800" }

\* 请求方法（rpc.go:227 OPTIONS；rpc.go:270 GET；其余 POST）
MethodSet == { "POST", "GET", "OPTIONS" }

\* Origin 头（rpc.go:203-210）
OriginSet == { "", "http://127.0.0.1:8080", "http://evil.example" }

\* Sec-Fetch-Site 头（rpc.go:219-222）
SiteSet == { "", "same-origin", "cross-site" }

\* Host 头（rpc.go:223-226）
HostSet == { "", "127.0.0.1:6800", "evil.example" }

\* TCP 来源地址 r.RemoteAddr（rpc.go:254 isLoopbackRemote）
RemoteSet == { "127.0.0.1:41337", "10.0.0.2:41337" }

\* jsoncallback 查询参数（rpc.go:231-258）
CbSet == { "absent", "valid", "invalid" }

\* token（rpc.go:336-350，相对当前 secret 分类）
TokenSet == { "correct", "wrong", "none" }

\* 一次请求的摘要
ReqSet ==
  { [method |-> m, origin |-> o, site |-> s, host |-> h,
     remote |-> rm, cb |-> c, tok |-> t] :
      m \in MethodSet, o \in OriginSet, s \in SiteSet, h \in HostSet,
      rm \in RemoteSet, c \in CbSet, t \in TokenSet }

\* 服务配置
CfgSet == { [secret |-> sc, listener |-> li] : sc \in SecretSet, li \in ListenerSet }

\* 结果枚举：拒绝原因码 + 放行
OutcomeSet == { "none", "403-origin", "403-site", "403-host", "403-cb",
                "unauthorized", "204-preflight", "dispatch" }

(***************************************************************************)
(* 2. 回环分类谓词（对应 rpc.go:126-180）                                    *)
(***************************************************************************)

\* isLoopbackHostport（rpc.go:126-141）："127.0.0.1:6800" 解析出回环 IP
HostLoopback(h) == h = "127.0.0.1:6800"

\* isLoopbackOrigin（rpc.go:143-151）：url.Parse 后 u.Host 指向回环
OriginLoopback(o) == o = "http://127.0.0.1:8080"

\* isLoopbackRemote（rpc.go:153-168）：TCP 对端地址，客户端不可伪造
RemoteLoopback(rm) == rm = "127.0.0.1:41337"

\* listenerIsLoopback（rpc.go:170-180）：ln.Addr() 的 TCPAddr.IP.IsLoopback()
ListenerLoopback(li) == li = "127.0.0.1:6800"

(***************************************************************************)
(* 3. 各道闸的「通过」谓词                                                 *)
(***************************************************************************)

\* G1：Origin 为空，或指向回环（rpc.go:203-210）
GateOriginPass(rq) == (rq.origin = "") \/ OriginLoopback(rq.origin)

\* G2：Sec-Fetch-Site 不是 cross-site（rpc.go:219 用 EqualFold，模型取值已归一）
GateSitePass(rq) == rq.site # "cross-site"

\* G3：配置了 secret 时 Host 完全不参与判定（Host 只拦不放）
GateHostPass(rq, cf) == (cf.secret # "") \/ (rq.host = "") \/ HostLoopback(rq.host)

\* G4：OPTIONS 预检在 G1-G3 之后、G5 之前
GateOptionsPass(rq) == rq.method # "OPTIONS"

\* G5：jsoncallback 缺省则整段跳过；存在则要求「字符集合法」且「来源回环」
\*     （rpc.go:254 是 !ok || !isLoopbackRemote(...) —— 逻辑与，不是逻辑或）
GateCbPass(rq) ==
  (rq.cb = "absent") \/ ((rq.cb = "valid") /\ RemoteLoopback(rq.remote))

\* G6：secret 非空时 token 必须精确等于 "token:"+secret（rpc.go:336-350）
GateTokenPass(rq, cf) == (cf.secret = "") \/ (rq.tok = "correct")

(***************************************************************************)
(* 4. Decide：按源码顺序的 first-deny-wins 决策函数                          *)
(***************************************************************************)

Decide(rq, cf) ==
  IF ~GateOriginPass(rq) THEN "403-origin"
  ELSE IF ~GateSitePass(rq) THEN "403-site"
  ELSE IF ~GateHostPass(rq, cf) THEN "403-host"
  ELSE IF ~GateOptionsPass(rq) THEN "204-preflight"
  ELSE IF ~GateCbPass(rq) THEN "403-cb"
  ELSE IF ~GateTokenPass(rq, cf) THEN "unauthorized"
  ELSE "dispatch"

(***************************************************************************)
(* 5. Expect：按规格文字独立重写的判定表（用于交叉校验）                      *)
(***************************************************************************)

Expect(rq, cf) ==
  IF (rq.origin # "") /\ ~OriginLoopback(rq.origin) THEN "403-origin"
  ELSE IF rq.site = "cross-site" THEN "403-site"
  ELSE IF (cf.secret = "") /\ (rq.host # "") /\ ~HostLoopback(rq.host) THEN "403-host"
  ELSE IF rq.method = "OPTIONS" THEN "204-preflight"
  ELSE IF (rq.cb # "absent") /\ ((rq.cb = "invalid") \/ ~RemoteLoopback(rq.remote)) THEN "403-cb"
  ELSE IF (cf.secret # "") /\ (rq.tok # "correct") THEN "unauthorized"
  ELSE "dispatch"

(***************************************************************************)
(* 6. 状态机                                                                *)
(***************************************************************************)

VARIABLES cfg, up, handled, req, outcome, disp

vars == << cfg, up, handled, req, outcome, disp >>

\* 初始：服务尚未启动；尚未处理任何请求（outcome = "none"）
Init ==
  /\ cfg \in CfgSet
  /\ up = FALSE
  /\ handled = FALSE
  /\ req = [method |-> "POST", origin |-> "", site |-> "", host |-> "",
           remote |-> "127.0.0.1:41337", cb |-> "absent", tok |-> "correct"]
  /\ outcome = "none"
  /\ disp = FALSE

\* validateListener（rpc.go:182-187）：secret 空 ⇒ 监听必须回环，否则启动失败
ListenerAccepted(cf) == (cf.secret # "") \/ ListenerLoopback(cf.listener)

Start ==
  /\ ~up
  /\ up' = ListenerAccepted(cfg)
  /\ UNCHANGED << cfg, handled, req, outcome, disp >>

\* 处理一个请求（rpc.go:201-331）
Handle ==
  /\ up
  /\ req' \in ReqSet
  /\ outcome' = Decide(req', cfg)
  /\ disp' = (outcome' = "dispatch")
  /\ handled' = TRUE
  /\ UNCHANGED << cfg, up >>

Idle == UNCHANGED vars

Next == Start \/ Handle \/ Idle

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* 7. 不变式                                                                *)
(***************************************************************************)

TypeOK ==
  /\ cfg \in CfgSet
  /\ up \in BOOLEAN
  /\ handled \in BOOLEAN
  /\ req \in ReqSet
  /\ outcome \in OutcomeSet
  /\ disp \in BOOLEAN

\* 1. 无 secret ⇒ 只允许回环：secret 为空时，只有
\*    (Origin 空或回环) ∧ (Sec-Fetch-Site ≠ cross-site) ∧ (Host 空或回环)
\*    ∧ (jsoncallback 空或字符集合法 ∧ 远程地址回环) 才允许进入派发。
InvNoSecretLoopbackOnly ==
  handled /\ (cfg.secret = "") /\ (outcome = "dispatch") =>
    /\ (req.origin = "") \/ OriginLoopback(req.origin)
    /\ req.site # "cross-site"
    /\ (req.host = "") \/ HostLoopback(req.host)
    /\ (req.cb = "absent") \/ ((req.cb = "valid") /\ RemoteLoopback(req.remote))

\* 1b. 非空真：上述条件全部满足且不是 OPTIONS 时，确实会放行（闸门不是空转）
InvNoSecretAllowsLoopback ==
  handled
  /\ (cfg.secret = "")
  /\ ((req.origin = "") \/ OriginLoopback(req.origin))
  /\ req.site # "cross-site"
  /\ ((req.host = "") \/ HostLoopback(req.host))
  /\ ((req.cb = "absent") \/ ((req.cb = "valid") /\ RemoteLoopback(req.remote)))
  /\ req.method # "OPTIONS"
  => outcome = "dispatch"

\* 2. cross-site 一律拒绝（无论是否配置 secret；rpc.go:219-222）
InvCrossSiteAlwaysDenied ==
  handled /\ (req.site = "cross-site") => outcome # "dispatch"

\* 3. 非回环 Origin 一律拒绝（rpc.go:205-208）
InvNonLoopbackOriginDenied ==
  handled /\ (req.origin # "") /\ ~OriginLoopback(req.origin) => outcome # "dispatch"

\* 4. Host 只拦不放：非回环 Host + 无 secret ⇒ 必须拒绝（rpc.go:223-226）
InvHostOnlyBlocks ==
  handled /\ (cfg.secret = "") /\ (req.host # "") /\ ~HostLoopback(req.host)
  => outcome # "dispatch"

\* 4b. 伪造回环 Host 不能免 token（rpc.go:336-350：鉴权只看 Secret+token）
InvForgedHostNoBypass ==
  handled /\ (cfg.secret # "") /\ HostLoopback(req.host) /\ (req.tok # "correct")
  => outcome # "dispatch"

\* 5. jsoncallback 注入防护（rpc.go:231-258）
InvCbInjectionGuard ==
  /\ handled /\ (req.cb = "invalid") => outcome # "dispatch"
  /\ handled /\ (req.cb # "absent") /\ ~RemoteLoopback(req.remote)
      => outcome # "dispatch"
  /\ handled /\ (req.cb = "valid") /\ RemoteLoopback(req.remote)
      /\ (outcome = "403-cb") => FALSE

\* 6. secret 校验：配置非空 secret 时 token 必须精确匹配 "token:"+secret
InvTokenExact ==
  handled /\ (cfg.secret # "") /\ (outcome = "dispatch") => req.tok = "correct"

\* 6b. token 错误/缺失 ⇒ 永不到达派发
InvTokenWrongNeverDispatches ==
  handled /\ (cfg.secret # "") /\ (req.tok # "correct") => outcome # "dispatch"

\* 6c. secret 为空 ⇒ token 检查被跳过（结果与 token 取值无关）
InvTokenIrrelevantWithoutSecret ==
  cfg.secret = "" =>
    \A t \in TokenSet : Decide(req, cfg) = Decide([req EXCEPT !.tok = t], cfg)

\* 7. 启动期 fail-closed：不存在「secret 空 + 非回环监听」的可达运行状态
InvListenerFailClosed ==
  up => (cfg.secret # "") \/ ListenerLoopback(cfg.listener)

\* 7b. 同上方向的显式写法：空 secret + 非回环监听 ⇒ 服务永远不运行
InvListenerRejectsUnsafe ==
  (cfg.secret = "") /\ ~ListenerLoopback(cfg.listener) => ~up

\* 8. fail-closed：到达派发 ⇒ 满足全部放行条件
InvFailClosed ==
  outcome = "dispatch" =>
    /\ GateOriginPass(req)
    /\ GateSitePass(req)
    /\ GateHostPass(req, cfg)
    /\ GateOptionsPass(req)
    /\ GateCbPass(req)
    /\ GateTokenPass(req, cfg)

\* 8b. 所有拒绝路径都到不了派发动作（disp 与 outcome 严格一致）
InvDenyNeverDispatches ==
  disp = (outcome = "dispatch")

\* 9. 闸门优先级 == 源码顺序（先到先拒）
InvOrderFirstDenyWins ==
  /\ (outcome = "403-site") =>
        ((req.origin = "") \/ OriginLoopback(req.origin))
  /\ (outcome = "403-host") =>
        /\ ((req.origin = "") \/ OriginLoopback(req.origin))
        /\ req.site # "cross-site"
  /\ (outcome = "204-preflight") =>
        /\ ((req.origin = "") \/ OriginLoopback(req.origin))
        /\ req.site # "cross-site"
        /\ ((cfg.secret # "") \/ (req.host = "") \/ HostLoopback(req.host))
  /\ (outcome = "403-cb") =>
        /\ ((req.origin = "") \/ OriginLoopback(req.origin))
        /\ req.site # "cross-site"
        /\ ((cfg.secret # "") \/ (req.host = "") \/ HostLoopback(req.host))
        /\ req.method # "OPTIONS"
  /\ (outcome = "unauthorized") =>
        /\ ((req.origin = "") \/ OriginLoopback(req.origin))
        /\ req.site # "cross-site"
        /\ ((cfg.secret # "") \/ (req.host = "") \/ HostLoopback(req.host))
        /\ req.method # "OPTIONS"
        /\ ((req.cb = "absent") \/ ((req.cb = "valid") /\ RemoteLoopback(req.remote)))

\* 10. 决策表自洽：模型实现与独立重写的判定表必须一致
InvTableAgreement ==
  handled => outcome = Expect(req, cfg)

(***************************************************************************)
(* 8. 汇总不变式（TLC 通过 ARPCAuth.cfg 的 INVARIANT Inv 逐条检查）           *)
(***************************************************************************)

Inv ==
  /\ TypeOK
  /\ InvNoSecretLoopbackOnly
  /\ InvNoSecretAllowsLoopback
  /\ InvCrossSiteAlwaysDenied
  /\ InvNonLoopbackOriginDenied
  /\ InvHostOnlyBlocks
  /\ InvForgedHostNoBypass
  /\ InvCbInjectionGuard
  /\ InvTokenExact
  /\ InvTokenWrongNeverDispatches
  /\ InvTokenIrrelevantWithoutSecret
  /\ InvListenerFailClosed
  /\ InvListenerRejectsUnsafe
  /\ InvFailClosed
  /\ InvDenyNeverDispatches
  /\ InvOrderFirstDenyWins
  /\ InvTableAgreement

(***************************************************************************)
(* 9. 决策表文档化（给读代码的人看）                                         *)
(***************************************************************************)

\* 闸门顺序表：顺序即优先级（rpc.go 行号递增）
GateOrder ==
  [ g1 |-> [name |-> "Origin",        src |-> "rpc.go:203-210", pass |-> "GateOriginPass"],
    g2 |-> [name |-> "Sec-Fetch-Site", src |-> "rpc.go:219-222", pass |-> "GateSitePass"],
    g3 |-> [name |-> "Host",           src |-> "rpc.go:223-226", pass |-> "GateHostPass"],
    g4 |-> [name |-> "OPTIONS",        src |-> "rpc.go:227-230", pass |-> "GateOptionsPass"],
    g5 |-> [name |-> "jsoncallback",   src |-> "rpc.go:231-258", pass |-> "GateCbPass"],
    g6 |-> [name |-> "token",          src |-> "rpc.go:336-350", pass |-> "GateTokenPass"] ]

\* HTTP 层面结果（unauthorized 是 JSON-RPC 错误体，HTTP 仍是 200）
OutcomeHTTP(o) ==
  CASE o = "403-origin"    -> "403"
    [] o = "403-site"      -> "403"
    [] o = "403-host"      -> "403"
    [] o = "403-cb"        -> "403"
    [] o = "unauthorized"  -> "200"
    [] o = "204-preflight" -> "204"
    [] o = "dispatch"      -> "200"
    [] OTHER               -> "none"

OutcomeReason(o) ==
  CASE o = "403-origin"    -> "forbidden: cross-origin request"
    [] o = "403-site"      -> "forbidden: cross-site request requires --rpc-secret"
    [] o = "403-host"      -> "forbidden: non-loopback Host requires --rpc-secret"
    [] o = "403-cb"        -> "forbidden: invalid jsoncallback"
    [] o = "unauthorized"  -> "Unauthorized (JSON-RPC error code 1)"
    [] o = "204-preflight" -> "No Content (CORS preflight)"
    [] o = "dispatch"      -> "dispatched to RPC method"
    [] OTHER               -> "no request handled yet"

====
