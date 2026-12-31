#!/usr/bin/env bash
# formal/run-all.sh — 一键跑完内核的形式化验证套件。
#
#   ./formal/run-all.sh            跑全部（缺少工具时跳过对应部分并提示）
#   ./formal/run-all.sh --strict   缺少任何必需工具都直接失败
#
# 组成：
#   1. Coq：形式化证明（分片规划 / 路径安全 / Content-Range）
#      —— 每个 .v 必须编译通过、无公理依赖（Print Assumptions → Closed under the global context）
#   2. TLA+：TLC 模型检查（分片调度 / 文件提交 / 任务生命周期 / RPC 鉴权）
#      —— 必须 "No error has been found"
#   3. 实现对照（harness）：把 Coq 定理在真实 Go 实现上做穷举检验
#   4. 差分测试：Content-Range 解析的 Go ↔ Python ↔ Z3 三方比对
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
FORMAL="$ROOT/formal"
COQ_DIR="$FORMAL/coq"
TLA_DIR="$FORMAL/tla"
HARNESS="$FORMAL/harness"
STRICT=0
[[ "${1:-}" == "--strict" ]] && STRICT=1

PASS=0
FAIL=0
SKIP=0
declare -a RESULTS=()

RED=$'\033[31m'; GREEN=$'\033[32m'; YELLOW=$'\033[33m'; BOLD=$'\033[1m'; OFF=$'\033[0m'
if [[ ! -t 1 ]]; then RED=""; GREEN=""; YELLOW=""; BOLD=""; OFF=""; fi

record() { # record <status> <name> <detail>
  case "$1" in
    PASS) PASS=$((PASS+1)); RESULTS+=("${GREEN}PASS${OFF}  $2 — $3") ;;
    FAIL) FAIL=$((FAIL+1)); RESULTS+=("${RED}FAIL${OFF}  $2 — $3") ;;
    SKIP) SKIP=$((SKIP+1)); RESULTS+=("${YELLOW}SKIP${OFF}  $2 — $3") ;;
  esac
  printf '%s\n' "${RESULTS[-1]}"
}

need() { # need <cmd> <label>
  if command -v "$1" >/dev/null 2>&1; then return 0; fi
  if [[ $STRICT -eq 1 ]]; then
    record FAIL "$2" "缺少必需工具：$1"
    return 1
  fi
  record SKIP "$2" "缺少工具：$1（已跳过）"
  return 1
}

echo "${BOLD}══ 内核形式化验证套件 ══${OFF}"
echo "仓库：$ROOT"
echo

# ---------------------------------------------------------------- Coq
echo "${BOLD}[1/4] Coq 形式化证明${OFF}"
if need coqc "Coq 工具链"; then
  for v in "$COQ_DIR"/*.v; do
    [[ -e "$v" ]] || continue
    name="$(basename "$v" .v)"
    log="$(mktemp)"
    if (cd "$COQ_DIR" && coqc -Q . "" "$(basename "$v")") >"$log" 2>&1; then
      # 无公理依赖检查：抽取所有顶层定理并 Print Assumptions
      chk="$(mktemp -d)"
      grep -oE '^(Theorem|Lemma|Corollary|Proposition) +[A-Za-z_][A-Za-z0-9_'"'"']*' "$v" \
        | awk '{print $2}' | sort -u >"$chk/theorems.txt"
      if [[ -s "$chk/theorems.txt" ]]; then
        {
          echo "Require Import $name."
          while read -r th; do echo "Print Assumptions $th."; done <"$chk/theorems.txt"
        } >"$chk/assump.v"
        if (cd "$COQ_DIR" && coqc -Q . "" "$chk/assump.v") >"$chk/out.log" 2>&1; then
          if grep -qv "Closed under the global context" "$chk/out.log" && \
             grep -q "Axioms:" "$chk/out.log"; then
            record FAIL "Coq $name" "存在公理依赖：$(grep -A2 'Axioms:' "$chk/out.log" | head -3 | tr '\n' ' ')"
          else
            if grep -nE '\b(Admitted|admit|Axiom|Parameter|Hypothesis)\b' "$v" >/dev/null; then
              record FAIL "Coq $name" "文件中出现 Admitted/admit/Axiom"
            else
              n="$(wc -l <"$chk/theorems.txt" | tr -d ' ')"
              record PASS "Coq $name" "编译通过，$n 条定理无公理依赖"
            fi
          fi
        else
          record FAIL "Coq $name" "Print Assumptions 检查失败"
        fi
        rm -rf "$chk"
      else
        record FAIL "Coq $name" "未找到顶层定理"
      fi
    else
      record FAIL "Coq $name" "编译失败：$(tail -3 "$log" | tr '\n' ' ')"
    fi
    rm -f "$log"
  done
fi
echo

# ---------------------------------------------------------------- TLA+
echo "${BOLD}[2/4] TLA+ 模型检查${OFF}"
TLA_JAR=""
for cand in "$FORMAL/../tla2tools.jar" /opt/formal/tla2tools.jar "$FORMAL/tla2tools.jar" /tmp/tla2tools.jar; do
  [[ -f "$cand" ]] && { TLA_JAR="$cand"; break; }
done
if [[ -z "$TLA_JAR" ]]; then
  if need java "TLA+ 工具链"; then
    record SKIP "TLA+ 模型检查" "找不到 tla2tools.jar"
  fi
elif ! command -v java >/dev/null 2>&1; then
  record SKIP "TLA+ 模型检查" "缺少 java"
else
  for tla in "$TLA_DIR"/*.tla; do
    [[ -e "$tla" ]] || continue
    mod="$(basename "$tla" .tla)"
    log="$(mktemp)"
    meta="/tmp/tlc-$$-$mod"
    mkdir -p "$meta"
    cfg="$TLA_DIR/$mod.cfg"
    cfgargs=()
    [[ -f "$cfg" ]] && cfgargs=(-config "$mod.cfg")
    if (cd "$TLA_DIR" && java -cp "$TLA_JAR" tlc2.TLC -deadlock "${cfgargs[@]}" -metadir "$meta" "$mod") >"$log" 2>&1; then
      if grep -q "No error has been found" "$log"; then
        states="$(grep -oE '[0-9,]+ distinct states' "$log" | head -1)"
        record PASS "TLA $mod" "TLC 通过（$states）"
      else
        record FAIL "TLA $mod" "TLC 未报告无错误"
      fi
    else
      record FAIL "TLA $mod" "TLC 失败：$(grep -E 'Error|error:' "$log" | head -2 | tr '\n' ' ')"
    fi
    rm -f "$log"
    rm -rf "$meta"
  done
fi
echo

# ---------------------------------------------------------------- harness
echo "${BOLD}[3/4] 实现对照（Go ↔ Coq 性质）${OFF}"
if need go "Go 工具链"; then
  for h in "$HARNESS"/segments "$HARNESS"/paths; do
    [[ -d "$h" ]] || continue
    nm="$(basename "$h")"
    log="$(mktemp)"
    if (cd "$ROOT" && go run "./formal/harness/$nm") >"$log" 2>&1; then
      record PASS "harness $nm" "$(grep -oE 'OK: .*' "$log" | head -1 || echo '通过')"
    else
      record FAIL "harness $nm" "$(grep -oE 'FAIL: .*' "$log" | head -1 || echo '运行失败')"
    fi
    rm -f "$log"
  done
fi
echo

# ---------------------------------------------------------------- 差分
echo "${BOLD}[4/4] 差分测试（Go ↔ Python ↔ Z3）${OFF}"
DIFF="$HARNESS/range"
if [[ -f "$DIFF/run_diff.py" ]]; then
  log="$(mktemp)"
  if (cd "$DIFF" && python3 run_diff.py) >"$log" 2>&1; then
    record PASS "差分 Content-Range" "$(grep -oE '[0-9]+ vectors, [0-9]+ mismatches' "$log" | head -1 || echo '通过')"
  else
    record FAIL "差分 Content-Range" "$(tail -3 "$log" | tr '\n' ' ')"
  fi
  rm -f "$log"
else
  record SKIP "差分 Content-Range" "未找到 $DIFF/run_diff.py"
fi
if [[ -f "$FORMAL/tools/range_diff.smt2" ]] && command -v z3 >/dev/null 2>&1; then
  log="$(mktemp)"
  if z3 "$FORMAL/tools/range_diff.smt2" >"$log" 2>&1; then
    if grep -q "unsat" "$log"; then
      record PASS "Z3 差分等价性" "模型判定与规格恒等（unsat）"
    else
      record FAIL "Z3 差分等价性" "未得到 unsat：$(tail -2 "$log" | tr '\n' ' ')"
    fi
  else
    record FAIL "Z3 差分等价性" "z3 执行失败"
  fi
  rm -f "$log"
fi
echo

# ---------------------------------------------------------------- 汇总
echo "${BOLD}══ 汇总 ══${OFF}"
for r in "${RESULTS[@]}"; do echo "  $r"; done
echo
echo "  通过 $PASS · 失败 $FAIL · 跳过 $SKIP"
[[ $FAIL -eq 0 ]] || exit 1
exit 0
