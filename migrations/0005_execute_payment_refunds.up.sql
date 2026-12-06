ALTER TABLE payment_refunds ALTER COLUMN proposal_id DROP NOT NULL;

CREATE INDEX IF NOT EXISTS idx_payment_refunds_pending
    ON payment_refunds (updated_at, id) WHERE status = 'pending';
