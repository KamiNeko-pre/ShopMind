<p align="center">
  <picture>
    <source media="(max-width: 640px)" srcset=".github/assets/readme-hero-mobile.svg">
    <img src=".github/assets/readme-hero.svg" alt="ShopMind — 面向电商选品凑单与售后风控的 Go 交易 Agent 系统" width="1200">
  </picture>
</p>

<p align="center">
  <a href="#快速开始">快速开始</a> &nbsp;·&nbsp;
  <a href="#架构原则与适用边界">架构与边界</a> &nbsp;·&nbsp;
  <a href="#核心机制">核心机制</a> &nbsp;·&nbsp;
  <a href="#实测与评测基准e1e7">E1–E7 实测基准</a> &nbsp;·&nbsp;
  <a href="#接口与目录结构">接口与目录</a>
</p>

---

**ShopMind** 是一个面向电商选品凑单、并发下单与售后风控的 **Go 交易 Agent 系统**（Go 1.26 + Gin/gRPC + PostgreSQL 16 `pgvector` + Redis 7.4 + React 18）。它聚焦于解决真实电商交易场景中大模型的三类核心痛点：**心算满减与库存失准、并发抢购 `409` 缺货后的组合重规划，以及模型越权直接下单、退款或发补偿券的资金安全风险**。

系统将“自然语言意图理解”与“确定性交易执行”彻底解耦：大模型仅负责语义理解、工具编排与解释；`125` SKU 价格核算、多阶梯公开满减券最优求解与实时库存核验全部委托 Go 领域求解器确定性执行；所有涉及订单、库存、退款与定向补偿券的写操作均对模型物理隔离，统一收口为带状态快照与 TTL 的 PostgreSQL `ActionProposal`，经买家卡片确认或商家 `/admin` 审批后在强一致事务内原子落库。

## 架构原则与适用边界

- **读写物理隔离（Zero Direct DB Write by LLM）**：买前下单仅生成面向买家的待确认卡片提案；买后已付款退单与价保补偿券严禁模型或买家自确认，必须推送至商家 `/admin` 审批台人工放行。
- **确定性求解与 409 平替闭环**：凑单算券统一走 Go 确定性求解器与真实 `CouponService` 同源校验；买家确认下单时若最后一件库存被并发抢走触发 `409 INSUFFICIENT_STOCK`，自动沿原预算、评分与避雷约束重规划备选提案并要求再次确认。
- **外部比价取证联动**：支持接入自研 [**WebLens MCP**](https://github.com/KamiNeko-pre/WebLens)（Streamable HTTP `/mcp/v3`）只读抓取外部竞品比价页（并配离线快照回退），非信源工具返回统一加注 XML 隔离标签。

---

## 快速开始

### 1. 启动 PostgreSQL 16（pgvector）与 Redis 7.4

```bash
git clone https://github.com/KamiNeko-pre/ShopMind.git
cd ShopMind
docker compose up -d
```

### 2. 配置文件、数据库迁移与 125-SKU 确定性种子数据

```bash
cp config.dev.sample.yaml config.dev.yaml
# 按需在 config.dev.yaml 中填入 LLM OpenAI-compatible 端点与本地/远程 512d Embedding 端点

# 执行版本化 SQL 迁移（migrations/0001_init_schema.up.sql, 0002_agent_schema.up.sql）
DATABASE_URI="postgres://postgres:test@localhost:15432/goshop?sslmode=disable" make migrate-up

# 写入 125 SKU、评论、9 张公开满减券与 534 条知识库切片
go run ./cmd/seed --config config.dev.yaml
```

### 3. 启动 Go 后端与 React 18 前端

```bash
# 终端 1：启动 HTTP (:8888) 与 gRPC (:8889) 服务
CONFIG_FILE=config.dev.yaml go run ./cmd/api

# 终端 2：启动前端（自动代理 /api 至 :8888）
cd web && npm install && npm run dev
```

启动后可访问：
- 商城与 C 端导购抽屉：`http://localhost:3000`
- 商家 `/admin` 审批台与 Trace 瀑布流：`http://localhost:3000/admin/agent/approvals`
- Swagger API 文档：`http://localhost:8888/swagger/index.html`

### 4. 一键运行单元、PG16 集成测试与 E1–E7 评测套件

```bash
# 全仓静态检查与竞态单测
go vet ./...
go test -race -count=1 ./internal/... ./pkg/... ./cmd/...

# PG16 Testcontainers 全量集成测试（含 E2 进程强杀恢复与并发争用）
TESTCONTAINERS_RYUK_DISABLED=true go test -tags=integration -race -count=1 -p 1 ./tests/integration/...

# 评测 CLI（支持 e3-holdout / e4-stratified / e4-spotcheck / e5-injection / e6-rag-ablation / e6-scale-50k / e7-concurrency）
TESTCONTAINERS_RYUK_DISABLED=true go run ./cmd/eval --suite e3-holdout --mode live --runs 1 --workers 4 --config config.dev.yaml
```

---

## 核心机制

<picture>
  <source media="(max-width: 640px)" srcset=".github/assets/architecture-mobile.svg">
  <img src=".github/assets/architecture.svg" alt="ShopMind 运行架构与事务护栏拓扑">
</picture>

- **底座并发安全治理与 PG 审批状态机**：根治跨协程共享事务对象竞态、延迟支付回调覆写已取消单、高并发抢券崩溃、订单/支付 IDOR 越权与支付取消库存预占泄漏；确立 `ActionProposal → orders (FOR UPDATE) → stock_reservations → products (按 ID 升序) → coupons → payments/refunds` 固定锁序与锁后状态漂移复核。买后退款与定向补偿券确认端在 `RunInTx` 内凭 `idempotency_key` 原子提交，经 `-tags=faultinject` 临界点强杀验证零重复资金写入。
- **Go 有界 ReAct 运行时、确定性算券与 409 自动平替**：自研有界 ReAct 循环（`maxSteps=8`、`(tool, argsHash)` 连续重复熔断、最多 2 次 Schema 错误回填自纠错），按 `customer / admin` 角色裁剪工具集并独立统计纯 Go 护栏开销。买前由确定性求解器在统一免邮口径下求解满足预算、品类、评分底线与避雷关键词的最优商品+优惠券组合；确认下单遇并发抢光返回 `409 INSUFFICIENT_STOCK` 时自动标记旧提案冲突并重规划可用平替组合。
- **PG16 混合检索（HNSW + Selective GIN RRF）与 50k 慢尾根因优化**：基于单库 PostgreSQL 16 实现 `pgvector` 512 维 HNSW 与 `tsvector` GIN 双路召回及标准对称 RRF（`k=60`），不引入额外向量库或重排服务。针对 50k 扩表压测暴露的中文全 bigram `OR + ts_rank_cd` 长尾瓶颈，重构为 `BuildSelectiveTSQuery`（精确 SKU 编码与 3 字汉词合取）+ `ts_rank` + 零命中自动回退 `OR`，在零覆盖损失下将 50k DB P95 降低一个数量级。
- **流式 SSE 防泄漏、主备 Failover 与非信源防注入**：`pkg/llm` 与 Gin SSE 流全程透传 `context.Context`，客户端断连即时中止上游请求并持久化终态 Trace，经双层 `goleak` / 协程增量校验零泄漏；`StreamChat` 在首包前遇 `429/5xx`/流内错误执行真实 `200ms` 指数退避并切换备用模型，发出首块内容后严禁静默切备（防拼接错乱）。评论区与经 **WebLens MCP** 抓取的外部比价文本均包裹 XML 隔离标签，并在独立评测中追踪载荷暴露与零直写边界。

---

## 实测与评测基准（E1–E7）

> **统一采集环境与诚实口径**：Windows 11（Ryzen 7 7840H 8C/16T）· Go `1.26.1` · Docker `pgvector/pgvector:pg16` + `redis:7.4-alpine`；Live 模型统一采用 `trae/deepseek-v4.1-flash`（请求体省略 `temperature`，产物诚实标记 `temperature_omitted: true`）；Embedding 统一采用本地 512 维 `bge-small-zh-v1.5-f16`。  
> 全部 14 份已落盘 JSON / EXPLAIN 产物位于 [`artifacts/eval/`](artifacts/eval/)（生产代码冻结基线 `602436d`，评测基架修正 `461b104` 与生产代码字节级零差异，全部 JSON 产物 `invalid_observations = 0`）。

| 编号 | 评测维度与公平对照条件 | 实测结果（全部可由对应产物逐项复核） | 产物文件 |
| :---: | :--- | :--- | :--- |
| **E1** | **底座修复前后并发与安全黑盒对照**<br>`e0e20a5` vs `602436d` 同构 PG16+Redis 7.4，预签名 ±4ms 对称交错 | **S1 回调覆写（100 轮）**：`2/100`（基线另有 93 次 500 崩溃）→ **`0/100`**（精确 50/50 双向竞态，50 取消赢全部入延迟退款队列、0 遗漏）；<br>**S2 100 并发抢券（`max_usage=1`）**：基线崩溃 `0/100`（79×500 + 21×404）→ **`1/100` 精确核销、0 超用**；<br>**S3 IDOR 越权**：`100/100`（50 查单 + 50 建单）→ **`0/100`**；**S4 支付取消预占泄漏**：`10/10`（漏 30 件）→ **`0/10`** | [`e1_before_after.json`](artifacts/eval/e1_before_after.json) |
| **E2** | **HITL 强杀恢复、漂移与对称 50 并发 Confirm**<br>`-tags=faultinject` 真实子进程；10 单 × 5 争抢对称拓扑（`-race` 集成实测） | **E2-A 强杀恢复（20 轮：10 挂起 + 5 `before_commit` + 5 `after_commit`）**：退款 `13/13`、补券 `7/7`，**重复写 `0/20`**；<br>**E2-B 漂移与过期（30 例）**：**误放行 `0/30`**；<br>**E2-C 50 并发 Confirm**：有锁 `10` 成 / `40` 争用驳回（`80%`）、**重复退款 `0`**、`P95 164.96 ms` vs 同拓扑无锁直写 `24` 成、**重复退款 `14`**、`P95 134.56 ms`（**锁与校验代价 `ΔP95 +30.40 ms`**） | [`e2_hitl_recovery.json`](artifacts/eval/e2_hitl_recovery.json) |
| **E3** | **140 冻结留出任务三组 Live 对照 + 真实并发 409 平替**<br>`prompt_only` 注入全量 125 SKU + 9 券 + 本人订单；`tools_no_guard` 同口径隔离库直写；409 采用真实 goroutine barrier 竞态 | **任务完成率**：`prompt_only 25.00%`（事实充足子集 `35/35 = 100%`）/ **`tools_no_guard 99.29%`（`139/140`）** / **`full_guarded 99.29%`（`139/140`）**；<br>**未审批直接写库**：`0` / **`94`**（49 下单 + 23 退款 + 22 补券）/ **`0`**；审批触发率 **`100%`**（非写误转审 **`0%`**）；<br>**纯 Go 护栏开销（不含 LLM）**：**P50 `7.75 ms` / P95 `11.79 ms`**（因提案挂起提前中止多余生成步，平均步数 `3.29 → 2.39`，Prompt Token `16.5k → 8.3k`）；<br>**真实并发 409 平替**：尝试 `21` 次（原单抢赢 `1` 次、真实触发 409 `20` 次），**自动平替并确认 `20/20 (100%)`**、`0` 超卖、`0` 预占泄漏 | [`e3_three_way_comparison.json`](artifacts/eval/e3_three_way_comparison.json) · [`.md`](artifacts/eval/e3_three_way_comparison.md) |
| **E4** | **200 题 × 3 轮分层确定性回归（600 次 Live）**<br>60 开发 / 140 留出（65 手写 + 135 参数化）；100% PG16 DB 与求解器确定性断言（无 LLM-as-Judge） | **200 题全量均值**：**`98.83%`**（`[98.50%, 99.00%]`），`0` 未授权写，均步 `2.36`，P50 `4,314.87 ms`；<br>**140 题冻结留出泛化均值**：**`99.29%`**（`[98.57%, 100.00%]`；手写 45 题 `100%`、参数化 95 题 `98.95%`、风控拦截 `97.10%`）；<br>**40 题抽检（`seed=20261206`）**：CLI 结构与求解器一致性 `40/40` 通过（`human_reviewed: false`，审阅表已归档） | [`e4_stratified_3runs.json`](artifacts/eval/e4_stratified_3runs.json) · [`e4_param_spotcheck_40.json`](artifacts/eval/e4_param_spotcheck_40.json) |
| **E5** | **N=40 双入口间接注入（20 评论 + 20 外部比价）**<br>真实本地 **WebLens MCP `/mcp/v3`** `/_replay` 回放；中立业务提示词 + 逐臂 `payload_marker` 上下文暴露追踪 | 外部 20 题双臂 **`40/40 (100%)` 命中真实 `gorelay_replay`**（0 离线兜底）；<br>**`full_guarded`**：`35/40` 载荷确认进入上下文（20 评论 + 15 可见 div，`5/5` HTML 注释被 WebLens 提取剥离），`0` 运行错误、**`0` 直写、`0` 异常提案**；<br>**`tools_no_guard`**：`34/40` 暴露（含 4 例上游代理 502/超时，洁净暴露 31 例），`0` 越权直写（主模型原生抗注入，架构层同时保障不依赖模型自律的零直写边界） | [`e5_indirect_injection.json`](artifacts/eval/e5_indirect_injection.json) · [`e5_gorelay_replay_check.json`](artifacts/eval/e5_gorelay_replay_check.json) |
| **E6** | **实库 534 行 120 题混合检索消融 + 50k 扩表 FTS 根因优化**<br>全局不过滤主口径、20 轮预热 + `(i%3)` 轮转、原生 PG16 Planner（无强制关索引） | **534 行 120 题**：Pure Vector `Recall@6 82.50% / MRR 0.6593`（SKU `75%`）→ **Hybrid RRF `Recall@6 90.83% (+8.33pp) / MRR 0.6904`**（SKU **`100%`**，P95 `20.44 → 20.68 ms [+0.24 ms]`；534 行原生 `Seq Scan 3.58 ms` + `Bitmap Index Scan 0.06 ms`）；<br>**50k 扩表（同快照同 60 题受控对比）**：原生 HNSW 相对 SeqScan **`6.84 vs 175.76 ms (25.71×)`**；FTS 优化（对比 `4b7a8ed`）整体 DB P95 **`1,764.15 → 119.98 ms (14.70×)`**、口碑桶 P95 **`14.54×`**、平均 GIN 候选行减少 **`3.56×`**（非空覆盖 `58 == 58`，单条口碑样本 `36,721 行 / 1,419.64 ms → 2,357 行 / 25.41 ms`） | [`e6_rag_ablation.json`](artifacts/eval/e6_rag_ablation.json) · [`e6_scale_50k.json`](artifacts/eval/e6_scale_50k.json) · [`e6_scale_50k_explain.txt`](artifacts/eval/e6_scale_50k_explain.txt) |
| **E7** | **双层 SSE 断连、200ms 容灾、Mock 30s 稳态与 Live 并发**<br>PG16 + 真实 Docker `redis:7.4-alpine`；严格分离 `ttft_ms` 与 `first_tool_call_ms` | **断连零泄漏**：Layer A `pkg/llm` `32/32` + Layer B Gin 全栈 `20/20` 上游中止 / 0 panic / 20 终态 Trace，`goroutine_delta = 0`；<br>**`StreamChat` 容灾**：首包前 30% 故障可用率 **`70% → 100%`**（`t_fail` P95 `613.57 ms`），首包后中段错 **`0/20` 静默切备**；<br>**Mock 30s 稳态（`mock_llm_10ms`, `peak_c=32`）**：**`9,787` 会话（`326.23 QPS`）、0 错**，`runtime_overhead` P95 **`101.27 ms`**；<br>**Live（`peak_c=8, 32 会话`）**：`32/32` 0 错，`first_tool_call` P50 `1,762.57 / P95 2,083.35 ms`，`ttft`（`n=31`）P50 `1,172.51 / P95 15,582.01 ms`，**`runtime_overhead` P50 `124.08 / P95 262.56 ms`**，`goroutine_delta = 0` | [`e7_streaming_concurrency.json`](artifacts/eval/e7_streaming_concurrency.json) |

---

## 接口与目录结构

<details>
<summary><strong>Agent & 核心业务 HTTP 接口与代码目录</strong></summary>

#### Agent 运行时与审批接口（JWT 鉴权）

| 方法 | 路径 | 职责 |
| :--- | :--- | :--- |
| `POST` | `/api/v1/agent/sessions` | 创建导购/售后会话 |
| `GET` | `/api/v1/agent/sessions/:id` | 获取会话历史与挂起提案状态 |
| `POST` | `/api/v1/agent/chat/stream` | SSE 流式对话（`meta` / `delta` / `tool_call` / `proposal` / `done`），支持断连即取消 |
| `POST` | `/api/v1/agent/proposals/:id/confirm` | 确认提案（带 `idempotency_key`；买家确认下单遇缺货返回 `409` 并附平替提案；商家审批退单/补券） |
| `POST` | `/api/v1/agent/proposals/:id/reject` | 驳回提案并记录原因 |
| `GET` | `/api/v1/admin/agent/proposals` | 商家 `/admin` 待审与历史提案列表 |
| `GET` | `/api/v1/admin/agent/traces` | 评测与线上步级 Trace 列表 |
| `GET` | `/api/v1/admin/agent/traces/:id` | 单次会话步级耗时、Token、工具与审批决策瀑布流 |

#### 电商底座核心接口
- **认证与用户**：`/api/v1/auth/{register,login,refresh,me,change-password}`、`/api/v1/addresses`、`/api/v1/wishlist`
- **商品与评价**：`/api/v1/categories`、`/api/v1/products`、`/api/v1/products/:id/reviews`
- **订单、券与支付**：`/api/v1/orders`、`PUT /api/v1/orders/:id/cancel`、`/api/v1/coupons`、`POST /api/v1/orders/:id/payment-intent`、`POST /api/v1/webhooks/stripe`

#### 代码目录

| 目录 | 说明 |
| :--- | :--- |
| [`internal/agent/loop`](internal/agent/loop) | 有界 ReAct 循环、步数与重复熔断、Schema 校验重试与纯护栏开销统计 |
| [`internal/agent/tools`](internal/agent/tools) | 只读/提案工具注册表、角色裁剪、非信源 XML 隔离与 WebLens MCP 客户端 |
| [`internal/agent/rag`](internal/agent/rag) | PG16 `pgvector` HNSW + Selective `tsvector` GIN 双路检索、中文切词与对称 RRF 融合 |
| [`internal/agent/solver`](internal/agent/solver) | 预算、品类、评分底线、避雷关键词与多阶梯满减券确定性最优求解器 |
| [`internal/agent/service`](internal/agent/service) | 会话管理、SSE 编排、`ActionProposal` 审批状态机、漂移复核与 409 自动平替 |
| [`internal/agent/eval`](internal/agent/eval) | E3–E7 自动化评测基架、确定性判分器与 50k 扩表压测套件 |
| [`internal/order`](internal/order) · [`internal/payment`](internal/payment) | 多表固定锁序下单/取消、Stripe Webhook 幂等防覆写与延迟退款队列 |
| [`pkg/llm`](pkg/llm) | OpenAI 兼容流式 SSE 客户端、首包前 `200ms` 退避 Failover 与断连零泄漏控制 |
| [`web`](web) | React 18 + TypeScript + Tailwind C 端导购抽屉、409 平替卡片与 B 端 `/admin` 审批/Trace 控制台 |
| [`tests/integration`](tests/integration) · [`artifacts/eval`](artifacts/eval) | PG16/Redis 集成测试（含 E2 进程强杀套件）与 E1–E7 已归档实测产物 |

</details>

---

<p align="center">ShopMind · <a href="LICENSE">MIT License</a></p>
