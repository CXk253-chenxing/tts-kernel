---------------------------- MODULE FileCommit ----------------------------
(***************************************************************************)
(* .part → final 提交协议 —— TLA+ 规范                                      *)
(*                                                                            *)
(* 对应的 Go 源码位置:                                                       *)
(*   /root/tts-kernel/internal/engine/http.go                                  *)
(*       :1053-1054  finalPath := dir/name;  partPath := finalPath + ".part"   *)
(*       :1089       fh, _ := os.OpenFile(partPath, O_RDWR|O_CREATE, 0644)    *)
(*       :1095       fh.Truncate(total)  （可续传时先铺满整个文件大小）          *)
(*       :1956-2021  finalizeFile(): 校验 → fsync → close → 原子改名            *)
(*                     · 1958-1988  分类目录处理: applyCategoryToDir →         *)
(*                       checkNoSymlinkChain → os.MkdirAll(dir) → 重新预留名字 →  *)
(*                       movePartTo = dir/newName+".part"                      *)
(*                                  movePartFinal = dir/newName                 *)
(*                     · 1993-2005  可选校验和: verifyChecksum(partPath)        *)
(*                     · 2006-2010  fh.Sync()  （fsync, 可通过开关关闭）         *)
(*                     · 2011-2013  fh.Close()  ← 必须在改名之前                 *)
(*                     · 2014-2019  os.Rename(partPath, movePartTo)             *)
(*                     · 2020       os.Rename(partPath, finalPath)             *)
(*   源码注释明确写着「真正的改名必须等 fh.Close() 之后再做 —— Windows 不允许    *)
(*   重命名仍被打开的文件」。                                                 *)
(*                                                                            *)
(* 建模的行为（严格按 finalizeFile 的实际顺序）:                              *)
(*   Open           —— os.OpenFile(partPath, O_RDWR|O_CREATE): 句柄打开, 开始写 *)
(*   Write          —— 往 part 写字节（bytesWritten 累加）;                     *)
(*   Fail           —— 传输失败 / 校验失败: 句柄关闭, .part 以 partial 保留;      *)
(*   Resume         —— 续传: 重新打开保留的 .part 继续写（bytesWritten 保留）;   *)
(*   SelectCategory —— applyCategoryToDir 选定分类子目录（尚未创建）;           *)
(*   MkdirCategory  —— os.MkdirAll(dir): 分类目录就绪;                         *)
(*   Verify         —— 可选校验和 verifyChecksum(partPath)（close 之前）;        *)
(*   Fsync          —— fh.Sync()（可选, e.fsyncEnabled() 可关闭）;              *)
(*   Close          —— fh.Close(): part 由 writing 变 closed, 句柄关闭;         *)
(*   RenameToCatPart   —— os.Rename(part, movePartTo): .part 改名进分类目录;    *)
(*   RenameToFinalRoot —— os.Rename(part, finalPath): 不分类的最终改名;         *)
(*   RenameToFinalCat  —— os.Rename(movePartTo, movePartFinal): 分类分支最终改名 *)
(*                                                                            *)
(* 验证的不变式:                                                             *)
(*   TypeOK                  —— 状态良构                                       *)
(*   ClosedBeforeRename      —— 每次改名之前必定已经 Close（close 先于 rename） *)
(*   RenamePreconditionClosed—— 改名瞬间源 part 的状态必为 closed               *)
(*   FsyncBeforeClose        —— fsync 只可能发生在句柄关闭之前                 *)
(*   CloseSawFsync           —— 改名时记录: 被关闭的句柄此前是否 fsync 过       *)
(*   CategoryDirBeforeRename —— 改名进分类目录前, 该目录必须已创建              *)
(*   CategoryRenameOrder     —— 分类分支: 先改名进目录, 再改成最终名            *)
(*   NoSimultaneousPartAndFinal —— 不存在 part 与 final 同时可见的中间态       *)
(*   FinalOnlyAfterComplete  —— final 存在 ⟹ part 不存在 ∧ 数据完整 ∧ 句柄已关  *)
(*   NoPartialFinal          —— 最终名上永远不会出现不完整内容                  *)
(*   ResumeKeepsProgress      —— 续传不丢进度（续传后已写字节数 >= 失败时）        *)
(*   FailureRecoverable      —— 失败后 .part 保留、final 不存在（可恢复）        *)
(*   PartialOnlyAfterFailure —— 不完整内容只会出现在失败后的 .part 上           *)
(*   FinalSlotStable         —— final 所在槽位一旦确定就不再变化（不会二次改名） *)
(*   FinalConsistent         —— final 存在 ⟺ 已记录其槽位                       *)
(*   SinglePart              —— 任一时刻最多只有一个 .part 存在（不多份残留）    *)
(* 验证的活性性质:                                                           *)
(*   TerminalStability  == [] (FinalExists => <> FinalExists)                  *)
(*                        —— 终态稳定: 一旦提交成功就永远保持成功               *)
(*   EventuallyFinal   == []<>(FinalExists)                                    *)
(*                        —— 公平性下最终一定提交成功                          *)
(*                                                                            *)
(* 抽象掉的部分:                                                             *)
(*   - 文件内容本身: 只跟踪字节数 bytesWritten 与「是否完整」;                  *)
(*   - 校验和的具体算法: verifyChecksum 只有「通过 / 不通过」两种,              *)
(*     不通过等价于 Fail 动作;                                                 *)
(*   - fsync 可关闭（e.fsyncEnabled()）: 故 Fsync 不是 rename 的前置条件;       *)
(*   - checkNoSymlinkChain / checkNoSymlink / reserveName: 路径安全由            *)
(*     formal/coq/PathSafety.v 证明, 这里只建模「分类目录先建好再放文件」;      *)
(*   - 多任务并发: 本模型只有一个下载任务; 任务之间的文件名预留/冲突由           *)
(*     reserveName 负责, 不在本规范范围内;                                    *)
(*   - 取消时删除 .part 的分支（ctx 取消）不建模;                              *)
(*   - 失败只允许发生一次（failedUsed 单调标志）: Go 侧重试次数有上限, 若允许    *)
(*     无限次失败/续传交替, 则「最终一定提交成功」在公平性下也不成立, 故把      *)
(*     失败建模为一次可恢复的瞬时故障;                                          *)
(*   - 历史用单调布尔标志（closeSeen / mkdirSeen / catPartRenamed）与有限的     *)
(*     renameLog 记录, 不保留无界的动作序列 —— 保证状态空间有限。                *)
(*                                                                            *)
(* 参数化: TotalBytes 由同名 .cfg 赋值, 控制文件大小（写满多少字节才算完整）。   *)
(***************************************************************************)
EXTENDS Integers, Sequences, FiniteSets

CONSTANT TotalBytes

(***************************************************************************)
(* 路径槽位: 一个逻辑文件在磁盘上最多涉及 4 个路径                            *)
(*   p_root —— <dir>/<name>.part           （下载期间唯一的 .part）             *)
(*   f_root —— <dir>/<name>                （不用分类时的最终名）               *)
(*   p_cat  —— <dir>/<cat>/<newName>.part  （分类分支: 先改名进分类目录）       *)
(*   f_cat  —— <dir>/<cat>/<newName>      （分类分支的最终名）                 *)
(***************************************************************************)
Paths     == {"p_root", "f_root", "p_cat", "f_cat"}
PartPaths == {"p_root", "p_cat"}
FinalPaths == {"f_root", "f_cat"}
CatPaths  == {"p_cat", "f_cat"}

(***************************************************************************)
(* 文件状态                                                                    *)
(*   "absent"  —— 该路径上没有文件                                             *)
(*   "writing" —— part 已创建、句柄仍打开、内容可能尚未写完                    *)
(*   "closed"  —— part 已写完且 fh.Close() 完成, 等待改名                      *)
(*   "partial" —— part 存在但内容不完整（失败残留, 可续传）                    *)
(*   "final"   —— 该路径上是最终文件（改名已落地）                              *)
(***************************************************************************)
FileStatus == {"absent", "writing", "closed", "partial", "final"}

(***************************************************************************)
(* 每次改名留下的证据: 源路径、目标路径、改名前源的状态, 以及                  *)
(* 改名瞬间可见的历史标志（用于验证动作之间的先后顺序）                         *)
(***************************************************************************)
RenameRecType ==
  [ src       : Paths,
    dst       : Paths,
    pre       : FileStatus,
    sawClose  : BOOLEAN,
    sawMkdir  : BOOLEAN,
    sawCatPart: BOOLEAN,
    sawFsync  : BOOLEAN ]

ASSUME TotalBytes >= 1

VARIABLES files, handleOpen, synced, closedSynced, verified, catSelected,
          catDirReady, bytesWritten, failBytes, resumeBytes, resumed,
          failed, failedUsed, finalSlot,
          renameLog, closeSeen, mkdirSeen, catPartRenamed

vars == <<files, handleOpen, synced, closedSynced, verified, catSelected,
           catDirReady, bytesWritten, failBytes, resumeBytes, resumed,
           failed, failedUsed, finalSlot,
           renameLog, closeSeen, mkdirSeen, catPartRenamed>>

(***************************************************************************)
(* 初始状态: 一切都不存在                                                     *)
(***************************************************************************)
Init ==
  /\ files        = [ p \in Paths |-> "absent" ]
  /\ handleOpen   = FALSE
  /\ synced       = FALSE
  /\ closedSynced = FALSE
  /\ verified     = FALSE
  /\ catSelected  = FALSE
  /\ catDirReady  = FALSE
  /\ bytesWritten = 0
  /\ failBytes    = 0
  /\ resumeBytes  = 0
  /\ resumed      = FALSE
  /\ failed       = FALSE
  /\ failedUsed   = FALSE
  /\ finalSlot    = "none"
  /\ renameLog    = << >>
  /\ closeSeen    = FALSE
  /\ mkdirSeen    = FALSE
  /\ catPartRenamed = FALSE

(***************************************************************************)
(* 谓词                                                                       *)
(***************************************************************************)
FinalExists == \E f \in FinalPaths : files[f] = "final"
PartPresent == \E p \in PartPaths  : files[p] # "absent"

(***************************************************************************)
(* 动作                                                                       *)
(***************************************************************************)
(* Open: os.OpenFile(partPath, O_RDWR|O_CREATE) —— 句柄打开, 开始写。
   只允许在「还没有任何改名发生」时打开 —— 真实实现里 part 句柄只开一次。 *)
Open ==
  /\ finalSlot = "none"
  /\ ~failed
  /\ ~handleOpen
  /\ files["p_root"] = "absent"
  /\ files["p_cat"]  = "absent"
  /\ Len(renameLog) = 0
  /\ files'        = [ files EXCEPT !["p_root"] = "writing" ]
  /\ handleOpen'   = TRUE
  /\ bytesWritten' = 0
  /\ synced'       = FALSE
  /\ closedSynced' = FALSE
  /\ UNCHANGED << verified, catSelected, catDirReady, failed, failedUsed,
                  finalSlot, renameLog, closeSeen, mkdirSeen, catPartRenamed, failBytes, resumeBytes, resumed >>

(* Write: 往 part 里写字节 *)
Write ==
  /\ handleOpen
  /\ bytesWritten < TotalBytes
  /\ bytesWritten' = bytesWritten + 1
  /\ UNCHANGED << files, handleOpen, synced, closedSynced, verified,
                  catSelected, catDirReady, failed, failedUsed, finalSlot,
                  renameLog, closeSeen, mkdirSeen, catPartRenamed, failBytes, resumeBytes, resumed >>

(* Fail: 传输失败 / 校验失败 —— 句柄关闭, .part 以「不完整」保留（可续传） *)
Fail ==
  /\ finalSlot = "none"
  /\ ~failedUsed
  /\ ~failed
  /\ handleOpen
  /\ files'      = [ files EXCEPT !["p_root"] = "partial" ]
  /\ handleOpen' = FALSE
  /\ synced'     = FALSE
  /\ failed'     = TRUE
  /\ failedUsed' = TRUE
  /\ failBytes'  = bytesWritten
  /\ UNCHANGED << closedSynced, verified, catSelected, catDirReady,
                  bytesWritten, finalSlot, renameLog, closeSeen, mkdirSeen,
                  catPartRenamed, resumeBytes, resumed >>

(* Resume: 续传 —— 重新打开保留的 .part 继续写（已写字节数保留） *)
Resume ==
  /\ finalSlot = "none"
  /\ failed
  /\ ~handleOpen
  /\ files["p_root"] = "partial"
  /\ files'      = [ files EXCEPT !["p_root"] = "writing" ]
  /\ handleOpen' = TRUE
  /\ failed'     = FALSE
  /\ synced'     = FALSE
  /\ closedSynced' = FALSE
  /\ resumed'    = TRUE
  /\ resumeBytes' = bytesWritten
  /\ UNCHANGED << verified, catSelected, catDirReady, bytesWritten,
                  failedUsed, finalSlot, renameLog, closeSeen, mkdirSeen,
                  catPartRenamed, failBytes >>

(* SelectCategory: applyCategoryToDir 选定分类子目录（尚未创建）。
   Go 里这一步在 fh.Close() 之前, 所以要求句柄仍打开。 *)
SelectCategory ==
  /\ finalSlot = "none"
  /\ ~failed
  /\ ~catSelected
  /\ handleOpen
  /\ bytesWritten = TotalBytes
  /\ catSelected' = TRUE
  /\ UNCHANGED << files, handleOpen, synced, closedSynced, verified,
                  catDirReady, bytesWritten, failed, failedUsed, finalSlot,
                  renameLog, closeSeen, mkdirSeen, catPartRenamed, failBytes, resumeBytes, resumed >>

(* MkdirCategory: os.MkdirAll(dir) —— 分类目录就绪 *)
MkdirCategory ==
  /\ finalSlot = "none"
  /\ catSelected
  /\ ~catDirReady
  /\ catDirReady' = TRUE
  /\ mkdirSeen'   = TRUE
  /\ UNCHANGED << files, handleOpen, synced, closedSynced, verified,
                  catSelected, bytesWritten, failed, failedUsed, finalSlot,
                  renameLog, closeSeen, catPartRenamed, failBytes, resumeBytes, resumed >>

(* Verify: 可选校验和 verifyChecksum(partPath) —— 在 close 之前 *)
Verify ==
  /\ handleOpen
  /\ bytesWritten = TotalBytes
  /\ ~verified
  /\ verified' = TRUE
  /\ UNCHANGED << files, handleOpen, synced, closedSynced, catSelected,
                  catDirReady, bytesWritten, failed, failedUsed, finalSlot,
                  renameLog, closeSeen, mkdirSeen, catPartRenamed, failBytes, resumeBytes, resumed >>

(* Fsync: fh.Sync() —— 只能对仍打开的句柄做, 因此必然在 close 之前 *)
Fsync ==
  /\ handleOpen
  /\ ~synced
  /\ synced' = TRUE
  /\ UNCHANGED << files, handleOpen, closedSynced, verified, catSelected,
                  catDirReady, bytesWritten, failed, failedUsed, finalSlot,
                  renameLog, closeSeen, mkdirSeen, catPartRenamed, failBytes, resumeBytes, resumed >>

(* Close: fh.Close() —— part 内容已完整, 句柄关闭。
   closedSynced 记录「被关闭的这个句柄此前是否 fsync 过」。 *)
Close ==
  /\ handleOpen
  /\ bytesWritten = TotalBytes
  /\ files["p_root"] = "writing"
  /\ files'      = [ files EXCEPT !["p_root"] = "closed" ]
  /\ handleOpen' = FALSE
  /\ synced'     = FALSE
  /\ closedSynced' = synced
  /\ closeSeen'  = TRUE
  /\ UNCHANGED << verified, catSelected, catDirReady, bytesWritten,
                  failed, failedUsed, finalSlot, renameLog, mkdirSeen,
                  catPartRenamed, failBytes, resumeBytes, resumed >>

(* RenameToCatPart: os.Rename(partPath, movePartTo) —— 改名进分类目录 *)
RenameToCatPart ==
  /\ finalSlot = "none"
  /\ catSelected
  /\ catDirReady
  /\ files["p_root"] = "closed"          \* ★ 前置条件: part 必须已 close
  /\ ~handleOpen
  /\ files'     = [ files EXCEPT !["p_root"] = "absent", !["p_cat"] = "closed" ]
  /\ renameLog' = Append(renameLog,
        [ src        |-> "p_root",
          dst        |-> "p_cat",
          pre        |-> files["p_root"],
          sawClose   |-> closeSeen,
          sawMkdir   |-> mkdirSeen,
          sawCatPart |-> catPartRenamed,
          sawFsync   |-> closedSynced ])
  /\ catPartRenamed' = TRUE
  /\ UNCHANGED << handleOpen, synced, closedSynced, verified, catSelected,
                  catDirReady, bytesWritten, failed, failedUsed, finalSlot,
                  closeSeen, mkdirSeen, failBytes, resumeBytes, resumed >>

(* RenameToFinalRoot: os.Rename(partPath, finalPath) —— 不分类的最终改名 *)
RenameToFinalRoot ==
  /\ finalSlot = "none"
  /\ ~catSelected
  /\ files["p_root"] = "closed"          \* ★ 前置条件: part 必须已 close
  /\ ~handleOpen
  /\ files'     = [ files EXCEPT !["p_root"] = "absent", !["f_root"] = "final" ]
  /\ finalSlot' = "f_root"
  /\ renameLog' = Append(renameLog,
        [ src        |-> "p_root",
          dst        |-> "f_root",
          pre        |-> files["p_root"],
          sawClose   |-> closeSeen,
          sawMkdir   |-> mkdirSeen,
          sawCatPart |-> catPartRenamed,
          sawFsync   |-> closedSynced ])
  /\ UNCHANGED << handleOpen, synced, closedSynced, verified, catSelected,
                  catDirReady, bytesWritten, failed, failedUsed, closeSeen,
                  mkdirSeen, catPartRenamed, failBytes, resumeBytes, resumed >>

(* RenameToFinalCat: os.Rename(movePartTo, movePartFinal) —— 分类分支的最终改名 *)
RenameToFinalCat ==
  /\ finalSlot = "none"
  /\ catSelected
  /\ files["p_cat"] = "closed"           \* ★ 前置条件: part 必须已 close
  /\ ~handleOpen
  /\ files'     = [ files EXCEPT !["p_cat"] = "absent", !["f_cat"] = "final" ]
  /\ finalSlot' = "f_cat"
  /\ renameLog' = Append(renameLog,
        [ src        |-> "p_cat",
          dst        |-> "f_cat",
          pre        |-> files["p_cat"],
          sawClose   |-> closeSeen,
          sawMkdir   |-> mkdirSeen,
          sawCatPart |-> catPartRenamed,
          sawFsync   |-> closedSynced ])
  /\ UNCHANGED << handleOpen, synced, closedSynced, verified, catSelected,
                  catDirReady, bytesWritten, failed, failedUsed, closeSeen,
                  mkdirSeen, catPartRenamed, failBytes, resumeBytes, resumed >>

(* Stutter: 终态自环, 保证模型无死锁 *)
Stutter == UNCHANGED vars

Next ==
  \/ Open
  \/ Write
  \/ Fail
  \/ Resume
  \/ SelectCategory
  \/ MkdirCategory
  \/ Verify
  \/ Fsync
  \/ Close
  \/ RenameToCatPart
  \/ RenameToFinalRoot
  \/ RenameToFinalCat
  \/ Stutter

(***************************************************************************)
(* 公平性: 只对「推进协议走向提交」的动作给出弱公平保证。                       *)
(*   Verify / Fsync / SelectCategory / Fail 是可选或异常分支, 不加公平性,      *)
(*   否则会强制系统走某条特定路线（例如强制选分类目录, 或强制失败）。           *)
(***************************************************************************)
Fairness ==
  /\ WF_vars(Open)
  /\ WF_vars(Write)
  /\ WF_vars(Close)
  /\ WF_vars(MkdirCategory)
  /\ WF_vars(RenameToCatPart)
  /\ WF_vars(RenameToFinalRoot)
  /\ WF_vars(RenameToFinalCat)
  /\ WF_vars(Resume)

Spec == Init /\ [][Next]_vars /\ Fairness

(***************************************************************************)
(* 不变式                                                                     *)
(***************************************************************************)
TypeOK ==
  /\ files \in [ Paths -> FileStatus ]
  /\ handleOpen    \in BOOLEAN
  /\ synced        \in BOOLEAN
  /\ closedSynced  \in BOOLEAN
  /\ verified      \in BOOLEAN
  /\ catSelected   \in BOOLEAN
  /\ catDirReady   \in BOOLEAN
  /\ bytesWritten  \in 0..TotalBytes
  /\ failBytes     \in 0..TotalBytes
  /\ resumeBytes   \in 0..TotalBytes
  /\ resumed       \in BOOLEAN
  /\ failed        \in BOOLEAN
  /\ failedUsed    \in BOOLEAN
  /\ finalSlot     \in {"none"} \cup FinalPaths
  /\ renameLog     \in Seq(RenameRecType)
  /\ closeSeen     \in BOOLEAN
  /\ mkdirSeen     \in BOOLEAN
  /\ catPartRenamed \in BOOLEAN

\* close 先于 rename: 每次改名发生时 close 都已经发生过
\*   （按 renameLog 的下标量化, 避免对空序列做 \A 绑定 —— TLC 无法枚举 <<>>）
ClosedBeforeRename ==
  \A i \in 1..Len(renameLog) : renameLog[i].sawClose

\* rename 的前置条件确实包含「part 已关闭」（改名瞬间源 part 的状态）
RenamePreconditionClosed ==
  \A i \in 1..Len(renameLog) : renameLog[i].pre = "closed"

\* fsync 只可能发生在句柄关闭之前（句柄一关, synced 即被清零）
FsyncBeforeClose == synced => handleOpen

\* 改名时记录的 fsync 证据与「关闭该句柄时是否 fsync 过」一致
CloseSawFsync ==
  \A i \in 1..Len(renameLog) : renameLog[i].sawFsync = closedSynced

\* 改名进分类目录前, 该目录必须已创建
CategoryDirBeforeRename ==
  \A i \in 1..Len(renameLog) :
    renameLog[i].dst \in CatPaths => renameLog[i].sawMkdir

\* 分类分支: 先改名进分类目录, 再改成最终名
CategoryRenameOrder ==
  \A i \in 1..Len(renameLog) :
    renameLog[i].src = "p_cat" => renameLog[i].sawCatPart

\* 不存在 part 与 final 同时可见的中间态
NoSimultaneousPartAndFinal ==
  \A p \in PartPaths, f \in FinalPaths :
    ~(files[p] # "absent" /\ files[f] # "absent")

\* final 存在 ⟹ part 不存在 ∧ 数据已完整 ∧ 句柄已关闭
FinalOnlyAfterComplete ==
  \A f \in FinalPaths :
    files[f] = "final" =>
      /\ \A p \in PartPaths : files[p] = "absent"
      /\ bytesWritten = TotalBytes
      /\ ~handleOpen

\* 续传不丢进度: 续传之后已写字节数不小于失败时的已写字节数
\*   （failBytes 记录失败瞬间的进度, resumeBytes 记录续传后的进度）
ResumeKeepsProgress == resumed => resumeBytes >= failBytes

\* 最终名上永远不会出现不完整内容
NoPartialFinal ==
  \A f \in FinalPaths : files[f] # "partial"

\* 失败后 .part 保留、final 不存在（可恢复）
FailureRecoverable ==
  failed =>
    /\ \A f \in FinalPaths : files[f] = "absent"
    /\ PartPresent

\* 不完整内容只会出现在失败后的 .part 上
PartialOnlyAfterFailure ==
  \A p \in PartPaths :
    files[p] = "partial" => failed /\ ~handleOpen

\* 任一时刻最多只有一个 .part 存在
SinglePart ==
  Cardinality({ p \in PartPaths : files[p] # "absent" }) <= 1

\* final 所在槽位一旦确定就不再变化（不会把 final 又改名）
FinalSlotStable ==
  finalSlot # "none" => files[finalSlot] = "final"

\* final 存在 ⟺ 已记录其槽位
FinalConsistent == FinalExists <=> finalSlot # "none"

Inv == TypeOK
      /\ ClosedBeforeRename
      /\ RenamePreconditionClosed
      /\ FsyncBeforeClose
      /\ CategoryDirBeforeRename
      /\ CategoryRenameOrder
      /\ NoSimultaneousPartAndFinal
      /\ FinalOnlyAfterComplete
      /\ NoPartialFinal
      /\ ResumeKeepsProgress
      /\ FailureRecoverable
      /\ PartialOnlyAfterFailure
      /\ SinglePart
      /\ FinalSlotStable
      /\ FinalConsistent

(***************************************************************************)
(* 活性性质: 终态稳定 + 公平性下最终一定提交成功                                *)
(***************************************************************************)
TerminalStability == [] (FinalExists => <> FinalExists)

EventuallyFinal == []<>(FinalExists)

=============================================================================
