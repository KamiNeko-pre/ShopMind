package repository

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"goshop/internal/payment/model"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
)

type PendingRefund struct {
	model.PaymentRefund
	ProviderIntentID string
}

type RefundRepository struct {
	db dbs.Database
}

func NewRefundRepository(db dbs.Database) *RefundRepository {
	return &RefundRepository{db: db}
}

func (r *RefundRepository) ListPending(ctx context.Context, provider string, limit int) ([]PendingRefund, error) {
	var refunds []PendingRefund
	err := r.refunds(ctx, provider).
		Where("payment_refunds.status = ? AND payments.status = ?", model.RefundStatusPending, model.PaymentStatusRefundPending).
		Order("payment_refunds.updated_at, payment_refunds.id").Limit(limit).Scan(&refunds).Error
	return refunds, err
}

func (r *RefundRepository) Get(ctx context.Context, provider, id string) (PendingRefund, error) {
	var refund PendingRefund
	err := r.refunds(ctx, provider).Where("payment_refunds.id = ?", id).Take(&refund).Error
	return refund, err
}

func (r *RefundRepository) refunds(ctx context.Context, provider string) *gorm.DB {
	return r.db.GetDB().WithContext(ctx).Model(&model.PaymentRefund{}).
		Select("payment_refunds.*, payments.provider_intent_id").
		Joins("JOIN payments ON payments.id = payment_refunds.payment_id").
		Where("payments.provider = ? AND payments.deleted_at IS NULL", provider)
}

func (r *RefundRepository) DeferPending(ctx context.Context, id string) error {
	return r.db.GetDB().WithContext(ctx).Model(&model.PaymentRefund{}).
		Where("id = ? AND status = ?", id, model.RefundStatusPending).
		UpdateColumn("updated_at", gorm.Expr("CURRENT_TIMESTAMP")).Error
}

// ResolveFailed records a refund paid outside Stripe while preserving the provider's failed result.
func (r *RefundRepository) ResolveFailed(ctx context.Context, orderID, refundID, adminID, reference string) error {
	db := r.db.GetDB().WithContext(ctx)
	result := db.Model(&model.PaymentRefund{}).
		Where("id = ? AND order_id = ? AND status = ? AND resolved_at IS NULL", refundID, orderID, model.RefundStatusFailed).
		Updates(map[string]any{
			"resolved_at":          gorm.Expr("CURRENT_TIMESTAMP"),
			"resolved_by":          adminID,
			"resolution_reference": reference,
		})
	if result.Error != nil || result.RowsAffected == 1 {
		return result.Error
	}

	var refund model.PaymentRefund
	err := db.Where("id = ? AND order_id = ?", refundID, orderID).Take(&refund).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return apperror.ErrNotFound
	}
	if err != nil {
		return err
	}
	if refund.ResolvedAt != nil && refund.ResolutionReference != nil && *refund.ResolutionReference == reference {
		return nil
	}
	return apperror.WrapMessage(apperror.ErrConflict, nil, "This refund no longer needs manual resolution.")
}

// RecordResult writes both records together. Only a provider failure can supersede a success.
func (r *RefundRepository) RecordResult(ctx context.Context, job PendingRefund, providerRefundID string, refundStatus model.RefundStatus, paymentStatus model.PaymentStatus) error {
	refundFrom := []model.RefundStatus{model.RefundStatusPending}
	paymentFrom := []model.PaymentStatus{model.PaymentStatusRefundPending}
	if refundStatus == model.RefundStatusFailed {
		refundFrom = append(refundFrom, model.RefundStatusSucceeded)
		paymentFrom = append(paymentFrom, model.PaymentStatusRefunded)
	}
	return r.db.RunInTx(ctx, func(txDB dbs.Database) error {
		db := txDB.GetDB().WithContext(ctx)
		result := db.Model(&model.PaymentRefund{}).
			Where("id = ? AND status IN ? AND (provider_refund_id IS NULL OR provider_refund_id = ?)", job.ID, refundFrom, providerRefundID).
			Updates(map[string]any{"provider_refund_id": providerRefundID, "status": refundStatus})
		if result.Error != nil || result.RowsAffected == 0 || paymentStatus == model.PaymentStatusRefundPending {
			return result.Error
		}
		result = db.Model(&model.Payment{}).Where("id = ? AND status IN ?", job.PaymentID, paymentFrom).
			Update("status", paymentStatus)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("refund %s payment %s is no longer pending", job.ID, job.PaymentID)
		}
		return nil
	})
}
