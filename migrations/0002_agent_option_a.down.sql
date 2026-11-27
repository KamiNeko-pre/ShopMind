-- migrations/0002_agent_option_a.down.sql
DROP TABLE IF EXISTS agent_action_proposals;
DROP TABLE IF EXISTS agent_spans;
DROP TABLE IF EXISTS agent_traces;
DROP TABLE IF EXISTS agent_messages;
DROP TABLE IF EXISTS agent_sessions;
DROP TABLE IF EXISTS knowledge_chunks;
DROP TABLE IF EXISTS payment_refunds;

DROP INDEX IF EXISTS idx_coupons_source_proposal_id;
DROP INDEX IF EXISTS idx_coupons_assigned_user_id;

ALTER TABLE coupons
    DROP COLUMN IF EXISTS source_proposal_id,
    DROP COLUMN IF EXISTS assigned_user_id;
