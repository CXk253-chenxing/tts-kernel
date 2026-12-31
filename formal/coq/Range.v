(* =====================================================================
   Range.v — tts-kernel 区间校验判定逻辑的形式化证明

   对应源码：internal/engine/segment.go
     func ValidateRange(reqStart, reqEnd, gotStart, gotEnd, gotTotal, wantTotal int64) error

   建模边界（明确说明）：
     - 本文只证 ValidateRange 的判定逻辑与关键安全性质（区间上界不可越界），
       在 nat 域上建模三条拒绝条件；
     - ParseContentRange 的字符串解析（TrimSpace / SplitN / strconv.ParseInt）
       以及 int64 负数、溢出语义由 Z3 脚本 formal/tools/range_diff.smt2
       与 Go 差分测试 formal/harness/range 覆盖。
     - 拒绝条件 1：gotStart <> reqStart
       拒绝条件 2：gotEnd > reqEnd
       拒绝条件 3：wantTotal > 0 且 gotTotal > 0 且 gotTotal <> wantTotal

   本文证明的性质（定理名即结论）：
     validate_rejects_overshoot  服务端谎报越界区间 => 必定报错
     validate_accept_iff         通过 <=> 三条拒绝条件都不成立
     validate_start_eq           通过 => gotStart = reqStart
     validate_end_le             通过 => gotEnd <= reqEnd
     validate_total_ok           通过 => 不是「远端大小变化」情形
     validate_interval_within    通过 => 服务端声明的区间落在请求区间内
   ===================================================================== *)

From Coq Require Import Arith.Arith Arith.PeanoNat Lia Bool.Bool.

(* ------------------------------------------------------------------ *)
(** ** 1. ValidateRange 的判定模型                                     *)
(* ------------------------------------------------------------------ *)

(** 三条拒绝条件（按 Go 的判定顺序）。 *)
Definition reject1 (reqStart gotStart : nat) : bool := negb (gotStart =? reqStart).
Definition reject2 (reqEnd gotEnd : nat) : bool := Nat.ltb reqEnd gotEnd.
Definition reject3 (wantTotal gotTotal : nat) : bool :=
  match wantTotal with
  | 0 => false
  | w => match gotTotal with
         | 0 => false
         | g => negb (g =? w)
         end
  end.

(** ValidateRange 是否通过：三条拒绝条件全不成立时为 true。 *)
Definition validateOK
           (reqStart reqEnd gotStart gotEnd gotTotal wantTotal : nat) : bool :=
  negb (reject1 reqStart gotStart)
  && negb (reject2 reqEnd gotEnd)
  && negb (reject3 wantTotal gotTotal).

(* ------------------------------------------------------------------ *)
(** ** 2. 安全性质与等价性                                             *)
(* ------------------------------------------------------------------ *)

(** 安全性质：服务端谎报越界区间必定报错。 *)
Theorem validate_rejects_overshoot :
  forall reqStart reqEnd gotStart gotEnd gotTotal wantTotal,
    reqEnd < gotEnd ->
    validateOK reqStart reqEnd gotStart gotEnd gotTotal wantTotal = false.
Proof.
  intros reqStart reqEnd gotStart gotEnd gotTotal wantTotal H.
  unfold validateOK, reject1, reject2, reject3.
  destruct (Nat.ltb reqEnd gotEnd) eqn:E2.
  - destruct (negb (negb (gotStart =? reqStart))); reflexivity.
  - apply Nat.ltb_ge in E2. lia.
Qed.

(** 拒绝条件 1 的刻画。 *)
Lemma reject1_true : forall a b, reject1 a b = true <-> b <> a.
Proof. intros a b. unfold reject1. rewrite negb_true_iff, Nat.eqb_neq. reflexivity. Qed.

Lemma reject1_false : forall a b, reject1 a b = false -> b = a.
Proof.
  intros a b H. unfold reject1 in H.
  apply negb_false_iff in H. apply Nat.eqb_eq in H. exact H.
Qed.

(** 拒绝条件 2 的刻画。 *)
Lemma reject2_true : forall a b, reject2 a b = true <-> a < b.
Proof. intros a b. unfold reject2. apply Nat.ltb_lt. Qed.

Lemma reject2_false : forall a b, reject2 a b = false -> b <= a.
Proof.
  intros a b H. unfold reject2 in H. apply Nat.ltb_ge in H. exact H.
Qed.

(** 拒绝条件 3 的刻画。 *)
Lemma reject3_true : forall w g,
  reject3 w g = true <-> w <> 0 /\ g <> 0 /\ g <> w.
Proof.
  intros [|w] [|g]; unfold reject3; simpl.
  - split; [discriminate|intros [H _]; contradiction].
  - split; [discriminate|intros [H _]; contradiction].
  - split; [discriminate|intros [_ [H _]]; contradiction].
  - rewrite negb_true_iff, Nat.eqb_neq. split; [intros H; repeat split; lia|intros [_ [_ H]]; lia].
Qed.

Lemma reject3_false : forall w g,
  reject3 w g = false -> w = 0 \/ g = 0 \/ g = w.
Proof.
  intros [|w] [|g].
  - intros H. left. reflexivity.
  - intros H. left. reflexivity.
  - intros H. right. left. reflexivity.
  - intros H. unfold reject3 in H. simpl in H.
    destruct (g =? w) eqn:E.
    + apply Nat.eqb_eq in E. right; right. lia.
    + discriminate H.
Qed.

(** 通过 <=> 三条拒绝条件都不成立。 *)
Theorem validate_accept_iff :
  forall reqStart reqEnd gotStart gotEnd gotTotal wantTotal,
    validateOK reqStart reqEnd gotStart gotEnd gotTotal wantTotal = true <->
    gotStart = reqStart /\ gotEnd <= reqEnd /\
    (wantTotal = 0 \/ gotTotal = 0 \/ gotTotal = wantTotal).
Proof.
  intros reqStart reqEnd gotStart gotEnd gotTotal wantTotal. split.
  - intro H. unfold validateOK in H.
    destruct (reject1 reqStart gotStart) eqn:R1;
      destruct (reject2 reqEnd gotEnd) eqn:R2;
      destruct (reject3 wantTotal gotTotal) eqn:R3;
      simpl in H; try discriminate H.
    pose proof (reject1_false reqStart gotStart R1) as Hs.
    pose proof (reject2_false reqEnd gotEnd R2) as He.
    pose proof (reject3_false wantTotal gotTotal R3) as Ht.
    repeat split; assumption.
  - intros [Hs [He Ht]]. unfold validateOK.
    assert (R1 : reject1 reqStart gotStart = false).
    { unfold reject1. rewrite <- Hs, Nat.eqb_refl. reflexivity. }
    assert (R2 : reject2 reqEnd gotEnd = false).
    { unfold reject2. apply Nat.ltb_ge. exact He. }
    assert (R3 : reject3 wantTotal gotTotal = false).
    { destruct Ht as [Hw | [Hg | Heq]].
      - subst wantTotal. unfold reject3. reflexivity.
      - subst gotTotal. unfold reject3. destruct wantTotal; reflexivity.
      - subst gotTotal. unfold reject3. rewrite Nat.eqb_refl.
        destruct wantTotal; reflexivity. }
    rewrite R1, R2, R3. reflexivity.
Qed.

(** 通过 => gotStart = reqStart（服务端不能改起点）。 *)
Theorem validate_start_eq :
  forall reqStart reqEnd gotStart gotEnd gotTotal wantTotal,
    validateOK reqStart reqEnd gotStart gotEnd gotTotal wantTotal = true ->
    gotStart = reqStart.
Proof.
  intros. apply (proj1 (validate_accept_iff _ _ _ _ _ _)) in H.
  destruct H as [H1 [H2 H3]]. exact H1.
Qed.

(** 通过 => gotEnd <= reqEnd（服务端不能把区间报得比请求更长）。 *)
Theorem validate_end_le :
  forall reqStart reqEnd gotStart gotEnd gotTotal wantTotal,
    validateOK reqStart reqEnd gotStart gotEnd gotTotal wantTotal = true ->
    gotEnd <= reqEnd.
Proof.
  intros. apply (proj1 (validate_accept_iff _ _ _ _ _ _)) in H.
  destruct H as [H1 [H2 H3]]. exact H2.
Qed.

(** 通过 => 不处于「远端大小变化」情形。 *)
Theorem validate_total_ok :
  forall reqStart reqEnd gotStart gotEnd gotTotal wantTotal,
    validateOK reqStart reqEnd gotStart gotEnd gotTotal wantTotal = true ->
    wantTotal = 0 \/ gotTotal = 0 \/ gotTotal = wantTotal.
Proof.
  intros. apply (proj1 (validate_accept_iff _ _ _ _ _ _)) in H.
  destruct H as [H1 [H2 H3]]. exact H3.
Qed.

(** 区间包含：通过校验时，服务端声明的区间落在请求区间内。 *)
Theorem validate_interval_within :
  forall reqStart reqEnd gotStart gotEnd gotTotal wantTotal b,
    validateOK reqStart reqEnd gotStart gotEnd gotTotal wantTotal = true ->
    gotStart <= b -> b <= gotEnd -> reqStart <= b /\ b <= reqEnd.
Proof.
  intros reqStart reqEnd gotStart gotEnd gotTotal wantTotal b H Hb1 Hb2.
  assert (Hs : gotStart = reqStart) by
    (apply (validate_start_eq reqStart reqEnd gotStart gotEnd gotTotal wantTotal); exact H).
  assert (He : gotEnd <= reqEnd) by
    (apply (validate_end_le reqStart reqEnd gotStart gotEnd gotTotal wantTotal); exact H).
  split; [rewrite <- Hs; exact Hb1 | lia].
Qed.

(* ------------------------------------------------------------------ *)
(** ** 3. 打印公理依赖（应全部为 Closed under the global context）      *)
(* ------------------------------------------------------------------ *)

Print Assumptions validate_rejects_overshoot.
Print Assumptions validate_accept_iff.
Print Assumptions validate_start_eq.
Print Assumptions validate_end_le.
Print Assumptions validate_total_ok.
Print Assumptions validate_interval_within.
