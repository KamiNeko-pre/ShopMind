# GoShop Agent 本地缺陷修复记录

修复基于 `24ff401` 和本地已有的评测代码。范围覆盖交易、审批、会话、结账、检索、可选比价和评测数据库。应用数据库需按序应用 `0003` 至 `0007`。

## 交易与结账

| 缺陷 | 修复手段 | 实现文件 |
| --- | --- | --- |
| Stripe 回调处理失败后，同一事件重投被跳过 | 将事件去重、付款更新、订单状态和库存变更放进同一 PostgreSQL 事务。失败回滚全部写入，重投仍可处理。已提交的重复事件由 `ON CONFLICT DO NOTHING` 忽略。 | `internal/payment/service/service.go`、`internal/payment/repository/payment.go`、`internal/payment/model/payment.go`、`internal/payment/port/http/routes.go`、`internal/order/service/order.go` |
| 乱序回调覆盖成功付款 | 回调按订单加锁并匹配同一个 PaymentIntent。成功、取消、待退款状态受到保护。之前失败的订单收到同一 Intent 的成功回调时，只要仍有有效预留，即可提交该笔付款。 | `internal/payment/service/service.go`、`internal/order/service/order.go` |
| Stripe 金额少一分 | USD 金额转换为最小货币单位时四舍五入。`19.99` 转成 `1999` 分，`0.29` 转成 `29` 分。 | `internal/payment/service/service.go` |
| 扫描批次切断同订单的库存预留 | 批次用于选出要处理的订单。每个订单在锁内重新读取并释放全部有效预留，事务成功后才计数与发通知。此前已取消却遗留的过期预留也能被本次扫描回收。 | `internal/order/service/order.go`、`internal/order/repository/reservation.go` |
| 管理员直接改状态绕过交易副作用 | 管理端的履约推进只允许已付款到处理中、处理中到完成。取消未付款订单走实际库存释放流程。已付款订单通过退款审批处理，后台下拉选项与业务许可保持一致。 | `internal/order/service/order.go`、`web/src/pages/admin/AdminOrdersPage.tsx` |
| 收货地址与备注在下单时丢失 | 普通结账提交选中地址的文本快照，自动预选默认地址或唯一地址。缺少选中地址时页面阻止提交。Agent 确认同样转发提案中的地址与备注。订单事务保存两项数据，详情页展示。旧订单及未传这两项的 API 调用兼容空值。 | `internal/order/domain/order.go`、`internal/order/domain/converters.go`、`internal/order/model/order.go`、`internal/order/service/order.go`、`internal/agent/service/proposal_service.go`、`web/src/types/index.ts`、`web/src/pages/CheckoutPage.tsx`、`web/src/pages/OrderDetailPage.tsx`、`migrations/0003_order_delivery_details.{up,down}.sql` |

## Agent 审批与会话

| 缺陷 | 修复手段 | 实现文件 |
| --- | --- | --- |
| 确认订单可能偏离卡片报价或用户预算 | 提案生成时校验预算及已有评分、排除词约束。确认时将预览总价和预算传入订单事务，按分比较后才允许写订单或预留库存。变化时返回 `409 QUOTE_CHANGED`，界面结束旧卡片并提示重新获取报价。 | `internal/agent/tools/builtin_proposals.go`、`internal/agent/solver/bundle_solver.go`、`internal/agent/service/proposal_service.go`、`internal/order/domain/order.go`、`internal/order/service/order.go`、`internal/order/service/errors.go`、`web/src/api/agent.ts`、`web/src/components/ProposalCard.tsx` |
| 审批已提交但响应丢失时无法恢复 | 买家和管理员按提案复用确认键。服务端同键回放已提交的结果，并尝试补齐会话状态和关联订单。 | `web/src/components/ProposalCard.tsx`、`web/src/pages/admin/AdminAgentApprovalsPage.tsx`、`internal/agent/service/proposal_service.go` |
| 缺货后旧提案已终结而替代提案丢失 | 原提案的冲突状态、替代提案和 409 回放数据共同提交。替代提案写入失败会回滚这次冲突处理。同键重试可拿回同一替代方案。确实没有替代品时，界面结束旧卡片并显示原因。 | `internal/agent/service/proposal_service.go`、`internal/agent/repository/proposal.go`、`web/src/components/ProposalCard.tsx` |
| 过期补偿券提案占着唯一名额 | 新建同一订单的补偿券提案前，在事务内将已过期的待审批记录转成过期状态。待审列表同时过滤过期记录。已执行记录仍受原唯一约束。 | `internal/agent/repository/proposal.go` |
| 同一会话并发时消息序号冲突、历史可能只写一半 | 同一 API 进程拒绝重叠的会话轮次。消息在 PostgreSQL 会话行锁下分配连续序号，并按轮批量写入。写入成功后才发送成功终态。 | `internal/agent/service/chat_service.go`、`internal/agent/repository/session.go` |
| SSE 截断当成成功，旧请求影响新会话 | 模型回复被截断或过滤、SSE 缺少终止事件时明确报错。浏览器取消或切换场景会中止创建会话及读取流，已取消请求无法覆盖新会话的状态。 | `internal/agent/loop/runner.go`、`web/src/api/agent.ts`、`web/src/components/AgentDrawer.tsx` |

## 检索、比价与评测

| 缺陷 | 修复手段 | 实现文件 |
| --- | --- | --- |
| 商品、评论和券信息变更后仍检索旧内容 | 增加 PostgreSQL 知识投影，在业务变更事务内同步商品、评论、分类和公开券，迁移回填已有数据。下架、删除和分配给指定用户的券会从公共索引移除。正文或标题变化时清空旧向量，支持 `go run ./cmd/seed -embeddings-only` 补齐缺失向量。补向量写回前再次比对文本，避免生成过程中的更新被旧结果覆盖。 | `migrations/0004_sync_rag_catalog.{up,down}.sql`、`cmd/seed/seeder/seed.go`、`cmd/seed/main.go` |
| embedding 服务故障导致全文检索也无法使用 | 混合检索的向量分支失败时，继续运行全文检索并记录降级。E6 的混合评测遇到降级时停止该次评分。 | `internal/agent/rag/retriever.go`、`internal/agent/eval/e6_rag.go` |
| GoRelay 比价丢失原始采集引用或返回 `0 USD` | GoShop 兼容扁平和 `data` 嵌套响应，保留 `capture_ref`。页面缺少可用价格时进入快照回退，快照也缺价时返回错误。 | `internal/agent/tools/gorelay_client.go` |
| 评测使用外部数据库时污染共享数据 | 指定 `--database-uri` 时在目标库内创建独立临时 schema，每次执行或实验组在各自 schema 迁移和 seed。合成向量、测试订单和表修改都作用在该 schema，退出时清理。传入的 PostgreSQL 需预装 `vector` 扩展，连接账号需有 `CREATE SCHEMA` 权限。 | `cmd/eval/main.go`、`internal/agent/eval/types.go`、`tests/testutil/migrate.go` |

## 初次修复验证记录

- 首先复用了现有 Go 和前端测试。针对现有测试覆盖不到的报价漂移、审批重放、断流、跨批库存和比价响应，补充了少量断言或最小回归用例。
- `go test -count=1 ./...`、`go vet ./...`、前端 29 项测试、TypeScript 无输出检查、Go API 构建和 Vite 内存构建通过。
- 使用本地嵌入式 PostgreSQL 和 pgvector 验证迁移回填、索引同步、事务回滚、原订单兼容，以及独立评测 schema 写入和清理不影响应用表。七个带 `integration` 标签的测试包完成编译。
- Docker 按用户要求停止。Testcontainers 实际运行、真实 Stripe 端到端回调、真实模型及外部网页比价留在本地验证范围之外。支付回调修复覆盖本地原子性与重试，真实资金已在支付服务结算而本地订单此前取消时，仍需要业务对账。本次未执行应用数据库迁移。

### 调整的验证文件

- `internal/agent/loop/runner_test.go`、`internal/agent/rag/retriever_test.go`、`internal/agent/repository/repository_test.go`、`internal/agent/service/service_test.go`、`internal/agent/tools/builtin_test.go`、`internal/agent/tools/gorelay_client_test.go`
- `internal/order/service/edge_cases_test.go`、`internal/order/service/mark_paid_test.go`、`internal/order/service/order_test.go`、`internal/order/service/sweep_test.go`、`internal/order/repository/reservation_test.go`
- `internal/payment/repository/payment_test.go`、`internal/payment/service/service_test.go`、`tests/integration/migrations/migration_0002_test.go`
- `web/src/api/agent.test.ts`、`web/src/pages/admin/AdminAgentApprovalsPage.test.tsx`

## 支付链路复验

本轮运行真实 GoShop API、Redis 和本地 PostgreSQL 16，迁移版本为 `4`，`dirty=false`。本地替身回归通过后，使用 Stripe CLI 创建无需账户登录的临时官方沙盒，由 Stripe 创建、确认和取消测试付款。成功、付款失败和取消事件均确认 `livemode=false`。 [Stripe 临时沙盒](https://docs.stripe.com/cli/sandbox)

### 普通下单与 Agent 确认

- 普通买家直接下单，Stripe 沙盒确认付款后，Stripe CLI 将原始成功事件转发至 GoShop webhook，返回 HTTP 200。订单为 `paid`，付款为 `succeeded`，预留为 `committed`，总库存从 15 降为 14，预留数为 0。
- Agent 通过实际会话、SSE 工具调用和提案确认接口生成订单。模型响应使用本地 SSE 替身。确认写入地址和备注，同键重放返回同一订单。接着使用 Stripe 沙盒完成付款，Stripe CLI 转发原始成功事件，返回 HTTP 200。订单、付款和库存状态与普通下单一致。 [Stripe CLI 回调转发](https://docs.stripe.com/cli/listen)

### 回调失败、重投、重复与乱序

从 Stripe Events API 读取该沙盒生成的事件，在本地签名后按指定顺序投递给正式 webhook 路由。故障与重投时序由本地验证控制。数据库状态按「订单／付款／预留／总库存／预留数」记录。 [Stripe 回调重投与乱序](https://docs.stripe.com/webhooks#event-ordering)

| 场景 | 实际结果 |
| --- | --- |
| 成功回调在最后更新订单时遇到数据库故障 | 在该笔测试订单的 `paid` 写入上注入一次性故障。API 返回 500，状态为 `pending_payment / pending / active / 15 / 2`，该事件去重记录数为 0。付款、库存和预留均回滚。 |
| 故障解除后重投同一事件 | API 返回 200，状态变为 `paid / succeeded / committed / 13 / 0`，去重记录数为 1。 |
| 8 个并发重复回调 | 8 次均返回 200。仍是同一笔付款、同一条已提交预留、一次扣减和一条去重记录。 |
| 成功事件后才收到旧失败和中间态事件 | 将 Stripe 实际生成的 `payment_intent.payment_failed` 排在较新的成功事件后投递，并补充本地构造的 `processing`、`requires_action`。均返回 200，状态保持 `paid / succeeded / committed / 14 / 0`。 |
| 失败后由付款页接口恢复支付 | 修复前重新请求支付意图返回 400。修复后返回 200，读取原 PaymentIntent。后续成功回调使状态从 `payment_failed / failed / active / 15 / 1` 变为 `paid / succeeded / committed / 14 / 0`。 |
| 取消回调重复投递 | 两次均返回 200，状态保持 `cancelled / canceled / released / 15 / 0`。 |

### 本轮新增修复

订单进入 `payment_failed` 后，原接口只接受 `pending_payment`，用户无法重新打开付款页。本轮允许已有关联付款记录的失败订单继续付款，按保存的 Intent ID 从 Stripe 查询同一个 PaymentIntent 的当前状态及客户端密钥。首次创建仍沿用订单级幂等键。订单详情增加继续付款或重试入口，付款页收到失败状态后解除等待。 [Stripe PaymentIntent 查询契约](https://docs.stripe.com/api/payment_intents/retrieve)

| 改动文件 | 用途 |
| --- | --- |
| `internal/payment/service/service.go` | 允许恢复失败支付，复用已有 Intent。 |
| `pkg/payment/payment.go`、`pkg/payment/stripe/stripe.go` | 增加 PaymentIntent 查询并复用 HTTP 响应解析。 |
| `web/src/pages/OrderDetailPage.tsx`、`web/src/pages/PaymentPage.tsx` | 提供可达的付款重试入口和失败后状态恢复。 |
| `internal/payment/service/service_test.go` | 改用现有用例分别验证待付款和失败订单能取回同一 Intent。 |

Go 全量单测、`go vet`、既有付款集成测试、前端 29 项测试、TypeScript 检查和 Vite 构建通过。付款集成测试在 Windows 上关闭了 Testcontainers 的 Ryuk 后重跑。普通下单沙盒回归退出时完成临时故障和测试数据清理。临时沙盒的本地凭据已删除。

### Agent 沙盒测试数据清理

2026-12-01 在 GoShop 的 PostgreSQL 开发库复查了 Agent 沙盒测试批次 `4f963cdf8bf0`。按测试买家、SKU、提案确认键和数据库事务记录核对范围后，在一个事务内按确切记录 ID 清理。

- 清理 1 个测试买家、5 个测试商品、4 笔订单、4 条订单明细、4 笔付款、4 条库存预留和 8 条回调去重记录。8 条去重记录中，6 条来自 Stripe 沙盒事件，2 条来自本地构造的晚到中间态事件。
- 同次清理 1 个 Agent 会话、1 个提案、3 条消息、1 条追踪、2 条 Span，以及 5 条商品检索投影。
- 提交后用独立只读查询复核，上述记录均为 0 条，故障注入的触发器和函数也均为 0。数据库迁移版本仍为 `4`，`dirty=false`。

## Stripe 迟到付款与审批退款复验

### 修复前复现

2026-12-01 在 Stripe 官方临时沙盒、真实 GoShop API、Redis 和独立 PostgreSQL 开发测试库复现。Stripe 已确认付款后，先用 GoShop 取消订单，再把 Stripe 实际生成的成功事件签名投递给正式 webhook。两次投递均返回 `422 INVALID_STATUS`。订单保持 `cancelled`，付款仍是 `pending`，库存预留已释放，Stripe 侧没有退款。另一次先收到拒付再付款，结果相同，付款留在 `failed`。

Agent 通过真实会话、提案和管理员确认接口创建退款请求，模型响应由本地 SSE 替身提供。审批和同键重放后，订单为 `cancelled`、库存已恢复，付款为 `refund_pending`，退款流水为 `pending`。Stripe 没有对应退款，流水也没有 Stripe 退款 ID。

### 修复方法

- 订单已取消且收到同一 PaymentIntent 的有效成功事件时，在回调事务内写入退款流水、付款待退款状态和事件去重记录。订单保持已取消，已释放的库存保持可用。 [回调分支](../internal/payment/service/service.go)
- Agent 原有审批事务继续负责取消订单、恢复库存和写入待退款流水。API 后台任务处理已经提交的流水，并以流水 ID 作为 Stripe 幂等键。Stripe 响应丢失时可用该 ID 查找已创建的退款。 [后台任务](../internal/payment/service/refund.go) [Stripe 退款接口](https://docs.stripe.com/api/refunds/create)
- 退款流水和付款状态一起回写。等待中的退款按 Stripe 退款 ID 查询。已签名的退款事件也可回写状态，退款失败可以覆盖先前的成功，晚到的成功事件不能覆盖失败。 [退款状态回写](../internal/payment/repository/refund.go)
- `0005` 允许自动退款流水没有提案 ID，并索引待处理流水。本地 GoShop 开发库已升级到 `5`，`dirty=false`。部署环境需订阅 `refund.created`、`refund.updated` 和 `refund.failed`，以接收退款成功后又失败等异步变化。 [迁移](../migrations/0005_execute_payment_refunds.up.sql) [Stripe 异步退款](https://docs.stripe.com/testing#refunds)

### 沙盒复验

用真实 Stripe 测试卡调用付款、退款和查询接口，异常时序由本地控制真实沙盒事件的签名投递。状态按「订单／付款／预留／总库存／预留数」记录。

| 场景 | 实际结果 |
| --- | --- |
| Stripe 已付款，本地取消先入库 | 成功事件及 4 个并发重投均返回 `200`。Stripe 只有一笔全额退款，状态为 `cancelled / refunded / released / 20 / 0`。 |
| 先拒付再付，成功回调晚于取消 | 最终仍只有一笔 Stripe 退款，状态为 `cancelled / refunded / released / 20 / 0`。 |
| 库存预留超时，清理任务先取消订单 | 限时预留由实际后台清理任务释放，迟到的成功事件触发一笔 Stripe 全额退款，状态为 `cancelled / refunded / released / 20 / 0`。 |
| Agent 审批退款，同键重放和旧成功事件重投 | Stripe 只有一笔全额退款，订单保持取消，库存只恢复一次。修复前留下的待退款流水也在新版启动后完成退款。 |
| Stripe 已退款，本地写回故障 | 注入 PostgreSQL 写回故障后，本地付款及流水保持待退款。解除故障后恢复写回，Stripe 仍只有一笔退款。 |
| Stripe 退款先待处理，随后成功 | Stripe `pm_card_pendingRefund` 先返回待处理。保存退款 ID 后，后台查询并将付款回写为 `refunded`、流水回写为 `succeeded`。Stripe 只有一笔退款，库存为 `20 / 0`。 |
| Stripe 退款先成功，随后失败 | Stripe `pm_card_refundFail` 先成功，之后生成实际 `refund.failed`。投递和重投均为 `200`，付款变为 `refund_failed`、流水变为 `failed`。随后投递旧的成功事件也未覆盖失败，订单仍为 `cancelled`、库存为 `20 / 0`。 |
| 正常付款回归 | 状态为 `paid / succeeded / committed / 19 / 0`。 |

复用了现有付款集成用例，补充 `pending` 到 `succeeded`、以及成功后失败并收到旧事件的状态断言。Go 全量单测、`go vet`、付款集成、Agent 售后审批以及订单取消和预留回收相关集成用例均通过。

沙盒联调使用独立 PostgreSQL 测试库。结束后已删除该库和本地沙盒凭据。只读复查确认主开发库没有本轮测试买家或商品，迁移版本仍为 `5`，`dirty=false`。本地取消先释放库存，已经开始的付款在其成功事件到达后走原路退款。

## 最低付款金额与下单幂等复验

### 修复前复现

2026-12-01 使用本地 GoShop API、Redis、独立 PostgreSQL 测试库和 Stripe 官方临时沙盒复现。优惠后应付 `$0.00` 和 `$0.49` 都会建单、占库存并计入优惠券使用，随后 Stripe 拒绝创建付款意图。同一下单键跨两个 API 进程产生两笔订单、两条库存预留和两次用券。首次并发创建 PaymentIntent 的 8 个请求只有 1 个返回 `200`，其余 7 个返回 `400`。

### 修复方法

- 下单端与付款入口按同一套 USD 美分规则校验最低应付额。优惠后低于 `$0.50` 返回 `422 PAYMENT_AMOUNT_TOO_LOW`，判定发生在订单、库存和用券写入之前。历史低额订单也会在进入 Stripe 前收到明确错误。 [下单校验](../internal/order/service/order.go) [付款金额](../pkg/payment/amount.go) [Stripe 最低金额](https://docs.stripe.com/api/payment_intents/create#payment_intent_create-amount)
- `POST /api/v1/orders` 支持 `Idempotency-Key`。每个买家按键和请求摘要保存结果，登记、建单、库存预留和用券写入同一事务。同一个键和同一请求返回已有订单，同一键携带不同订单内容返回 `409 ORDER_IDEMPOTENCY_CONFLICT`。后者按买家隔离，原有无键请求仍可下单。浏览器在同一标签页的刷新和重试中保留该次结账的键。 [并发登记](../internal/order/repository/checkout.go) [结账页](../web/src/pages/CheckoutPage.tsx) [迁移 `0006`](../migrations/0006_idempotent_order_checkout.up.sql)
- 付款入口在事务中按订单加锁，首个请求完成 Stripe 创建和本地记录保存，后续请求读取同一个 PaymentIntent。Stripe 创建继续使用订单级幂等键，覆盖 Stripe 成功、本地保存失败后的重试。 [付款服务](../internal/payment/service/service.go) [Stripe 幂等键](https://docs.stripe.com/api/idempotent_requests)

### 实际验证

| 场景 | 结果 |
| --- | --- |
| 实付 `$0.00`、`$0.49` | 均返回 `422`，订单明细、库存预留和优惠券使用次数的增量均为 0。历史 `$0.49` 订单的付款入口也返回 `422`，本地付款记录为 0。 |
| 实付恰好 `$0.50` | Stripe 官方测试卡付款成功。投递 Stripe 实际生成的签名事件后，订单为 `paid`，付款为 `succeeded`，库存从 10 降到 9，预留数为 0。 |
| 普通下单同键并发和内容改动 | 跨两个 API 进程 8 次均返回 `200`，只有一笔订单、一条预留和一次用券。改地址后复用原键返回 `409`。缺货失败会回滚登记，补货后同一键可成功下单并重放。 |
| 浏览器丢失首次下单响应 | 本地 Chrome 实际点击下单，API 已提交后测试代理丢弃成功响应并返回 `502`。刷新同一标签页再下单，浏览器发送相同的键，跳转至原订单付款页。库中只有一个订单和一件库存预留。 |
| 首次创建 PaymentIntent 并发 | 跨两个 API 进程 8 次均返回 `200` 和同一个 Stripe ID。有且仅有一条本地付款记录及一个 Stripe PaymentIntent。 |
| Stripe 创建成功但本地写入失败 | 注入付款记录写入故障后，本地记录仍为 0。解除故障后换另一个 API 进程重试，保存的是原 Stripe ID。两侧各只有一条记录。 |

本地开发库通过 golang-migrate 应用 `0006`，版本为 `6`，`dirty=false`。复用既有下单集成用例验收同键重放、商品顺序变化和不同内容冲突。Go 全量单测、`go vet`、相关下单、付款和 Agent 买前集成用例，以及前端 29 项测试、TypeScript 和 Vite 构建均通过。

复验结束后已删除独立测试库、临时 Stripe 凭据和浏览器测试配置。只读复查确认主开发库没有本轮测试买家或商品。

## 普通结账缺货与公开券检索复验

2026-12-01，本地复验通过。

| 场景 | 修复和复验结果 |
| --- | --- |
| 普通结账时商品缺货 | 修复前，本地 API 返回 `409 INSUFFICIENT_STOCK`，详情在 `result.error`，结账页只读顶层 `error`，因此显示通用报错。修复后复用原缺货弹窗，显示缺货商品和请求数量，移除了取自购物车缓存的可用库存数字。Chrome 连续两次收到真实 `409`，验证可返回购物车编辑，也可只移除缺货商品。保留其余商品后重试返回 `200`，数据库只新增一笔订单和一条库存预留。 [结账页](../web/src/pages/CheckoutPage.tsx) |
| Agent 检索公开券 | 修复前，已过期或次数用完的券仍可能留在知识投影中，三种检索模式都能搜到。修复后，全文和向量查询在截取候选前按 `coupons` 表当前状态过滤，混合检索使用同样的结果。复用原 PostgreSQL 16 + pgvector 集成套件，用合成向量验证三种模式均排除过期券。仅更新有限额券的使用次数后，它达到上限即退出结果，可用券和有使用记录的无限次券仍能命中。原有商品排序用例也通过。 [检索查询](../internal/agent/rag/retriever.go) [集成用例](../tests/integration/agent/rag_test.go) |

`go test -count=1 ./...`、`go vet ./...`、既有检索套件、普通下单及定向券 API 集成用例通过。前端 29 项测试、TypeScript 检查和 Vite 构建通过。本轮使用已有数据库结构，开发库仍处于迁移 `0006`（`dirty=false`）。独立测试库和临时 Chrome 配置已清理，主开发库复查无本轮测试买家或商品。

## Stripe 退款失败后的人工处置

### 修复前复现

2026-12-01 使用 Stripe 官方临时沙盒、本地 GoShop API 和 PostgreSQL。用 `pm_card_refundFail` 完成沙盒付款，从 Agent 会话发起退款提案并审批。模型响应由本地 SSE 替身提供。Stripe 退款先成功，随后生成真实 `refund.failed`。将该事件签名后投递到本地 webhook，付款写为 `refund_failed`、退款流水写为 `failed`，订单是 `cancelled`，总库存 20、预留为 0。买家详情与管理员订单列表的响应均缺少退款状态，后台也没有跟进这笔退款的入口。 [Stripe 失败测试卡](https://docs.stripe.com/testing#refunds)

### 修复内容

- 买家在订单详情能看到退款金额、进行中、已发送、失败或客服确认的人工处理结果。失败时提示联系支持。订单状态和退款状态分别展示，买家接口只返回退款状态、金额和币种。 [订单详情](../web/src/pages/OrderDetailPage.tsx) [订单响应](../internal/order/domain/converters.go)
- 管理员在「后台 → 订单」可筛选待跟进的退款失败单，查看原 Stripe 退款 ID 和应退金额。实际通过其他方式完成全额退款后，管理员在该订单下登记凭证。系统保存操作人、时间和凭证，并移出待跟进列表。这个操作只登记人工结果，原 Stripe 流水保留为失败，付款、订单和库存状态沿用原记录。 [后台入口](../web/src/pages/admin/AdminOrdersPage.tsx) [管理员接口](../internal/payment/port/http/refunds.go) [迁移 0007](../migrations/0007_refund_manual_resolution.up.sql) [Stripe 失败退款处理](https://docs.stripe.com/refunds#failed-refunds)

### 本地复验

| 场景 | 结果 |
| --- | --- |
| 买家订单详情 | Chrome 实测沙盒退款进行中、已发送、失败，以及仅取消未付款的订单。分别显示对应状态，有退款的订单显示正确金额，无退款的订单没有退款区块。 |
| 管理员处置真实沙盒失败单 | Chrome 筛选到修复前复现的同一笔失败单，表单显示 Stripe 退款 ID 和 $19.99。使用模拟凭证提交后，待处理列表清空，后台保留凭证，买家详情显示客服已确认。复验没有通过其他渠道转账。 |
| 权限与并发重复提交 | 未登录返回 `401`，买家调用管理员接口和其他买家读取该订单均返回 `403`。空白凭证为 `400`，订单与流水不匹配为 `404`，对进行中或成功流水操作为 `409`。已登记的相同凭证并发重放四次均为 `204`，改用不同凭证为 `409`。 |
| 晚到事件及账实对照 | 重投真实沙盒失败事件和原始创建事件后，原失败记录与人工登记均保留。Stripe 侧仍只有一笔失败退款。GoShop 的订单／付款／预留／总库存／预留数仍为 `cancelled / refund_failed / released / 20 / 0`。 |

Go 全量单测、`go vet`、现有订单、付款及 Agent 售后定向集成测试通过。前端 29 项测试、TypeScript 检查和 Vite 构建通过。主开发库已应用 `0007`，版本为 `7`，`dirty=false`。独立测试库、临时 Stripe 凭据和 Chrome 测试配置已清理，主开发库复查无本轮测试买家、商品或模拟凭证。

## 取消后的付款页与迟到拒付回调

### 修复前复现

- 本地 Chrome 打开付款页，再通过真实 GoShop API 取消订单。付款页已经轮询到 `cancelled`，仍能点击付款并调用 Stripe 客户端。另一笔订单在等待确认时收到取消状态，页面仍显示等待。
- Stripe 官方沙盒生成真实的 `payment_intent.payment_failed`。在本地取消订单后签名投递，同一事件两次都返回 `422 INVALID_STATUS`。付款更新和事件去重记录一起回滚，订单／付款／预留／总库存／预留数为 `cancelled / pending / released / 20 / 0`，事件记录为 0 条。

### 修复与本地复验

| 场景 | 结果 |
| --- | --- |
| 付款页收到取消 | 将 `cancelled` 作为付款页终态，显示取消提示和订单详情入口，并退出等待、停止轮询和倒计时。Chrome 实测空闲、等待确认和刷新后均显示取消状态。 |
| Stripe 客户端调用进行中收到取消 | Chrome 中延迟表单校验与确认返回。取消后，校验完成不会再发起确认，已经发出的确认返回后也不会恢复等待或弹出已提交提示。 |
| 原始拒付事件重投 | 回调记录付款失败，保留订单取消状态。修复前的同一沙盒事件及 4 次并发重投全部返回 `200`。事件记录仅 1 条，退款流水为 0 条，最终为 `cancelled / failed / released / 20 / 0`。 |
| 取消后才发生拒付，之后又付款成功 | 真实沙盒拒付正确入库，随后同一 PaymentIntent 的成功事件仍触发一笔全额退款，最终为 `cancelled / refunded / released / 20 / 0`。 |
| 正常订单回归 | 未取消订单收到真实拒付后仍进入 `payment_failed`，可用同一 Intent 重新付款。成功后库存只扣一次。Chrome 等待确认时收到正常沙盒付款回调，仍会跳转至订单详情。 |

浏览器使用本地 Stripe.js 替身控制异步返回时序，读取真实 GoShop API 和 PostgreSQL 的状态。付款、拒付与退款由 Stripe 官方临时沙盒生成，回调异常顺序及重投由本地控制。 [Stripe 沙盒](https://docs.stripe.com/cli/sandbox) [付款页](../web/src/pages/PaymentPage.tsx) [拒付回调](../internal/payment/service/service.go)

原有付款事件表驱动测试增加一个取消后拒付的用例，修复前失败、修复后通过。Go 全量单测、`go vet`、现有付款和订单取消相关集成测试，以及前端 29 项测试、TypeScript 检查和 Vite 构建均通过。开发库仍为 `0007`（`dirty=false`）。本轮独立测试库、临时 Stripe 凭据和 Chrome 配置已清理，开发库复查无本轮测试买家或商品。
