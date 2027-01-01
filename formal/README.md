# 内核形式化验证套件（formal/）

> 本目录是 `tts-kernel` 的**形式化验证层**：用机器检查的证明与模型，
> 把内核里"容易改坏、且改坏后果严重"的几块核心逻辑钉死。
>
> 目标不是"给代码写注释"，而是让**规格与实现分离、且两者都必须通过检查**：
> Coq/TLA+ 描述"应该是什么"，Go harness 在真实实现上检验"是不是"。

---

## 目录结构

```
formal/
├── README.md            ← 本文件
├── run-all.sh           ← 一键跑完全部验证（CI 与本地共用）
├── coq/                 ← Coq 8.18 证明（可执行、无公理依赖）
│   ├── Segments.v         分片规划 PlanSegments
│   ├── PathSafety.v       路径安全 SafeSubDir / safeRelJoin / allow-dir
│   └── Range.v            Content-Range 解析与区间校验
├── tla/                 ← TLA+ 规范（TLC 模型检查）
│   ├── SegmentDispatch.tla 分片并发调度（claim/steal/write/finish）
│   ├── FileCommit.tla      .part → final 提交协议（close-before-rename）
│   ├── TaskLifecycle.tla   任务生命周期 + NDJSON rid 回显
│   └── ARPCAuth.tla        aria2 RPC 鉴权判定表
├── harness/             ← 实现对照（Go）与差分测试
│   ├── segments/main.go    Coq 定理 ↔ engine.PlanSegments 穷举对照
│   ├── paths/main.go       Coq 定理 ↔ 路径安全实现对照
│   └── range/              Content-Range 差分（Go ↔ Python ↔ Z3）
└── tools/
    └── range_diff.smt2   Z3 差分等价性证明
```

---

## 三层验证结构

| 层 | 工具 | 验证的是什么 | 失败意味着 |
|---|---|---|---|
| **证明** | Coq 8.18 | 规格性质在**所有**输入下成立 | 规格本身有洞 |
| **模型检查** | TLA+ / TLC | 并发协议在**所有可达状态**下成立 | 协议有竞态或死锁 |
| **实现对照** | Go harness / 差分 | 真实实现满足证明里陈述的性质 | **规格与实现漂移** |

三层互补：Coq 穷尽但只管单线程纯函数；TLA+ 管并发但不保证对应实现；
harness 把两者钉在真实代码上。

---

## 1. Coq 证明

```bash
cd formal/coq
coqc -Q . "" Segments.v     # 编译
```

**硬性要求**（由 `formal/run-all.sh` 与 CI 自动检查）：

1. 无 `Admitted` / `admit` / `Axiom` / `Parameter` / `Hypothesis`；
2. 每条定理 `Print Assumptions` 输出 `Closed under the global context`
   （即证明只依赖 Coq 内核，没有偷偷引入公理）。

### 证明内容

**`Segments.v` — 分片规划（对应 `internal/engine/segment.go`）**

`PlanSegments(total, connections, minSeg)` 把文件切成若干字节区间。
证明陈述：

- `plan_none`：total ≤ 0 时不产生分片
- `plan_count_pos` / `plan_count_le_conn` / `plan_count_le_total`：段数 ≥ 1，且不超过钳位后的连接数（≤ 64）与文件长度
- `plan_count_mul_minseg_le`：total ≥ minSeg 时 `段数 × minSeg ≤ total`
- `plan_base_ge1` / `plan_base_mul_le` / `plan_base_ge_minseg`：每段非空、不越界、且不短于最小分片
- `plan_tiles`：分片**首尾相接、无缝无叠**地铺满 `[0, total)`
- `plan_length`：各段长度之和 = total（字节不重不漏）
- `plan_cover` / `plan_disjoint` / `plan_within` / `plan_last_segment`：覆盖性、互斥性、越界检查

**`PathSafety.v` — 路径安全（对应 `internal/engine/paths.go`）**

- `safeRelJoin` 成功 ⇒ 拼接结果的分量全部安全（无 `..`、无分隔符逃逸）
- `safeRelJoin` 失败 ⇔ 输入含 `..` 或非法分量
- `SafeSubDir` 成功 ⇒ 结果必在 base 之内
- `PathWithinRoot` 的充要刻画：目标在 root 内 ⟺ 相对分量不以 `..` 开头
- `CheckAllowedDir`：**白名单非空时，落在任何 root 之外的目录必被拒**
- `sanitizeName` 清洗后不含路径分隔符、控制字符与 Windows 保留名

**`Range.v` — Content-Range（对应 `internal/engine/segment.go`）**

- 解析成功 ⇒ `start ≤ end`；total > 0 时 `end < total`
- `ValidateRange` 三条拒绝条件与规格等价
- **安全性质**：服务端谎报越界区间时，`ValidateRange` 必须报错
  （内核绝不会写出请求范围之外的字节）

---

## 2. TLA+ 模型检查

```bash
cd formal/tla
java -cp /opt/formal/tla2tools.jar tlc2.TLC -deadlock SegmentDispatch
```

| 规范 | 建模的行为 | 关键不变式 |
|---|---|---|
| `SegmentDispatch.tla` | claim / write / **steal**（慢连接被窃取一半）/ finish / exit | 区间互斥、覆盖完整、写入互斥、完成即释放、完成不超写、分段数 ≤ 64 |
| `FileCommit.tla` | `.part` 写入 → close → rename → final | rename 只在 close 之后；**不存在 part 与 final 同时可见**；失败可恢复；终态稳定 |
| `TaskLifecycle.tla` | NDJSON 请求 → 响应；idle/running/done/failed | **rid 不串台**、同 rid 只回一次、终态互斥且不可变、终态后不再接新分片 |
| `ARPCAuth.tla` | aria2 RPC 的 origin / Sec-Fetch-Site / Host / jsoncallback / token 五道闸 | cross-site 一律拒、非回环 Origin 一律拒、**Host 只拦不放**、secret 为空时只允许回环、fail-closed |

---

## 3. 实现对照与差分

```bash
go run ./formal/harness/segments   # Coq 定理 ↔ engine.PlanSegments
go run ./formal/harness/paths      # Coq 定理 ↔ 路径安全实现
cd formal/harness/range && python3 run_diff.py   # Go ↔ Python ↔ Z3
z3 formal/tools/range_diff.smt2    # SMT 层的判定等价性
```

harness 把 Coq 的每条定理翻译成一条可执行断言，在真实实现上跑边界与穷举输入；
差分测试则用三套独立实现（Go 源码镜像 / Python 参考实现 / Z3 公式）
对同一批边界向量给出判定，任何一方不一致都会被抓住。

---

## 4. 一键运行

```bash
./formal/run-all.sh            # 缺少工具则跳过对应部分
./formal/run-all.sh --strict   # 缺少任何必需工具即失败（CI 用）
```

输出形如：

```
PASS  Coq Segments — 编译通过，36 条定理无公理依赖
PASS  Coq PathSafety — 编译通过，38 条定理无公理依赖
PASS  TLA SegmentDispatch — TLC 通过（… distinct states）
PASS  harness segments — OK: 10500 组输入全部满足 Coq 证明的全部不变式
PASS  harness paths — OK: 29 组路径用例全部满足 Coq 证明的不变式
PASS  差分 Content-Range — 760 vectors, 0 mismatches
PASS  Z3 差分等价性 — 模型判定与规格恒等（unsat）

  通过 11 · 失败 0 · 跳过 0
```

---

## 5. CI

`.github/workflows/formal.yml` 四个作业：

| 作业 | 内容 |
|---|---|
| `coq` | 编译全部 .v、逐定理 `Print Assumptions`、禁止 Admitted/admit/Axiom |
| `tla` | TLC 跑全部 .tla，必须 "No error has been found" |
| `harness` | Go 实现对照 + Content-Range 差分 + Z3 等价性 |
| `suite` | 依赖前三个全绿后跑 `run-all.sh --strict` |

`internal/**` 或 `formal/**` 变更时自动触发。

---

## 6. 约定

- **证明文件不放公理**：任何 `Axiom`/`Parameter` 都会让 CI 变红；
  需要假设时把假设写成定理的前提（`forall ..., hypothesis -> conclusion`）。
- **证明与实现分工**：Coq/TLA+ 只描述**行为与性质**，不描述 Go 的具体数据结构；
  对应关系写在每个文件的头部注释里（注明源码文件与行号）。
- **harness 必须真实调用实现**：不能把逻辑复制一份到 harness 里再自我验证——
  harness 调 `engine.PlanSegments` 等真实导出函数，否则证明与实现的绑定是假的。
- **新增模块三步走**：写 `.v`/`.tla` → 在 `run-all.sh` 的对应段自动被发现 →
  若有对应 Go 实现，补一个 harness 对照。
