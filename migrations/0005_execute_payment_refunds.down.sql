-- Refuse to discard automatic refund history when reverting to the approval-only schema.
ALTER TABLE payment_refunds ALTER COLUMN proposal_id SET NOT NULL;

DROP INDEX IF EXISTS idx_payment_refunds_pending;
