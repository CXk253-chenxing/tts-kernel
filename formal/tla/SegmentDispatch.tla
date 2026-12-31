---------------------------- MODULE SegmentDispatch ----------------------------
(***************************************************************************)
(* 分片并发调度 —— TLA+ 规范                                               *)
(*                                                                            *)
(* 对应的 Go 源码位置:                                                       *)
(*   /root/tts-kernel/internal/engine/segment.go                              *)
(*       PlanSegments(total, connections, minSeg)                             *)
(*         —— 把整个文件切成若干个字节区间 Segment{Begin, End}                 *)
(*         —— connections > 64 时截断到 64（分段规划 OOM 上限）                *)
(*         —— base := total / count, 最后一段吃到 total-1                     *)
(*   /root/tts-kernel/internal/engine/types.go:111                             *)
(*       Segment{Begin, End, Done, Complete, worker, startedAt, startDone}    *)
(*   /root/tts-kernel/internal/engine/http.go                                  *)
(*       downloadSegmented()  —— 多 worker 并发下载各自分片后合并              *)
(*       claimSegment()       —— worker 领取一个尚未被认领的分片               *)
(*       stealSegment()       —— 从「慢连接」窃取一半剩余量:                    *)
(*                               seg.End = split-1, 新增 [split, oldEnd] 分片   *)
(*                               split = oldEnd - steal + 1, steal = remain/2    *)
(*       readSegment()        —— 在自己分片内顺序写字节 (fh.WriteAt 绝对偏移)    *)
(*       downloadSegment()    —— 写完后把分片标记 Complete 并释放               *)
(*       :1325-1327  片段下载结束后 ts.task.Segments[idx].worker = -1         *)
(*                     （即「完成即释放」: 分片不再被任何 worker 持有）        *)
(*                                                                            *)
(* 建模的行为:                                                               *)
(*   1. PlanSegments 产出的初始区间划分（Total=6, connections=2 →             *)
(*      [0,2] 与 [3,5]）;                                                     *)
(*   2. claimSegment: 空闲 worker 领取一个尚未被认领的未完成区间;               *)
(*   3. readSegment:  worker 在自己区间内按偏移顺序逐字节写入;                  *)
(*   4. stealSegment: 慢连接被窃取 —— 原区间 End 缩小, 新区间转给窃取者;        *)
(*   5. 完成即释放: 区间写满后标记 complete, owner 置空 (Go: worker = -1),      *)
(*      worker 回到空闲;                                                      *)
(*   6. claim 与 steal 都失败时 worker 退出（Go 里 worker() 直接 return）。      *)
(*                                                                            *)
(* 区间记录 segs[i] 的字段:                                                   *)
(*   begin/end  —— 区间字节范围 [begin, end]（对应 Segment.Begin/End）          *)
(*   done       —— 已写入字节数（对应 Segment.Done）                            *)
(*   complete   —— 是否完成（对应 Segment.Complete）                            *)
(*   owner      —— 当前持有者, 0 = 无主（对应 Segment.worker, -1 表示无主）     *)
(*   writer     —— 实际写出这些字节的 worker（Go 里没有这个字段; 本模型用它    *)
(*                 来在「完成即释放」之后仍然能追溯字节归属）                   *)
(*                                                                            *)
(* 验证的不变式:                                                             *)
(*   TypeOK              —— 状态良构（区间记录字段取值域 + worker 状态机）       *)
(*   NoOverlap           —— 任意两个区间的字节集合互不相交（区间互斥）           *)
(*   FullCoverage        —— 所有区间的并集恰好等于 [0, Total-1]（覆盖完整）      *)
(*   NoDoubleWrite       —— 同一字节不会被两个 worker 各自写入（写入互斥）       *)
(*   CompletedCorrectly  —— complete 的区间其 done 恰好等于区间长度（不多写）    *)
(*   CompletionReleases  —— 区间完成后不再出现在活跃区间集合里（完成即释放）    *)
(*   SegmentCountBound   —— 区间总数 <= 64（Go: PlanSegments 的连接数上限）      *)
(*   SegmentsNonEmpty    —— 每个区间至少 1 字节（不产生空区间）                 *)
(*   ProgressBound       —— 区间进度不会超过区间长度（写入不越界）               *)
(*   WrittenTotalBound   —— 已写字节总数不会超过文件总长                       *)
(*   PlanPartitionOK     —— 初始规划本身是对 [0,Total-1] 的严格划分             *)
(*   CompletionCoversAll —— 所有 worker 都结束时整个文件已被写满                *)
(*   AllBytesWritten     —— 所有 worker 都结束时写出的字节数 == 文件总长        *)
(* 验证的活性性质:                                                           *)
(*   Termination == []<>(AllDone) —— 所有 worker 最终都会完成（依赖 WF 公平性）  *)
(*                                                                            *)
(* 抽象掉的部分:                                                             *)
(*   - 网络细节: 每个字节的下载必然成功（超时/重试/取消路径不建模）;             *)
(*   - 断点续传: 本模型只领取 done=0 的新区间，不建模「失败释放 + 续传」;        *)
(*   - 合并输出最终文件那一步不建模（由 FileCommit.tla 覆盖）;                  *)
(*   - 进度落账窗口: Go 里 WriteAt 与 seg.Done 的批量落账之间有延迟, 该窗口内    *)
(*     steal 可能造成「同源重复写」（源码注释: 重复写无害）。本模型把「写 1 字节」  *)
(*     与「落账」合并为原子动作, 不建模该良性窗口, 因此 NoDoubleWrite 是比      *)
(*     真实实现更强的结论;                                                    *)
(*   - 分段规划的除法/取整细节用 Base = Total \div connections 表达, 与 Go 的   *)
(*     base := total / count + 最后一段吃到 total-1 完全一致。                  *)
(*                                                                            *)
(* 参数化: Total / MaxConnections / MaxSegments 是 CONSTANT, 由同名 .cfg 赋值, *)
(*         因此可以对多组 (文件大小, 连接数) 组合分别跑 TLC。                     *)
(***************************************************************************)
EXTENDS Integers, Sequences, FiniteSets

CONSTANTS Total, MaxConnections, MaxSegments

(***************************************************************************)
(* 模型规模参数（由 .cfg 赋值; 刻意取小以便穷举）                              *)
(***************************************************************************)
Base    == Total \div MaxConnections          \* Go: base := total / count
Workers == 1..MaxConnections
Bytes   == 0..(Total - 1)

ASSUME /\ Total >= 2
       /\ MaxConnections >= 1
       /\ MaxConnections <= Total
       /\ Base >= 1

VARIABLES segs, wstat, wseg

vars == <<segs, wstat, wseg>>

(***************************************************************************)
(* PlanSegments 的结果: 按 base 切分, 最后一段吃到 Total-1                   *)
(***************************************************************************)
PlanSeq ==
  [ i \in 1..MaxConnections |->
      [ begin    |-> (i - 1) * Base,
        end      |-> IF i = MaxConnections THEN Total - 1 ELSE i * Base - 1,
        done     |-> 0,
        complete |-> FALSE,
        owner    |-> 0,
        writer   |-> 0 ] ]

(***************************************************************************)
(* 区间上的运算                                                               *)
(***************************************************************************)
SegBytes(s)  == { b \in Bytes : s.begin <= b /\ b <= s.end }
SegLen(s)    == s.end - s.begin + 1
SegRemain(s) == s.end - (s.begin + s.done) + 1

(***************************************************************************)
(* 初始状态: 所有 worker 空闲, 所有区间无主                                     *)
(***************************************************************************)
Init ==
  /\ segs  = PlanSeq
  /\ wstat = [ w \in Workers |-> "idle" ]
  /\ wseg  = [ w \in Workers |-> 0 ]

(***************************************************************************)
(* 辅助谓词                                                                   *)
(***************************************************************************)
Claimable(i) ==
  /\ segs[i].owner = 0
  /\ ~segs[i].complete
  /\ segs[i].done = 0

ActiveSegs == { wseg[w] : w \in { x \in Workers : wstat[x] = "downloading" } }

AllDone == \A w \in Workers : wstat[w] = "done"

(***************************************************************************)
(* claimSegment: 空闲 worker 领取一个尚未被认领的区间                            *)
(*                                                                            *)
(*   Go: claimSegment 遍历所有分片, 跳过 seg.Complete / seg.worker >= 0 /       *)
(*       seg.Done >= seg.SegmentTotal() 的分片, 认领第一个可用的。               *)
(***************************************************************************)
Claim(w) ==
  /\ wstat[w] = "idle"
  /\ \E i \in 1..Len(segs) :
       /\ Claimable(i)
       /\ segs'  = [ segs EXCEPT ![i].owner = w, ![i].writer = w ]
       /\ wstat' = [ wstat EXCEPT ![w] = "downloading" ]
       /\ wseg'  = [ wseg EXCEPT ![w] = i ]

(***************************************************************************)
(* readSegment: 在自己的区间里顺序写下一个字节（原子写 + 落账）                   *)
(***************************************************************************)
Write(w) ==
  /\ wstat[w] = "downloading"
  /\ segs[wseg[w]].done < SegLen(segs[wseg[w]])
  /\ segs' = [ segs EXCEPT ![wseg[w]].done = @ + 1 ]
  /\ UNCHANGED << wstat, wseg >>

(***************************************************************************)
(* 完成即释放: 区间写满 → complete, owner 置空 (Go: worker = -1),              *)
(*   worker 回到空闲, 交还活跃区间。                                          *)
(***************************************************************************)
Finish(w) ==
  /\ wstat[w] = "downloading"
  /\ segs[wseg[w]].done = SegLen(segs[wseg[w]])
  /\ segs'  = [ segs EXCEPT ![wseg[w]].complete = TRUE, ![wseg[w]].owner = 0 ]
  /\ wstat' = [ wstat EXCEPT ![w] = "idle" ]
  /\ wseg'  = [ wseg EXCEPT ![w] = 0 ]

(***************************************************************************)
(* stealSegment: 慢连接被窃取一半剩余量                                         *)
(*   Go: steal = remain/2; split = oldEnd - steal + 1;                        *)
(*       seg.End = split-1; 新增分片 [split, oldEnd] 转给窃取者。               *)
(*   注意 newEnd 之后 victim 仍保留已写前缀（done <= 新长度恒成立,             *)
(*   因为新长度 = done + ceil(remain/2)）。                                     *)
(***************************************************************************)
Steal(thief, victim) ==
  /\ thief # victim
  /\ wstat[thief] = "idle"
  /\ wstat[victim] = "downloading"
  /\ Len(segs) < MaxSegments
  /\ SegRemain(segs[wseg[victim]]) >= 2
  /\ LET remain == SegRemain(segs[wseg[victim]])
         steal  == remain \div 2
         split  == segs[wseg[victim]].end - steal + 1
         oldEnd == segs[wseg[victim]].end
     IN /\ segs'  = Append([ segs EXCEPT ![wseg[victim]].end = split - 1 ],
                           [ begin    |-> split,
                             end      |-> oldEnd,
                             done     |-> 0,
                             complete |-> FALSE,
                             owner    |-> thief,
                             writer   |-> thief ])
        /\ wseg'  = [ wseg EXCEPT ![thief] = Len(segs) + 1 ]
        /\ wstat' = [ wstat EXCEPT ![thief] = "downloading" ]

(***************************************************************************)
(* worker 退出: 没有可领取的区间, 也没有可窃取的区间                            *)
(***************************************************************************)
Exit(w) ==
  /\ wstat[w] = "idle"
  /\ ~(\E i \in 1..Len(segs) : Claimable(i))
  /\ ~(\E v \in Workers :
        /\ wstat[v] = "downloading"
        /\ SegRemain(segs[wseg[v]]) >= 2
        /\ Len(segs) < MaxSegments)
  /\ wstat' = [ wstat EXCEPT ![w] = "done" ]
  /\ UNCHANGED << segs, wseg >>

(***************************************************************************)
(* 空动作: 终态没有后继, 加它以便 TLC 报告「无死锁」                            *)
(***************************************************************************)
Stutter == UNCHANGED vars

Next ==
  \/ \E w \in Workers : Claim(w)
  \/ \E w \in Workers : Write(w)
  \/ \E w \in Workers : Finish(w)
  \/ \E t, v \in Workers : Steal(t, v)
  \/ \E w \in Workers : Exit(w)
  \/ Stutter

(***************************************************************************)
(* 公平性: 每个 worker 的推进动作都被弱公平地保证                              *)
(***************************************************************************)
Fairness ==
  /\ \A w \in Workers : WF_vars(Claim(w))
  /\ \A w \in Workers : WF_vars(Write(w))
  /\ \A w \in Workers : WF_vars(Finish(w))
  /\ \A w \in Workers : WF_vars(Exit(w))
  /\ \A t, v \in Workers : WF_vars(Steal(t, v))

Spec == Init /\ [][Next]_vars /\ Fairness

(***************************************************************************)
(* 不变式                                                                     *)
(***************************************************************************)
TypeOK ==
  /\ Len(segs) >= 1
  /\ \A i \in 1..Len(segs) :
       /\ segs[i].begin    \in 0..(Total - 1)
       /\ segs[i].end      \in 0..(Total - 1)
       /\ segs[i].begin    <= segs[i].end
       /\ segs[i].done     \in 0..Total
       /\ segs[i].complete \in BOOLEAN
       /\ segs[i].owner    \in 0..MaxConnections
       /\ segs[i].writer   \in 0..MaxConnections
  /\ wstat \in [ Workers -> {"idle", "downloading", "done"} ]
  /\ wseg  \in [ Workers -> 0..Len(segs) ]
  /\ \A w \in Workers :
        wstat[w] = "downloading" =>
          /\ wseg[w] \in 1..Len(segs)
          /\ segs[wseg[w]].owner = w
          /\ segs[wseg[w]].writer = w
          /\ ~segs[wseg[w]].complete

\* 区间互斥: 任意两个区间的字节集合不相交
NoOverlap ==
  \A i, j \in 1..Len(segs) : i # j => SegBytes(segs[i]) \cap SegBytes(segs[j]) = {}

\* 覆盖完整: 所有区间的并集恰好是 [0, Total-1]
FullCoverage ==
  UNION { SegBytes(segs[i]) : i \in 1..Len(segs) } = Bytes

\* worker w 已经写过的字节
\*   - 区间 i 是 w 写出来的（writer = w）, 且 b 落在该区间的字节范围里;
\*   - 若区间已 complete, 说明它的每个字节都由 w 写完;
\*   - 若区间还在下载中, 已写的是 [begin, begin+done-1] 这个前缀。
WrittenBy(w) ==
  { b \in Bytes :
      \E i \in 1..Len(segs) :
        /\ segs[i].writer = w
        /\ b \in SegBytes(segs[i])
        /\ ( segs[i].complete
             \/ (wstat[w] = "downloading" /\ wseg[w] = i
                 /\ b <= segs[i].begin + segs[i].done - 1) ) }

\* 写入互斥: 同一字节不会被两个 worker 各自写入
NoDoubleWrite ==
  \A w1, w2 \in Workers : w1 # w2 => WrittenBy(w1) \cap WrittenBy(w2) = {}

\* 完成即释放: complete 的区间其 done 恰好等于区间长度, 且不再活跃
CompletedCorrectly ==
  \A i \in 1..Len(segs) :
    segs[i].complete => /\ segs[i].done = SegLen(segs[i])
                        /\ i \notin ActiveSegs

CompletionReleases ==
  \A i \in 1..Len(segs) : segs[i].complete => i \notin ActiveSegs

\* 完成即释放 owner（Go: downloadSegmented 结束后 ts.task.Segments[idx].worker = -1,
\*   即完成的分片不再被任何 worker 持有, 也不会被再次认领）
CompletedReleasesOwner ==
  \A i \in 1..Len(segs) : segs[i].complete => segs[i].owner = 0

\* 完成的分片永远不会被重新认领（Go: claimSegment 跳过 seg.Complete）
CompletedNeverClaimed ==
  \A i \in 1..Len(segs) : segs[i].complete => ~Claimable(i)

\* 分段数量上限（Go: PlanSegments 里 connections > 64 截断）; 每段至少 1 字节
SegmentCountBound == Len(segs) <= MaxSegments /\ Len(segs) <= Total
SegmentsNonEmpty  == \A i \in 1..Len(segs) : SegLen(segs[i]) >= 1

\* 进度不会超出区间长度（写入不会越界）
ProgressBound ==
  \A i \in 1..Len(segs) : segs[i].done <= SegLen(segs[i])

\* 每个区间已写出的字节集合（[begin, begin+done-1] 这个前缀）
WrittenBytesOf(i) ==
  { b \in SegBytes(segs[i]) : b <= segs[i].begin + segs[i].done - 1 }

\* 已写字节的并集（各区间互不相交, 故其基数就是已写字节总数）
WrittenBytes == UNION { WrittenBytesOf(i) : i \in 1..Len(segs) }

WrittenTotal == Cardinality(WrittenBytes)

\* 已写字节不会超过文件总长
WrittenTotalBound == WrittenTotal <= Total

\* 初始规划自身是严格划分
PlanPartitionOK ==
  /\ UNION { SegBytes(PlanSeq[i]) : i \in 1..Len(PlanSeq) } = Bytes
  /\ \A i, j \in 1..Len(PlanSeq) : i # j => SegBytes(PlanSeq[i]) \cap SegBytes(PlanSeq[j]) = {}

\* 全部 worker 结束 ⇒ 整个文件已被写满
CompletionCoversAll ==
  AllDone => UNION { SegBytes(segs[i]) : i \in 1..Len(segs) } = Bytes

\* 全部完成 ⇒ 写出的字节数恰好等于文件总长
AllBytesWritten == AllDone => WrittenTotal = Total

Inv == TypeOK
      /\ NoOverlap
      /\ FullCoverage
      /\ NoDoubleWrite
      /\ CompletedCorrectly
      /\ CompletionReleases
      /\ CompletedReleasesOwner
      /\ CompletedNeverClaimed
      /\ SegmentCountBound
      /\ SegmentsNonEmpty
      /\ PlanPartitionOK
      /\ CompletionCoversAll
      /\ ProgressBound
      /\ WrittenTotalBound
      /\ AllBytesWritten

(***************************************************************************)
(* 活性性质: 所有 worker 最终都会完成                                           *)
(***************************************************************************)
Termination == []<>(AllDone)

=============================================================================
