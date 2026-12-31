---------------------------- MODULE TaskLifecycle ----------------------------
(***************************************************************************)
(* 任务生命周期 + NDJSON rid 回显 —— TLA+ 规范                               *)
(*                                                                            *)
(* ========================================================================== *)
(* 【一、对应的 Go 源码位置】                                                 *)
(* ========================================================================== *)
(*                                                                            *)
(* A. NDJSON 服务协议层（回执 / rid 回显）                                    *)
(*    /root/tts-kernel/main.go                                                *)
(*      :557-585  rpcRequest —— 请求结构体;                                   *)
(*                 :566-568 RID string `json:"rid,omitempty"`, 注释原文:      *)
(*                   「RID：请求关联 id（可选）。内核在对应回执里原样回显,     *)
(*                     客户端据此精确匹配回执, 不再依赖「回执顺序 = 请求        *)
(*                     顺序」的 FIFO 假设; 不带 rid 的旧客户端仍按顺序匹配。」   *)
(*      :639-648  write(v) —— 写一行 NDJSON 到 stdout（互斥锁 outMu 串行化）   *)
(*      :649-658  makeReply(rid) —— **per-request 闭包**生成回执函数:          *)
(*                   闭包捕获该请求自己的 rid;                                 *)
(*                   源码注释：「用 per-request 闭包而不是全局变量, 这样         *)
(*                   add/resolve 可以并发处理而不会串 rid。」                    *)
(*                   —— 正是本规范 RidNoCrossTalk 要保护的那条性质。            *)
(*      :688-699  读入一行 JSON → rid := ridOfRaw(rawReq) → reply :=          *)
(*                 makeReply(rid); 「关联 id：即使后续校验失败也要回显,          *)
(*                 客户端才能把回执对到自己的请求上」                            *)
(*      :726-989  switch req.Op —— 各 op 分发; 每次请求**恰好一次** reply(...)  *)
(*                 （成功回 ok/added, 失败回 error, 都只写一行）                *)
(*      :1024-1038 ridOfRaw —— 取 rid; 缺失/类型错/长度 > 128 → 空串（不 echo）  *)
(*      :999      serveAllowedFields —— 顶层字段白名单, 含 "rid"                *)
(*                                                                            *)
(*    协议文档 /root/tts-kernel/docs/ndjson-protocol.md:10-16, 47             *)
(*      「命令可带 rid（≤128 字符）, 内核在对应回执里原样回显。客户端据此精确    *)
(*        匹配回执, 不再依赖「回执顺序 = 请求顺序」……内核也保证**一次请求只   *)
(*        回一行**（add 批量部分失败时把 failed/errors 并入同一条 added 回执）」  *)
(*                                                                            *)
(* B. 任务状态机（生命周期）                                                  *)
(*    /root/tts-kernel/internal/engine/types.go:5-15                         *)
(*      Status = "queued" | "downloading" | "paused" | "completed"             *)
(*                | "failed" | "canceled"                                     *)
(*    /root/tts-kernel/internal/engine/engine.go                              *)
(*      :84-97    taskState —— mu 互斥锁保护 task/cancel/doneCh/paused/        *)
(*                 canceled/started —— 同一任务的状态写入被串行化               *)
(*      :294-348  Add()       —— 新任务 Status=StatusQueued                    *)
(*      :350-396  schedule()   —— 按优先级把 queued 任务起 goroutine            *)
(*      :398-436  startTask()  —— Status = StatusDownloading                  *)
(*      :439-462  run() 收尾 —— **在同一个 ts.mu 临界区内**一次性定终态:       *)
(*                   err==nil    → StatusCompleted                             *)
(*                   ts.paused   → StatusPaused                               *)
(*                   ts.canceled → StatusCanceled                             *)
(*                   else        → StatusFailed (+ Task.Error 文案)           *)
(*      :526-557  Pause()      —— 对 completed/failed/canceled 直接返回错误    *)
(*      :559-591  Cancel()     —— 对 completed/failed 直接返回错误;            *)
(*                  对 paused/queued 在 ts.mu 下直接置 StatusCanceled           *)
(*      :593-615  Resume()     —— 仅 paused/failed/queued 可恢复                *)
(*      :702-726  Retry()      —— failed/canceled/paused/queued → queued,      *)
(*                  且 Task.Error = ""（清空错误）                              *)
(*      :839-877  RemoveResult() —— 从 e.tasks 删除任务记录                    *)
(*    /root/tts-kernel/internal/engine/http.go                                *)
(*      :1409-1423 claimSegment() —— 分片被单个 worker 认领（单一写者）        *)
(*      :1604+     readSegment()  —— 在自己分片内顺序写字节                    *)
(*      :1049-1052 重启下载且无法续传时 Segments = nil（重新规划分片）           *)
(*                                                                            *)
(* ========================================================================== *)
(* 【二、建模的行为】                                                         *)
(* ========================================================================== *)
(*   1. NDJSON 请求/回执通道:                                                 *)
(*      Receive —— 一个请求到达并携带 rid; 同时创建该请求专属的回执闭包          *)
(*                 closure[q]（Go: makeReply(rid) 捕获 rid）;                  *)
(*                 rid 不可被两个请求复用（客户端侧契约）。                       *)
(*      Reply   —— 内核调用 closure[q] 回一行回执, 把 closure[q] 写到线上。     *)
(*                 **回执可乱序**（可选择任意一个待回执请求）, 对应             *)
(*                 docs 里「回执顺序不再等于请求顺序」的现实（add/resolve 在    *)
(*                 goroutine 里跑）。乱序正是「串台」最容易发生的地方。          *)
(*   2. 任务状态机（Go 状态到本模型 4 状态的映射见下）:                        *)
(*      StartTask     —— idle → running（对应 queued/paused → downloading）;     *)
(*                       同时重新规划分片（segCount 清零, 对应 http.go 的        *)
(*                       Segments = nil）。                                      *)
(*      Segment       —— running 任务接受一个新分片（对应 worker 写分片）;       *)
(*      CancelRequest —— 控制面在运行中的任务上挂起一个取消请求                 *)
(*                       （对应 Go 的 ts.canceled=true + cancel(ctx);             *)
(*                       此动作不改 status, 状态仍由下载循环最终写）;            *)
(*      FinishTask    —— running → done | failed 一次性定终态; 若已有取消请求     *)
(*                       挂起, 则不能是 done（对应 run() 里先看 ts.canceled）;    *)
(*      Reset         —— failed → idle（对应 Retry(): Status=queued 且           *)
(*                       Task.Error=""）; 同时清掉旧的终态标记;                  *)
(*      Remove        —— 任务被移出内核（对应 RemoveResult()）。                  *)
(*   3. Go 状态 → 本模型 4 状态的映射:                                        *)
(*        queued / paused        → idle                                       *)
(*        downloading            → running                                    *)
(*        completed              → done                                       *)
(*        failed                 → failed                                     *)
(*        canceled               → idle（可被 Retry 的语义覆盖; 非终态）      *)
(*      即: 本模型只保留 idle/running/done/failed 四态, 把 queued/paused 归入  *)
(*      idle、把 canceled 归入 idle。这是任务书要求的 status 取值集合。         *)
(*   4. 写者互斥: 同一任务同一时刻只有一个写者/转移 —— 用两类写入者显式建模:   *)
(*        下载 goroutine（写 status 的终态）与控制面请求（写 ctlReq）。         *)
(*        两者对同一任务的竞争由 Go 的 ts.mu 串行化, 本模型用「FinishTask 的   *)
(*        前置条件 + CancelBlocksDone 不变式」表达这一顺序保证。                *)
(*   5. 回执「只回一次」: 由 Reply 动作的前置条件 respRid[q] = "" 与计数器      *)
(*        replyCount 共同刻画; 计数器让「同一 rid 出现两条回执」成为可检测的    *)
(*        状态级违规（而不是被「响应是函数」的表示方式掩盖）。                  *)
(*                                                                            *)
(* ========================================================================== *)
(* 【三、验证的不变式 / 性质】                                                *)
(* ========================================================================== *)
(*   不变式（INVARIANT）:                                                     *)
(*     TypeOK                   —— 类型正确性                                  *)
(*     RidNoCrossTalk           —— ① rid 无串台: 回执 rid == 触发它的请求 rid  *)
(*     ResponseMatchesRequest   —— ① 请求与回执一一配对                         *)
(*     ResponseIsFunction       —— ② 同一 rid 只回一次（响应是函数, 非多值集）  *)
(*     OneReplyPerRequest       —— ② 一次请求只回一行                           *)
(*     TerminalMutualExclusion  —— ③ 终态互斥（不能同时 done 与 failed）        *)
(*     NoSegmentAfterTerminal   —— ⑤ 终态后不再接收新分片                       *)
(*     ResetClearsTerminalMarks —— ⑥ failed 重置为 idle 后不残留旧 done 状态   *)
(*     SingleWriter             —— ⑦ 并发互斥: 控制面写与下载写不重叠            *)
(*     CancelBlocksDone         —— ⑦ 取消挂起后不得报 done（run() 的顺序保证）  *)
(*                                                                            *)
(*   性质（PROPERTY, 时序公式）:                                               *)
(*     TerminalImmutable        —— ④ 终态不可变（终态下所有 Next 动作不改       *)
(*                                  status, 唯一例外是显式的 Retry 重置）        *)
(*     TerminalSegFrozen        —— ⑤ 终态后分片计数不再增长                      *)
(*     SingleWriterStep         —— ⑦ 同一时刻至多一个任务发生状态转移            *)
(*     RequestEventuallyAnswered—— ⑧ 活性: 公平性下每个请求最终得到回执        *)
(*     TaskEventuallyTerminal   —— ⑧ 活性: 每个运行中的任务最终到达终态        *)
(*                                                                            *)
(* ========================================================================== *)
(* 【四、抽象边界 —— 本规范刻意不建模的东西】                                 *)
(* ========================================================================== *)
(*   - 真实文件 IO（.part 写入 / fsync / 原子 rename）与磁盘容量: 用抽象的     *)
(*     segCount 计数器表示「写入了多少分片」。                                  *)
(*   - 真实网络（HTTP/FTP/SFTP/BT/磁力）与协议栈: 只建模「任务是否在跑」与      *)
(*     「分片是否被接受」, 不建模字节流、重试退避、镜像、BT peer、BT 做种。     *)
(*   - 真实时间: 不建模超时/退避/时间戳; 进展性靠 WF_vars 公平性假设表达,       *)
(*     对应「内核不会无限期扣住一个请求不回执、也不会让任务永远停在 running」。   *)
(*   - 并发执行结构: Go 里 add/resolve 在 goroutine 里并发执行                 *)
(*     (main.go:737-798, 853-876); TLA+ 用交错语义覆盖同一并发交错集合。        *)
(*   - 磁盘容量/任务总数上限 (maxTasks=20000) / 长操作信号量 (longOpSem=8):     *)
(*     不建模（只影响吞吐, 不影响本规范要验证的安全性质）。                     *)
(*   - rid 为空（旧客户端按 FIFO 匹配）的情况: 本规范只建模带 rid 的新协议      *)
(*     路径; 空 rid 在 Go 里就是「不带 rid 字段」, 不参与配对检查。              *)
(*   - Go 状态机的 canceled / paused / queued 三态被合并进 idle（见上）。        *)
(*   - 分片的字节区间与写偏移: 不建模（由 SegmentDispatch.tla 负责）。           *)
(*   - Retry 后旧分片能否续传（http.go 的续传校验）: 不建模; 一律按「重新      *)
(*     规划分片」处理, 这对本规范要验证的性质无影响。                           *)
(*                                                                            *)
(* ========================================================================== *)
(* 【五、模型规模】模块内固定（不使用 CONSTANTS）                              *)
(* ========================================================================== *)
(*   Tasks=2, Reqs=2, Rids=2, SegMax=2。                                        *)
(*   —— 规模参数写死在模块内, 因此 `tlc2.TLC TaskLifecycle` 可直接运行;        *)
(*      同目录另附 TaskLifecycle.cfg（只声明检查项, 不含 CONSTANTS）, 供        *)
(*      run-all.sh 用 -config 使用, 两者不冲突。                                *)
(*                                                                            *)
(* ========================================================================== *)
(* 【六、Lead 修复记录（维护备忘）】                                          *)
(* ========================================================================== *)
(*   Lead 在验收时修复过本文件的三处语法问题, 供后续维护者理解为什么会踩到:    *)
(*     1. 注释块断裂: 头部的逐行块注释里有一行结尾多写了一个闭合符,         *)
(*        导致块提前闭合, 把后面写 CancelRequest 描述的那一行吞掉/错位。      *)
(*        —— 本文件用「每行一个自包含块注释」的写法, 每行都必须自平衡。       *)
(*     2. 行首残行: 有一行以 ` *` 开头（少了 `(`）, 已被解析器当成正文代码,     *)
(*        报 "Encountered: ... after : \"\"" 之类的乱码错误。                    *)
(*        维护时新增注释行请整行以开括号开头、闭括号结尾。                     *)
(*     3. EXTENDS 关键字缺失: 上面一段注释块把 `EXTENDS` 关键字吃掉, 只剩      *)
(*        裸的 `Naturals, FiniteSets, Sequences`, 解析器报                    *)
(*        "Was expecting ==== or more Module body / Encountered Naturals"。   *)
(*        —— 新增注释块后请确认 `EXTENDS Naturals, FiniteSets` 这一行完整。   *)
(*   这三处都只影响解析, 不影响建模语义; 现已修复并实测通过。                  *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

(***************************************************************************)
(* 模型规模参数（模块内固定值, 不使用 CONSTANTS）                              *)
(***************************************************************************)
Tasks    == {"T0", "T1"}                 \* 内核任务集合（dl_xxx 任务 id 的抽象）
Reqs     == {"Q0", "Q1"}                 \* NDJSON 请求槽位（每次请求占一个槽）
Rids     == {"r0", "r1"}                 \* 请求关联 id（rid）取值域
SegMax   == 2                            \* 单任务最多接受的分片数（抽象小规模）

Statuses == {"idle", "running", "done", "failed"}
Terminal == {"done", "failed"}            \* 终态集合（Go: completed / failed）
Active   == {"idle", "running"}          \* 非终态
Markers  == {"none", "done", "failed"}   \* 任务携带的终态标记（Go: Task.Error /
                                         \*   Task.CompletedAt 的抽象）

VARIABLES
    reqRid,     \* [Reqs -> Rids ∪ {""}] 请求自身携带的 rid（"" = 槽位空闲）
    closure,    \* [Reqs -> Rids ∪ {""}] 该请求专属的回执闭包捕获的 rid
    respRid,    \* [Reqs -> Rids ∪ {""}] 实际写到线上那条回执里的 rid
    replyCount, \* [Rids -> Nat]         每个 rid 在回执里出现的次数
    status,     \* [Tasks -> Statuses]   任务状态
    segCount,   \* [Tasks -> 0..SegMax]   已接受的分片数
    marker,     \* [Tasks -> Markers]     任务携带的终态标记
    ctlReq,     \* [Tasks -> BOOLEAN]     控制面取消请求已送达、待下载循环处理
    removed     \* [Tasks -> BOOLEAN]     任务是否已被移出内核

vars == <<reqRid, closure, respRid, replyCount, status, segCount, marker,
          ctlReq, removed>>

(***************************************************************************)
(* 派生量（不是变量, 不额外增加状态空间）                                      *)
(***************************************************************************)
\* 已到达但尚未回执的请求集合（对应 Go: makeReply 闭包尚未被调用的请求）
pending == {q \in Reqs : reqRid[q] # "" /\ respRid[q] = ""}

\* 携带 rid r 的回执条数（对应 Go: 同一 rid 出现在几条回执里）
ridHits(r) == Cardinality({q \in Reqs : respRid[q] = r})

(***************************************************************************)
(* 初始状态                                                                  *)
(*                                                                            *)
(* Go: cmdServe 启动时 e.tasks 为空（main.go:661-674 NewWithConfig）, 每个     *)
(*     请求槽位 / 任务槽位都处于空闲状态。                                      *)
(***************************************************************************)
Init ==
    /\ reqRid     = [q \in Reqs |-> ""]
    /\ closure    = [q \in Reqs |-> ""]
    /\ respRid    = [q \in Reqs |-> ""]
    /\ replyCount = [r \in Rids |-> 0]
    /\ status     = [t \in Tasks |-> "idle"]
    /\ segCount   = [t \in Tasks |-> 0]
    /\ marker     = [t \in Tasks |-> "none"]
    /\ ctlReq     = [t \in Tasks |-> FALSE]
    /\ removed    = [t \in Tasks |-> FALSE]

(***************************************************************************)
(* 动作 1: Receive —— NDJSON 请求到达                                           *)
(*                                                                            *)
(* Go: main.go:688-695 —— 读入一行 JSON, 取 rid（ridOfRaw）, 为该请求建立      *)
(*     makeReply(rid) 闭包。rid 全局唯一是**客户端侧契约**（协议文档把 rid     *)
(*     当作关联 id, 复用就没有配对意义了）, 建模为 Receive 的前置条件。         *)
(***************************************************************************)
Receive(q, r) ==
    /\ reqRid[q] = ""                       \* 该请求槽位空闲
    /\ r \in Rids
    /\ \A q2 \in Reqs : reqRid[q2] # r       \* rid 不可被两个请求复用
    /\ reqRid'  = [reqRid EXCEPT ![q] = r]
    /\ closure' = [closure EXCEPT ![q] = r]  \* Go: makeReply(rid) 捕获 rid
    /\ UNCHANGED <<respRid, replyCount, status, segCount, marker, ctlReq,
                    removed>>

(***************************************************************************)
(* 动作 2: Reply —— 内核对该请求回一行回执                                     *)
(*                                                                            *)
(* Go: main.go:649-658 makeReply(rid) —— 回执闭包捕获该请求自己的 rid, 写回执  *)
(*     时原样回显; :726-989 每个 op 分支恰好一次 reply(...)。                    *)
(*                                                                            *)
(* 本动作可以**乱序**地选择任意一个待回执请求 —— 对应 docs/ndjson-protocol.md  *)
(* 「回执顺序不再等于请求顺序」的现实（add/resolve 在 goroutine 里跑）。         *)
(*                                                                            *)
(* 注意: respRid[q] = "" 这个前置条件正是「一次请求只回一行」的语义; 去掉它    *)
(*       就会让同一请求被回两次 —— 这是本规范的非空泛性验证点（变异测试 M2）。  *)
(***************************************************************************)
Reply(q) ==
    /\ q \in Reqs
    /\ reqRid[q] # ""                       \* 请求已到达
    /\ respRid[q] = ""                      \* 该请求尚未回执（一次请求只回一行）
    /\ respRid' = [respRid EXCEPT ![q] = closure[q]]  \* 原样回显闭包里的 rid
    /\ replyCount' = [replyCount EXCEPT ![closure[q]] = @ + 1]
    /\ UNCHANGED <<reqRid, closure, status, segCount, marker, ctlReq, removed>>

(***************************************************************************)
(* 动作 3: StartTask —— 任务开始下载                                           *)
(*                                                                            *)
(* Go: engine.go:398-436 startTask() —— Status = StatusDownloading;            *)
(*     :350-396 schedule() —— queued 任务被起 goroutine;                        *)
(*     http.go:1049-1052 —— 无法续传时 Segments = nil（重新规划分片）。         *)
(***************************************************************************)
StartTask(t) ==
    /\ ~removed[t]
    /\ status[t] = "idle"                   \* 仅未运行的任务可被调度
    /\ status'   = [status EXCEPT ![t] = "running"]
    /\ segCount' = [segCount EXCEPT ![t] = 0] \* 重新规划分片
    /\ UNCHANGED <<reqRid, closure, respRid, replyCount, marker, ctlReq, removed>>

(***************************************************************************)
(* 动作 4: Segment —— 运行中的任务接受一个新分片                                *)
(*                                                                            *)
(* Go: engine.go:1409-1423 claimSegment() —— worker 领取一个尚未被认领的分片;  *)
(*     http.go:1604+ readSegment() —— 在自己分片内顺序写字节。                  *)
(*     **只有 running 的任务能接受分片** —— 这就是要验证的不变式 ⑤。            *)
(***************************************************************************)
Segment(t) ==
    /\ ~removed[t]
    /\ status[t] = "running"                \* 终态任务不可接受分片
    /\ segCount[t] < SegMax
    /\ segCount' = [segCount EXCEPT ![t] = @ + 1]
    /\ UNCHANGED <<reqRid, closure, respRid, replyCount, status, marker,
                    ctlReq, removed>>

(***************************************************************************)
(* 动作 5: CancelRequest —— 控制面在运行中的任务上挂起取消请求                   *)
(*                                                                            *)
(* Go: engine.go:559-591 Cancel() —— 在 ts.mu 下设 ts.canceled=true 并 cancel  *)
(*     ctx; **status 并不在这里写**（running 任务的终态仍由 run() 写）。         *)
(*     这里用 ctlReq 表达「取消已送达、等待下载循环观察」。                      *)
(***************************************************************************)
CancelRequest(t) ==
    /\ ~removed[t]
    /\ status[t] = "running"
    /\ ~ctlReq[t]
    /\ ctlReq' = [ctlReq EXCEPT ![t] = TRUE]
    /\ UNCHANGED <<reqRid, closure, respRid, replyCount, status, segCount,
                    marker, removed>>

(***************************************************************************)
(* 动作 6: FinishTask —— 运行中的任务一次性进入终态                            *)
(*                                                                            *)
(* Go: engine.go:439-462 run() 收尾 —— 在同一个 ts.mu 临界区内:                *)
(*     先看 ts.paused / ts.canceled, 再决定写 completed / paused / canceled /    *)
(*     failed。因此**若取消已经送达, 任务不能报 done** —— 这正是本动作的前置    *)
(*     条件 ctlReq[t] => s # "done"（对应 Go 的 ts.mu 顺序保证）。              *)
(***************************************************************************)
FinishTask(t, s) ==
    /\ ~removed[t]
    /\ status[t] = "running"
    /\ s \in Terminal
    /\ (ctlReq[t] => s # "done")            \* 取消已送达 ⇒ 不得报 done
    /\ status' = [status EXCEPT ![t] = s]
    /\ marker' = [marker EXCEPT ![t] = s]   \* Go: Task.Error / CompletedAt
    /\ ctlReq' = [ctlReq EXCEPT ![t] = FALSE]  \* 消费掉该取消请求
    /\ UNCHANGED <<reqRid, closure, respRid, replyCount, segCount, removed>>

(***************************************************************************)
(* 动作 7: Reset —— 失败任务重置为 idle（Retry 语义）                           *)
(*                                                                            *)
(* Go: engine.go:702-726 Retry() —— failed/canceled/paused/queued → queued,     *)
(*     且 Task.Error = ""。重排队后旧的失败标记不得残留（否则客户端会把一次     *)
(*     成功的重试误判成失败）。                                                  *)
(***************************************************************************)
Reset(t) ==
    /\ ~removed[t]
    /\ status[t] = "failed"                 \* 仅失败任务可重置
    /\ status' = [status EXCEPT ![t] = "idle"]
    /\ marker' = [marker EXCEPT ![t] = "none"]   \* Go: Task.Error = ""
    /\ ctlReq' = [ctlReq EXCEPT ![t] = FALSE]
    /\ UNCHANGED <<reqRid, closure, respRid, replyCount, segCount, removed>>

(***************************************************************************)
(* 动作 8: Remove —— 任务被移出内核                                            *)
(*                                                                            *)
(* Go: engine.go:839-877 RemoveResult() —— 进行中先 Cancel, 再从 e.tasks 删除。  *)
(*     本模型只允许移除**非运行中**的任务（抽象掉 Remove 内部的取消等待）。     *)
(***************************************************************************)
Remove(t) ==
    /\ ~removed[t]
    /\ status[t] # "running"
    /\ removed' = [removed EXCEPT ![t] = TRUE]
    /\ UNCHANGED <<reqRid, closure, respRid, replyCount, status, segCount,
                    marker, ctlReq>>

(***************************************************************************)
(* Next —— 交错语义: 每一步执行一个动作                                        *)
(*                                                                            *)
(* Go 的 add/resolve 走 goroutine 并发执行（main.go:737-798, 853-876）;        *)
(* TLA+ 的交错语义覆盖同样的并发交错集合。                                      *)
(***************************************************************************)
Next ==
    \/ \E q \in Reqs, r \in Rids : Receive(q, r)
    \/ \E q \in Reqs : Reply(q)
    \/ \E t \in Tasks : StartTask(t)
    \/ \E t \in Tasks : Segment(t)
    \/ \E t \in Tasks : CancelRequest(t)
    \/ \E t \in Tasks, s \in Terminal : FinishTask(t, s)
    \/ \E t \in Tasks : Reset(t)
    \/ \E t \in Tasks : Remove(t)

(***************************************************************************)
(* 供公平性假设使用的无参动作包装（WF_vars 要求无参动作）                       *)
(***************************************************************************)
FinishTaskFor(t) == \E s \in Terminal : FinishTask(t, s)

(***************************************************************************)
(* 公平性假设                                                                *)
(*                                                                            *)
(*   WF_vars(Reply(q))        —— 内核不会无限期扣住一个已到达的请求不回执。     *)
(*                                对应 Go: 每个 op 分支都通向一次 reply(...);   *)
(*                                长操作有 100s/120s 超时预算（main.go:762,    *)
(*                                868）, 超时也回 error 回执。                   *)
(*   WF_vars(FinishTaskFor(t)) —— 一个运行中的任务最终会被下载循环收尾。        *)
(*                                对应 Go: run() 一定会在 ctx 结束后写终态。      *)
(***************************************************************************)
Spec ==
    /\ Init
    /\ [][Next]_vars
    /\ \A q \in Reqs : WF_vars(Reply(q))
    /\ \A t \in Tasks : WF_vars(FinishTaskFor(t))

(***************************************************************************)
(* 不变式 0: TypeOK —— 类型正确性                                               *)
(*                                                                            *)
(* 对应 Go: internal/engine/types.go 的 Status 常量集合与 Task 结构体字段类型。  *)
(***************************************************************************)
TypeOK ==
    /\ reqRid     \in [Reqs -> Rids \cup {""}]
    /\ closure    \in [Reqs -> Rids \cup {""}]
    /\ respRid    \in [Reqs -> Rids \cup {""}]
    /\ replyCount \in [Rids -> Nat]
    /\ status     \in [Tasks -> Statuses]
    /\ segCount   \in [Tasks -> 0..SegMax]
    /\ marker     \in [Tasks -> Markers]
    /\ ctlReq     \in [Tasks -> BOOLEAN]
    /\ removed    \in [Tasks -> BOOLEAN]

(***************************************************************************)
(* 不变式 ①: RidNoCrossTalk —— rid 无串台                                       *)
(*                                                                            *)
(* 每条回执上带的 rid 必须**等于**触发该回执的那个请求所带的 rid。                *)
(* 对应 Go: main.go:649-658 makeReply(rid) 用 per-request 闭包捕获 rid;         *)
(*          :653-655 if rid != "" { v["rid"] = rid } —— 原样回显。              *)
(***************************************************************************)
RidNoCrossTalk ==
    \A q \in Reqs : respRid[q] # "" => respRid[q] = reqRid[q]

(***************************************************************************)
(* 不变式 ① 续: ResponseMatchesRequest —— 请求与回执一一配对                    *)
(*                                                                            *)
(* 每条回执都能唯一地找回触发它的那个请求。                                    *)
(* 对应 Go: docs/ndjson-protocol.md「一次请求只回一行」「回执原样回显 rid」。   *)
(***************************************************************************)
ResponseMatchesRequest ==
    /\ \A q \in Reqs : respRid[q] # "" => reqRid[q] # ""      \* 回执必有对应请求
    /\ \A r \in Rids :
          ridHits(r) = 1 => \E q \in Reqs : reqRid[q] = r /\ respRid[q] = r
    /\ \A r \in Rids :
          \A q1 \in Reqs, q2 \in Reqs :
            (respRid[q1] = r /\ respRid[q2] = r) => q1 = q2

(***************************************************************************)
(* 不变式 ②: ResponseIsFunction —— 同一 rid 只回一次（响应是函数）               *)
(*                                                                            *)
(* responses 按 rid 看必须是**函数**而非多值集合: 每个 rid 至多出现一条回执。   *)
(* 对应 Go: main.go:759-760「协议约定：一次请求只回一行」;  :794/796 add 的     *)
(*          部分失败被并入同一条 added 回执, 不额外再写一行 error。               *)
(***************************************************************************)
ResponseIsFunction ==
    /\ \A r \in Rids : ridHits(r) <= 1
    /\ \A r \in Rids : replyCount[r] <= 1
    /\ \A q \in Reqs : reqRid[q] # "" => ridHits(reqRid[q]) <= 1

(***************************************************************************)
(* 不变式 ② 续: OneReplyPerRequest —— 一次请求只回一行                          *)
(*                                                                            *)
(* 每个请求槽位至多产生一条回执; 已回执的请求不再处于 pending。                 *)
(***************************************************************************)
OneReplyPerRequest ==
    /\ \A q \in Reqs : respRid[q] # "" => q \notin pending
    /\ \A q \in Reqs : q \in pending => respRid[q] = ""

(***************************************************************************)
(* 不变式 ③: TerminalMutualExclusion —— 终态互斥                                 *)
(*                                                                            *)
(* 一个任务不能同时是 done 和 failed; status 是单值函数, 天然互斥, 此处显式   *)
(* 断言。                                                                      *)
(* 对应 Go: engine.go:439-462 run() 的 switch —— 一次只赋一个终态;              *)
(*          types.go:5-15 Status 是 string 类型（不可能同时是两个值）。         *)
(***************************************************************************)
TerminalMutualExclusion ==
    /\ \A t \in Tasks : ~(status[t] = "done" /\ status[t] = "failed")
    /\ \A t \in Tasks : status[t] \in Terminal => status[t] \notin Active

(***************************************************************************)
(* 不变式 ⑤: NoSegmentAfterTerminal —— 终态后不再接收新分片                      *)
(*                                                                            *)
(* 终态任务**不能**再接受新分片: Segment 动作在终态下根本不可被使能。          *)
(* 对应 Go: engine.go:439-462 终态后 run() 已退出, 不再有 worker;               *)
(*          http.go:1261-1336 downloadSegmented 的 worker 在 ctx 取消后退出;    *)
(*          http.go:1399-1405 verifySegments 只在下载过程中检查分片完整性。     *)
(***************************************************************************)
NoSegmentAfterTerminal ==
    \A t \in Tasks : status[t] \in Terminal => ~ENABLED Segment(t)

(***************************************************************************)
(* 不变式 ⑥: ResetClearsTerminalMarks —— 失败可重试语义                          *)
(*                                                                            *)
(* failed 被重置为 idle 后, 不残留旧的 done/failed 标记。                        *)
(* 对应 Go: engine.go:702-726 Retry() —— Status = StatusQueued 且               *)
(*          Task.Error = "";  旧的失败原因/完成标记不得残留（否则客户端会把     *)
(*          一次成功的重试误判成失败）。                                        *)
(***************************************************************************)
ResetClearsTerminalMarks ==
    /\ \A t \in Tasks : status[t] = "idle" => marker[t] = "none"
    /\ \A t \in Tasks : marker[t] = "done"   => status[t] = "done"
    /\ \A t \in Tasks : marker[t] = "failed" => status[t] = "failed"

(***************************************************************************)
(* 不变式 ⑦: SingleWriter —— 并发请求下的互斥（同一任务同一时刻一个写者）       *)
(*                                                                            *)
(* 控制面写（ctlReq）与下载 goroutine 写（status 终态）对同一任务的竞争,       *)
(* 由 Go 的 ts.mu 串行化: 取消请求只对**运行中**的任务挂起; 被移除的任务不再   *)
(* 有活动写者。                                                                *)
(* 对应 Go: engine.go:84-97 taskState.mu —— 同一任务的状态读写都在 ts.mu 临界   *)
(*          区内完成, 因此同一任务的写入是串行化的。                            *)
(***************************************************************************)
SingleWriter ==
    /\ \A t \in Tasks : ctlReq[t] => status[t] = "running"
    /\ \A t \in Tasks : removed[t] => status[t] # "running"
    /\ \A t \in Tasks : removed[t] => ~ctlReq[t]

(***************************************************************************)
(* 不变式 ⑦ 续: CancelBlocksDone —— 取消挂起后不得报 done                        *)
(*                                                                            *)
(* 控制面取消送达后, 任务不能以 done 收尾 —— 对应 Go: run() 在同一个 ts.mu     *)
(* 临界区内先看 ts.canceled 再写终态。                                          *)
(***************************************************************************)
CancelBlocksDone ==
    /\ \A t \in Tasks : ctlReq[t] => status[t] # "done"
    /\ \A t \in Tasks : status[t] = "done" => ~ctlReq[t]

(***************************************************************************)
(* 性质 ④: TerminalImmutable —— 终态不可变（时序公式）                          *)
(*                                                                            *)
(* 任务进入 done/failed 后, 所有 Next 动作都不改它的 status —— 唯一例外是    *)
(* 显式的 Retry 重置（failed → idle）。                                         *)
(* 对应 Go: engine.go:526-557 Pause() 与 :559-591 Cancel() 对 completed/failed  *)
(*          直接返回错误; :593-615 Resume() 只接受 paused/failed/queued;        *)
(*          :702-726 Retry() 只接受 failed/canceled/paused/queued。             *)
(*          —— 即「终态之后只有 Retry 能改变状态」。                             *)
(*                                                                            *)
(* TLC 要求 PROPERTY 必须是时序公式, 故写成 [][Action]_vars。                    *)
(***************************************************************************)
TerminalImmutable ==
    [][ \A t \in Tasks :
          (status[t] = "done"   => status'[t] = "done")
          /\ (status[t] = "failed" => status'[t] \in {"failed", "idle"})
    ]_vars

(***************************************************************************)
(* 性质 ⑤: TerminalSegFrozen —— 终态后分片计数不再增长                          *)
(***************************************************************************)
TerminalSegFrozen ==
    [][ \A t \in Tasks :
          (status[t] \in Terminal => segCount'[t] = segCount[t])
    ]_vars

(***************************************************************************)
(* 性质 ⑦: SingleWriterStep —— 同一时刻至多一个任务发生状态转移                 *)
(*                                                                            *)
(* 这是「同一任务同一时刻只有一个写者/转移」在交错语义下的形式化: 每一步至多   *)
(* 改动一个任务的状态。                                                        *)
(***************************************************************************)
SingleWriterStep ==
    [][ \A t1 \in Tasks, t2 \in Tasks :
          (status'[t1] # status[t1] /\ status'[t2] # status[t2]) => t1 = t2
    ]_vars

(***************************************************************************)
(* 性质 ⑧: RequestEventuallyAnswered —— 活性（进展性）                          *)
(*                                                                            *)
(* 在公平性假设 WF_vars(Reply(q)) 下, 每个已到达的请求最终得到回执。            *)
(* 对应 Go: main.go 每个 op 分支都通向一次 reply(...); 长操作有超时预算,        *)
(*          超时也回 error 回执 —— 请求不会无限期悬空。                          *)
(***************************************************************************)
RequestEventuallyAnswered ==
    \A q \in Reqs : (q \in pending) ~> (respRid[q] # "")

(***************************************************************************)
(* 性质 ⑧ 续: TaskEventuallyTerminal —— 运行中的任务最终到达终态                *)
(*                                                                            *)
(* 对应 Go: engine.go:439-462 run() 一定会在 ctx 结束后写终态。                 *)
(***************************************************************************)
TaskEventuallyTerminal ==
    \A t \in Tasks : (status[t] = "running") ~> (status[t] \in Terminal)

(***************************************************************************)
(* 汇总                                                                       *)
(***************************************************************************)
Inv ==
    /\ TypeOK
    /\ RidNoCrossTalk
    /\ ResponseMatchesRequest
    /\ ResponseIsFunction
    /\ OneReplyPerRequest
    /\ TerminalMutualExclusion
    /\ NoSegmentAfterTerminal
    /\ ResetClearsTerminalMarks
    /\ SingleWriter
    /\ CancelBlocksDone

=============================================================================
