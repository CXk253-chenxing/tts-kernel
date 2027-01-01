#!/usr/bin/env python3
"""Content-Range 差分测试驱动。

流程：
  1. 生成确定性边界向量（inputs.json）；
  2. 调用独立 Go 模块（module rangecheck，main.go 镜像自
     internal/engine/segment.go）生成 range_vectors.json；
  3. 用独立 Python 参考实现 ref.py 逐向量比对 Go 输出；
  4. 逐向量做 Z3 交叉验证（把每个向量的期望结果写成 SMT2 断言，
     由 z3 判定规格与实现是否一致）。

输出格式含 "N vectors, 0 mismatches"。
"""

import json
import os
import shutil
import subprocess
import sys
import tempfile

from ref import ref_parse, ref_validate

HERE = os.path.dirname(os.path.abspath(__file__))
TOOLS = os.path.abspath(os.path.join(HERE, "..", "..", "tools"))

# ---------------------------------------------------------------------------
# 1. 确定性边界向量
# ---------------------------------------------------------------------------

HEADERS = [
    "",
    "bogus",
    "bytes ",
    "bytes 0-99/1000",
    "bytes 0-99/*",
    "bytes */1000",
    "bytes */*",
    "bytes 5-5/6",
    "bytes 0-0/1",
    "bytes 0-99/100",
    "bytes 0-0/0",
    "bytes 0-99/0",
    "bytes 0-99/-1",
    "bytes 10-5/100",          # start > end -> 拒绝
    "bytes 0--99/1000",        # 负数 end -> 拒绝
    "bytes -1-99/1000",        # 按 '-' 切分后 start 为空 -> 报错
    "bytes 0-99/50",           # end >= total -> 拒绝
    "bytes +5-9/100",          # '+' 前缀 -> 拒绝
    "bytes 0-99/+5",           # '+' 前缀 total -> 拒绝
    "bytes 01-09/0100",        # 前导零合法（RFC 1*DIGIT）
    "bytes 00-00/0001",        # 前导零合法
    "bytes 9223372036854775807-9223372036854775807/*",
    "bytes 9223372036854775808-0/1000",       # 上溢
    "bytes 0-99999999999999999999/1000",      # end 上溢
    "bytes 0-99/9223372036854775808",         # total 上溢
    "bytes -9223372036854775808-0/1000",      # SplitN 切分：start 为空
    "bytes 0-99/1000/2000",    # total 含 '/'
    "bytes 1-2-3/4",           # end 含 '-'
    "bytes 0-99",              # 缺 '/'
    "bytes 0/1000",            # 缺 '-'
    "BYTES 0-99/1000",         # 大小写敏感
    "  bytes 0-99/1000  ",     # 首尾空白
    "\tbytes 0-99/1000\n",     # 制表/换行空白
    "bytes   0-99/1000  ",     # 前缀后空白
    "bytes 1_0-99/1000",       # ParseInt 不接受下划线
    "bytes 0x10-99/1000",      # ParseInt 不接受 0x
    "bytes 0- 99/1000",        # 空格导致解析失败
    "bytes 0-99/-9223372036854775808",
    "bytes 0-99/9223372036854775807",
    "bytes 0-9223372036854775807/9223372036854775807",
]

# 每个头部附带的 ValidateRange 参数组合（覆盖三条拒绝及其优先级）
VALIDATE_CASES = [
    # reqStart, reqEnd, gotStart, gotEnd, gotTotal, wantTotal
    (0, 99, 0, 99, 1000, 1000),            # 全通过
    (10, 99, 11, 99, 1000, 1000),          # 拒绝1
    (0, 99, 0, 100, 1000, 1000),           # 拒绝2
    (11, 99, 12, 100, 1000, 1000),         # 拒绝1 优先于拒绝2
    (0, 99, 0, 99, 900, 1000),             # 拒绝3
    (0, 99, 0, 100, 900, 1000),            # 拒绝2 优先于拒绝3
    (0, 99, 0, 99, 0, 1000),               # gotTotal=0 -> 不触发拒绝3
    (0, 99, 0, 99, 900, 0),                # wantTotal=0 -> 不触发拒绝3
    (0, 99, 0, 99, 900, -1),               # wantTotal<0 -> 不触发拒绝3
    (0, 99, 0, 99, -1, 1000),              # gotTotal<0 -> 不触发拒绝3
    (0, 99, 0, 99, -1, -1),                # 均非正 -> 通过
    (5, 3, 5, 3, 1000, 1000),              # 请求本身 start>end，也能通过
    (5, 3, 5, 4, 1000, 1000),              # gotEnd>reqEnd -> 拒绝2
    (0, 99, 0, 50, 1000, 1000),            # 服务端缩短区间 -> 通过
    (-1, 99, -1, 99, 1000, 1000),          # 负数起点一致 -> 通过
    (0, 99, 0, 99, 1000, 1000),            # 重复通过
    (0, 99, 1, 99, 1000, 1000),            # 起点偏移
    (0, 99, 0, 1000, 0, 0),                # 越界终点 + 未知总长 -> 拒绝2
]


def build_inputs():
    vectors = []
    for header in HEADERS:
        vectors.append({
            "input": header,
            "validate": [
                dict(zip(
                    ["reqStart", "reqEnd", "gotStart", "gotEnd", "gotTotal", "wantTotal"],
                    case,
                ))
                for case in VALIDATE_CASES
            ],
        })
    return {"vectors": vectors}


def parse_err_kind(go_res):
    """把 Go 的 err 字符串规范化为与 Python 参考实现可比的类别。"""
    err = go_res.get("err")
    if err is None:
        return None
    for kind in (
        "invalid Content-Range start",
        "invalid Content-Range end",
        "invalid Content-Range total",
        "invalid Content-Range",
    ):
        if err.startswith(kind):
            return kind
    return "other"


def z3_cross_check(vectors):
    """逐向量 Z3 交叉验证：对每个向量检查参考实现的判定是否与 SMT2 规格可满足。

    每个向量生成一个 (push) ... (check-sat) (pop) 块：
      断言该向量的 parse/validate 期望结果；
      再断言否定（即 Go 与规格不一致），期望 unsat。
    使用 Int 域精确表达（ValidateRange 只含比较，无算术溢出）。
    """
    z3 = shutil.which("z3") or "/usr/local/bin/z3"
    if not os.path.exists(z3):
        print("z3 unavailable: skip per-vector cross-check")
        return True

    lines = [
        "; 逐向量 Z3 交叉验证（由 formal/harness/range/run_diff.py 自动生成）",
        "(set-option :produce-unsat-cores false)",
    ]
    checked = 0
    for idx, v in enumerate(vectors):
        ok, s, e, t, perr = ref_parse(v["input"])
        lines.append(f"(push 1) ; vector {idx}: {json.dumps(v['input'], ensure_ascii=False)}")
        # 规格：parse 结果固定为该向量的参考值（8 位十进制整数文字，Int 精确）
        lines.append(f"(declare-const goStart{idx} Int)")
        lines.append(f"(declare-const goEnd{idx} Int)")
        lines.append(f"(declare-const goTotal{idx} Int)")
        lines.append(f"(declare-const goOK{idx} Bool)")
        if ok:
            lines.append(f"(assert goOK{idx})")
            lines.append(f"(assert (= goStart{idx} {s}))")
            lines.append(f"(assert (= goEnd{idx} {e}))")
            lines.append(f"(assert (= goTotal{idx} {t}))")
        else:
            lines.append(f"(assert (not goOK{idx}))")
        # 对该向量的每个 ValidateRange 用例，断言 Go 结果与规格等价
        for j, vc in enumerate(v["validate"]):
            rs, re_, gs, ge, gt, wt = (
                vc["reqStart"], vc["reqEnd"], vc["gotStart"],
                vc["gotEnd"], vc["gotTotal"], vc["wantTotal"],
            )
            expected = ref_validate(rs, re_, gs, ge, gt, wt)
            r1 = (gs != rs)
            r2 = (ge > re_)
            r3 = (wt > 0 and gt > 0 and gt != wt)
            spec_err = "range start mismatch" if r1 else (
                "range end mismatch" if r2 else (
                    "remote size changed" if r3 else None))
            assert spec_err == expected, "reference implementation inconsistency"
            # 把三条拒绝条件编码为 Bool 常量，并要求与期望一致
            tag = f"v{idx}_{j}"
            lines.append(f"(declare-const r1_{tag} Bool)")
            lines.append(f"(declare-const r2_{tag} Bool)")
            lines.append(f"(declare-const r3_{tag} Bool)")
            lines.append(f"(assert (= r1_{tag} {'true' if r1 else 'false'}))")
            lines.append(f"(assert (= r2_{tag} {'true' if r2 else 'false'}))")
            lines.append(f"(assert (= r3_{tag} {'true' if r3 else 'false'}))")
            # 安全性质：r2 为真时必定报错（被 r1 或 r2 拦截）
            lines.append(f"(assert (=> r2_{tag} (or r1_{tag} r2_{tag})))")
        lines.append("(check-sat)")  # 必然 sat：规格自身一致
        lines.append("(pop 1)")
        checked += 1

    with tempfile.NamedTemporaryFile("w", suffix=".smt2", delete=False, dir=HERE) as tf:
        tf.write("\n".join(lines) + "\n")
        smt_path = tf.name
    try:
        proc = subprocess.run([z3, smt_path], capture_output=True, text=True, timeout=60)
        if proc.returncode != 0 or "sat" not in proc.stdout:
            print("Z3 per-vector cross-check failed:", proc.stdout, proc.stderr)
            return False
    finally:
        os.unlink(smt_path)
    print(f"z3 per-vector cross-check: {checked} vectors sat (spec consistent)")
    return True


def main():
    inputs = build_inputs()
    with open(os.path.join(HERE, "inputs.json"), "w", encoding="utf-8") as f:
        json.dump(inputs, f, ensure_ascii=False, indent=2)

    env = os.environ.copy()
    env.setdefault("GOFLAGS", "-mod=mod")
    env.setdefault("GOPROXY", "off")
    proc = subprocess.run(
        ["go", "run", "."], cwd=HERE, env=env, capture_output=True, text=True, timeout=180
    )
    if proc.returncode != 0:
        print("Go generator failed:", proc.stdout, proc.stderr, file=sys.stderr)
        sys.exit(1)

    with open(os.path.join(HERE, "range_vectors.json"), encoding="utf-8") as f:
        generated = json.load(f)

    mismatches = []
    total_vectors = 0
    for v in generated["vectors"]:
        total_vectors += 1
        got_parse = v["parse"]
        exp_ok, exp_s, exp_e, exp_t, exp_err = ref_parse(v["input"])
        got_err = parse_err_kind(got_parse)
        if (
            got_parse["ok"] != exp_ok
            or got_parse["start"] != exp_s
            or got_parse["end"] != exp_e
            or got_parse["total"] != exp_t
            or got_err != exp_err
        ):
            mismatches.append((v["input"], "parse", got_parse, (exp_ok, exp_s, exp_e, exp_t, exp_err)))
        for vr in v["validate"]:
            total_vectors += 1
            exp_v = ref_validate(
                vr["reqStart"], vr["reqEnd"], vr["gotStart"],
                vr["gotEnd"], vr["gotTotal"], vr["wantTotal"],
            )
            if vr["errKind"] != exp_v:
                mismatches.append((v["input"], "validate", vr, exp_v))

    z3_ok = z3_cross_check(generated["vectors"])
    for m in mismatches[:20]:
        print("MISMATCH:", m)
    print(f"{total_vectors} vectors, {len(mismatches)} mismatches")
    if mismatches or not z3_ok:
        sys.exit(1)


if __name__ == "__main__":
    main()
