<p align="center">
  <picture>
    <source media="(max-width: 640px)" srcset=".github/assets/readme-hero-mobile.svg">
    <img src=".github/assets/readme-hero.svg" alt="ShopMind — 会算账、守底线的开源电商 AI 导购与交易助手" width="1200">
  </picture>
</p>

<p align="center">
  <a href="#解决什么问题">解决什么问题</a> &nbsp;·&nbsp;
  <a href="#快速开始">快速开始</a> &nbsp;·&nbsp;
  <a href="#工作原理">工作原理</a> &nbsp;·&nbsp;
  <a href="#配置与开发参考">配置与开发</a>
</p>

---

> **大模型导购很会聊天，但一到算满减、核库存、下单退款就容易算错账或越权操作——ShopMind 用 Go 把算价、并发库存锁和人工审批做成确定性护栏，让电商 AI 助手真正做到“算得准、敢下单、守底线”。**

**ShopMind** 是一套开箱即用的全栈电商 AI 导购与售后系统（Go + PostgreSQL 16 `pgvector` + Redis + React 18）。它不只是一个问答聊天框，而是直接打通了**挑商品、避差评、算最优满减券、一键卡片下单、抢光自动换平替**以及**商家后台审批退款/补券**的完整交易体验。

---

## 解决什么问题

<picture>
  <source media="(max-width: 640px)" srcset=".github/assets/workflow-mobile.svg">
  <img src=".github/assets/workflow.svg" alt="ShopMind 三大核心痛点与交互闭环">
</picture>

- **告别“AI 乱报价、瞎凑单”**：大模型负责听懂你的预算、品类和避雷要求，具体的商品筛选、差评过滤、多阶梯满减券组合计算和实时库存核验全部交由后端 Go 确定性求解器完成，直接生成清晰的**下单确认卡片**。
- **告别“点下单时被抢光，一切重来”**：高并发抢购下最后一件库存售罄时，系统不会只丢出一个冷冰冰的报错，而是保留你原本的预算、评分与避雷条件，原地自动推荐**可下单的平替方案卡片**，点确认即可继续成交，且严格防超卖。
- **告别“怕 AI 被忽悠擅自退款发券”**：AI 没有任何直接修改订单、库存或资金账本的权限。涉及退单退款、价保补发优惠券等高风险操作时，只生成待审提案并推入**商家 `/admin` 审批台**，商家看清订单快照与完整执行轨迹后一键放行或驳回。

---

## 快速开始

### 1. 启动数据库与缓存（需要 Docker、Go 1.26+、Node.js 18+）

```bash
git clone https://github.com/KamiNeko-pre/ShopMind.git
cd ShopMind
docker compose up -d
```

### 2. 配置模型与导入示例商城数据

```bash
cp config.dev.sample.yaml config.dev.yaml
```

打开 `config.dev.yaml`，填入任意 OpenAI 兼容大模型的 `base_url` / `api_key` / `model` 以及 Embedding 端点，然后执行建表与 125 款示例商品导入：

```bash
DATABASE_URI="postgres://postgres:test@localhost:15432/goshop?sslmode=disable" make migrate-up
go run ./cmd/seed --config config.dev.yaml
```

### 3. 启动前后端并打开页面

```bash
# 终端 1：启动 Go 后端（HTTP :8888 / gRPC :8889）
CONFIG_FILE=config.dev.yaml go run ./cmd/api

# 终端 2：启动 React 前端（自动代理 /api 到 :8888）
cd web && npm install && npm run dev
```

打开浏览器即可体验完整前后台：
- **买家商城与 AI 导购抽屉**：`http://localhost:3000`
- **商家 `/admin` 审批台与轨迹回放**：`http://localhost:3000/admin/agent/approvals`
- **交互式 API 文档（Swagger）**：`http://localhost:8888/swagger/index.html`

### 4. 试试这 3 句开箱对话

登录示例买家账号后，在右侧导购抽屉里直接输入：
1. **选品凑单算券**：`预算 320 美元买一副降噪耳机和一只无线鼠标，要求评分 4.3 以上、避开续航差评，帮我凑最优满减并出下单方案`
2. **精确型号与口碑查询**：`查一下 p2024004 的真实优缺点，再告诉我满 200 和满 300 分别有什么公开满减券`
3. **买后退单 / 价保补券**：`我的已付款订单想申请全额退款，请帮我提交审核`（随后切到 `/admin/agent/approvals` 即可看到待审卡片与每一步执行轨迹）

---

## 工作原理

<picture>
  <source media="(max-width: 640px)" srcset=".github/assets/architecture-mobile.svg">
  <img src=".github/assets/architecture.svg" alt="ShopMind 运行架构与事务护栏拓扑">
</picture>

- **有界工具编排与流式响应**：后端内置有界 ReAct 循环（步数上限、重复调用熔断、工具参数错误自纠错），SSE 流透传 `Context` 支持页面关闭或停止生成时即时中止上游模型请求，并支持主备模型自动故障切换。
- **单库 PG16 混合检索**：基于 PostgreSQL 16 同时提供 `pgvector` 向量检索与 `tsvector` 全文检索，并通过 RRF 融合排序，兼顾精确 SKU 型号查找、商品评论口碑避坑与满减规则问答，无需额外部署独立向量库。
- **强一致审批状态机**：所有写操作落盘为带过期时间与订单状态快照的提案记录；确认执行阶段在数据库事务内按固定锁序加行锁、复核状态是否已变更并校验幂等键，避免并发抢购超卖、状态漂移误放行或重复退款。
- **可选外部比价扩展**：如需让助手实时核对外部电商网页价格作为价保依据，可在配置中填入自研 [**WebLens MCP**](https://github.com/KamiNeko-pre/WebLens) 端点（`/mcp/v3`），外部网页文本会自动加注非信源隔离标签并保留抓取证据编号。

---

## 配置与开发参考

<details>
<summary><strong>常用开发命令、核心接口与目录结构</strong></summary>

#### 开发与测试

```bash
# 静态检查与单元测试
go vet ./...
go test -race -count=1 ./internal/... ./pkg/... ./cmd/...

# PG16 Testcontainers 集成测试（需要运行中的 Docker）
TESTCONTAINERS_RYUK_DISABLED=true go test -tags=integration -race -count=1 -p 1 ./tests/integration/...

# 前端测试与构建
cd web && npm test -- --run && npm run build
```

> 如需复现或查看自动化回归测试、并发压测与检索消融报告，请查阅 [`cmd/eval`](cmd/eval) 与 [`artifacts/eval`](artifacts/eval)。

#### Agent 核心 HTTP 接口（JWT 鉴权）

| 方法 | 路径 | 说明 |
| :--- | :--- | :--- |
| `POST` | `/api/v1/agent/sessions` | 创建导购/售后会话 |
| `GET` | `/api/v1/agent/sessions/:id` | 获取会话历史与待确认提案 |
| `POST` | `/api/v1/agent/chat/stream` | SSE 流式对话，支持断连即取消上游 |
| `POST` | `/api/v1/agent/proposals/:id/confirm` | 确认下单卡片（遇缺货返回 `409` 并附平替）或商家审批通过 |
| `POST` | `/api/v1/agent/proposals/:id/reject` | 驳回待审提案 |
| `GET` | `/api/v1/admin/agent/proposals` | 商家审批队列查询 |
| `GET` | `/api/v1/admin/agent/traces/:id` | 查看会话步级工具耗时、Token 与审批轨迹 |

#### 目录结构

| 目录 | 说明 |
| :--- | :--- |
| [`internal/agent/loop`](internal/agent/loop) | 有界 ReAct 循环、步数/重复熔断与 Schema 自纠错 |
| [`internal/agent/tools`](internal/agent/tools) | 只读/提案工具注册表、角色权限裁剪、XML 隔离与 WebLens MCP 客户端 |
| [`internal/agent/rag`](internal/agent/rag) | PG16 `pgvector` + `tsvector` 双路混合检索与 RRF 融合 |
| [`internal/agent/solver`](internal/agent/solver) | 预算、评分、避雷词与多阶梯满减券确定性求解器 |
| [`internal/agent/service`](internal/agent/service) | 会话编排、审批状态机、状态漂移校验与 409 缺货自动平替 |
| [`internal/order`](internal/order) · [`internal/payment`](internal/payment) | 固定锁序下单/取消、支付回调幂等防覆写与退款账本 |
| [`pkg/llm`](pkg/llm) | OpenAI 兼容流式客户端、主备自动切换与断连防泄漏 |
| [`web`](web) | React 18 + Tailwind 商城前台、导购抽屉、平替卡片与 `/admin` 审批控制台 |

</details>

---

<p align="center">ShopMind · <a href="LICENSE">MIT License</a></p>
