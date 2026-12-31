(* =====================================================================
   PathSafety.v — tts-kernel 路径安全的形式化证明

   对应源码：
     internal/engine/paths.go  SafeSubDir / safeRelJoin /
                              checkNoSymlinkChain / RealPath /
                              PathWithinRoot / CheckAllowedDir
     internal/engine/http.go   sanitizeName / capFileName

   建模取舍（各节内另有局部说明）：
     1. 路径 = 分量序列（pth = list comp），分量 comp = 字节串（list nat）。
        Go 侧按 rune 迭代、按 UTF-8 字节计长；本模型统一按字节建模。
     2. 字符串级操作（Base / TrimSpace / TrimRight）按字节语义重建，
        统一为「前导删除 / 尾随删除」两个通用算子，便于逐条证明不变量。
     3. 文件系统抽象为 fs : pth -> fsinfo（种类 + 符号链接目标）；
        符号链接以「路径分量上的标记」（fsKind = KSymlink）建模。
     4. RealPath 抽象为「把路径中的符号链接分量替换成其目标」的解析
        函数；符号链接环的检测被抽象掉（只解析一层）。
     5. 字符集合简化为 ASCII：控制字符 = 小于 0x20 或 0x7f。

   本文证明的性质（定理名即结论）：

     清洗（sanitizeName，http.go:700）
       sanitize_name_no_sep        清洗结果不含路径分隔符
       sanitize_name_no_ctrl       清洗结果不含控制字符
       sanitize_name_no_bad        清洗结果不含 Windows 非法字符
       sanitize_name_not_special   清洗结果为空，或既非 "." 也非 ".."
       sanitize_name_len           清洗结果不超过 256 字节

     safeRelJoin（paths.go:60）
       safereljoin_ok_shape        成功时结果 = dir ++ 清洗后的分量表
       safereljoin_ok_safe         成功时新增分量均经清洗且非 "."/".."
       safereljoin_fail_iff        失败 <=> 盘符 / ".." 段 / 非法分量

     SafeSubDir（paths.go:13）
       safesubdir_within_base      成功时结果在 baseDir 之内（分量前缀）
       safesubdir_ok_no_dotdot     成功时新增分量不以 ".." 开头
       safesubdir_no_escape        成功时结果不含逃逸分量
       safesubdir_reject_escape    含逃逸分量的相对目录必被拒绝

     相对路径与 within（PathWithinRoot 的核心）
       within_rel_iff_prefix       相对分量不以 ".." 开头 <=> 分量前缀关系

     checkNoSymlinkChain（paths.go:95）
       symlink_chain_reject_link   含符号链接目录的路径必被拒绝
       symlink_chain_reject_escape 目标不在 root 之内必被拒绝
       symlink_chain_accept_plain  普通目录链被接受
       symlink_chain_rejects_unsafe 逃逸或含符号链接的路径绝不通过检查

     RealPath / PathWithinRoot / CheckAllowedDir
       realPath_no_escape          真实路径解析不引入逃逸分量
       path_within_root_iff_prefix PathWithinRoot 正确性（真实路径）
       allowed_dir_no_roots_ok     allow-dir 为空 -> 不限制
       allowed_dir_accept_inside   落在某个 root 之内 -> 接受
       allowed_dir_reject_outside  不在任何 root 之内 -> 报错
   ===================================================================== *)

From Coq Require Import Arith.Arith Arith.PeanoNat Lists.List Lia Bool.Bool.
Import ListNotations.

(* ------------------------------------------------------------------ *)
(** ** 0. 基础类型与字符谓词                                          *)
(* ------------------------------------------------------------------ *)

(** 路径分量：按字节建模的字符串（对应 Go 的 string）。 *)
Definition comp := list nat.

(** 路径：分量序列。 *)
Definition pth := list comp.

Definition bDot   : nat := 46.   (* .  *)
Definition bSlash : nat := 47.   (* /  *)
Definition bBack  : nat := 92.   (* 反斜杠 *)
Definition bSpace : nat := 32.   (* 空格 *)
Definition bUnder : nat := 95.   (* _  *)
Definition bColon : nat := 58.   (* :  *)
Definition bDEL   : nat := 127.  (* 0x7f *)
Definition bLow   : nat := 32.   (* 控制字符上界（小于 0x20） *)

(** 路径分隔符：斜杠与反斜杠都算（Go 侧先把反斜杠统一成斜杠）。 *)
Definition isSepByte (b : nat) : bool := (b =? bSlash) || (b =? bBack).

(** ASCII 空白：空格、制表、换行、垂直制表、换页、回车。 *)
Definition isWsByte (b : nat) : bool :=
  (b =? bSpace) || (b =? 9) || (b =? 10) || (b =? 11) || (b =? 12) || (b =? 13).

(** Go 的 TrimRight(s, ". ") 所针对的两类尾随字符。 *)
Definition isDotOrSpace (b : nat) : bool := (b =? bDot) || (b =? bSpace).

(** Go 的非法字符集合：小于 0x20 的控制字符、0x7f，以及尖括号、冒号、
    双引号、竖线、问号、星号。 *)
Definition isBadByte (b : nat) : bool :=
  (b <? bLow) || (b =? bDEL)
  || (b =? 60) || (b =? 62) || (b =? bColon) || (b =? 34)
  || (b =? 124) || (b =? 63) || (b =? 42).

(** 常见分量字面量。 *)
Definition dotComp    : comp := [bDot].
Definition dotdotComp : comp := [bDot; bDot].
Definition slashComp  : comp := [bSlash].

(** 分量级安全性质。 *)
Definition NoSep  (s : comp) : Prop := Forall (fun b => isSepByte b = false) s.
Definition NoCtrl (s : comp) : Prop := Forall (fun b => ((b <? bLow) || (b =? bDEL)) = false) s.
Definition NoBad  (s : comp) : Prop := Forall (fun b => isBadByte b = false) s.

(** 末字节（空串记为 0）。 *)
Fixpoint lastByte (s : comp) : nat :=
  match s with
  | [] => 0
  | [c] => c
  | c :: r => lastByte r
  end.

(** 首字节（空串记为 0）。 *)
Definition headByte (s : comp) : nat :=
  match s with
  | [] => 0
  | c :: _ => c
  end.

(** 分量相等。 *)
Definition compEq (a b : comp) : bool :=
  if list_eq_dec Nat.eq_dec a b then true else false.

Lemma compEq_true : forall a b, compEq a b = true -> a = b.
Proof.
  intros a b H. unfold compEq in H.
  destruct (list_eq_dec Nat.eq_dec a b) as [Heq|Hne]; [exact Heq|discriminate].
Qed.

Lemma compEq_false : forall a b, compEq a b = false -> a <> b.
Proof.
  intros a b H. unfold compEq in H.
  destruct (list_eq_dec Nat.eq_dec a b) as [Heq|Hne]; [discriminate|exact Hne].
Qed.

Lemma compEq_refl : forall a, compEq a a = true.
Proof.
  intros a. unfold compEq.
  destruct (list_eq_dec Nat.eq_dec a a) as [Heq|Hne]; [reflexivity|contradiction].
Qed.

Lemma compEq_neq : forall a b, compEq a b = false <-> a <> b.
Proof.
  intros a b. split.
  - intros H. apply compEq_false. exact H.
  - intros Hne. unfold compEq.
    destruct (list_eq_dec Nat.eq_dec a b) as [Heq|Hne2]; [contradiction|reflexivity].
Qed.

(** 空串 / 单点 / 双点。 *)
Definition compIsSpecial (c : comp) : bool :=
  compEq c [] || compEq c dotComp || compEq c dotdotComp.

(** 分量是否以两个点开头（Go 侧 HasPrefix(p, "..") 的分量级刻画）。 *)
Definition startsWithTwoDots (c : comp) : bool :=
  match c with
  | 46 :: 46 :: _ => true
  | _ => false
  end.

(** 分量不是双点串。 *)
Lemma startsWithTwoDots_false_not_dotdot : forall c,
  startsWithTwoDots c = false -> c <> dotdotComp.
Proof.
  intros c H Hc. subst c. simpl in H. discriminate.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 0.1 通用列表性质                                              *)
(* ------------------------------------------------------------------ *)

(** 布尔「或」为假 => 两侧都为假。 *)
Lemma orb_false : forall b1 b2 : bool, b1 || b2 = false -> b1 = false /\ b2 = false.
Proof.
  intros b1 b2 H. destruct b1; [discriminate|].
  destruct b2; [discriminate|split; reflexivity].
Qed.

Lemma NoSep_app : forall a b, NoSep a -> NoSep b -> NoSep (a ++ b).
Proof. intros a b Ha Hb. unfold NoSep in *. apply Forall_app. split; assumption. Qed.

Lemma NoCtrl_app : forall a b, NoCtrl a -> NoCtrl b -> NoCtrl (a ++ b).
Proof. intros a b Ha Hb. unfold NoCtrl in *. apply Forall_app. split; assumption. Qed.

Lemma NoBad_app : forall a b, NoBad a -> NoBad b -> NoBad (a ++ b).
Proof. intros a b Ha Hb. unfold NoBad in *. apply Forall_app. split; assumption. Qed.

Lemma NoSep_app_l : forall a b, NoSep (a ++ b) -> NoSep a.
Proof. intros a b H. unfold NoSep in *. apply Forall_app in H. destruct H as [H1 H2]. exact H1. Qed.

Lemma NoCtrl_app_l : forall a b, NoCtrl (a ++ b) -> NoCtrl a.
Proof. intros a b H. unfold NoCtrl in *. apply Forall_app in H. destruct H as [H1 H2]. exact H1. Qed.

Lemma NoBad_app_l : forall a b, NoBad (a ++ b) -> NoBad a.
Proof. intros a b H. unfold NoBad in *. apply Forall_app in H. destruct H as [H1 H2]. exact H1. Qed.

Lemma NoSep_app_r : forall a b, NoSep (a ++ b) -> NoSep b.
Proof. intros a b H. unfold NoSep in *. apply Forall_app in H. destruct H as [H1 H2]. exact H2. Qed.

Lemma NoCtrl_app_r : forall a b, NoCtrl (a ++ b) -> NoCtrl b.
Proof. intros a b H. unfold NoCtrl in *. apply Forall_app in H. destruct H as [H1 H2]. exact H2. Qed.

Lemma NoBad_app_r : forall a b, NoBad (a ++ b) -> NoBad b.
Proof. intros a b H. unfold NoBad in *. apply Forall_app in H. destruct H as [H1 H2]. exact H2. Qed.

(** 反转不改变「是否含分隔符」。 *)
Lemma NoSep_rev : forall s, NoSep s -> NoSep (rev s).
Proof.
  induction s as [|c s IH]; intro H.
  - cbn [rev]. apply Forall_nil.
  - cbn [rev]. apply Forall_app. split.
    + apply IH. exact (Forall_inv_tail H).
    + apply Forall_cons. exact (Forall_inv H). apply Forall_nil.
Qed.

(** existsb 为假 iff 每个元素都满足谓词为假。 *)
Lemma existsb_false_forall : forall (A : Type) (f : A -> bool) l,
  existsb f l = false -> Forall (fun x => f x = false) l.
Proof.
  intros A f l. induction l as [|a l IH]; intro H.
  - cbn [existsb]. apply Forall_nil.
  - cbn [existsb] in H. destruct (f a) eqn:E; [discriminate|].
    constructor; [exact E|]. apply IH. exact H.
Qed.

Lemma existsb_false_in : forall (A : Type) (f : A -> bool) l x,
  existsb f l = false -> In x l -> f x = false.
Proof.
  intros A f l x H Hin.
  pose proof (existsb_false_forall A f l H) as Hf.
  rewrite Forall_forall in Hf. apply Hf. exact Hin.
Qed.

(** Forall 全体为假 => existsb 为假。 *)
Lemma existsb_false_of_forall : forall (A : Type) (f : A -> bool) l,
  Forall (fun x => f x = false) l -> existsb f l = false.
Proof.
  intros A f l H. induction H as [|x l Hx Hl IH].
  - cbn [existsb]. reflexivity.
  - cbn [existsb]. rewrite Hx. exact IH.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 1. 字节串工具（对应 Go 的 Base / TrimSpace / TrimRight 等）        *)
(* ------------------------------------------------------------------ *)

(** 通用「前导删除」：从左往右丢掉满足 P 的前缀字节。 *)
Fixpoint dropLeadingIf (P : nat -> bool) (s : comp) : comp :=
  match s with
  | [] => []
  | c :: r => if P c then dropLeadingIf P r else s
  end.

(** 通用「尾随删除」：从右往左丢掉满足 P 的后缀字节。 *)
Fixpoint dropTrailingIf (P : nat -> bool) (s : comp) : comp :=
  match s with
  | [] => []
  | c :: r =>
    match dropTrailingIf P r with
    | [] => if P c then [] else [c]
    | d => c :: d
    end
  end.

(** Go: strings.TrimSpace。 *)
Definition trimSpace (s : comp) : comp := dropTrailingIf isWsByte (dropLeadingIf isWsByte s).

(** Go: strings.TrimRight(s, ". ")。 *)
Definition dropTrailingDotSpace (s : comp) : comp := dropTrailingIf isDotOrSpace s.

(** Go: 去掉尾部的路径分隔符。 *)
Definition dropTrailingSeps (s : comp) : comp := dropTrailingIf isSepByte s.

(** Go: strings.ReplaceAll(name, 反斜杠, 斜杠)。 *)
Definition normSlashes (s : comp) : comp :=
  map (fun b => if (b =? bBack) then bSlash else b) s.

(** 从右往左扫描，遇到分隔符即停（累积最后一个分隔符之后的段，逆序）。 *)
Fixpoint lastSegRev (s : comp) : comp :=
  match s with
  | [] => []
  | c :: r => if isSepByte c then [] else c :: lastSegRev r
  end.

(** 最后一个路径段。 *)
Definition lastSeg (s : comp) : comp := rev (lastSegRev (rev s)).

(** Go: filepath.Base（盘符前缀抽象掉）。 *)
Definition baseName (s : comp) : comp :=
  match s with
  | [] => dotComp
  | _ =>
    match dropTrailingSeps s with
    | [] => slashComp
    | t => lastSeg t
    end
  end.

(* ------------------------------------------------------------------ *)
(** ** 1.1 字节串工具的性质                                            *)
(* ------------------------------------------------------------------ *)

(** 前导删除的结果非空时，其首字节不满足 P。 *)
Lemma dropLeadingIf_head : forall P s,
  dropLeadingIf P s <> [] -> P (headByte (dropLeadingIf P s)) = false.
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - cbn [dropLeadingIf] in H. contradiction.
  - cbn [dropLeadingIf] in H. cbn [dropLeadingIf].
    destruct (P c) eqn:E.
    + cbn [dropLeadingIf] in H. apply IH. exact H.
    + cbn [headByte]. exact E.
Qed.

(** 尾随删除的结果非空时，其末字节不满足 P。 *)
Lemma dropTrailingIf_tail : forall P s,
  dropTrailingIf P s <> [] -> P (lastByte (dropTrailingIf P s)) = false.
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - cbn [dropTrailingIf] in H. contradiction.
  - cbn [dropTrailingIf] in H. cbn [dropTrailingIf].
    destruct (dropTrailingIf P s) as [|d r] eqn:E.
    + destruct (P c) eqn:Ew.
      * exfalso. cbn [dropTrailingIf] in H. apply H. reflexivity.
      * cbn [lastByte]. exact Ew.
    + assert (Hne2 : d :: r <> []) by discriminate.
      assert (Hlt := IH Hne2).
      cbn [lastByte]. exact Hlt.
Qed.

(** 尾随删除在末字节不满足 P 时保持原串。 *)
Lemma dropTrailingIf_id : forall P s,
  s = [] \/ P (lastByte s) = false -> dropTrailingIf P s = s.
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - reflexivity.
  - destruct s as [|b s'].
    + destruct H as [H|H]; [discriminate|].
      cbn [lastByte] in H. cbn [dropTrailingIf]. rewrite H. reflexivity.
    + destruct H as [H|H]; [discriminate|].
      cbn [lastByte] in H.
      assert (Hs : dropTrailingIf P (b :: s') = b :: s')
        by (apply IH; right; exact H).
      change (match dropTrailingIf P (b :: s') with
              | [] => if P c then [] else [c]
              | d => c :: d end = c :: b :: s').
      rewrite Hs. reflexivity.
Qed.

(** 尾随删除保持首字节不变（当首字节不满足 P 时）。 *)
Lemma dropTrailingIf_head : forall P s,
  s <> [] -> P (headByte s) = false ->
  exists r, dropTrailingIf P s = headByte s :: r.
Proof.
  intros P s. destruct s as [|c s]; [contradiction|].
  intros Hne Hc. cbn [headByte] in Hc. simpl dropTrailingIf.
  destruct (dropTrailingIf P s) as [|d r] eqn:E.
  - destruct (P c) eqn:Ew.
    + discriminate.
    + exists []. reflexivity.
  - exists (d :: r). reflexivity.
Qed.

(** 前导删除在首字节不满足 P 时保持原串。 *)
Lemma dropLeadingIf_id : forall P s,
  s = [] \/ P (headByte s) = false -> dropLeadingIf P s = s.
Proof.
  intros P s. destruct s as [|c s].
  - intro H. destruct H as [H|H]; [exact H|reflexivity].
  - intro H. destruct H as [H|H]; [discriminate|].
    cbn [headByte] in H. simpl dropLeadingIf. rewrite H. reflexivity.
Qed.

(** 前导/尾随删除都不增长长度。 *)
Lemma length_dropLeadingIf_le : forall P s, length (dropLeadingIf P s) <= length s.
Proof.
  intros P s. induction s as [|c s IH]; simpl.
  - lia.
  - destruct (P c); simpl; lia.
Qed.

Lemma length_dropTrailingIf_le : forall P s, length (dropTrailingIf P s) <= length s.
Proof.
  intros P s. induction s as [|c s IH]; simpl.
  - lia.
  - destruct (dropTrailingIf P s) as [|d r] eqn:E.
    + destruct (P c); simpl; lia.
    + simpl in IH. simpl. lia.
Qed.

(** 三类字节性质在前导/尾随删除下保持。 *)
Lemma NoSep_dropLeadingIf : forall P s, NoSep s -> NoSep (dropLeadingIf P s).
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - cbn [dropLeadingIf]. apply Forall_nil.
  - cbn [dropLeadingIf]. destruct (P c) eqn:E.
    + apply IH. exact (Forall_inv_tail H).
    + exact H.
Qed.

Lemma NoSep_dropTrailingIf : forall P s, NoSep s -> NoSep (dropTrailingIf P s).
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - cbn [dropTrailingIf]. apply Forall_nil.
  - cbn [dropTrailingIf]. destruct (dropTrailingIf P s) as [|d r] eqn:E.
    + destruct (P c) eqn:Ew.
      * apply Forall_nil.
      * apply Forall_cons. exact (Forall_inv H). apply Forall_nil.
    + apply Forall_cons. exact (Forall_inv H). apply IH. exact (Forall_inv_tail H).
Qed.

Lemma NoCtrl_dropLeadingIf : forall P s, NoCtrl s -> NoCtrl (dropLeadingIf P s).
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - cbn [dropLeadingIf]. apply Forall_nil.
  - cbn [dropLeadingIf]. destruct (P c) eqn:E.
    + apply IH. exact (Forall_inv_tail H).
    + exact H.
Qed.

Lemma NoCtrl_dropTrailingIf : forall P s, NoCtrl s -> NoCtrl (dropTrailingIf P s).
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - cbn [dropTrailingIf]. apply Forall_nil.
  - cbn [dropTrailingIf]. destruct (dropTrailingIf P s) as [|d r] eqn:E.
    + destruct (P c) eqn:Ew.
      * apply Forall_nil.
      * apply Forall_cons. exact (Forall_inv H). apply Forall_nil.
    + apply Forall_cons. exact (Forall_inv H). apply IH. exact (Forall_inv_tail H).
Qed.

Lemma NoBad_dropLeadingIf : forall P s, NoBad s -> NoBad (dropLeadingIf P s).
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - cbn [dropLeadingIf]. apply Forall_nil.
  - cbn [dropLeadingIf]. destruct (P c) eqn:E.
    + apply IH. exact (Forall_inv_tail H).
    + exact H.
Qed.

Lemma NoBad_dropTrailingIf : forall P s, NoBad s -> NoBad (dropTrailingIf P s).
Proof.
  intros P s. induction s as [|c s IH]; intro H.
  - cbn [dropTrailingIf]. apply Forall_nil.
  - cbn [dropTrailingIf]. destruct (dropTrailingIf P s) as [|d r] eqn:E.
    + destruct (P c) eqn:Ew.
      * apply Forall_nil.
      * apply Forall_cons. exact (Forall_inv H). apply Forall_nil.
    + apply Forall_cons. exact (Forall_inv H). apply IH. exact (Forall_inv_tail H).
Qed.

(** 尾随删除（点/空格）保持三类安全性质。 *)
Lemma NoSep_dropTrailingIf_DS : forall s, NoSep s -> NoSep (dropTrailingIf isDotOrSpace s).
Proof.
  induction s as [|c s IH]; intro H.
  - cbn [dropTrailingIf]. apply Forall_nil.
  - cbn [dropTrailingIf]. destruct (dropTrailingIf isDotOrSpace s) as [|d r] eqn:E.
    + destruct (isDotOrSpace c) eqn:Ew.
      * apply Forall_nil.
      * apply Forall_cons. exact (Forall_inv H). apply Forall_nil.
    + apply Forall_cons. exact (Forall_inv H). apply IH. exact (Forall_inv_tail H).
Qed.

Lemma NoCtrl_dropTrailingIf_DS : forall s, NoCtrl s -> NoCtrl (dropTrailingIf isDotOrSpace s).
Proof.
  induction s as [|c s IH]; intro H.
  - cbn [dropTrailingIf]. apply Forall_nil.
  - cbn [dropTrailingIf]. destruct (dropTrailingIf isDotOrSpace s) as [|d r] eqn:E.
    + destruct (isDotOrSpace c) eqn:Ew.
      * apply Forall_nil.
      * apply Forall_cons. exact (Forall_inv H). apply Forall_nil.
    + apply Forall_cons. exact (Forall_inv H). apply IH. exact (Forall_inv_tail H).
Qed.

Lemma NoBad_dropTrailingIf_DS : forall s, NoBad s -> NoBad (dropTrailingIf isDotOrSpace s).
Proof.
  induction s as [|c s IH]; intro H.
  - cbn [dropTrailingIf]. apply Forall_nil.
  - cbn [dropTrailingIf]. destruct (dropTrailingIf isDotOrSpace s) as [|d r] eqn:E.
    + destruct (isDotOrSpace c) eqn:Ew.
      * apply Forall_nil.
      * apply Forall_cons. exact (Forall_inv H). apply Forall_nil.
    + apply Forall_cons. exact (Forall_inv H). apply IH. exact (Forall_inv_tail H).
Qed.

(** firstn 保持三类安全性质。 *)
Lemma NoSep_firstn : forall n s, NoSep s -> NoSep (firstn n s).
Proof.
  induction n as [|n IH]; intros s H.
  - cbn [firstn]. apply Forall_nil.
  - destruct s as [|c s].
    + cbn [firstn]. apply Forall_nil.
    + cbn [firstn]. apply Forall_cons.
      * exact (Forall_inv H).
      * apply IH. exact (Forall_inv_tail H).
Qed.

Lemma NoCtrl_firstn : forall n s, NoCtrl s -> NoCtrl (firstn n s).
Proof.
  induction n as [|n IH]; intros s H.
  - cbn [firstn]. apply Forall_nil.
  - destruct s as [|c s].
    + cbn [firstn]. apply Forall_nil.
    + cbn [firstn]. apply Forall_cons.
      * exact (Forall_inv H).
      * apply IH. exact (Forall_inv_tail H).
Qed.

Lemma NoBad_firstn : forall n s, NoBad s -> NoBad (firstn n s).
Proof.
  induction n as [|n IH]; intros s H.
  - cbn [firstn]. apply Forall_nil.
  - destruct s as [|c s].
    + cbn [firstn]. apply Forall_nil.
    + cbn [firstn]. apply Forall_cons.
      * exact (Forall_inv H).
      * apply IH. exact (Forall_inv_tail H).
Qed.

(** trimSpace 保持三类安全性质。 *)
Lemma NoSep_trimSpace : forall s, NoSep s -> NoSep (trimSpace s).
Proof.
  intros s H. unfold trimSpace.
  apply NoSep_dropTrailingIf. apply NoSep_dropLeadingIf. exact H.
Qed.

Lemma NoCtrl_trimSpace : forall s, NoCtrl s -> NoCtrl (trimSpace s).
Proof.
  intros s H. unfold trimSpace.
  apply NoCtrl_dropTrailingIf. apply NoCtrl_dropLeadingIf. exact H.
Qed.

Lemma NoBad_trimSpace : forall s, NoBad s -> NoBad (trimSpace s).
Proof.
  intros s H. unfold trimSpace.
  apply NoBad_dropTrailingIf. apply NoBad_dropLeadingIf. exact H.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 2. sanitizeName（对应 http.go:700）                              *)
(* ------------------------------------------------------------------ *)

(** Go: 单字节替换（控制字符 / 0x7f / Windows 非法字符 -> 下划线）。 *)
Definition sanitizeByte (b : nat) : nat := if isBadByte b then bUnder else b.

Definition sanitizeBytes (s : comp) : comp := map sanitizeByte s.

(** Go: maxFileNameLen = 255（ext4 / APFS / NTFS 的单文件名上限）。 *)
Definition maxFileNameLen : nat := 255.

(** Go: capFileName（http.go:753）。

    建模取舍：Go 版按 rune 边界截断并保留扩展名；本模型简化为
    「按字节截断到 255 字节，再去掉末尾的点与空格并去空白」。该差异
    只影响超长文件名尾部的字符，不影响本文证明的性质（不含分隔符 /
    控制字符 / Windows 非法字符、长度上界、非 "." / 非 ".."）。 *)
Definition capFileName (name : comp) : comp :=
  if Nat.leb (length name) maxFileNameLen then name
  else trimSpace (dropTrailingIf isDotOrSpace (firstn maxFileNameLen name)).

(** Windows 保留设备名（CON / PRN / AUX / NUL / COM1-9 / LPT1-9）。

    建模取舍：Go 版先大写再去掉扩展名后比对；本模型直接比对整串。 *)
Definition reservedList : list comp :=
  [ [67;79;78]; [80;82;78]; [65;85;88]; [78;85;76];
    [67;79;77;49]; [67;79;77;50]; [67;79;77;51]; [67;79;77;52]; [67;79;77;53];
    [67;79;77;54]; [67;79;77;55]; [67;79;77;56]; [67;79;77;57];
    [76;80;84;49]; [76;80;84;50]; [76;80;84;51]; [76;80;84;52]; [76;80;84;53];
    [76;80;84;54]; [76;80;84;55]; [76;80;84;56]; [76;80;84;57] ].

Definition isReservedName (name : comp) : bool :=
  existsb (fun r => compEq r name) reservedList.

(** 清洗流水线第一段：取最后一个路径分量、去空白、排除空串与特殊名。 *)
Definition stage1 (name : comp) : option comp :=
  let b1 := trimSpace (baseName (normSlashes name)) in
  if compEq b1 [] then None
  else if compEq b1 dotComp then None
  else if compEq b1 slashComp then None
  else if compEq b1 dotdotComp then None
  else Some b1.

(** 清洗流水线第二段：替换非法字符、去掉末尾的点与空格、去空白。 *)
Definition stage2 (b1 : comp) : option comp :=
  let b3 := trimSpace (dropTrailingIf isDotOrSpace (sanitizeBytes b1)) in
  if compEq b3 [] then None
  else if compEq b3 dotComp then None
  else if compEq b3 dotdotComp then None
  else Some b3.

(** 清洗流水线第三段：长度截断。 *)
Definition stage3 (b3 : comp) : option comp :=
  let b4 := capFileName b3 in
  if compEq b4 [] then None
  else if compEq b4 dotComp then None
  else if compEq b4 dotdotComp then None
  else Some b4.

(** Go: sanitizeName（http.go:700）。 *)
Definition sanitizeName (name : comp) : comp :=
  match stage1 name with
  | None => []
  | Some b1 =>
    match stage2 b1 with
    | None => []
    | Some b3 =>
      match stage3 b3 with
      | None => []
      | Some b4 => if isReservedName b4 then bUnder :: b4 else b4
      end
    end
  end.

(* ------------------------------------------------------------------ *)
(** ** 2.1 清洗相关的辅助引理                                          *)
(* ------------------------------------------------------------------ *)

Lemma isBadByte_false_not_ctrl : forall c,
  isBadByte c = false -> (c <? bLow) || (c =? bDEL) = false.
Proof.
  intros c H. unfold isBadByte in H.
  apply orb_false_elim in H; destruct H as [H _].
  apply orb_false_elim in H; destruct H as [H _].
  apply orb_false_elim in H; destruct H as [H _].
  apply orb_false_elim in H; destruct H as [H _].
  apply orb_false_elim in H; destruct H as [H _].
  apply orb_false_elim in H; destruct H as [H _].
  apply orb_false_elim in H; destruct H as [H _].
  exact H.
Qed.

Lemma sanitizeByte_not_sep : forall c, isSepByte c = false -> isSepByte (sanitizeByte c) = false.
Proof.
  intros c H. unfold sanitizeByte. destruct (isBadByte c) eqn:E.
  - reflexivity.
  - exact H.
Qed.

Lemma sanitizeByte_not_ctrl : forall c,
  (c <? bLow) || (c =? bDEL) = false ->
  ((sanitizeByte c <? bLow) || (sanitizeByte c =? bDEL)) = false.
Proof.
  intros c H. unfold sanitizeByte. destruct (isBadByte c) eqn:E.
  - reflexivity.
  - exact H.
Qed.

Lemma sanitizeByte_not_bad : forall c,
  isBadByte c = false -> isBadByte (sanitizeByte c) = false.
Proof.
  intros c H. unfold sanitizeByte. destruct (isBadByte c) eqn:E.
  - unfold isBadByte. reflexivity.
  - exact E.
Qed.

(** 替换非法字符后不含控制字符（无条件成立）。 *)
Lemma NoCtrl_sanitizeBytes : forall s, NoCtrl (sanitizeBytes s).
Proof.
  induction s as [|c s IH].
  - cbn [sanitizeBytes]. apply Forall_nil.
  - cbn [sanitizeBytes]. apply Forall_cons.
    + unfold sanitizeByte. destruct (isBadByte c) eqn:E.
      * cbn. reflexivity.
      * apply isBadByte_false_not_ctrl. exact E.
    + exact IH.
Qed.

(** 替换非法字符后不含 Windows 非法字符（无条件成立）。 *)
Lemma NoBad_sanitizeBytes : forall s, NoBad (sanitizeBytes s).
Proof.
  induction s as [|c s IH].
  - cbn [sanitizeBytes]. apply Forall_nil.
  - cbn [sanitizeBytes]. apply Forall_cons.
    + unfold sanitizeByte. destruct (isBadByte c) eqn:E.
      * cbn. reflexivity.
      * exact E.
    + exact IH.
Qed.

(** 替换非法字符不改变「是否含分隔符」。 *)
Lemma NoSep_sanitizeBytes : forall s, NoSep s -> NoSep (sanitizeBytes s).
Proof.
  induction s as [|c s IH]; intro H.
  - cbn [sanitizeBytes]. apply Forall_nil.
  - cbn [sanitizeBytes]. apply Forall_cons.
    + unfold NoSep in H. inversion H as [|x l Hx Hl]; subst.
      apply sanitizeByte_not_sep. exact Hx.
    + apply IH. unfold NoSep in H. inversion H as [|x l Hx Hl]; subst. exact Hl.
Qed.

(** 不含非法字符时替换是恒等的。 *)
Lemma sanitizeBytes_id : forall s, NoBad s -> sanitizeBytes s = s.
Proof.
  induction s as [|c s IH]; intro H.
  - reflexivity.
  - unfold sanitizeBytes. cbn [map]. unfold sanitizeByte. destruct (isBadByte c) eqn:E.
    + exfalso. unfold NoBad in H. inversion H as [|x l Hx Hl]; subst.
      rewrite E in Hx. discriminate.
    + f_equal. apply IH. unfold NoBad in H. inversion H as [|x l Hx Hl]; subst. exact Hl.
Qed.

(** capFileName 保持「不含分隔符 / 控制字符 / 非法字符」。 *)
Lemma capFileName_no_sep : forall s, NoSep s -> NoSep (capFileName s).
Proof.
  intros s H. unfold capFileName.
  destruct (Nat.leb (length s) maxFileNameLen) eqn:E.
  - exact H.
  - apply NoSep_trimSpace. apply NoSep_dropTrailingIf_DS. apply NoSep_firstn. exact H.
Qed.

Lemma capFileName_no_ctrl : forall s, NoCtrl s -> NoCtrl (capFileName s).
Proof.
  intros s H. unfold capFileName.
  destruct (Nat.leb (length s) maxFileNameLen) eqn:E.
  - exact H.
  - apply NoCtrl_trimSpace. apply NoCtrl_dropTrailingIf_DS. apply NoCtrl_firstn. exact H.
Qed.

Lemma capFileName_no_bad : forall s, NoBad s -> NoBad (capFileName s).
Proof.
  intros s H. unfold capFileName.
  destruct (Nat.leb (length s) maxFileNameLen) eqn:E.
  - exact H.
  - apply NoBad_trimSpace. apply NoBad_dropTrailingIf_DS. apply NoBad_firstn. exact H.
Qed.

(** capFileName 不增长长度。 *)
Lemma capFileName_len : forall s, length (capFileName s) <= maxFileNameLen.
Proof.
  intros s. unfold capFileName.
  destruct (Nat.leb (length s) maxFileNameLen) eqn:E.
  - apply Nat.leb_le in E. exact E.
  - unfold trimSpace.
    pose proof (firstn_length maxFileNameLen s) as H3.
    assert (Hf : length (firstn maxFileNameLen s) <= maxFileNameLen).
    { rewrite H3. apply Nat.le_min_l. }
    pose proof (length_dropTrailingIf_le isDotOrSpace (firstn maxFileNameLen s)) as H1.
    pose proof (length_dropLeadingIf_le isWsByte
                  (dropTrailingIf isDotOrSpace (firstn maxFileNameLen s))) as H2.
    pose proof (length_dropTrailingIf_le isWsByte
                  (dropLeadingIf isWsByte
                    (dropTrailingIf isDotOrSpace (firstn maxFileNameLen s)))) as H4.
    lia.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 2.2 sanitizeName 的主要性质                                      *)
(* ------------------------------------------------------------------ *)

(** lastSegRev 的结果不含分隔符。 *)
Lemma lastSegRev_no_sep : forall s, NoSep (lastSegRev s).
Proof.
  induction s as [|c s IH].
  - cbn [lastSegRev]. apply Forall_nil.
  - cbn [lastSegRev]. destruct (isSepByte c) eqn:E.
    + apply Forall_nil.
    + apply Forall_cons. exact E. exact IH.
Qed.

Lemma lastSegRev_all : forall s, NoSep s -> lastSegRev s = s.
Proof.
  induction s as [|c s IH]; intro H.
  - reflexivity.
  - cbn [lastSegRev]. destruct (isSepByte c) eqn:E.
    + exfalso. pose proof (Forall_inv H) as Hc. cbn in Hc. rewrite E in Hc. discriminate.
    + rewrite IH by exact (Forall_inv_tail H). reflexivity.
Qed.

(** 不含分隔符时 lastSeg 是恒等的。 *)
Lemma lastSeg_id : forall s, NoSep s -> lastSeg s = s.
Proof.
  intros s H. unfold lastSeg.
  rewrite (lastSegRev_all (rev s)) by (apply NoSep_rev; exact H).
  rewrite rev_involutive. reflexivity.
Qed.

(** baseName 的结果要么不含分隔符，要么恰为斜杠。 *)
Lemma baseName_no_sep : forall s, NoSep (baseName s) \/ baseName s = slashComp.
Proof.
  intros s. unfold baseName. destruct s as [|c r].
  - left. apply Forall_cons. reflexivity. apply Forall_nil.
  - destruct (dropTrailingSeps (c :: r)) as [|d r'] eqn:E.
    + right. reflexivity.
    + left. unfold lastSeg. apply NoSep_rev. apply lastSegRev_no_sep.
Qed.

(** trimSpace 对斜杠是恒等的（Base("/") = "/" 的基础）。 *)
Lemma trimSpace_slash : trimSpace [bSlash] = [bSlash].
Proof.
  unfold trimSpace. cbn [dropLeadingIf].
  destruct (isWsByte bSlash) eqn:E; [discriminate|].
  cbn [dropTrailingIf].
  destruct (isWsByte bSlash) eqn:E2; [discriminate|]. reflexivity.
Qed.

(** stage1 成功时：结果不含分隔符。 *)
Lemma stage1_no_sep : forall name b1,
  stage1 name = Some b1 -> NoSep b1.
Proof.
  intros name b1 H. unfold stage1 in H.
  destruct (compEq (trimSpace (baseName (normSlashes name))) []) eqn:E0; [discriminate|].
  destruct (compEq (trimSpace (baseName (normSlashes name))) dotComp) eqn:E1; [discriminate|].
  destruct (compEq (trimSpace (baseName (normSlashes name))) slashComp) eqn:E2; [discriminate|].
  destruct (compEq (trimSpace (baseName (normSlashes name))) dotdotComp) eqn:E3; [discriminate|].
  inversion H. subst b1.
  apply NoSep_dropTrailingIf. apply NoSep_dropLeadingIf.
  destruct (baseName_no_sep (normSlashes name)) as [Hns|Hsl].
  - exact Hns.
  - assert (Hb : trimSpace slashComp = slashComp).
    { unfold slashComp. apply trimSpace_slash. }
    rewrite Hsl in E2. rewrite Hb in E2. rewrite compEq_refl in E2. discriminate.
Qed.

(** stage2 成功时：结果不含分隔符、控制字符与 Windows 非法字符。 *)
Lemma stage2_props : forall b1 b3,
  NoSep b1 -> stage2 b1 = Some b3 ->
  NoSep b3 /\ NoCtrl b3 /\ NoBad b3.
Proof.
  intros b1 b3 Hb1 H. unfold stage2 in H.
  destruct (compEq (trimSpace (dropTrailingIf isDotOrSpace (sanitizeBytes b1))) []) eqn:E0;
    [discriminate|].
  destruct (compEq (trimSpace (dropTrailingIf isDotOrSpace (sanitizeBytes b1))) dotComp) eqn:E1;
    [discriminate|].
  destruct (compEq (trimSpace (dropTrailingIf isDotOrSpace (sanitizeBytes b1))) dotdotComp) eqn:E2;
    [discriminate|].
  inversion H. subst b3.
  split; [| split].
  - apply NoSep_trimSpace. apply NoSep_dropTrailingIf_DS. apply NoSep_sanitizeBytes. exact Hb1.
  - apply NoCtrl_trimSpace. apply NoCtrl_dropTrailingIf_DS. apply NoCtrl_sanitizeBytes.
  - apply NoBad_trimSpace. apply NoBad_dropTrailingIf_DS. apply NoBad_sanitizeBytes.
Qed.

(** stage3 成功时：结果不含分隔符 / 控制字符 / 非法字符，长度 <= 255，
    且既非 "." 也非 ".."。 *)
Lemma stage3_props : forall b3 b4,
  NoSep b3 -> NoCtrl b3 -> NoBad b3 ->
  stage3 b3 = Some b4 ->
  NoSep b4 /\ NoCtrl b4 /\ NoBad b4 /\ length b4 <= maxFileNameLen /\
  b4 <> dotComp /\ b4 <> dotdotComp.
Proof.
  intros b3 b4 Hs Hc Hb H. unfold stage3 in H.
  destruct (compEq (capFileName b3) []) eqn:E0; [discriminate|].
  destruct (compEq (capFileName b3) dotComp) eqn:E1; [discriminate|].
  destruct (compEq (capFileName b3) dotdotComp) eqn:E2; [discriminate|].
  inversion H. subst b4.
  repeat split.
  - apply capFileName_no_sep. exact Hs.
  - apply capFileName_no_ctrl. exact Hc.
  - apply capFileName_no_bad. exact Hb.
  - apply capFileName_len.
  - apply compEq_neq. exact E1.
  - apply compEq_neq. exact E2.
Qed.

(** 沿流水线传递：stage1 + stage2 + stage3 全部成功。 *)
Lemma stage3_full : forall name b1 b3 b4,
  stage1 name = Some b1 -> stage2 b1 = Some b3 -> stage3 b3 = Some b4 ->
  NoSep b4 /\ NoCtrl b4 /\ NoBad b4 /\ length b4 <= maxFileNameLen /\
  b4 <> dotComp /\ b4 <> dotdotComp.
Proof.
  intros name b1 b3 b4 E1 E2 E3.
  assert (Hb1 : NoSep b1) by (apply (stage1_no_sep name b1 E1)).
  destruct (stage2_props b1 b3 Hb1 E2) as [Hs [Hc Hb]].
  exact (stage3_props b3 b4 Hs Hc Hb E3).
Qed.

(** 清洗结果：不含分隔符。 *)
Theorem sanitize_name_no_sep : forall x s, sanitizeName x = s -> NoSep s.
Proof.
  intros x s H. unfold sanitizeName in H.
  destruct (stage1 x) as [b1|] eqn:E1.
  - destruct (stage2 b1) as [b3|] eqn:E2.
    + destruct (stage3 b3) as [b4|] eqn:E3.
      * destruct (isReservedName b4) eqn:Er; subst s.
        -- apply Forall_cons.
           ++ reflexivity.
           ++ pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
              destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. exact Hs.
        -- pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
           destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. exact Hs.
      * subst s. apply Forall_nil.
    + subst s. apply Forall_nil.
  - subst s. apply Forall_nil.
Qed.

(** 清洗结果：不含控制字符。 *)
Theorem sanitize_name_no_ctrl : forall x s, sanitizeName x = s -> NoCtrl s.
Proof.
  intros x s H. unfold sanitizeName in H.
  destruct (stage1 x) as [b1|] eqn:E1.
  - destruct (stage2 b1) as [b3|] eqn:E2.
    + destruct (stage3 b3) as [b4|] eqn:E3.
      * destruct (isReservedName b4) eqn:Er; subst s.
        -- apply Forall_cons.
           ++ reflexivity.
           ++ pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
              destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. exact Hc.
        -- pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
           destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. exact Hc.
      * subst s. apply Forall_nil.
    + subst s. apply Forall_nil.
  - subst s. apply Forall_nil.
Qed.

(** 清洗结果：不含 Windows 非法字符。 *)
Theorem sanitize_name_no_bad : forall x s, sanitizeName x = s -> NoBad s.
Proof.
  intros x s H. unfold sanitizeName in H.
  destruct (stage1 x) as [b1|] eqn:E1.
  - destruct (stage2 b1) as [b3|] eqn:E2.
    + destruct (stage3 b3) as [b4|] eqn:E3.
      * destruct (isReservedName b4) eqn:Er; subst s.
        -- apply Forall_cons.
           ++ reflexivity.
           ++ pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
              destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. exact Hb.
        -- pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
           destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. exact Hb.
      * subst s. apply Forall_nil.
    + subst s. apply Forall_nil.
  - subst s. apply Forall_nil.
Qed.

(** 清洗结果：为空，或既非 "." 也非 ".."。 *)
Theorem sanitize_name_not_special : forall x s,
  sanitizeName x = s -> s = [] \/ (s <> dotComp /\ s <> dotdotComp).
Proof.
  intros x s H. unfold sanitizeName in H.
  destruct (stage1 x) as [b1|] eqn:E1.
  - destruct (stage2 b1) as [b3|] eqn:E2.
    + destruct (stage3 b3) as [b4|] eqn:E3.
      * destruct (isReservedName b4) eqn:Er; subst s.
        -- right. split.
           ++ intro Heq. injection Heq as Hc _. discriminate Hc.
           ++ intro Heq. injection Heq as Hc _. discriminate Hc.
        -- right. split.
           ++ pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
              destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. exact Hd1.
           ++ pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
              destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. exact Hd2.
      * subst s. left. reflexivity.
    + subst s. left. reflexivity.
  - subst s. left. reflexivity.
Qed.

(** 清洗结果：长度不超过 256 字节（255 字节上限 + 保留名前缀 "_"）。 *)
Theorem sanitize_name_len : forall x s, sanitizeName x = s -> length s <= S maxFileNameLen.
Proof.
  intros x s H. unfold sanitizeName in H.
  destruct (stage1 x) as [b1|] eqn:E1.
  - destruct (stage2 b1) as [b3|] eqn:E2.
    + destruct (stage3 b3) as [b4|] eqn:E3.
      * destruct (isReservedName b4) eqn:Er; subst s.
        -- cbn [length]. pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
           destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. lia.
        -- cbn [length]. pose proof (stage3_full x b1 b3 b4 E1 E2 E3) as Hp.
           destruct Hp as [Hs [Hc [Hb [Hl [Hd1 Hd2]]]]]. lia.
      * subst s. cbn [length]. lia.
    + subst s. cbn [length]. lia.
  - subst s. cbn [length]. lia.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 3. safeRelJoin（对应 paths.go:60）                                *)
(* ------------------------------------------------------------------ *)

(** 段的分类：跳过（空串 / 单点）、双点（硬错误）、正常段。 *)
Definition segSkip   (p : comp) : bool := compEq p [] || compEq p dotComp.
Definition segDotDot (p : comp) : bool := compEq p dotdotComp.
Definition segKeep   (p : comp) : bool := negb (segSkip p) && negb (segDotDot p).

(** 正常段但清洗结果非法（空串 / 单点 / 双点）。 *)
Definition segBadOnly (p : comp) : bool :=
  segKeep p && compIsSpecial (sanitizeName p).

Lemma segSkip_not_dotdot : forall p, segSkip p = true -> segDotDot p = false.
Proof.
  intros p H. unfold segSkip in H.
  destruct (compEq p []) eqn:E0; [| destruct (compEq p dotComp) eqn:E1].
  - apply compEq_true in E0. subst p. reflexivity.
  - apply compEq_true in E1. subst p. reflexivity.
  - exfalso. cbn in H. discriminate.
Qed.

Lemma segSkip_not_keep : forall p, segSkip p = true -> segKeep p = false.
Proof.
  intros p H. unfold segKeep, segSkip in *. rewrite H. reflexivity.
Qed.

Lemma segKeep_parts : forall p,
  segKeep p = true -> segSkip p = false /\ segDotDot p = false.
Proof.
  intros p H. unfold segKeep in H.
  destruct (segSkip p) eqn:E1; [discriminate|].
  destruct (segDotDot p) eqn:E2; [discriminate|].
  split; reflexivity.
Qed.

(** 丢掉一个前导空段（对应 Go 去掉一个前导斜杠）。 *)
Definition dropLeadEmpty (ps : pth) : pth :=
  match ps with
  | [] => []
  | c :: r => if compEq c [] then r else ps
  end.

(** Go: rel 规范化（逐段去空白 + 丢掉一个前导空段）。 *)
Definition relNorm (rel : pth) : pth := dropLeadEmpty (map trimSpace rel).

(** Windows 盘符分量（形如 "C:"）。 *)
Definition isVolumeComp (c : comp) : bool :=
  match c with
  | [x; b] => (b =? bColon) && ((65 <=? x) && (x <=? 90) || (97 <=? x) && (x <=? 122))
  | _ => false
  end.

(** Go: 逐段清洗；遇 ".." 或清洗后为空/特殊名即失败。 *)
Fixpoint cleanSegs (ps : pth) : option pth :=
  match ps with
  | [] => Some []
  | p :: r =>
    if segSkip p then cleanSegs r
    else if segDotDot p then None
    else if compIsSpecial (sanitizeName p) then None
    else match cleanSegs r with
         | None => None
         | Some rest => Some (sanitizeName p :: rest)
         end
  end.

(** Go: safeRelJoin（paths.go:60）；None 表示非法。 *)
Definition safeRelJoin (dir : pth) (rel : pth) : option pth :=
  match relNorm rel with
  | [] => Some dir
  | p :: ps =>
    if isVolumeComp p then None
    else match cleanSegs (p :: ps) with
         | None => None
         | Some clean => Some (dir ++ clean)
         end
  end.

(** 输入侧的三类非法标记。 *)
Definition relHasVolume (rel : pth) : bool :=
  match relNorm rel with
  | p :: _ => isVolumeComp p
  | [] => false
  end.

Definition relHasDotDot (rel : pth) : bool := existsb segDotDot (relNorm rel).
Definition relHasBadComp (rel : pth) : bool := existsb segBadOnly (relNorm rel).

(* ------------------------------------------------------------------ *)
(** ** 3.1 cleanSegs 的规格                                            *)
(* ------------------------------------------------------------------ *)

(** cleanSegs 失败 <=> 输入含 ".." 段或含非法分量（充要刻画）。 *)
Lemma cleanSegs_fail_iff : forall ps,
  cleanSegs ps = None <->
  (existsb segDotDot ps = true \/ existsb segBadOnly ps = true).
Proof.
  induction ps as [|p ps IH].
  - split; intro H.
    + discriminate.
    + destruct H as [H|H]; cbn [existsb] in H; discriminate.
  - destruct (segSkip p) eqn:E1.
    + cbn [cleanSegs]. rewrite E1.
      assert (Hdot : segDotDot p = false) by (apply segSkip_not_dotdot; exact E1).
      assert (Hkeep : segKeep p = false) by (apply segSkip_not_keep; exact E1).
      cbn [existsb]. rewrite Hdot. cbn [orb].
      unfold segBadOnly. rewrite Hkeep. cbn [andb orb].
      exact IH.
    + destruct (segDotDot p) eqn:E2.
      * cbn [cleanSegs]. rewrite E1, E2.
        split.
        { left. cbn [existsb]. rewrite E2. reflexivity. }
        { intro H. reflexivity. }
      * assert (Hkeep : segKeep p = true).
        { unfold segKeep. rewrite E1, E2. reflexivity. }
        destruct (compIsSpecial (sanitizeName p)) eqn:E3.
        -- cbn [cleanSegs]. rewrite E1, E2, E3.
           split.
           { right. cbn [existsb]. unfold segBadOnly. rewrite Hkeep, E3. reflexivity. }
           { intro H. reflexivity. }
        -- assert (Hbad : segBadOnly p = false).
           { unfold segBadOnly. rewrite Hkeep, E3. reflexivity. }
           cbn [cleanSegs]. rewrite E1, E2, E3.
           cbn [existsb]. rewrite E2, Hbad. cbn [orb].
           destruct (cleanSegs ps) as [rest|] eqn:E4.
           { split.
             { intro H. discriminate. }
             { intro H. pose proof (proj2 IH H) as Heq. discriminate Heq. } }
           { exact IH. }
Qed.

(** cleanSegs 成功时：被保留的段全部清洗后合法。 *)
Lemma cleanSegs_kept : forall ps clean,
  cleanSegs ps = Some clean ->
  Forall (fun p => compIsSpecial (sanitizeName p) = false) (filter segKeep ps).
Proof.
  induction ps as [|p ps IH]; intros clean H.
  - cbn [cleanSegs] in H. inversion H. subst clean. cbn [filter]. apply Forall_nil.
  - destruct (segSkip p) eqn:E1.
    + assert (Hkeep : segKeep p = false) by (apply segSkip_not_keep; exact E1).
      cbn [cleanSegs] in H. rewrite E1 in H.
      cbn [filter]. rewrite Hkeep. exact (IH clean H).
    + destruct (segDotDot p) eqn:E2.
      * cbn [cleanSegs] in H. rewrite E1, E2 in H. discriminate.
      * destruct (compIsSpecial (sanitizeName p)) eqn:E3.
        -- cbn [cleanSegs] in H. rewrite E1, E2, E3 in H. discriminate.
        -- assert (Hkeep : segKeep p = true) by (unfold segKeep; rewrite E1, E2; reflexivity).
           cbn [cleanSegs] in H. rewrite E1, E2, E3 in H.
           destruct (cleanSegs ps) as [rest|] eqn:E4; [|discriminate].
           inversion H. subst clean.
           cbn [filter]. rewrite Hkeep.
           apply Forall_cons. exact E3. exact (IH rest eq_refl).
Qed.

(** cleanSegs 成功时：结果分量的形状来自被保留的段。 *)
Lemma cleanSegs_shape : forall ps clean,
  cleanSegs ps = Some clean -> clean = map sanitizeName (filter segKeep ps).
Proof.
  induction ps as [|p ps IH]; intros clean H.
  - cbn [cleanSegs] in H. inversion H. subst clean. cbn [map]. reflexivity.
  - destruct (segSkip p) eqn:E1.
    + assert (Hkeep : segKeep p = false) by (apply segSkip_not_keep; exact E1).
      cbn [cleanSegs] in H. rewrite E1 in H. apply IH in H. subst clean.
      cbn [filter]. rewrite Hkeep. reflexivity.
    + destruct (segDotDot p) eqn:E2.
      * cbn [cleanSegs] in H. rewrite E1, E2 in H. discriminate.
      * destruct (compIsSpecial (sanitizeName p)) eqn:E3.
        -- cbn [cleanSegs] in H. rewrite E1, E2, E3 in H. discriminate.
        -- assert (Hkeep : segKeep p = true) by (unfold segKeep; rewrite E1, E2; reflexivity).
           cbn [cleanSegs] in H. rewrite E1, E2, E3 in H.
           destruct (cleanSegs ps) as [rest|] eqn:E4; [|discriminate].
           inversion H. subst clean.
           assert (Hrest : rest = map sanitizeName (filter segKeep ps))
             by (exact (IH rest eq_refl)).
           subst rest.
           cbn [filter]. rewrite Hkeep. cbn [map]. reflexivity.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 3.2 safeRelJoin 的主性质                                         *)
(* ------------------------------------------------------------------ *)

(** safeRelJoin 成功：结果 = dir ++ 清洗后的分量表，且每个被保留的段
    清洗后都不是特殊名。 *)
Theorem safereljoin_ok_shape : forall dir rel out,
  safeRelJoin dir rel = Some out ->
  exists clean,
    out = dir ++ clean /\
    clean = map sanitizeName (filter segKeep (relNorm rel)) /\
    Forall (fun p => compIsSpecial (sanitizeName p) = false) (filter segKeep (relNorm rel)).
Proof.
  intros dir rel out H. unfold safeRelJoin in H.
  destruct (relNorm rel) as [|p ps] eqn:Ep.
  - inversion H. subst out.
    exists []. split; [rewrite app_nil_r; reflexivity|]. split.
    + cbn [map]. reflexivity.
    + cbn [filter]. apply Forall_nil.
  - destruct (isVolumeComp p) eqn:Ev.
    + discriminate.
    + destruct (cleanSegs (p :: ps)) as [clean|] eqn:Ec.
      * inversion H. subst out.
        exists clean. split; [reflexivity|]. split.
        -- exact (cleanSegs_shape (p :: ps) clean Ec).
        -- exact (cleanSegs_kept (p :: ps) clean Ec).
      * discriminate.
Qed.

(** 清洗后的分量既非空串，也非 "." / ".."。 *)
Lemma sanitize_not_special : forall p,
  compIsSpecial (sanitizeName p) = false ->
  sanitizeName p <> [] /\ sanitizeName p <> dotComp /\ sanitizeName p <> dotdotComp.
Proof.
  intros p H. unfold compIsSpecial in H.
  repeat split; intro Heq; rewrite Heq in H; cbn in H; discriminate.
Qed.

(** safeRelJoin 成功：新增分量全部经清洗、非 "." / ".."、且不含分隔符；
    且每个新增分量都来自输入的某个被保留段。 *)
Theorem safereljoin_ok_safe : forall dir rel out,
  safeRelJoin dir rel = Some out ->
  exists clean,
    out = dir ++ clean /\
    Forall (fun c => c <> [] /\ c <> dotComp /\ c <> dotdotComp /\ NoSep c) clean /\
    Forall (fun c => exists p, In p (relNorm rel) /\ segKeep p = true /\ c = sanitizeName p) clean.
Proof.
  intros dir rel out H.
  destruct (safereljoin_ok_shape dir rel out H) as [clean [Hout [Hclean Hkept]]].
  exists clean. split; [exact Hout|]. split.
  - (* 分量安全性 *)
    rewrite Hclean.
    apply Forall_forall. intros c Hin.
    apply in_map_iff in Hin. destruct Hin as [p [Hp Hcin]].
    apply filter_In in Hcin. destruct Hcin as [Hcin Hkeep].
    subst c.
    assert (Hspec : compIsSpecial (sanitizeName p) = false).
    { rewrite Forall_forall in Hkept. apply Hkept.
      apply filter_In. split; [exact Hcin | exact Hkeep]. }
    destruct (sanitize_not_special p Hspec) as [Ha [Hb Hc]].
    split; [exact Ha|]. split; [exact Hb|]. split; [exact Hc|].
    apply (sanitize_name_no_sep p (sanitizeName p)). reflexivity.
  - (* 来源 *)
    rewrite Hclean.
    apply Forall_forall. intros c Hin.
    apply in_map_iff in Hin. destruct Hin as [p [Hp Hcin]].
    apply filter_In in Hcin. destruct Hcin as [Hcin Hkeep].
    exists p. split.
    + exact Hcin.
    + split; [exact Hkeep|]. symmetry. exact Hp.
Qed.

(** safeRelJoin 失败：充要刻画（盘符 / ".." 段 / 非法分量）。 *)
Theorem safereljoin_fail_iff : forall dir rel,
  safeRelJoin dir rel = None <->
  (relHasVolume rel = true \/ relHasDotDot rel = true \/ relHasBadComp rel = true).
Proof.
  intros dir rel. split.
  - intro H. unfold safeRelJoin in H.
    destruct (relNorm rel) as [|p ps] eqn:Ep.
    + cbn in H. discriminate.
    + destruct (isVolumeComp p) eqn:Ev.
      * left. unfold relHasVolume. rewrite Ep. exact Ev.
      * destruct (cleanSegs (p :: ps)) as [clean|] eqn:Ec.
        -- discriminate.
        -- right.
           assert (Hdisj : existsb segDotDot (p :: ps) = true
                           \/ existsb segBadOnly (p :: ps) = true)
             by (apply (proj1 (cleanSegs_fail_iff (p :: ps))); exact Ec).
           unfold relHasDotDot, relHasBadComp. rewrite Ep. exact Hdisj.
  - intro H. destruct H as [H|H].
    + unfold relHasVolume in H. unfold safeRelJoin.
      destruct (relNorm rel) as [|p ps] eqn:Ep.
      * cbn in H. discriminate.
      * cbn in H. destruct (isVolumeComp p) eqn:Ev; [|rewrite H in Ev; discriminate].
        reflexivity.
    + destruct H as [H|H].
      * unfold relHasDotDot in H. unfold safeRelJoin.
        destruct (relNorm rel) as [|p ps] eqn:Ep.
        -- cbn in H. discriminate.
        -- destruct (isVolumeComp p) eqn:Ev; [reflexivity|].
           assert (Hres : cleanSegs (p :: ps) = None).
           { apply (proj2 (cleanSegs_fail_iff (p :: ps))). left. cbn in H. exact H. }
           rewrite Hres. reflexivity.
      * unfold relHasBadComp in H. unfold safeRelJoin.
        destruct (relNorm rel) as [|p ps] eqn:Ep.
        -- cbn in H. discriminate.
        -- destruct (isVolumeComp p) eqn:Ev; [reflexivity|].
           assert (Hres : cleanSegs (p :: ps) = None).
           { apply (proj2 (cleanSegs_fail_iff (p :: ps))). right. cbn in H. exact H. }
           rewrite Hres. reflexivity.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 4. SafeSubDir（对应 paths.go:13）                                *)
(* ------------------------------------------------------------------ *)

(** Go: filepath.Clean 的分量级建模：去掉 "." 与空段，".." 弹掉前一段
    （无处可弹时保留为前导 ".."）。 *)
Fixpoint cleanAux (acc : pth) (ps : pth) : pth :=
  match ps with
  | [] => rev acc
  | p :: r =>
    if compEq p [] then cleanAux acc r
    else if compEq p dotComp then cleanAux acc r
    else if compEq p dotdotComp then
      match acc with
      | [] => cleanAux (dotdotComp :: acc) r
      | d :: acc' =>
          if compEq d dotdotComp then cleanAux acc r else cleanAux acc' r
      end
    else cleanAux (p :: acc) r
  end.

Definition cleanPath (ps : pth) : pth := cleanAux [] ps.

(** Go: SafeSubDir（paths.go:13）；None 表示非法。 *)
Definition safeSubDir (base : pth) (rel : pth) : option pth :=
  match cleanPath (relNorm rel) with
  | [] => Some base
  | p :: ps =>
    if isVolumeComp p then None
    else if existsb startsWithTwoDots (p :: ps) then None
    else Some (base ++ (p :: ps))
  end.

(** 路径分量表层面的前缀关系（target 以 base 为前缀）。 *)
Definition isPathPrefix (p l : pth) : Prop := exists s, l = p ++ s.

(** 路径分量表中不含以 ".." 开头的分量（逃逸的定义）。 *)
Definition noEscape (p : pth) : Prop := Forall (fun c => startsWithTwoDots c = false) p.

Lemma noEscape_app : forall a b, noEscape (a ++ b) -> noEscape b.
Proof.
  intros a b H. unfold noEscape in *. apply Forall_app in H. destruct H as [H1 H2]. exact H2.
Qed.

Lemma noEscape_app_intro : forall a b, noEscape a -> noEscape b -> noEscape (a ++ b).
Proof.
  intros a b Ha Hb. unfold noEscape in *. apply Forall_app. split; assumption.
Qed.

Lemma noEscape_nil : noEscape [].
Proof. unfold noEscape. apply Forall_nil. Qed.

(** SafeSubDir 成功：结果在 baseDir 之内（分量前缀关系）。 *)
Theorem safesubdir_within_base : forall base rel out,
  safeSubDir base rel = Some out -> isPathPrefix base out.
Proof.
  intros base rel out H. unfold safeSubDir in H.
  destruct (cleanPath (relNorm rel)) as [|p ps] eqn:Ec.
  - inversion H. subst out. exists []. rewrite app_nil_r. reflexivity.
  - destruct (isVolumeComp p) eqn:Ev; [discriminate|].
    destruct (existsb startsWithTwoDots (p :: ps)) eqn:Ee; [discriminate|].
    inversion H. subst out. exists (p :: ps). reflexivity.
Qed.

(** SafeSubDir 成功：新增分量都不以 ".." 开头。 *)
Theorem safesubdir_ok_no_dotdot : forall base rel out,
  safeSubDir base rel = Some out ->
  exists ps, out = base ++ ps /\ Forall (fun c => startsWithTwoDots c = false) ps.
Proof.
  intros base rel out H. unfold safeSubDir in H.
  destruct (cleanPath (relNorm rel)) as [|p ps] eqn:Ec.
  - inversion H. subst out. exists []. split; [rewrite app_nil_r; reflexivity|apply Forall_nil].
  - destruct (isVolumeComp p) eqn:Ev; [discriminate|].
    destruct (existsb startsWithTwoDots (p :: ps)) eqn:Ee; [discriminate|].
    inversion H. subst out. exists (p :: ps). split; [reflexivity|].
    apply (existsb_false_forall comp startsWithTwoDots (p :: ps) Ee).
Qed.

(** SafeSubDir 成功：结果不含逃逸分量（前提 baseDir 本身不含逃逸分量）。 *)
Theorem safesubdir_no_escape : forall base rel out,
  noEscape base -> safeSubDir base rel = Some out -> noEscape out.
Proof.
  intros base rel out Hbase H. unfold safeSubDir in H.
  destruct (cleanPath (relNorm rel)) as [|p ps] eqn:Ec.
  - inversion H. subst out. exact Hbase.
  - destruct (isVolumeComp p) eqn:Ev; [discriminate|].
    destruct (existsb startsWithTwoDots (p :: ps)) eqn:Ee; [discriminate|].
    inversion H. subst out.
    apply noEscape_app_intro; [exact Hbase|].
    apply (existsb_false_forall comp startsWithTwoDots (p :: ps) Ee).
Qed.

(** SafeSubDir 拒绝逃逸：含逃逸分量的相对目录必被拒绝。 *)
Theorem safesubdir_reject_escape : forall base rel,
  existsb startsWithTwoDots (cleanPath (relNorm rel)) = true ->
  safeSubDir base rel = None.
Proof.
  intros base rel H. unfold safeSubDir.
  destruct (cleanPath (relNorm rel)) as [|p ps] eqn:Ec.
  - cbn [existsb] in H. discriminate.
  - destruct (isVolumeComp p) eqn:Ev; [reflexivity|].
    rewrite H. reflexivity.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 5. 相对路径与 within（PathWithinRoot 的核心）                     *)
(* ------------------------------------------------------------------ *)

(** n 个 ".." 分量。 *)
Fixpoint dotsFor (n : nat) : pth :=
  match n with
  | 0 => []
  | S n' => dotdotComp :: dotsFor n'
  end.

(** Go: filepath.Rel 的分量级建模：公共前缀之外，root 侧每多一段就补一个
    ".."，target 侧剩余的段原样保留。 *)
Fixpoint relDiff (r t : pth) : pth :=
  match r, t with
  | [], _ => t
  | _ :: _, [] => dotsFor (length r)
  | x :: r', y :: t' =>
      if compEq x y then relDiff r' t' else dotsFor (S (length r')) ++ t
  end.

(** 相对分量列表的首段不是 ".."（即在 root 之内）。 *)
Definition relHeadOk (rel : pth) : bool :=
  match rel with
  | [] => true
  | q :: _ => negb (compEq q dotdotComp)
  end.

(** Go: PathWithinRoot 的判定核心。 *)
Definition withinRel (r t : pth) : bool := relHeadOk (relDiff r t).

(** 前缀关系的分解。 *)
Lemma isPathPrefix_cons : forall x r y t,
  isPathPrefix (x :: r) (y :: t) -> x = y /\ isPathPrefix r t.
Proof.
  intros x r y t [s Heq].
  assert (Hinj : y :: t = x :: (r ++ s)) by exact Heq.
  injection Hinj as Hy Ht.
  split; [symmetry; exact Hy|].
  exists s. exact Ht.
Qed.

Lemma isPathPrefix_cons_intro : forall x r y t,
  x = y -> isPathPrefix r t -> isPathPrefix (x :: r) (y :: t).
Proof.
  intros x r y t Hxy [s Hs]. exists s. subst y. rewrite Hs. reflexivity.
Qed.

Lemma isPathPrefix_nil : forall l, isPathPrefix [] l.
Proof. intros l. exists l. rewrite app_nil_l. reflexivity. Qed.

(** 目标不含逃逸分量时，其首段不是 ".."。 *)
Lemma noEscape_head_not_dotdot : forall q r,
  noEscape (q :: r) -> q <> dotdotComp.
Proof.
  intros q r H. unfold noEscape in H.
  assert (Hs : startsWithTwoDots q = false) by (apply (Forall_inv H)).
  apply (startsWithTwoDots_false_not_dotdot q). exact Hs.
Qed.

(** relHeadOk 对「以若干个 ".." 打头的相对路径」的判定。 *)
Lemma relHeadOk_dotdot : forall t, relHeadOk (dotdotComp :: t) = false.
Proof.
  intros t. cbn [relHeadOk]. rewrite compEq_refl. reflexivity.
Qed.

Lemma relHeadOk_dots : forall n t,
  relHeadOk (dotsFor (S n) ++ t) = false.
Proof.
  intros n t. cbn [dotsFor]. cbn [app]. apply relHeadOk_dotdot.
Qed.

(** 核心：相对分量列表不以 ".." 开头 <=> root 是 target 的分量前缀。 *)
Lemma relDiff_head : forall r t, noEscape t ->
  (relHeadOk (relDiff r t) = true <-> isPathPrefix r t).
Proof.
  induction r as [|x r IH]; intros t Ht.
  - cbn [relDiff]. split.
    + intro H. exact (isPathPrefix_nil t).
    + intro H. destruct t as [|q r'].
      * reflexivity.
      * cbn [relHeadOk].
        destruct (compEq q dotdotComp) eqn:E.
        -- exfalso. apply compEq_true in E. subst q.
           apply (noEscape_head_not_dotdot dotdotComp r') in Ht.
           apply Ht. reflexivity.
        -- reflexivity.
  - destruct t as [|y t'].
    + cbn [relDiff length dotsFor]. rewrite relHeadOk_dotdot.
      split.
      * intro H. discriminate.
      * intro H. exfalso.
        destruct H as [s Hs].
        destruct s as [|a l]; [simpl in Hs; discriminate|].
        simpl in Hs. discriminate.
    + cbn [relDiff]. destruct (compEq x y) eqn:E.
      * assert (Hxy : x = y) by (apply compEq_true; exact E).
        rewrite Hxy.
        assert (Ht' : noEscape t').
        { unfold noEscape in Ht. inversion Ht as [|a l Ha Hl]; subst. exact Hl. }
        split.
        -- intro H. apply isPathPrefix_cons_intro; [reflexivity|].
           apply (proj1 (IH t' Ht')). exact H.
        -- intro H. apply (proj2 (IH t' Ht')).
           apply isPathPrefix_cons in H. destruct H as [Hxy' Hrest]. exact Hrest.
      * assert (Hhd : relHeadOk (dotsFor (S (length r)) ++ (y :: t')) = false)
          by (apply relHeadOk_dots).
        split.
        -- intro H. rewrite Hhd in H. discriminate.
        -- intro H. apply isPathPrefix_cons in H. destruct H as [Hxy' Hrest].
           apply compEq_false in E. contradiction.
Qed.

(** withinRel 的正确性：target 在 root 之内 <=> 相对分量不以 ".." 开头。 *)
Theorem within_rel_iff_prefix : forall r t,
  noEscape t -> (withinRel r t = true <-> isPathPrefix r t).
Proof.
  intros r t Ht. unfold withinRel. apply relDiff_head. exact Ht.
Qed.

(* ------------------------------------------------------------------ *)
(** ** 6. 文件系统模型与 checkNoSymlinkChain（对应 paths.go:95）          *)
(* ------------------------------------------------------------------ *)

(** 文件系统中一个路径的种类。 *)
Inductive fsKind : Type :=
  | KMissing   (** 尚未创建 *)
  | KDir       (** 普通目录 *)
  | KFile      (** 普通文件 *)
  | KSymlink.  (** 符号链接 *)

Record fsinfo : Type := mkInfo {
  fKind   : fsKind;
  fTarget : option pth   (** 符号链接的目标 *)
}.

Definition fExists  (k : fsKind) : bool :=
  match k with KMissing => false | _ => true end.
Definition fSymlink (k : fsKind) : bool :=
  match k with KSymlink => true | _ => false end.
Definition fIsDir   (k : fsKind) : bool :=
  match k with KDir => true | _ => false end.

(** 抽象文件系统：把每个路径映射到它的种类与（符号链接的）目标。
    符号链接以「路径分量上的标记」建模：分量 c 所在路径是符号链接，
    当且仅当 fKind (fs (acc ++ [c])) = KSymlink。 *)
Definition fs := pth -> fsinfo.

Definition kindOf (fsv : fs) (p : pth) : fsKind := fKind (fsv p).

(** 符号链接的目标（非符号链接或目标缺失时为 None）。 *)
Definition symTarget (fsv : fs) (p : pth) : option pth :=
  match fsv p with
  | mkInfo KSymlink (Some tgt) => Some tgt
  | _ => None
  end.

(** 文件系统良构性：所有符号链接的目标都不含逃逸分量。 *)
Definition fsOK (fsv : fs) : Prop :=
  forall p tgt, symTarget fsv p = Some tgt -> noEscape tgt.

(** 逐级向下扫描的结果。 *)
Inductive chainResult : Type :=
  | ChainOK        (** 全链干净 *)
  | ChainSymlink   (** 遇到符号链接目录 *)
  | ChainNotDir.   (** 遇到非目录组件 *)

(** Go: checkNoSymlinkChain 的核心循环（paths.go:110-128）：
    逐级检查每一级「已存在」的目录；遇到不存在的一级即停止（后续由
    MkdirAll 新建）。 *)
Fixpoint scanChain (fsv : fs) (cur : pth) (ps : pth) : chainResult :=
  match ps with
  | [] => ChainOK
  | p :: r =>
    let k := kindOf fsv (cur ++ [p]) in
    if negb (fExists k) then ChainOK
    else if fSymlink k then ChainSymlink
    else if negb (fIsDir k) then ChainNotDir
    else scanChain fsv (cur ++ [p]) r
  end.

(** 链上的每一级都「已存在且是普通目录」（或该级不存在从而停止检查）。 *)
Fixpoint chainClean (fsv : fs) (cur : pth) (ps : pth) : bool :=
  match ps with
  | [] => true
  | p :: r =>
    let k := kindOf fsv (cur ++ [p]) in
    if negb (fExists k) then true
    else if fSymlink k then false
    else if negb (fIsDir k) then false
    else chainClean fsv (cur ++ [p]) r
  end.

(** 链上存在符号链接目录（且其之前的各级都是普通目录）。 *)
Fixpoint chainHasSymlink (fsv : fs) (cur : pth) (ps : pth) : bool :=
  match ps with
  | [] => false
  | p :: r =>
    let k := kindOf fsv (cur ++ [p]) in
    if negb (fExists k) then false
    else if fSymlink k then true
    else if negb (fIsDir k) then false
    else chainHasSymlink fsv (cur ++ [p]) r
  end.

(** checkNoSymlinkChain 的三类错误。 *)
Inductive pathError : Type :=
  | ErrSymlink    (** 路径包含符号链接目录 *)
  | ErrNotDir     (** 路径包含非目录组件 *)
  | ErrNotInRoot. (** 路径不在目标目录内 *)

Definition chainError (c : chainResult) : option pathError :=
  match c with
  | ChainOK => None
  | ChainSymlink => Some ErrSymlink
  | ChainNotDir => Some ErrNotDir
  end.

(* ------------------------------------------------------------------ *)
(** ** 7. RealPath / PathWithinRoot / CheckAllowedDir                    *)
(* ------------------------------------------------------------------ *)

(** Go: RealPath（paths.go:134）。

    建模取舍：把路径中的符号链接分量替换成其目标；符号链接环的检测被
    抽象掉（只解析一层，目标内的符号链接不再展开）。 *)
Fixpoint resolveSegs (fsv : fs) (acc : pth) (ps : pth) : option pth :=
  match ps with
  | [] => Some acc
  | c :: r =>
    match symTarget fsv (acc ++ [c]) with
    | Some tgt => resolveSegs fsv (acc ++ tgt) r
    | None => resolveSegs fsv (acc ++ [c]) r
    end
  end.

Definition realPath (fsv : fs) (p : pth) : option pth := resolveSegs fsv [] p.

Lemma resolveSegs_no_escape : forall fsv ps acc q,
  fsOK fsv -> noEscape acc -> noEscape ps ->
  resolveSegs fsv acc ps = Some q -> noEscape q.
Proof.
  intros fsv ps. induction ps as [|c ps IH]; intros acc q Hok Hacc Hps H.
  - cbn [resolveSegs] in H. inversion H. subst q. exact Hacc.
  - cbn [resolveSegs] in H.
    assert (Hx : startsWithTwoDots c = false) by (apply (Forall_inv Hps)).
    assert (Hps' : noEscape ps) by (apply (Forall_inv_tail Hps)).
    destruct (symTarget fsv (acc ++ [c])) as [tgt|] eqn:Et.
    + apply (IH (acc ++ tgt) q Hok).
      * assert (Hnk : noEscape tgt)
          by (unfold fsOK in Hok; apply (Hok (acc ++ [c]) tgt Et)).
        apply noEscape_app_intro; [exact Hacc|exact Hnk].
      * exact Hps'.
      * exact H.
    + apply (IH (acc ++ [c]) q Hok).
      * apply noEscape_app_intro; [exact Hacc|].
        apply Forall_cons. exact Hx. apply Forall_nil.
      * exact Hps'.
      * exact H.
Qed.

(** 真实路径解析不引入逃逸分量。 *)
Theorem realPath_no_escape : forall fsv p q,
  fsOK fsv -> noEscape p -> realPath fsv p = Some q -> noEscape q.
Proof.
  intros fsv p q Hok Hp H. unfold realPath in H.
  apply (resolveSegs_no_escape fsv p [] q Hok); [ | exact Hp | exact H].
  apply noEscape_nil.
Qed.

(** Go: PathWithinRoot（paths.go:165）。 *)
Definition pathWithinRoot (fsv : fs) (t r : pth) : bool :=
  match realPath fsv t with
  | None => false
  | Some tr =>
    match realPath fsv r with
    | None => false
    | Some rr => withinRel rr tr
    end
  end.

(** Go: CheckAllowedDir（paths.go:183）；true 表示允许。 *)
Definition checkAllowedDir (fsv : fs) (roots : list pth) (dir : pth) : bool :=
  match roots with
  | [] => true
  | _ => existsb (fun r => pathWithinRoot fsv dir r) roots
  end.

(* ------------------------------------------------------------------ *)
(** ** 8. 主定理                                                      *)
(* ------------------------------------------------------------------ *)

(** Go: checkNoSymlinkChain（paths.go:95）。 *)
Definition checkNoSymlinkChain (fsv : fs) (root target : pth) : option pathError :=
  if relHeadOk (relDiff root target) then
    chainError (scanChain fsv root (removelast (relDiff root target)))
  else Some ErrNotInRoot.

(** scanChain：链上干净 => 扫描结果为 OK。 *)
Lemma scanChain_clean : forall fsv ps cur,
  chainClean fsv cur ps = true -> scanChain fsv cur ps = ChainOK.
Proof.
  intros fsv ps. induction ps as [|p ps IH]; intros cur H.
  - reflexivity.
  - cbn [chainClean] in H. cbn [scanChain].
    destruct (kindOf fsv (cur ++ [p])) eqn:Ek.
    + cbn in H |- *. reflexivity.
    + cbn in H |- *. apply IH. exact H.
    + cbn in H |- *. discriminate.
    + cbn in H |- *. discriminate.
Qed.

(** scanChain：链上存在符号链接 => 扫描结果为 ChainSymlink。 *)
Lemma scanChain_symlink : forall fsv ps cur,
  chainHasSymlink fsv cur ps = true -> scanChain fsv cur ps = ChainSymlink.
Proof.
  intros fsv ps. induction ps as [|p ps IH]; intros cur H.
  - cbn in H. discriminate.
  - cbn [chainHasSymlink] in H. cbn [scanChain].
    destruct (kindOf fsv (cur ++ [p])) eqn:Ek.
    + cbn in H |- *. discriminate.
    + cbn in H |- *. apply IH. exact H.
    + cbn in H |- *. discriminate.
    + cbn in H |- *. reflexivity.
Qed.

(** checkNoSymlinkChain：目标不在 root 之内必被拒绝。 *)
Theorem symlink_chain_reject_escape : forall fsv root target,
  relHeadOk (relDiff root target) = false ->
  checkNoSymlinkChain fsv root target = Some ErrNotInRoot.
Proof.
  intros fsv root target H. unfold checkNoSymlinkChain.
  destruct (relHeadOk (relDiff root target)) eqn:E; [discriminate|].
  reflexivity.
Qed.

(** checkNoSymlinkChain：普通目录链被接受。 *)
Theorem symlink_chain_accept_plain : forall fsv root target,
  relHeadOk (relDiff root target) = true ->
  chainClean fsv root (removelast (relDiff root target)) = true ->
  checkNoSymlinkChain fsv root target = None.
Proof.
  intros fsv root target Hrel Hclean. unfold checkNoSymlinkChain.
  destruct (relHeadOk (relDiff root target)) eqn:E; [|discriminate].
  unfold chainError. rewrite (scanChain_clean fsv (removelast (relDiff root target)) root Hclean).
  reflexivity.
Qed.

(** checkNoSymlinkChain：含符号链接目录的路径必被拒绝。 *)
Theorem symlink_chain_reject_link : forall fsv root target,
  relHeadOk (relDiff root target) = true ->
  chainHasSymlink fsv root (removelast (relDiff root target)) = true ->
  checkNoSymlinkChain fsv root target = Some ErrSymlink.
Proof.
  intros fsv root target Hrel Hsym. unfold checkNoSymlinkChain.
  destruct (relHeadOk (relDiff root target)) eqn:E; [|discriminate].
  unfold chainError.
  rewrite (scanChain_symlink fsv (removelast (relDiff root target)) root Hsym).
  reflexivity.
Qed.

(** 关键安全性质：含符号链接或逃逸的路径绝不会通过检查。 *)
Theorem symlink_chain_rejects_unsafe : forall fsv root target,
  relHeadOk (relDiff root target) = false \/
  chainHasSymlink fsv root (removelast (relDiff root target)) = true ->
  checkNoSymlinkChain fsv root target <> None.
Proof.
  intros fsv root target [Hesc|Hsym].
  - rewrite (symlink_chain_reject_escape fsv root target Hesc). discriminate.
  - destruct (relHeadOk (relDiff root target)) eqn:E.
    + rewrite (symlink_chain_reject_link fsv root target E Hsym). discriminate.
    + rewrite (symlink_chain_reject_escape fsv root target E). discriminate.
Qed.

(** PathWithinRoot 的正确性：判定为真 <=> 真实路径落在真实 root 之内。 *)
Theorem path_within_root_iff_prefix : forall fsv t r tr rr,
  realPath fsv t = Some tr ->
  realPath fsv r = Some rr ->
  noEscape tr ->
  (pathWithinRoot fsv t r = true <-> isPathPrefix rr tr).
Proof.
  intros fsv t r tr rr Ht Hr Htr. unfold pathWithinRoot.
  rewrite Ht. rewrite Hr. unfold withinRel. apply relDiff_head. exact Htr.
Qed.

(** allow-dir 列表为空：不限制任何目录。 *)
Theorem allowed_dir_no_roots_ok : forall fsv dir, checkAllowedDir fsv [] dir = true.
Proof. intros fsv dir. reflexivity. Qed.

(** allow-dir 列表非空：落在某个 root 之内即被接受。 *)
Theorem allowed_dir_accept_inside : forall fsv roots dir r tr rr,
  In r roots ->
  realPath fsv dir = Some tr ->
  realPath fsv r = Some rr ->
  noEscape tr ->
  isPathPrefix rr tr ->
  checkAllowedDir fsv roots dir = true.
Proof.
  intros fsv roots dir r tr rr Hin Ht Hr Htr Hpref. unfold checkAllowedDir.
  destruct roots as [|q qs]; [contradiction|].
  apply existsb_exists. exists r. split; [exact Hin|].
  unfold pathWithinRoot. rewrite Ht. rewrite Hr. unfold withinRel.
  apply (proj2 (relDiff_head rr tr Htr)). exact Hpref.
Qed.

(** 关键安全性质：不在任何 root 之内的目录必被 allow-dir 校验拒绝。 *)
Theorem allowed_dir_reject_outside : forall fsv roots dir tr,
  roots <> [] ->
  realPath fsv dir = Some tr ->
  noEscape tr ->
  (forall r rr, In r roots -> realPath fsv r = Some rr -> ~ isPathPrefix rr tr) ->
  checkAllowedDir fsv roots dir = false.
Proof.
  intros fsv roots dir tr Hne Ht Htr Hout. unfold checkAllowedDir.
  destruct roots as [|q qs]; [contradiction|].
  assert (Hall : forall r, In r (q :: qs) -> pathWithinRoot fsv dir r = false).
  { intros r Hin. unfold pathWithinRoot. rewrite Ht.
    destruct (realPath fsv r) as [rr|] eqn:Hr.
    - unfold withinRel.
      assert (Hiff := relDiff_head rr tr Htr).
      destruct (relHeadOk (relDiff rr tr)) eqn:E.
      + exfalso. exact (Hout r rr Hin Hr (proj1 Hiff eq_refl)).
      + reflexivity.
    - reflexivity. }
  assert (Hfa : Forall (fun r => pathWithinRoot fsv dir r = false) (q :: qs)).
  { apply Forall_cons; [apply Hall; left; reflexivity|].
    apply Forall_forall. intros r Hin. apply Hall. right. exact Hin. }
  apply existsb_false_of_forall. exact Hfa.
Qed.
