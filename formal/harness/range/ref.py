"""独立 Python 参考实现：Content-Range 解析与区间校验的规格模型。

不复用 Go 代码；用正则与整数运算独立刻画 ParseContentRange / ValidateRange
的分支结构与 int64 边界。用于与 Go 生成器输出 (range_vectors.json) 比对。
"""

import re

INT64_MAX = 2 ** 63 - 1

UINT_RE = re.compile(r"[0-9]+")


def ref_parse_uint(text):
    """镜像 Go parseRangeUint：只接受 ASCII 数字，拒绝 +/- 符号，溢出 int64 失败。"""
    if not UINT_RE.fullmatch(text):
        return None
    value = int(text, 10)
    if value > INT64_MAX:
        return None
    return value


def ref_parse(v):
    """返回 (ok, start, end, total, err_kind)。"""
    s = v.strip()
    if not s.startswith("bytes "):
        return False, 0, 0, 0, "invalid Content-Range"
    s = s[len("bytes "):].strip()
    if "/" not in s:
        return False, 0, 0, 0, "invalid Content-Range"
    range_part, total_part = s.split("/", 1)

    if range_part == "*":
        # "bytes */total" 是 416 的 unsatisfied-range，不是 206 的部分区间
        return False, 0, 0, 0, "invalid Content-Range"
    if "-" not in range_part:
        return False, 0, 0, 0, "invalid Content-Range"
    a, b = range_part.split("-", 1)
    start = ref_parse_uint(a)
    if start is None:
        return False, 0, 0, 0, "invalid Content-Range start"
    end = ref_parse_uint(b)
    if end is None:
        return False, 0, 0, 0, "invalid Content-Range end"
    if start > end:
        return False, 0, 0, 0, "invalid Content-Range"

    if total_part == "*":
        # 未知总长：total=0；合法 total 必 > 0，所以 0 无歧义
        return True, start, end, 0, None
    total = ref_parse_uint(total_part)
    if total is None:
        return False, 0, 0, 0, "invalid Content-Range total"
    if total <= 0:
        return False, 0, 0, 0, "invalid Content-Range total"
    if end >= total:
        return False, 0, 0, 0, "invalid Content-Range"

    return True, start, end, total, None


def ref_validate(req_start, req_end, got_start, got_end, got_total, want_total):
    """返回错误类别字符串，通过则为 None。"""
    if got_start != req_start:
        return "range start mismatch"
    if got_end > req_end:
        return "range end mismatch"
    if want_total > 0 and got_total > 0 and got_total != want_total:
        return "remote size changed"
    return None
