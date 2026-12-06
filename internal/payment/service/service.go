package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"

	orderModel "goshop/internal/order/model"
	"goshop/internal/payment/model"
	"goshop/internal/payment/repository"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
	"goshop/pkg/payment"
)

const stripeProvider = "stripe"

//go:generate mockery --name=PaymentService
type PaymentService interface {
	// CreateIntentForOrder creates (or reuses) a payment intent for the given order. Idempotent
	// per order: a second call returns the existing intent instead of charging twice.
	CreateIntentForOrder(ctx context.Context, orderID string) (*payment.Intent, error)
	// CreateIntentForActor enforces order ownership (or admin role) before creating a payment intent.
	CreateIntentForActor(ctx context.Context, orderID, actorID, actorRole string) (*payment.Intent, error)
	// HandleWebhook verifies, deduplicates, and applies a provider webhook payload. Returns
	// nil for events that are valid but unrelated (ignored types, duplicates).
	HandleWebhook(ctx context.Context, payload []byte, signatureHeader string) error
}

// OrderQuery reads order metadata before external calls and locks the order row in the short persistence transaction.
type OrderQuery interface {
	GetOrderByID(ctx context.Context, id string) (*orderModel.Order, error)
	LockOrderForPayment(ctx context.Context, txDB dbs.Database, orderID string) (*orderModel.Order, error)
}

type paymentOrderUpdater interface {
	ApplyPaymentStatusInTx(ctx context.Context, txDB dbs.Database, orderID string, updatePayment func(orderModel.OrderStatus) (orderModel.OrderStatus, error)) (func(), error)
}

type intentCall struct {
	done chan struct{}
	val  *payment.Intent
	err  error
}

type intentGroup struct {
	mu    sync.Mutex
	calls map[string]*intentCall
}

func (g *intentGroup) do(ctx context.Context, key string, fn func() (*payment.Intent, error)) (*payment.Intent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*intentCall)
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		select {
		case <-c.done:
			return c.val, c.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c := &intentCall{done: make(chan struct{})}
	g.calls[key] = c
	g.mu.Unlock()

	normalReturn := false
	defer func() {
		if r := recover(); r != nil {
			c.err = fmt.Errorf("payment intent flight panicked: %v", r)
			g.mu.Lock()
			delete(g.calls, key)
			g.mu.Unlock()
			close(c.done)
			panic(r)
		}
		if !normalReturn && c.err == nil {
			c.err = errors.New("payment intent flight aborted unexpectedly")
		}
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(c.done)
	}()

	c.val, c.err = fn()
	normalReturn = true
	return c.val, c.err
}

type paymentService struct {
	provider     payment.Provider
	repo         repository.TransactionalPaymentRepository
	orderQuery   OrderQuery
	orderService paymentOrderUpdater
	providerName string
	flights      intentGroup
}

func NewPaymentService(
	provider payment.Provider,
	repo repository.TransactionalPaymentRepository,
	orderQuery OrderQuery,
	orderSvc paymentOrderUpdater,
) PaymentService {
	return &paymentService{
		provider:     provider,
		repo:         repo,
		orderQuery:   orderQuery,
		orderService: orderSvc,
		providerName: stripeProvider,
	}
}

func (s *paymentService) CreateIntentForOrder(ctx context.Context, orderID string) (*payment.Intent, error) {
	return s.createIntentForOrder(ctx, orderID, nil)
}

func (s *paymentService) CreateIntentForActor(ctx context.Context, orderID, actorID, actorRole string) (*payment.Intent, error) {
	return s.createIntentForOrder(ctx, orderID, func(order *orderModel.Order) error {
		if actorRole != "admin" && order.UserID != actorID {
			return apperror.ErrForbidden
		}
		return nil
	})
}

func (s *paymentService) createIntentForOrder(ctx context.Context, orderID string, authorize func(*orderModel.Order) error) (*payment.Intent, error) {
	// Stage 1: Lightweight read-only auth and validation without holding any DB row lock.
	order, err := s.orderQuery.GetOrderByID(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if authorize != nil {
		if err := authorize(order); err != nil {
			return nil, err
		}
	}
	if order.Status != orderModel.OrderStatusPendingPayment && order.Status != orderModel.OrderStatusPaymentFailed {
		return nil, fmt.Errorf("order %s cannot accept payment (status=%s)", order.ID, order.Status)
	}

	existing, err := s.repo.GetByOrderID(ctx, order.ID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if existing != nil {
		getCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return s.provider.GetIntent(getCtx, existing.ProviderIntentID)
	}
	if order.Status == orderModel.OrderStatusPaymentFailed {
		return nil, fmt.Errorf("order %s has no previous payment to retry", order.ID)
	}

	amount := payment.USDMinorUnits(order.FinalPrice)
	if amount < payment.MinimumUSDChargeCents {
		return nil, payment.ErrAmountTooLow
	}

	// Stage 2 & 3: Deduplicate in-process calls per order, call Stripe outside any DB tx,
	// then atomically record the intent inside a microsecond transaction.
	return s.flights.do(ctx, order.ID, func() (*payment.Intent, error) {
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()

		// Re-check before hitting Stripe in case another process/leader just committed.
		existing, err := s.repo.GetByOrderID(callCtx, order.ID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if existing != nil {
			return s.provider.GetIntent(callCtx, existing.ProviderIntentID)
		}

		intent, err := s.provider.CreateIntent(callCtx, payment.CreateIntentParams{
			Amount:         amount,
			Currency:       "usd",
			OrderID:        order.ID,
			IdempotencyKey: "order_" + order.ID,
		})
		if err != nil {
			return nil, err
		}

		var winningIntentID string
		err = s.repo.RunInTx(callCtx, func(txDB dbs.Database, txPayments repository.PaymentRepository) error {
			lockedOrder, err := s.orderQuery.LockOrderForPayment(callCtx, txDB, order.ID)
			if err != nil {
				return err
			}
			if lockedOrder.Status != orderModel.OrderStatusPendingPayment {
				return fmt.Errorf("order %s cannot accept payment (status=%s)", lockedOrder.ID, lockedOrder.Status)
			}
			if payment.USDMinorUnits(lockedOrder.FinalPrice) != amount {
				return fmt.Errorf("order %s amount changed during payment intent creation", lockedOrder.ID)
			}

			txExisting, err := txPayments.GetByOrderID(callCtx, lockedOrder.ID)
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if txExisting != nil {
				winningIntentID = txExisting.ProviderIntentID
				return nil
			}

			inserted, err := txPayments.CreateIdempotent(callCtx, &model.Payment{
				OrderID:          lockedOrder.ID,
				Provider:         s.providerName,
				ProviderIntentID: intent.ID,
				Amount:           amount,
				Currency:         "usd",
				Status:           model.PaymentStatusPending,
			})
			if err != nil {
				return err
			}
			if !inserted {
				txExisting, err = txPayments.GetByOrderID(callCtx, lockedOrder.ID)
				if err != nil {
					return err
				}
				winningIntentID = txExisting.ProviderIntentID
				return nil
			}
			winningIntentID = intent.ID
			return nil
		})
		if err != nil {
			return nil, err
		}
		if winningIntentID != "" && winningIntentID != intent.ID {
			return s.provider.GetIntent(callCtx, winningIntentID)
		}
		return intent, nil
	})
}

func (s *paymentService) HandleWebhook(ctx context.Context, payload []byte, signatureHeader string) error {
	event, err := s.provider.VerifyWebhook(payload, signatureHeader)
	if err != nil {
		return err
	}

	switch event.Type {
	case payment.EventPaymentSucceeded, payment.EventPaymentFailed, payment.EventPaymentCanceled,
		payment.EventPaymentProcessing, payment.EventPaymentRequiresAction:
		if event.ID == "" || event.OrderID == "" || event.PaymentIntentID == "" {
			return fmt.Errorf("webhook event %s missing event ID, order_id metadata or payment intent ID", event.ID)
		}
	case payment.EventRefundCreated, payment.EventRefundUpdated, payment.EventRefundFailed:
		if event.LocalRefundID == "" {
			return nil
		}
		if event.ID == "" || event.Refund == nil {
			return fmt.Errorf("refund webhook missing event ID or refund")
		}
	default:
		return nil
	}

	var afterCommit func()
	err = s.repo.RunInTx(ctx, func(txDB dbs.Database, txPayments repository.PaymentRepository) error {
		// A failed payment/order/inventory mutation rolls the event row back as well.
		if err := txPayments.RecordProviderEvent(ctx, s.providerName, event.ID); err != nil {
			if errors.Is(err, repository.ErrEventAlreadyProcessed) {
				return nil
			}
			return err
		}
		if event.Refund != nil {
			refunds := repository.NewRefundRepository(txDB)
			job, err := refunds.Get(ctx, s.providerName, event.LocalRefundID)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			return reconcileRefund(ctx, refunds, job, event.Refund)
		}
		var updateErr error
		afterCommit, updateErr = s.orderService.ApplyPaymentStatusInTx(ctx, txDB, event.OrderID, func(status orderModel.OrderStatus) (orderModel.OrderStatus, error) {
			return s.applyPaymentEvent(ctx, txPayments, event, status)
		})
		return updateErr
	})
	if err != nil {
		return err
	}
	if afterCommit != nil {
		afterCommit()
	}
	return nil
}

func (s *paymentService) applyPaymentEvent(ctx context.Context, txPayments repository.PaymentRepository, event *payment.Event, orderStatus orderModel.OrderStatus) (orderModel.OrderStatus, error) {
	rec, err := txPayments.GetByOrderID(ctx, event.OrderID)
	if err != nil {
		return "", err
	}
	if rec.ProviderIntentID != event.PaymentIntentID {
		return "", nil
	}
	switch rec.Status {
	case model.PaymentStatusRefundPending, model.PaymentStatusRefunded, model.PaymentStatusRefundFailed:
		return "", nil
	case model.PaymentStatusCanceled:
		if event.Type == payment.EventPaymentSucceeded {
			return "", apperror.ErrInvalidStatus
		}
		return "", nil
	}
	if orderStatus == orderModel.OrderStatusCancelled && event.Type == payment.EventPaymentSucceeded {
		return "", txPayments.QueueLateRefundInTx(ctx, rec)
	}
	if rec.Status == model.PaymentStatusSucceeded {
		if event.Type == payment.EventPaymentCanceled {
			return "", apperror.ErrInvalidStatus
		}
		if event.Type == payment.EventPaymentSucceeded && (orderStatus == orderModel.OrderStatusPendingPayment || orderStatus == orderModel.OrderStatusPaymentFailed) {
			return orderModel.OrderStatusPaid, nil
		}
		return "", nil
	}
	var nextOrderStatus orderModel.OrderStatus
	switch event.Type {
	case payment.EventPaymentSucceeded:
		rec.Status = model.PaymentStatusSucceeded
		nextOrderStatus = orderModel.OrderStatusPaid
	case payment.EventPaymentFailed:
		rec.Status = model.PaymentStatusFailed
		if orderStatus != orderModel.OrderStatusCancelled {
			nextOrderStatus = orderModel.OrderStatusPaymentFailed
		}
	case payment.EventPaymentCanceled:
		rec.Status = model.PaymentStatusCanceled
		nextOrderStatus = orderModel.OrderStatusCancelled
	case payment.EventPaymentProcessing:
		rec.Status = model.PaymentStatusProcessing
	case payment.EventPaymentRequiresAction:
		rec.Status = model.PaymentStatusRequiresAction
	}
	return nextOrderStatus, txPayments.Update(ctx, rec)
}
