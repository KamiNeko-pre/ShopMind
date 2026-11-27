package model

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type PaymentStatus string

const (
	PaymentStatusPending        PaymentStatus = "pending"
	PaymentStatusProcessing     PaymentStatus = "processing"
	PaymentStatusRequiresAction PaymentStatus = "requires_action"
	PaymentStatusSucceeded      PaymentStatus = "succeeded"
	PaymentStatusFailed         PaymentStatus = "failed"
	PaymentStatusCanceled       PaymentStatus = "canceled"
	PaymentStatusRefundPending  PaymentStatus = "refund_pending"
)

// Payment is the local record of a charge attempt against an external provider. Each Order
// has at most one active Payment; a previously-failed payment can be superseded by a new one.
type Payment struct {
	ID        string     `json:"id" gorm:"primary_key"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	DeletedAt *time.Time `json:"deleted_at" gorm:"index"`

	OrderID          string        `json:"order_id" gorm:"uniqueIndex;not null"`
	Provider         string        `json:"provider" gorm:"not null"`
	ProviderIntentID string        `json:"provider_intent_id" gorm:"index;not null"`
	Amount           int64         `json:"amount" gorm:"not null"`
	Currency         string        `json:"currency" gorm:"not null"`
	Status           PaymentStatus `json:"status" gorm:"index;not null"`
}

func (p *Payment) BeforeCreate(tx *gorm.DB) error {
	if p.ID == "" {
		p.ID = uuid.New().String()
	}
	if p.Status == "" {
		p.Status = PaymentStatusPending
	}
	return nil
}

// ProviderEvent is the dedup table for provider webhook deliveries. Inserting a row with the
// same (provider, event_id) is rejected by the unique index, giving exactly-once processing.
type ProviderEvent struct {
	CreatedAt time.Time `json:"created_at"`
	Provider  string    `json:"provider" gorm:"primaryKey;size:32"`
	EventID   string    `json:"event_id" gorm:"primaryKey;size:128"`
}

type RefundStatus string

const (
	RefundStatusPending   RefundStatus = "pending"
	RefundStatusSucceeded RefundStatus = "succeeded"
	RefundStatusFailed    RefundStatus = "failed"
)

// PaymentRefund records an atomic refund ledger entry linked to an approval proposal.
type PaymentRefund struct {
	ID               string       `json:"id" gorm:"primary_key"`
	CreatedAt        time.Time    `json:"created_at"`
	UpdatedAt        time.Time    `json:"updated_at"`
	OrderID          string       `json:"order_id" gorm:"index;not null"`
	PaymentID        string       `json:"payment_id" gorm:"not null"`
	ProposalID       string       `json:"proposal_id" gorm:"uniqueIndex;not null"`
	Amount           int64        `json:"amount" gorm:"not null"`
	Currency         string       `json:"currency" gorm:"not null"`
	Status           RefundStatus `json:"status" gorm:"not null"`
	ProviderRefundID *string      `json:"provider_refund_id,omitempty"`
	Reason           *string      `json:"reason,omitempty"`
	IdempotencyKey   string       `json:"idempotency_key" gorm:"uniqueIndex;not null"`
}

func (PaymentRefund) TableName() string {
	return "payment_refunds"
}

func (r *PaymentRefund) BeforeCreate(tx *gorm.DB) error {
	if r.ID == "" {
		r.ID = uuid.New().String()
	}
	if r.Status == "" {
		r.Status = RefundStatusPending
	}
	return nil
}
