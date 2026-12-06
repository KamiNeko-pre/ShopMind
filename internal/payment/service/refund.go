package service

import (
	"context"
	"fmt"
	"time"

	"github.com/quangdangfit/gocommon/logger"

	"goshop/internal/payment/model"
	"goshop/internal/payment/repository"
	"goshop/pkg/payment"
)

const (
	refundPollInterval = 5 * time.Second
	refundBatchSize    = 50
)

// RunRefundWorker uses the committed refund ledger as its retry queue, including after restart.
func RunRefundWorker(ctx context.Context, repo *repository.RefundRepository, provider payment.RefundProvider) {
	ticker := time.NewTicker(refundPollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := ProcessPendingRefunds(ctx, repo, provider); err != nil && ctx.Err() == nil {
			logger.Errorf("stripe refunds: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func ProcessPendingRefunds(ctx context.Context, repo *repository.RefundRepository, provider payment.RefundProvider) error {
	jobs, err := repo.ListPending(ctx, stripeProvider, refundBatchSize)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := processRefund(ctx, repo, provider, job); err != nil && ctx.Err() == nil {
			logger.Errorf("stripe refund %s: %v", job.ID, err)
			if err := repo.DeferPending(ctx, job.ID); err != nil {
				logger.Errorf("stripe refund %s retry: %v", job.ID, err)
			}
		}
	}
	return nil
}

func processRefund(ctx context.Context, repo *repository.RefundRepository, provider payment.RefundProvider, job repository.PendingRefund) error {
	var refund *payment.Refund
	var err error
	if job.ProviderRefundID != nil {
		refund, err = provider.GetRefund(ctx, *job.ProviderRefundID)
	} else {
		refund, err = provider.CreateRefund(ctx, job.ID, job.ProviderIntentID, job.Amount)
	}
	if err != nil {
		return err
	}
	return reconcileRefund(ctx, repo, job, refund)
}

func reconcileRefund(ctx context.Context, repo *repository.RefundRepository, job repository.PendingRefund, refund *payment.Refund) error {
	if refund == nil || refund.ID == "" || refund.PaymentIntentID != job.ProviderIntentID || refund.Amount != job.Amount || refund.Currency != job.Currency ||
		(job.ProviderRefundID != nil && refund.ID != *job.ProviderRefundID) {
		return fmt.Errorf("Stripe refund does not match the local ledger")
	}
	var refundStatus model.RefundStatus
	var paymentStatus model.PaymentStatus
	switch refund.Status {
	case "pending", "requires_action":
		refundStatus, paymentStatus = model.RefundStatusPending, model.PaymentStatusRefundPending
	case "succeeded":
		refundStatus, paymentStatus = model.RefundStatusSucceeded, model.PaymentStatusRefunded
	case "failed", "canceled":
		refundStatus, paymentStatus = model.RefundStatusFailed, model.PaymentStatusRefundFailed
	default:
		return fmt.Errorf("unexpected Stripe refund status %q", refund.Status)
	}
	return repo.RecordResult(ctx, job, refund.ID, refundStatus, paymentStatus)
}
