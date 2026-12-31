; =====================================================================
; range_diff.smt2 — ValidateRange 与规格的等价性证明（Z3）
;
; 对应源码：internal/engine/segment.go:85-96
;   func ValidateRange(reqStart, reqEnd, gotStart, gotEnd, gotTotal, wantTotal int64) error
;
; 建模说明：
;   - 全部变量用 BitVec 64 精确刻画 Go 的 int64；
;   - ValidateRange 只做相等与有符号大小比较，无任何算术运算，
;     因此不存在 int64 溢出；bvslt / bvsle 与 Go 的 <、> 语义一致；
;   - Go 实现与规格分别独立编码：
;       Go：三条拒绝条件按优先级依次检查（start / end / total）；
;       规格：以正向条件刻画「起点一致、终点不越界、总长不冲突」，
;             并按同一优先级映射错误类别。
;   - 断言两者结果不同，检查不可满足（unsat 即证明等价）。
;
; 期望输出：unsat
; =====================================================================

(set-logic QF_BV)

(declare-const reqStart  (_ BitVec 64))
(declare-const reqEnd    (_ BitVec 64))
(declare-const gotStart  (_ BitVec 64))
(declare-const gotEnd    (_ BitVec 64))
(declare-const gotTotal  (_ BitVec 64))
(declare-const wantTotal (_ BitVec 64))

(define-fun isPos ((x (_ BitVec 64))) Bool
  (bvslt #x0000000000000000 x))

(define-fun gt ((a (_ BitVec 64)) (b (_ BitVec 64))) Bool
  (bvslt b a))

; ---- Go 实现（镜像 internal/engine/segment.go:85-96） ----
; 错误类别编码：0 = nil, 1 = range start mismatch,
;               2 = range end mismatch, 3 = remote size changed

(define-fun rej1_go () Bool
  (not (= gotStart reqStart)))

(define-fun rej2_go () Bool
  (gt gotEnd reqEnd))

(define-fun rej3_go () Bool
  (and (isPos wantTotal) (isPos gotTotal) (not (= gotTotal wantTotal))))

(define-fun errGo () (_ BitVec 2)
  (ite rej1_go #b01
       (ite rej2_go #b10
            (ite rej3_go #b11 #b00))))

; ---- 独立规格（正向条件刻画区间校验通过） ----

(define-fun passSpec () Bool
  (and (= gotStart reqStart)
       (bvsle gotEnd reqEnd)
       (or (not (isPos wantTotal))
           (not (isPos gotTotal))
           (= gotTotal wantTotal))))

(define-fun errSpec () (_ BitVec 2)
  (ite (= gotStart reqStart)
       (ite (bvsle gotEnd reqEnd)
            (ite (or (not (isPos wantTotal))
                     (not (isPos gotTotal))
                     (= gotTotal wantTotal))
                 #b00
                 #b11)
            #b10)
       #b01))

; ---- 差分断言：Go 实现与规格等价（两者不同则不可满足） ----

(assert (or (not (= (= errGo #b00) passSpec))
            (not (= errGo errSpec))))

(check-sat)
