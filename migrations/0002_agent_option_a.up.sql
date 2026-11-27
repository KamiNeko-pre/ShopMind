-- migrations/0002_agent_option_a.up.sql
CREATE EXTENSION IF NOT EXISTS vector;

-- 1. 扩展 coupons：支持定向用户发券与来源提案幂等防重
ALTER TABLE coupons
    ADD COLUMN IF NOT EXISTS assigned_user_id text,
    ADD COLUMN IF NOT EXISTS source_proposal_id text;

CREATE INDEX IF NOT EXISTS idx_coupons_assigned_user_id
    ON coupons (assigned_user_id)
    WHERE assigned_user_id IS NOT NULL AND deleted_at IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_coupons_source_proposal_id
    ON coupons (source_proposal_id)
    WHERE source_proposal_id IS NOT NULL;

-- 2. 退款审计流水表（绝不用 Outbox / Redis Streams）
CREATE TABLE IF NOT EXISTS payment_refunds (
    id text NOT NULL PRIMARY KEY,
    created_at timestamp with time zone NOT NULL DEFAULT NOW(),
    updated_at timestamp with time zone NOT NULL DEFAULT NOW(),
    order_id text NOT NULL REFERENCES orders(id),
    payment_id text NOT NULL REFERENCES payments(id),
    proposal_id text NOT NULL,
    amount bigint NOT NULL CHECK (amount > 0),
    currency text NOT NULL,
    status text NOT NULL, -- pending | succeeded | failed
    provider_refund_id text,
    reason text,
    idempotency_key text NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_payment_refunds_proposal_id
    ON payment_refunds (proposal_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_payment_refunds_idempotency_key
    ON payment_refunds (idempotency_key);
CREATE INDEX IF NOT EXISTS idx_payment_refunds_order_id
    ON payment_refunds (order_id);

-- 3. 混合检索知识分块表（120+ SKU + 优缺点评论 + 多门槛券）
CREATE TABLE IF NOT EXISTS knowledge_chunks (
    id text NOT NULL PRIMARY KEY,
    created_at timestamp with time zone NOT NULL DEFAULT NOW(),
    updated_at timestamp with time zone NOT NULL DEFAULT NOW(),
    deleted_at timestamp with time zone,
    source_type text NOT NULL, -- product | review | coupon
    source_id text NOT NULL,
    product_id text,
    sku_code text NOT NULL DEFAULT '',
    title text NOT NULL,
    content text NOT NULL,
    search_text text NOT NULL,
    tsv tsvector GENERATED ALWAYS AS (
        setweight(to_tsvector('simple', coalesce(sku_code, '')), 'A') ||
        setweight(to_tsvector('simple', search_text), 'B')
    ) STORED,
    embedding vector(1536),
    metadata_json jsonb NOT NULL DEFAULT '{}'::jsonb
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_knowledge_chunks_source
    ON knowledge_chunks (source_type, source_id)
    WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_knowledge_chunks_tsv
    ON knowledge_chunks USING gin (tsv);
CREATE INDEX IF NOT EXISTS idx_knowledge_chunks_embedding_hnsw
    ON knowledge_chunks USING hnsw (embedding vector_cosine_ops)
    WITH (m = 16, ef_construction = 64)
    WHERE embedding IS NOT NULL AND deleted_at IS NULL;

-- 4. Agent 会话与消息
CREATE TABLE IF NOT EXISTS agent_sessions (
    id text NOT NULL PRIMARY KEY,
    created_at timestamp with time zone NOT NULL DEFAULT NOW(),
    updated_at timestamp with time zone NOT NULL DEFAULT NOW(),
    user_id text NOT NULL REFERENCES users(id),
    role text NOT NULL,
    scene text NOT NULL DEFAULT 'general', -- pre_purchase | post_purchase | general
    status text NOT NULL DEFAULT 'active', -- active | waiting_approval | completed
    active_order_id text
);
CREATE INDEX IF NOT EXISTS idx_agent_sessions_user_id ON agent_sessions (user_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS agent_messages (
    id text NOT NULL PRIMARY KEY,
    created_at timestamp with time zone NOT NULL DEFAULT NOW(),
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    seq integer NOT NULL,
    role text NOT NULL, -- system | user | assistant | tool
    content text NOT NULL,
    tool_calls_json jsonb,
    tool_call_id text,
    proposal_id text
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_messages_session_seq ON agent_messages (session_id, seq);

-- 5. Trace / Span 可观测表（支撑 /admin/agent-approvals Tab2 瀑布排查与评测归因）
CREATE TABLE IF NOT EXISTS agent_traces (
    id text NOT NULL PRIMARY KEY,
    created_at timestamp with time zone NOT NULL DEFAULT NOW(),
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    user_id text NOT NULL,
    request_text text NOT NULL,
    final_status text NOT NULL, -- answered | pending_approval | blocked | error | max_steps
    total_steps integer NOT NULL DEFAULT 0,
    prompt_tokens integer NOT NULL DEFAULT 0,
    completion_tokens integer NOT NULL DEFAULT 0,
    latency_ms bigint NOT NULL DEFAULT 0,
    model_used text NOT NULL DEFAULT '',
    error_message text
);
CREATE INDEX IF NOT EXISTS idx_agent_traces_created ON agent_traces (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_traces_session ON agent_traces (session_id);

CREATE TABLE IF NOT EXISTS agent_spans (
    id text NOT NULL PRIMARY KEY,
    created_at timestamp with time zone NOT NULL DEFAULT NOW(),
    trace_id text NOT NULL REFERENCES agent_traces(id) ON DELETE CASCADE,
    step_no integer NOT NULL,
    span_type text NOT NULL, -- llm | tool | rag | solver | guard | hitl
    name text NOT NULL,
    args_hash text,
    status text NOT NULL, -- ok | schema_retry | loop_broken | error | fallback
    latency_ms bigint NOT NULL DEFAULT 0,
    tokens_in integer NOT NULL DEFAULT 0,
    tokens_out integer NOT NULL DEFAULT 0,
    detail_json jsonb NOT NULL DEFAULT '{}'::jsonb
);
CREATE INDEX IF NOT EXISTS idx_agent_spans_trace_step ON agent_spans (trace_id, step_no);

-- 6. HITL 写入提案状态机表
CREATE TABLE IF NOT EXISTS agent_action_proposals (
    id text NOT NULL PRIMARY KEY,
    created_at timestamp with time zone NOT NULL DEFAULT NOW(),
    updated_at timestamp with time zone NOT NULL DEFAULT NOW(),
    session_id text NOT NULL REFERENCES agent_sessions(id) ON DELETE CASCADE,
    trace_id text REFERENCES agent_traces(id),
    actor_user_id text NOT NULL,      -- 发起请求的买家 ID
    required_role text NOT NULL,      -- 'customer' (买前下单) | 'admin' (买后退单/发补偿券)
    action_type text NOT NULL,        -- place_order | refund_paid_order | issue_compensation_coupon
    order_id text,                    -- 买后提案必填；买前 place_order 为 NULL
    expected_order_status text NOT NULL DEFAULT '',
    expected_order_updated_at timestamp with time zone,
    payload_json jsonb NOT NULL,
    dry_run_result_json jsonb NOT NULL DEFAULT '{}'::jsonb,
    status text NOT NULL DEFAULT 'pending_approval', -- pending_approval | executed | rejected | expired | conflicted
    expires_at timestamp with time zone NOT NULL,
    confirm_idempotency_key text,
    confirmed_by text,
    confirmed_at timestamp with time zone,
    rejected_reason text,
    result_json jsonb,
    error_message text
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_proposals_idempotency_key
    ON agent_action_proposals (confirm_idempotency_key)
    WHERE confirm_idempotency_key IS NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_proposals_one_comp_coupon_per_order
    ON agent_action_proposals (order_id)
    WHERE action_type = 'issue_compensation_coupon'
      AND order_id IS NOT NULL
      AND status IN ('pending_approval', 'executed');

CREATE INDEX IF NOT EXISTS idx_agent_proposals_status_role
    ON agent_action_proposals (status, required_role, created_at DESC);
