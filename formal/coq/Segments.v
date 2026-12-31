(* =====================================================================
   Segments.v — tts-kernel 分片规划（PlanSegments）的形式化证明

   对应源码：internal/engine/segment.go

     func PlanSegments(total int64, connections int, minSeg int64) []Segment {
       if total <= 0 { return nil }
       if connections < 1 { connections = 1 }
       if connections > 64 { connections = 64 }
       if minSeg < 1 { minSeg = 1 }
       maxBySize := total / minSeg;  if maxBySize < 1 { maxBySize = 1 }
       count := connCount; if count > maxBySize { count = maxBySize }
       if count < 1 { count = 1 }
       base := total / count
       for i := 0; i < count; i++ {
           begin := base * i
           end   := begin + base - 1
           if i == count-1 { end = total - 1 }
           segs = append(segs, Segment{Begin: begin, End: end})
       }
     }

   本文证明的性质（定理名即结论）：

     plan_none                 total = 0 时不产生任何分片
     plan_count_pos            段数 >= 1
     plan_count_le_conn        段数 <= 钳位后的连接数（<= 64）
     plan_count_le_total       段数 <= total
     plan_count_mul_minseg_le  total >= minSeg 时 段数 * minSeg <= total
     plan_base_ge1             base >= 1
     plan_base_mul_le          段数 * base <= total
     plan_base_ge_minseg       total >= minSeg 时 base >= minSeg
     plan_tiles                分片首尾相接、无缝、无重叠地铺满 [0, total)
     plan_length               各段长度之和 = total（字节不重不漏）
     plan_cover                [0,total) 中每个字节恰好属于一个分片
     plan_disjoint             任意两段不交叠
     plan_within               每段非空且完全落在 [0,total) 内
     plan_last_segment         末段覆盖到 total-1

   证明风格：Coq 标准库引理 + lia/ring；含 nat 除法的目标改写为
   Nat.Div0.mul_div_le / Nat.div_le_lower_bound 等显式引理
   （lia 无法直接推理 nat 除法）。
   ===================================================================== *)

From Coq Require Import Arith.Arith Arith.PeanoNat Lists.List Lia Ring.
Import ListNotations.

(* ------------------------------------------------------------------ *)
(** ** 1. 分片与「铺满」关系                                            *)
(* ------------------------------------------------------------------ *)

(** 分片：首字节下标与末字节下标（闭区间）。 *)
Definition seg := (nat * nat)%type.

Definition segBegin (s : seg) : nat := fst s.
Definition segEnd   (s : seg) : nat := snd s.
Definition segLen   (s : seg) : nat := snd s - fst s + 1.

(** [TilesFrom L s n]：分片序列 [L] 从字节 [s] 开始无缝铺满到字节 [n]。
    语义：第一段起点为 [s]，每段非空，相邻两段首尾相接（后段起点 = 前段终点+1），
    最后一段终点为 [n-1]。 *)
Inductive TilesFrom : list seg -> nat -> nat -> Prop :=
| tf_nil : forall s,
    TilesFrom [] s s
| tf_cons : forall b e rest s n,
    b = s ->
    s <= e ->
    TilesFrom rest (e+1) n ->
    TilesFrom ((b,e) :: rest) s n.

(** [Tiles L n]：分片序列 [L] 从 0 铺满到 n。 *)
Definition Tiles (L : list seg) (n : nat) : Prop := TilesFrom L 0 n.

(** 分片长度之和。 *)
Fixpoint sumLens (L : list seg) : nat :=
  match L with
  | [] => 0
  | s :: rest => segLen s + sumLens rest
  end.

(* ------------------------------------------------------------------ *)
(** ** 2. 铺满关系的推论                                                *)
(* ------------------------------------------------------------------ *)

(** 铺满 ⇒ 跨度合法：起点 <= 终点。 *)
Lemma tiles_span : forall L s n,
  TilesFrom L s n -> s <= n.
Proof.
  intros L s n H.
  induction H as [s|b e rest s n Hb He Hrest IH].
  - lia.
  - lia.
Qed.

(** 铺满 ⇒ 长度之和 = 跨度：字节既不重复计入也不遗漏。 *)
Lemma tiles_length : forall L s n,
  TilesFrom L s n -> sumLens L = n - s.
Proof.
  intros L s n H.
  induction H as [s|b e rest s n Hb He Hrest IH].
  - simpl. rewrite Nat.sub_diag. reflexivity.
  - simpl. rewrite IH.
    assert (Hle : e+1 <= n) by (apply tiles_span in Hrest; exact Hrest).
    assert (Heq : e - b + 1 + (n - (e+1)) = n - s) by (subst b; lia).
    exact Heq.
Qed.

(** 铺满 ⇒ 每段起点 >= s。 *)
Lemma tiles_begin_ge : forall L s n,
  TilesFrom L s n ->
  forall sg, In sg L -> s <= segBegin sg.
Proof.
  intros L s n H.
  induction H as [s|b e rest s n Hb He Hrest IH].
  - intros sg Hin. contradiction.
  - intros sg [Hsg|Hin].
    + subst sg. simpl. lia.
    + assert (Hs : s <= e + 1) by lia.
      exact (Nat.le_trans s (e+1) (segBegin sg) Hs (IH sg Hin)).
Qed.

(** 铺满 ⇒ 每段终点 < n。 *)
Lemma tiles_end_lt : forall L s n,
  TilesFrom L s n ->
  forall sg, In sg L -> segEnd sg < n.
Proof.
  intros L s n H.
  induction H as [s|b e rest s n Hb He Hrest IH].
  - intros sg Hin. contradiction.
  - intros sg [Hsg|Hin].
    + subst sg. simpl.
      assert (Hle : e + 1 <= n) by (apply tiles_span in Hrest; exact Hrest).
      lia.
    + apply IH. exact Hin.
Qed.

(** 铺满 ⇒ 每段非空。 *)
Lemma tiles_nonempty : forall L s n,
  TilesFrom L s n ->
  forall sg, In sg L -> segBegin sg <= segEnd sg.
Proof.
  intros L s n H.
  induction H as [s|b e rest s n Hb He Hrest IH].
  - intros sg Hin. contradiction.
  - intros sg [Hsg|Hin].
    + subst sg. simpl. lia.
    + apply IH. exact Hin.
Qed.

(** 铺满 ⇒ 覆盖性：任意 x ∈ [s,n) 落在某一段内。 *)
Lemma tiles_cover : forall L s n,
  TilesFrom L s n ->
  forall x, s <= x < n ->
  exists sg, In sg L /\ segBegin sg <= x /\ x <= segEnd sg.
Proof.
  intros L s n H.
  induction H as [s|b e rest s n Hb He Hrest IH].
  - intros x Hx. lia.
  - intros x Hx.
    destruct (le_lt_dec x e).
    + exists (b,e). split; [left; reflexivity|].
      split; simpl; lia.
    + assert (Hx' : e+1 <= x < n) by lia.
      destruct (IH x Hx') as [sg [Hin [H1 H2]]].
      exists sg. split; [right; exact Hin | split; assumption].
Qed.

(** 铺满 ⇒ 不交叠：两段要么相同，要么严格上下分离。 *)
Lemma tiles_disjoint : forall L s n,
  TilesFrom L s n ->
  forall sg1 sg2, In sg1 L -> In sg2 L -> sg1 <> sg2 ->
    segEnd sg1 < segBegin sg2 \/ segEnd sg2 < segBegin sg1.
Proof.
  intros L s n H.
  induction H as [s|b e rest s n Hb He Hrest IH].
  - intros sg1 sg2 H1 H2 Hne. contradiction.
  - intros sg1 sg2 [Hg1|Hg1] [Hg2|Hg2] Hne.
    + subst sg1. subst sg2. contradiction.
    + subst sg1. left. simpl.
      assert (Hbeg : e+1 <= segBegin sg2).
      { apply (tiles_begin_ge rest (e+1) n Hrest sg2 Hg2). }
      lia.
    + subst sg2. right. simpl.
      assert (Hbeg : e+1 <= segBegin sg1).
      { apply (tiles_begin_ge rest (e+1) n Hrest sg1 Hg1). }
      lia.
    + destruct (IH sg1 sg2 Hg1 Hg2 Hne) as [C|C]; [left|right]; assumption.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 3. 与 Go 实现逐步对应的规划函数                                  *)
(* ------------------------------------------------------------------ *)

(** 均匀段序列：从段下标 [i] 起生成 [n] 个等长段，第 k 段为
    [base*(i+k), base*(i+k)+base-1]（与 Go 的 begin=base*i, end=begin+base-1 一致）。 *)
Fixpoint uniformSegs (base : nat) (i n : nat) : list seg :=
  match n with
  | 0 => []
  | S k => (base * i, base * i + base - 1) :: uniformSegs base (S i) k
  end.

(** Go: connections < 1 -> 1；connections > 64 -> 64。 *)
Definition clampConn (c : nat) : nat :=
  if c <? 1 then 1 else if 64 <? c then 64 else c.

(** Go: minSeg < 1 -> 1。 *)
Definition clampMinSeg (m : nat) : nat := if m <? 1 then 1 else m.

(** 段数：与 Go 的 count 完全一致。 *)
Definition planCount (total conn minSeg : nat) : nat :=
  if total =? 0 then 0
  else Nat.max 1 (Nat.min (clampConn conn)
                       (Nat.max 1 (total / clampMinSeg minSeg))).

(** 每段长度基数：与 Go 的 base 完全一致。 *)
Definition planBase (total conn minSeg : nat) : nat :=
  if total =? 0 then 0 else total / planCount total conn minSeg.

(** 分片序列：与 Go 的 PlanSegments 完全一致
    （前 count-1 段等长，末段补到 total-1）。 *)
Definition planSegs (total conn minSeg : nat) : list seg :=
  if total =? 0 then []
  else uniformSegs (planBase total conn minSeg) 0 (planCount total conn minSeg - 1)
       ++ [(planBase total conn minSeg * (planCount total conn minSeg - 1), total - 1)].

(* ------------------------------------------------------------------ *)
(** ** 4. 算术辅助引理                                                  *)
(* ------------------------------------------------------------------ *)

(** nat 乘积非负：lia 无法自行推导 a*b >= 0，需显式提供。 *)
Lemma prod_nonneg : forall a b : nat, 0 <= a * b.
Proof. intros a b. apply Nat.le_0_l. Qed.

(** 由 a+1 <= n 推出 a <= n-1（nat 截断减法）。 *)
Lemma le_sub_of_succ_le : forall a n : nat, a + 1 <= n -> a <= n - 1.
Proof.
  intros a n H. apply (Nat.le_add_le_sub_l 1 n a). lia.
Qed.

Lemma clampConn_ge1 : forall c, 1 <= clampConn c.
Proof.
  intros c. unfold clampConn.
  destruct (c <? 1) eqn:E.
  - lia.
  - destruct (64 <? c) eqn:E2.
    + lia.
    + apply (proj1 (Nat.ltb_ge c 1)) in E. lia.
Qed.

Lemma clampConn_le64 : forall c, clampConn c <= 64.
Proof.
  intros c. unfold clampConn.
  destruct (c <? 1) eqn:E; [lia|].
  destruct (64 <? c) eqn:E2; [lia|].
  apply (proj1 (Nat.ltb_ge 64 c)) in E2. lia.
Qed.

Lemma clampMinSeg_ge1 : forall m, 1 <= clampMinSeg m.
Proof.
  intros m. unfold clampMinSeg.
  destruct (m <? 1) eqn:E; [lia|].
  apply (proj1 (Nat.ltb_ge m 1)) in E. lia.
Qed.

Lemma max1_eq : forall x, 1 <= x -> Nat.max 1 x = x.
Proof. intros x H. apply Nat.max_r. exact H. Qed.

Lemma max1_ge1 : forall x, 1 <= Nat.max 1 x.
Proof. intros x. apply Nat.le_max_l. Qed.

(** 段数 = min(连接数, max(1, total/minSeg))，当 total > 0。 *)
Lemma planCount_eq_min : forall total conn minSeg,
  1 <= total ->
  planCount total conn minSeg =
    Nat.min (clampConn conn) (Nat.max 1 (total / clampMinSeg minSeg)).
Proof.
  intros total conn minSeg Ht.
  unfold planCount.
  destruct (total =? 0) eqn:E.
  - apply Nat.eqb_eq in E. lia.
  - apply max1_eq.
    apply Nat.min_glb; [apply clampConn_ge1 | apply max1_ge1].
Qed.

(** 段数 >= 1。 *)
Lemma planCount_pos : forall total conn minSeg,
  1 <= total -> 1 <= planCount total conn minSeg.
Proof.
  intros total conn minSeg Ht. unfold planCount.
  destruct (total =? 0) eqn:E.
  - apply Nat.eqb_eq in E. lia.
  - apply max1_ge1.
Qed.

(** 段数 <= 钳位后的连接数。 *)
Lemma planCount_le_conn : forall total conn minSeg,
  1 <= total ->
  planCount total conn minSeg <= clampConn conn.
Proof.
  intros total conn minSeg Ht. rewrite planCount_eq_min by exact Ht.
  apply Nat.le_min_l.
Qed.

(** 段数 <= max(1, total/minSeg)。 *)
Lemma planCount_le_maxBySize : forall total conn minSeg,
  1 <= total ->
  planCount total conn minSeg <= Nat.max 1 (total / clampMinSeg minSeg).
Proof.
  intros total conn minSeg Ht. rewrite planCount_eq_min by exact Ht.
  apply Nat.le_min_r.
Qed.

(** 段数 <= total（段数不会超过文件字节数）。 *)
Lemma planCount_le_total : forall total conn minSeg,
  1 <= total ->
  planCount total conn minSeg <= total.
Proof.
  intros total conn minSeg Ht. rewrite planCount_eq_min by exact Ht.
  apply Nat.le_trans with (Nat.max 1 (total / clampMinSeg minSeg)).
  - apply Nat.le_min_r.
  - assert (Hms : 1 <= clampMinSeg minSeg) by apply clampMinSeg_ge1.
    assert (Hdiv : total / clampMinSeg minSeg <= total).
    { apply Nat.Private_NDivProp.div_le_upper_bound; [lia|].
      nia. }
    lia.
Qed.

(** total >= minSeg 时：段数 * minSeg <= total。

    证明思路：count <= maxBy = max(1, total/minSeg)。
      - 若 maxBy = 1，则 count <= 1，又 count >= 1，故 count = 1，
        结论退化为 minSeg <= total（假设）。
      - 若 maxBy >= 2，则 maxBy = total/minSeg，于是
        count * minSeg <= (total/minSeg) * minSeg <= total
        （最后一步用 Nat.Div0.mul_div_le）。 *)
Lemma planCount_mul_minseg_le : forall total conn minSeg,
  1 <= total ->
  clampMinSeg minSeg <= total ->
  planCount total conn minSeg * clampMinSeg minSeg <= total.
Proof.
  intros total conn minSeg Ht Hms.
  rewrite planCount_eq_min by exact Ht.
  set (ms := clampMinSeg minSeg).
  set (maxBy := Nat.max 1 (total / ms)).
  assert (Hms1 : 1 <= ms) by (unfold ms; apply clampMinSeg_ge1).
  assert (Hmax1 : 1 <= maxBy) by (unfold maxBy; apply max1_ge1).
  destruct (Nat.eq_dec maxBy 1) as [Hone|Hgt].
  - assert (Hcnt1 : Nat.min (clampConn conn) maxBy = 1).
    { unfold maxBy in *. rewrite Hone.
      apply Nat.min_r. apply clampConn_ge1. }
    rewrite Hcnt1. lia.
  - assert (Hdiv2 : 1 < total / ms).
    { unfold maxBy in *. destruct (Nat.max_spec 1 (total / ms)) as [H|H]; [lia|].
      destruct (Nat.eq_dec (total / ms) 1); [lia|]. lia. }
    assert (Hmaxby : maxBy = total / ms).
    { unfold maxBy. rewrite max1_eq by lia. reflexivity. }
    assert (Hmul : ms * (total / ms) <= total) by apply Nat.Div0.mul_div_le.
    assert (Hstep : Nat.min (clampConn conn) maxBy * ms <= maxBy * ms) by nia.
    lia.
Qed.

(** base >= 1。 *)
Lemma planBase_ge1 : forall total conn minSeg,
  1 <= total -> 1 <= planBase total conn minSeg.
Proof.
  intros total conn minSeg Ht.
  assert (Hle : planCount total conn minSeg <= total) by (apply planCount_le_total; exact Ht).
  assert (Hcnt1 : 1 <= planCount total conn minSeg) by (apply planCount_pos; exact Ht).
  unfold planBase. destruct (total =? 0) eqn:E.
  - apply Nat.eqb_eq in E. lia.
  - apply Nat.div_le_lower_bound; [lia|].
    rewrite Nat.mul_1_r. exact Hle.
Qed.

(** 段数 * base <= total（分段不超出文件长度）。 *)
Lemma planBase_mul_le : forall total conn minSeg,
  1 <= total ->
  planCount total conn minSeg * planBase total conn minSeg <= total.
Proof.
  intros total conn minSeg Ht.
  unfold planBase. destruct (total =? 0) eqn:E.
  - apply Nat.eqb_eq in E. lia.
  - apply Nat.Div0.mul_div_le.
Qed.

(** total >= minSeg 时 base >= minSeg（每段不短于最小分片）。 *)
Lemma planBase_ge_minseg : forall total conn minSeg,
  1 <= total ->
  clampMinSeg minSeg <= total ->
  clampMinSeg minSeg <= planBase total conn minSeg.
Proof.
  intros total conn minSeg Ht Hms.
  assert (Hmul : planCount total conn minSeg * clampMinSeg minSeg <= total).
  { apply planCount_mul_minseg_le; assumption. }
  assert (Hcnt1 : 1 <= planCount total conn minSeg)
    by (apply planCount_pos; exact Ht).
  assert (Hne : planCount total conn minSeg <> 0) by lia.
  unfold planBase. destruct (total =? 0) eqn:E.
  - apply Nat.eqb_eq in E. lia.
  - apply Nat.div_le_lower_bound; [exact Hne | exact Hmul].
Qed.

(* ------------------------------------------------------------------ *)
(** ** 5. 均匀段序列的铺满性                                            *)
(* ------------------------------------------------------------------ *)

Lemma uniformSegs_length : forall base i n,
  length (uniformSegs base i n) = n.
Proof.
  intros base i n. revert i.
  induction n as [|n IH]; intros i.
  - reflexivity.
  - simpl. rewrite (IH (S i)). reflexivity.
Qed.

(** 均匀段序列从 base*i 铺满到 base*(i+n)。 *)
Lemma uniformSegs_tiles : forall base i n,
  1 <= base ->
  TilesFrom (uniformSegs base i n) (base * i) (base * (i + n)).
Proof.
  intros base i n Hb. revert i.
  induction n as [|n IH]; intros i.
  - simpl. replace (base * (i + 0)) with (base * i) by (rewrite Nat.add_0_r; reflexivity).
    apply tf_nil.
  - simpl.
    replace (base * (i + S n)) with (base * (S i) + base * n) by nia.
    refine (tf_cons (base * i) (base * i + base - 1) (uniformSegs base (S i) n)
                   (base * i) (base * (S i) + base * n) _ _ _).
    + reflexivity.
    + nia.
    + replace (base * i + base - 1 + 1) with (base * (S i)) by nia.
      replace (base * (S i) + base * n) with (base * (S i + n)) by nia.
      apply IH.
Qed.

(** 均匀段序列从 0 铺满到 base*n（起点写成 0 而非 base*0）。 *)
Lemma uniformSegs_tiles0 : forall base n,
  1 <= base ->
  TilesFrom (uniformSegs base 0 n) 0 (base * n).
Proof.
  intros base n Hb.
  pose proof (uniformSegs_tiles base 0 n Hb) as H.
  rewrite Nat.mul_0_r in H.
  replace (base * (0 + n)) with (base * n) in H by ring.
  exact H.
Qed.

(** 两段序列拼接后仍然铺满。 *)
Lemma tf_app : forall L M s m n,
  TilesFrom L s m ->
  TilesFrom M m n ->
  TilesFrom (L ++ M) s n.
Proof.
  intros L M s m n HL HM.
  induction HL as [s|b e rest s m Hb He Hrest IH].
  - simpl. exact HM.
  - simpl. refine (tf_cons b e (rest ++ M) s n _ _ _).
    + exact Hb.
    + exact He.
    + apply IH. exact HM.
Qed.

(** 单段铺满：非空段 [b,e] 铺满 [b, e+1)。 *)
Lemma tiles_single : forall b e n,
  b <= e -> e + 1 = n -> TilesFrom [(b,e)] b n.
Proof.
  intros b e n Hle Hn. subst n. simpl.
  refine (tf_cons b e [] b (e + 1) _ _ _).
  - reflexivity.
  - exact Hle.
  - apply tf_nil.
Qed.

(** 末段单独铺满最后一段字节。 *)
Lemma last_tiles : forall base cnt total,
  1 <= base ->
  base * (cnt - 1) + 1 <= total ->
  TilesFrom [(base * (cnt - 1), total - 1)] (base * (cnt - 1)) total.
Proof.
  intros base cnt total Hb Hle.
  assert (Hp : 0 <= base * (cnt - 1)) by apply prod_nonneg.
  assert (Htot : 1 <= total) by lia.
  assert (Hbeg : base * (cnt - 1) <= total - 1).
  { apply (le_sub_of_succ_le (base * (cnt - 1)) total). lia. }
  apply (tiles_single (base * (cnt - 1)) (total - 1) total).
  - exact Hbeg.
  - apply Nat.sub_add. exact Htot.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 6. 主定理                                                      *)
(* ------------------------------------------------------------------ *)

(** 主性质：分片序列无缝、无重叠地铺满 [0, total)。 *)
Theorem plan_tiles : forall total conn minSeg,
  1 <= total ->
  Tiles (planSegs total conn minSeg) total.
Proof.
  intros total conn minSeg Ht.
  unfold Tiles, planSegs. destruct (total =? 0) eqn:E.
  - apply Nat.eqb_eq in E. lia.
  - set (cnt := planCount total conn minSeg).
    set (base := planBase total conn minSeg).
    assert (Hcnt : 1 <= cnt) by (unfold cnt; apply planCount_pos; exact Ht).
    assert (Hbase : 1 <= base) by (unfold base; apply planBase_ge1; exact Ht).
    assert (Hmul : cnt * base <= total) by (unfold cnt, base; apply planBase_mul_le; exact Ht).
    assert (Hlast : base * (cnt - 1) + 1 <= total).
    { assert (Hsub : base * (cnt - 1) = base * cnt - base) by nia. lia. }
    assert (Hu : TilesFrom (uniformSegs base 0 (cnt - 1)) 0 (base * (cnt - 1))).
    { apply uniformSegs_tiles0. exact Hbase. }
    assert (Hv : TilesFrom [(base * (cnt - 1), total - 1)]
                           (base * (cnt - 1)) total).
    { apply last_tiles; assumption. }
    apply (tf_app (uniformSegs base 0 (cnt - 1))
                  [(base * (cnt - 1), total - 1)]
                  0 (base * (cnt - 1)) total Hu Hv).
Qed.

(** 长度守恒：各段长度之和 = total。 *)
Theorem plan_length : forall total conn minSeg,
  1 <= total ->
  sumLens (planSegs total conn minSeg) = total.
Proof.
  intros total conn minSeg Ht.
  pose proof (plan_tiles total conn minSeg Ht) as H.
  unfold Tiles in H.
  assert (HL := tiles_length _ _ _ H).
  rewrite Nat.sub_0_r in HL. exact HL.
Qed.

(** 覆盖性：每个字节恰属于一段。 *)
Theorem plan_cover : forall total conn minSeg,
  1 <= total ->
  forall x, x < total ->
  exists sg, In sg (planSegs total conn minSeg) /\ segBegin sg <= x /\ x <= segEnd sg.
Proof.
  intros total conn minSeg Ht x Hx.
  pose proof (plan_tiles total conn minSeg Ht) as H.
  unfold Tiles in H.
  assert (Hx' : 0 <= x < total) by lia.
  destruct (tiles_cover _ _ _ H x Hx') as [sg [Hin [H1 H2]]].
  exists sg. auto.
Qed.

(** 不交叠：任意两段要么相同，要么严格分离。 *)
Theorem plan_disjoint : forall total conn minSeg,
  1 <= total ->
  forall sg1 sg2, In sg1 (planSegs total conn minSeg) -> In sg2 (planSegs total conn minSeg) ->
  sg1 <> sg2 ->
  segEnd sg1 < segBegin sg2 \/ segEnd sg2 < segBegin sg1.
Proof.
  intros total conn minSeg Ht sg1 sg2 H1 H2 Hne.
  pose proof (plan_tiles total conn minSeg Ht) as H.
  unfold Tiles in H.
  exact (tiles_disjoint _ _ _ H sg1 sg2 H1 H2 Hne).
Qed.

(** 每段非空且完全落在 [0,total) 内。 *)
Theorem plan_within : forall total conn minSeg,
  1 <= total ->
  forall sg, In sg (planSegs total conn minSeg) ->
  segBegin sg <= segEnd sg /\ segEnd sg < total.
Proof.
  intros total conn minSeg Ht sg Hin.
  pose proof (plan_tiles total conn minSeg Ht) as H.
  unfold Tiles in H.
  split.
  - apply (tiles_nonempty _ _ _ H sg Hin).
  - apply (tiles_end_lt _ _ _ H sg Hin).
Qed.

(** 末段覆盖到 total-1。 *)
Theorem plan_last_segment : forall total conn minSeg,
  1 <= total ->
  exists sg,
    In sg (planSegs total conn minSeg) /\ segEnd sg = total - 1.
Proof.
  intros total conn minSeg Ht.
  unfold planSegs. destruct (total =? 0) eqn:E.
  - apply Nat.eqb_eq in E. lia.
  - exists (planBase total conn minSeg * (planCount total conn minSeg - 1), total - 1).
    split.
    + apply in_or_app. right. simpl. left. reflexivity.
    + reflexivity.
Qed.

(** total = 0 时不产生任何分片。 *)
Theorem plan_none : forall conn minSeg,
  planSegs 0 conn minSeg = [].
Proof.
  intros. unfold planSegs. rewrite Nat.eqb_refl. reflexivity.
Qed.
