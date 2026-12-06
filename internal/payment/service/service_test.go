package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	orderModel "goshop/internal/order/model"
	"goshop/internal/payment/model"
	"goshop/internal/payment/repository"
	"goshop/pkg/apperror"
	"goshop/pkg/dbs"
	"goshop/pkg/payment"
)

type stubProvider struct {
	createFn func(ctx context.Context, p payment.CreateIntentParams) (*payment.Intent, error)
	getFn    func(ctx context.Context, id string) (*payment.Intent, error)
	verifyFn func(payload []byte, sig string) (*payment.Event, error)
}

func (s *stubProvider) CreateIntent(ctx context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
	return s.createFn(ctx, p)
}
func (s *stubProvider) GetIntent(ctx context.Context, id string) (*payment.Intent, error) {
	return s.getFn(ctx, id)
}
func (s *stubProvider) VerifyWebhook(payload []byte, sig string) (*payment.Event, error) {
	return s.verifyFn(payload, sig)
}

type stubRepo struct {
	getFn              func(ctx context.Context, orderID string) (*model.Payment, error)
	createFn           func(ctx context.Context, p *model.Payment) error
	createIdempotentFn func(ctx context.Context, p *model.Payment) (bool, error)
	updateFn           func(ctx context.Context, p *model.Payment) error
	recordFn           func(ctx context.Context, provider, eventID string) error
	onRollback         func()
	onTxEnter          func()
	onTxExit           func()
	createCall         int
	updateCall         int
}

func (s *stubRepo) RunInTx(_ context.Context, fn func(dbs.Database, repository.PaymentRepository) error) error {
	if s.onTxEnter != nil {
		s.onTxEnter()
	}
	if s.onTxExit != nil {
		defer s.onTxExit()
	}
	err := fn(nil, s)
	if err != nil && s.onRollback != nil {
		s.onRollback()
	}
	return err
}

func (s *stubRepo) GetByOrderID(ctx context.Context, o string) (*model.Payment, error) {
	return s.getFn(ctx, o)
}
func (s *stubRepo) Create(ctx context.Context, p *model.Payment) error {
	s.createCall++
	return s.createFn(ctx, p)
}
func (s *stubRepo) CreateIdempotent(ctx context.Context, p *model.Payment) (bool, error) {
	if s.createIdempotentFn != nil {
		s.createCall++
		return s.createIdempotentFn(ctx, p)
	}
	if err := s.Create(ctx, p); err != nil {
		return false, err
	}
	return true, nil
}
func (s *stubRepo) Update(ctx context.Context, p *model.Payment) error {
	s.updateCall++
	return s.updateFn(ctx, p)
}
func (s *stubRepo) RecordProviderEvent(ctx context.Context, provider, eventID string) error {
	return s.recordFn(ctx, provider, eventID)
}
func (s *stubRepo) MarkRefundPendingInTx(_ context.Context, _, _, _, _ string) (*model.PaymentRefund, error) {
	return nil, nil
}

func (s *stubRepo) QueueLateRefundInTx(_ context.Context, _ *model.Payment) error {
	return errors.New("unexpected late refund")
}

type stubOrderQuery struct {
	getFn  func(ctx context.Context, id string) (*orderModel.Order, error)
	lockFn func(ctx context.Context, txDB dbs.Database, id string) (*orderModel.Order, error)
}

func (s *stubOrderQuery) GetOrderByID(ctx context.Context, id string) (*orderModel.Order, error) {
	return s.getFn(ctx, id)
}

func (s *stubOrderQuery) LockOrderForPayment(ctx context.Context, txDB dbs.Database, id string) (*orderModel.Order, error) {
	if s.lockFn != nil {
		return s.lockFn(ctx, txDB, id)
	}
	return s.getFn(ctx, id)
}

type stubOrderUpdater struct {
	currentStatus orderModel.OrderStatus
	onTransition  func(orderModel.OrderStatus) error
}

func (s *stubOrderUpdater) ApplyPaymentStatusInTx(_ context.Context, _ dbs.Database, _ string, update func(orderModel.OrderStatus) (orderModel.OrderStatus, error)) (func(), error) {
	currentStatus := s.currentStatus
	if currentStatus == "" {
		currentStatus = orderModel.OrderStatusPendingPayment
	}
	status, err := update(currentStatus)
	if err != nil || status == "" || s.onTransition == nil {
		return nil, err
	}
	return nil, s.onTransition(status)
}

func newOrderSvcMock(t *testing.T) *stubOrderUpdater {
	t.Helper()
	return &stubOrderUpdater{}
}

func TestCreateIntent_OrderNotFound(t *testing.T) {
	osvc := newOrderSvcMock(t)
	q := &stubOrderQuery{getFn: func(_ context.Context, _ string) (*orderModel.Order, error) {
		return nil, errors.New("not found")
	}}
	svc := NewPaymentService(&stubProvider{}, &stubRepo{}, q, osvc)
	_, err := svc.CreateIntentForOrder(context.Background(), "o1")
	require.Error(t, err)
}

func TestCreateIntent_OrderNotPending(t *testing.T) {
	osvc := newOrderSvcMock(t)
	q := &stubOrderQuery{getFn: func(_ context.Context, _ string) (*orderModel.Order, error) {
		return &orderModel.Order{ID: "o1", Status: orderModel.OrderStatusPaid}, nil
	}}
	svc := NewPaymentService(&stubProvider{}, &stubRepo{}, q, osvc)
	_, err := svc.CreateIntentForOrder(context.Background(), "o1")
	require.Error(t, err)
}

func TestCreateIntent_ExistingRow_ReturnsCurrentIntentAfterPaymentFailure(t *testing.T) {
	for _, orderStatus := range []orderModel.OrderStatus{orderModel.OrderStatusPendingPayment, orderModel.OrderStatusPaymentFailed} {
		t.Run(string(orderStatus), func(t *testing.T) {
			q := &stubOrderQuery{getFn: func(context.Context, string) (*orderModel.Order, error) {
				return &orderModel.Order{ID: "o1", Status: orderStatus, FinalPrice: 10}, nil
			}}
			repo := &stubRepo{getFn: func(context.Context, string) (*model.Payment, error) {
				return &model.Payment{ProviderIntentID: "pi_1", Amount: 1000, Currency: "usd"}, nil
			}}
			prov := &stubProvider{
				createFn: func(context.Context, payment.CreateIntentParams) (*payment.Intent, error) {
					t.Fatal("a stored payment must retrieve its intent instead of creating another")
					return nil, nil
				},
				getFn: func(_ context.Context, id string) (*payment.Intent, error) {
					require.Equal(t, "pi_1", id)
					return &payment.Intent{ID: id, ClientSecret: "pi_1_secret_replay", Status: "requires_payment_method", Amount: 1000, Currency: "usd"}, nil
				},
			}
			svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))
			intent, err := svc.CreateIntentForOrder(context.Background(), "o1")
			require.NoError(t, err)
			require.Equal(t, "pi_1", intent.ID)
			require.Equal(t, "pi_1_secret_replay", intent.ClientSecret)
			require.Zero(t, repo.createCall)
		})
	}
}

func TestCreateIntent_GetPaymentErrorPropagates(t *testing.T) {
	osvc := newOrderSvcMock(t)
	q := &stubOrderQuery{getFn: func(_ context.Context, _ string) (*orderModel.Order, error) {
		return &orderModel.Order{ID: "o1", Status: orderModel.OrderStatusPendingPayment}, nil
	}}
	repo := &stubRepo{getFn: func(_ context.Context, _ string) (*model.Payment, error) {
		return nil, errors.New("db down")
	}}
	svc := NewPaymentService(&stubProvider{}, repo, q, osvc)
	_, err := svc.CreateIntentForOrder(context.Background(), "o1")
	require.Error(t, err)
}

func TestCreateIntent_CreatesNewWhenNoExisting(t *testing.T) {
	for _, tt := range []struct {
		price float64
		cents int64
	}{{19.99, 1999}, {0.50, 50}, {1.5, 150}} {
		q := &stubOrderQuery{getFn: func(context.Context, string) (*orderModel.Order, error) {
			return &orderModel.Order{ID: "o1", Status: orderModel.OrderStatusPendingPayment, FinalPrice: tt.price}, nil
		}}
		repo := &stubRepo{
			getFn: func(context.Context, string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound },
			createFn: func(_ context.Context, p *model.Payment) error {
				require.Equal(t, "stripe", p.Provider)
				require.Equal(t, tt.cents, p.Amount)
				return nil
			},
		}
		prov := &stubProvider{createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
			require.Equal(t, "order_o1", p.IdempotencyKey)
			require.Equal(t, tt.cents, p.Amount)
			return &payment.Intent{ID: "pi_new"}, nil
		}}
		svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))
		intent, err := svc.CreateIntentForOrder(context.Background(), "o1")
		require.NoError(t, err)
		require.Equal(t, "pi_new", intent.ID)
	}
}

func TestCreateIntent_ProviderError(t *testing.T) {
	osvc := newOrderSvcMock(t)
	q := &stubOrderQuery{getFn: func(_ context.Context, _ string) (*orderModel.Order, error) {
		return &orderModel.Order{ID: "o1", Status: orderModel.OrderStatusPendingPayment, FinalPrice: 10}, nil
	}}
	repo := &stubRepo{getFn: func(_ context.Context, _ string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound }}
	wantErr := errors.New("stripe down")
	prov := &stubProvider{createFn: func(_ context.Context, _ payment.CreateIntentParams) (*payment.Intent, error) {
		return nil, wantErr
	}}
	svc := NewPaymentService(prov, repo, q, osvc)
	_, err := svc.CreateIntentForOrder(context.Background(), "o1")
	require.ErrorIs(t, err, wantErr)
}

func TestCreateIntent_RepoCreateError(t *testing.T) {
	osvc := newOrderSvcMock(t)
	q := &stubOrderQuery{getFn: func(_ context.Context, _ string) (*orderModel.Order, error) {
		return &orderModel.Order{ID: "o1", Status: orderModel.OrderStatusPendingPayment, FinalPrice: 10}, nil
	}}
	wantErr := errors.New("disk full")
	repo := &stubRepo{
		getFn:    func(_ context.Context, _ string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound },
		createFn: func(_ context.Context, _ *model.Payment) error { return wantErr },
	}
	prov := &stubProvider{createFn: func(_ context.Context, _ payment.CreateIntentParams) (*payment.Intent, error) {
		return &payment.Intent{ID: "pi"}, nil
	}}
	svc := NewPaymentService(prov, repo, q, osvc)
	_, err := svc.CreateIntentForOrder(context.Background(), "o1")
	require.ErrorIs(t, err, wantErr)
}

func TestCreateIntentForActor_IDOR(t *testing.T) {
	osvc := newOrderSvcMock(t)
	q := &stubOrderQuery{getFn: func(_ context.Context, _ string) (*orderModel.Order, error) {
		return &orderModel.Order{ID: "o1", UserID: "owner-1", Status: orderModel.OrderStatusPendingPayment, FinalPrice: 10}, nil
	}}
	repo := &stubRepo{
		getFn:    func(_ context.Context, _ string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound },
		createFn: func(_ context.Context, _ *model.Payment) error { return nil },
	}
	prov := &stubProvider{createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
		return &payment.Intent{ID: "pi_1", Amount: p.Amount, Currency: p.Currency}, nil
	}}
	svc := NewPaymentService(prov, repo, q, osvc)

	_, err := svc.CreateIntentForActor(context.Background(), "o1", "intruder", "customer")
	require.ErrorIs(t, err, apperror.ErrForbidden)

	intent, err := svc.CreateIntentForActor(context.Background(), "o1", "owner-1", "customer")
	require.NoError(t, err)
	require.Equal(t, "pi_1", intent.ID)

	intent, err = svc.CreateIntentForActor(context.Background(), "o1", "admin-1", "admin")
	require.NoError(t, err)
	require.Equal(t, "pi_1", intent.ID)
}

func TestHandleWebhook_VerifyError(t *testing.T) {
	prov := &stubProvider{verifyFn: func(_ []byte, _ string) (*payment.Event, error) {
		return nil, payment.ErrInvalidSignature
	}}
	svc := NewPaymentService(prov, &stubRepo{}, &stubOrderQuery{}, newOrderSvcMock(t))
	require.Error(t, svc.HandleWebhook(context.Background(), nil, "sig"))
}

func TestHandleWebhook_DuplicateIsNoop(t *testing.T) {
	prov := &stubProvider{verifyFn: func(_ []byte, _ string) (*payment.Event, error) {
		return &payment.Event{ID: "evt_1", OrderID: "o1", PaymentIntentID: "pi_1", Type: payment.EventPaymentSucceeded}, nil
	}}
	repo := &stubRepo{recordFn: func(_ context.Context, _, _ string) error { return repository.ErrEventAlreadyProcessed }}
	svc := NewPaymentService(prov, repo, &stubOrderQuery{}, newOrderSvcMock(t))
	require.NoError(t, svc.HandleWebhook(context.Background(), nil, "sig"))
}

func TestHandleWebhook_RecordError(t *testing.T) {
	prov := &stubProvider{verifyFn: func(_ []byte, _ string) (*payment.Event, error) {
		return &payment.Event{ID: "evt_1", OrderID: "o1", PaymentIntentID: "pi_1", Type: payment.EventPaymentSucceeded}, nil
	}}
	repo := &stubRepo{recordFn: func(_ context.Context, _, _ string) error { return errors.New("db down") }}
	svc := NewPaymentService(prov, repo, &stubOrderQuery{}, newOrderSvcMock(t))
	require.Error(t, svc.HandleWebhook(context.Background(), nil, "sig"))
}

func TestHandleWebhook_MissingOrderID(t *testing.T) {
	prov := &stubProvider{verifyFn: func(_ []byte, _ string) (*payment.Event, error) {
		return &payment.Event{ID: "evt_1", PaymentIntentID: "pi_1", Type: payment.EventPaymentSucceeded}, nil
	}}
	repo := &stubRepo{recordFn: func(_ context.Context, _, _ string) error { return nil }}
	svc := NewPaymentService(prov, repo, &stubOrderQuery{}, newOrderSvcMock(t))
	require.Error(t, svc.HandleWebhook(context.Background(), nil, "sig"))
}

func TestHandleWebhook_GetByOrderError(t *testing.T) {
	prov := &stubProvider{verifyFn: func(_ []byte, _ string) (*payment.Event, error) {
		return &payment.Event{ID: "evt", OrderID: "o1", PaymentIntentID: "pi_1", Type: payment.EventPaymentSucceeded}, nil
	}}
	repo := &stubRepo{
		recordFn: func(_ context.Context, _, _ string) error { return nil },
		getFn:    func(_ context.Context, _ string) (*model.Payment, error) { return nil, errors.New("gone") },
	}
	svc := NewPaymentService(prov, repo, &stubOrderQuery{}, newOrderSvcMock(t))
	require.Error(t, svc.HandleWebhook(context.Background(), nil, "sig"))
}

func newWebhookSvc(t *testing.T, evt payment.EventType) (PaymentService, *stubRepo, *stubOrderUpdater) {
	prov := &stubProvider{verifyFn: func(_ []byte, _ string) (*payment.Event, error) {
		return &payment.Event{ID: "evt", OrderID: "o1", PaymentIntentID: "pi_1", Type: evt}, nil
	}}
	repo := &stubRepo{
		recordFn: func(_ context.Context, _, _ string) error { return nil },
		getFn: func(_ context.Context, _ string) (*model.Payment, error) {
			return &model.Payment{ID: "p1", ProviderIntentID: "pi_1", Status: model.PaymentStatusPending}, nil
		},
		updateFn: func(_ context.Context, _ *model.Payment) error { return nil },
	}
	osvc := newOrderSvcMock(t)
	return NewPaymentService(prov, repo, &stubOrderQuery{}, osvc), repo, osvc
}

func TestHandleWebhook_PerEventType(t *testing.T) {
	tests := []struct {
		name        string
		event       payment.EventType
		updateErr   bool
		orderStatus orderModel.OrderStatus
		orderErr    bool
	}{
		{"succeeded_happy", payment.EventPaymentSucceeded, false, orderModel.OrderStatusPaid, false},
		{"succeeded_update_error", payment.EventPaymentSucceeded, true, "", false},
		{"succeeded_mark_paid_error", payment.EventPaymentSucceeded, false, orderModel.OrderStatusPaid, true},

		{"failed_happy", payment.EventPaymentFailed, false, orderModel.OrderStatusPaymentFailed, false},
		{"failed_update_error", payment.EventPaymentFailed, true, "", false},
		{"failed_order_update_error", payment.EventPaymentFailed, false, orderModel.OrderStatusPaymentFailed, true},

		{"canceled_happy", payment.EventPaymentCanceled, false, orderModel.OrderStatusCancelled, false},
		{"canceled_update_error", payment.EventPaymentCanceled, true, "", false},
		{"canceled_order_update_error", payment.EventPaymentCanceled, false, orderModel.OrderStatusCancelled, true},

		{"processing_happy", payment.EventPaymentProcessing, false, "", false},
		{"processing_update_error", payment.EventPaymentProcessing, true, "", false},

		{"requires_action_happy", payment.EventPaymentRequiresAction, false, "", false},
		{"requires_action_update_error", payment.EventPaymentRequiresAction, true, "", false},

		{"unknown_event_ignored", payment.EventType("unknown.weird"), false, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, repo, osvc := newWebhookSvc(t, tt.event)
			if tt.updateErr {
				repo.updateFn = func(_ context.Context, _ *model.Payment) error { return errors.New("db") }
			}
			var orderStatus orderModel.OrderStatus
			osvc.onTransition = func(status orderModel.OrderStatus) error {
				orderStatus = status
				if tt.orderErr {
					return errors.New("order update failed")
				}
				return nil
			}

			err := svc.HandleWebhook(context.Background(), nil, "sig")
			require.Equal(t, tt.orderStatus, orderStatus)
			if tt.updateErr || tt.orderErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				if tt.event == payment.EventPaymentSucceeded {
					require.Equal(t, 1, repo.updateCall)
				}
			}
		})
	}

	t.Run("failed_after_local_cancel", func(t *testing.T) {
		svc, repo, osvc := newWebhookSvc(t, payment.EventPaymentFailed)
		osvc.currentStatus = orderModel.OrderStatusCancelled
		osvc.onTransition = func(orderModel.OrderStatus) error { return apperror.ErrInvalidStatus }
		repo.updateFn = func(_ context.Context, rec *model.Payment) error {
			require.Equal(t, model.PaymentStatusFailed, rec.Status)
			return nil
		}

		require.NoError(t, svc.HandleWebhook(context.Background(), nil, "sig"))
		require.Equal(t, 1, repo.updateCall)
	})
}

func TestHandleWebhook_CanceledRejectsSucceededPayment(t *testing.T) {
	prov := &stubProvider{verifyFn: func(_ []byte, _ string) (*payment.Event, error) {
		return &payment.Event{ID: "evt_late_cancel", OrderID: "o1", PaymentIntentID: "pi_1", Type: payment.EventPaymentCanceled}, nil
	}}
	repo := &stubRepo{
		recordFn: func(_ context.Context, _, _ string) error { return nil },
		getFn: func(_ context.Context, _ string) (*model.Payment, error) {
			return &model.Payment{ID: "p1", OrderID: "o1", ProviderIntentID: "pi_1", Status: model.PaymentStatusSucceeded}, nil
		},
		updateFn: func(_ context.Context, _ *model.Payment) error {
			t.Fatal("repo.Update must not be called when payment is already succeeded")
			return nil
		},
	}
	osvc := newOrderSvcMock(t)
	svc := NewPaymentService(prov, repo, &stubOrderQuery{}, osvc)

	err := svc.HandleWebhook(context.Background(), nil, "sig")
	require.ErrorIs(t, err, apperror.ErrInvalidStatus)
	require.Equal(t, 0, repo.updateCall)
}

func TestHandleWebhook_LateNonterminalEventsKeepSucceededPayment(t *testing.T) {
	for _, eventType := range []payment.EventType{payment.EventPaymentProcessing, payment.EventPaymentRequiresAction, payment.EventPaymentFailed} {
		t.Run(string(eventType), func(t *testing.T) {
			prov := &stubProvider{verifyFn: func([]byte, string) (*payment.Event, error) {
				return &payment.Event{ID: "evt_late", OrderID: "o1", PaymentIntentID: "pi_1", Type: eventType}, nil
			}}
			repo := &stubRepo{
				recordFn: func(context.Context, string, string) error { return nil },
				getFn: func(context.Context, string) (*model.Payment, error) {
					return &model.Payment{ID: "p1", OrderID: "o1", ProviderIntentID: "pi_1", Status: model.PaymentStatusSucceeded}, nil
				},
				updateFn: func(context.Context, *model.Payment) error {
					return errors.New("late event attempted to overwrite payment")
				},
			}
			svc := NewPaymentService(prov, repo, &stubOrderQuery{}, newOrderSvcMock(t))
			require.NoError(t, svc.HandleWebhook(context.Background(), nil, "sig"))
			require.Zero(t, repo.updateCall)
		})
	}
}

func TestHandleWebhook_RetriesSameEventAfterTemporaryFailure(t *testing.T) {
	for _, failDuringUpdate := range []bool{false, true} {
		firstAttempt := true
		recorded := false
		wantErr := errors.New("temporary database failure")
		prov := &stubProvider{verifyFn: func([]byte, string) (*payment.Event, error) {
			return &payment.Event{ID: "evt_retried", OrderID: "o1", PaymentIntentID: "pi_1", Type: payment.EventPaymentProcessing}, nil
		}}
		repo := &stubRepo{
			onRollback: func() { recorded = false },
			recordFn: func(context.Context, string, string) error {
				if recorded {
					return repository.ErrEventAlreadyProcessed
				}
				recorded = true
				return nil
			},
			getFn: func(context.Context, string) (*model.Payment, error) {
				if firstAttempt && !failDuringUpdate {
					return nil, wantErr
				}
				return &model.Payment{ID: "p1", OrderID: "o1", ProviderIntentID: "pi_1", Status: model.PaymentStatusPending}, nil
			},
			updateFn: func(context.Context, *model.Payment) error {
				if firstAttempt && failDuringUpdate {
					return wantErr
				}
				return nil
			},
		}
		svc := NewPaymentService(prov, repo, &stubOrderQuery{}, newOrderSvcMock(t))
		require.ErrorIs(t, svc.HandleWebhook(context.Background(), nil, "sig"), wantErr)
		firstAttempt = false
		failedUpdates := repo.updateCall
		require.NoError(t, svc.HandleWebhook(context.Background(), nil, "sig"))
		require.Equal(t, failedUpdates+1, repo.updateCall)
		require.NoError(t, svc.HandleWebhook(context.Background(), nil, "sig"))
		require.Equal(t, failedUpdates+1, repo.updateCall, "committed events must still be deduplicated")
	}
}

func TestCreateIntent_DoesNotHoldDBTransactionDuringStripeHTTP(t *testing.T) {
	var inTx atomic.Bool
	var txCount atomic.Int32
	var createCalls atomic.Int32

	q := &stubOrderQuery{
		getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
			require.False(t, inTx.Load(), "GetOrderByID must run outside DB transaction")
			return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 25}, nil
		},
		lockFn: func(_ context.Context, _ dbs.Database, id string) (*orderModel.Order, error) {
			require.True(t, inTx.Load(), "LockOrderForPayment must run inside short DB transaction")
			return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 25}, nil
		},
	}
	repo := &stubRepo{
		onTxEnter: func() {
			inTx.Store(true)
			txCount.Add(1)
		},
		onTxExit: func() {
			inTx.Store(false)
		},
		getFn: func(_ context.Context, _ string) (*model.Payment, error) {
			return nil, gorm.ErrRecordNotFound
		},
		createFn: func(_ context.Context, p *model.Payment) error {
			require.True(t, inTx.Load(), "CreateIdempotent must run inside short DB transaction")
			require.Equal(t, "pi_no_lock", p.ProviderIntentID)
			return nil
		},
	}
	prov := &stubProvider{
		createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
			require.False(t, inTx.Load(), "provider.CreateIntent must NOT be called while holding a DB transaction")
			createCalls.Add(1)
			return &payment.Intent{ID: "pi_no_lock", Amount: p.Amount, Currency: p.Currency}, nil
		},
	}

	svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))
	intent, err := svc.CreateIntentForOrder(context.Background(), "o-tx-free")
	require.NoError(t, err)
	require.Equal(t, "pi_no_lock", intent.ID)
	require.Equal(t, int32(1), createCalls.Load())
	require.Equal(t, int32(1), txCount.Load())
	require.False(t, inTx.Load())
}

func TestCreateIntent_ConcurrentSameOrder_SingleStripeCallAndAll200(t *testing.T) {
	const workers = 8
	var mu sync.Mutex
	var stored *model.Payment
	var createCalls atomic.Int32
	var insertCalls atomic.Int32
	stripeEntered := make(chan struct{})
	releaseStripe := make(chan struct{})

	q := &stubOrderQuery{
		getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
			return &orderModel.Order{ID: id, UserID: "buyer-1", Status: orderModel.OrderStatusPendingPayment, FinalPrice: 42}, nil
		},
	}
	repo := &stubRepo{
		getFn: func(_ context.Context, _ string) (*model.Payment, error) {
			mu.Lock()
			defer mu.Unlock()
			if stored == nil {
				return nil, gorm.ErrRecordNotFound
			}
			cp := *stored
			return &cp, nil
		},
		createIdempotentFn: func(_ context.Context, p *model.Payment) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			insertCalls.Add(1)
			if stored != nil {
				return false, nil
			}
			cp := *p
			stored = &cp
			return true, nil
		},
	}
	prov := &stubProvider{
		createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
			if createCalls.Add(1) == 1 {
				close(stripeEntered)
			}
			<-releaseStripe
			return &payment.Intent{
				ID:           "pi_singleflight_1",
				ClientSecret: "cs_singleflight_1",
				Amount:       p.Amount,
				Currency:     p.Currency,
				Status:       "requires_payment_method",
			}, nil
		},
		getFn: func(_ context.Context, id string) (*payment.Intent, error) {
			return &payment.Intent{ID: id, ClientSecret: "cs_singleflight_1", Amount: 4200, Currency: "usd"}, nil
		},
	}

	svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))

	start := make(chan struct{})
	results := make([]*payment.Intent, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = svc.CreateIntentForOrder(context.Background(), "o-concurrent")
		}(i)
	}
	close(start)
	<-stripeEntered
	// Let the remaining goroutines pile onto the in-flight singleflight slot before releasing Stripe.
	time.Sleep(15 * time.Millisecond)
	close(releaseStripe)
	wg.Wait()

	require.Equal(t, int32(1), createCalls.Load(), "only one Stripe CreateIntent call should be made")
	require.Equal(t, int32(1), insertCalls.Load(), "only one local payments row should be written")
	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		require.NotNil(t, results[i])
		require.Equal(t, "pi_singleflight_1", results[i].ID)
	}
}

func TestCreateIntent_CrossProcessDuplicateInsert_ReturnsSameIntent(t *testing.T) {
	t.Run("detected_in_short_tx_before_insert", func(t *testing.T) {
		var mu sync.Mutex
		var stored *model.Payment
		var inTx atomic.Bool
		var getIntentCalls atomic.Int32
		var createIdempotentCalled atomic.Bool

		q := &stubOrderQuery{
			getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
				return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 15}, nil
			},
		}
		repo := &stubRepo{
			onTxEnter: func() { inTx.Store(true) },
			onTxExit:  func() { inTx.Store(false) },
			getFn: func(_ context.Context, _ string) (*model.Payment, error) {
				mu.Lock()
				defer mu.Unlock()
				if stored == nil {
					return nil, gorm.ErrRecordNotFound
				}
				cp := *stored
				return &cp, nil
			},
			createIdempotentFn: func(_ context.Context, _ *model.Payment) (bool, error) {
				createIdempotentCalled.Store(true)
				return true, nil
			},
		}
		prov := &stubProvider{
			createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
				// Simulate another API process committing a payment row while this process was calling Stripe.
				mu.Lock()
				stored = &model.Payment{
					ID:               "pay-winner",
					OrderID:          p.OrderID,
					Provider:         "stripe",
					ProviderIntentID: "pi_winner",
					Amount:           p.Amount,
					Currency:         "usd",
					Status:           model.PaymentStatusPending,
				}
				mu.Unlock()
				return &payment.Intent{ID: "pi_loser", Amount: p.Amount, Currency: p.Currency}, nil
			},
			getFn: func(_ context.Context, id string) (*payment.Intent, error) {
				require.False(t, inTx.Load(), "GetIntent must be called outside DB transaction")
				require.Equal(t, "pi_winner", id)
				getIntentCalls.Add(1)
				return &payment.Intent{ID: "pi_winner", ClientSecret: "cs_winner", Amount: 1500, Currency: "usd"}, nil
			},
		}

		svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))
		intent, err := svc.CreateIntentForOrder(context.Background(), "o-cross")
		require.NoError(t, err)
		require.Equal(t, "pi_winner", intent.ID)
		require.False(t, createIdempotentCalled.Load(), "must skip duplicate write when row is found in tx")
		require.Equal(t, int32(1), getIntentCalls.Load())
	})

	t.Run("unique_conflict_handled_idempotently", func(t *testing.T) {
		var mu sync.Mutex
		var stored *model.Payment
		var inTx atomic.Bool
		var txReadCount atomic.Int32

		q := &stubOrderQuery{
			getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
				return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 15}, nil
			},
		}
		repo := &stubRepo{
			onTxEnter: func() { inTx.Store(true) },
			onTxExit:  func() { inTx.Store(false) },
			getFn: func(_ context.Context, orderID string) (*model.Payment, error) {
				mu.Lock()
				defer mu.Unlock()
				if inTx.Load() && txReadCount.Add(1) == 1 {
					// Simulate snapshot/read before ON CONFLICT DO NOTHING fires.
					return nil, gorm.ErrRecordNotFound
				}
				if stored == nil {
					return nil, gorm.ErrRecordNotFound
				}
				cp := *stored
				return &cp, nil
			},
			createIdempotentFn: func(_ context.Context, p *model.Payment) (bool, error) {
				mu.Lock()
				defer mu.Unlock()
				stored = &model.Payment{
					ID:               "pay-existing",
					OrderID:          p.OrderID,
					Provider:         "stripe",
					ProviderIntentID: "pi_same",
					Amount:           p.Amount,
					Currency:         "usd",
					Status:           model.PaymentStatusPending,
				}
				return false, nil
			},
		}
		prov := &stubProvider{
			createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
				return &payment.Intent{ID: "pi_same", ClientSecret: "cs_same", Amount: p.Amount, Currency: p.Currency}, nil
			},
			getFn: func(_ context.Context, id string) (*payment.Intent, error) {
				t.Fatalf("GetIntent should not be called when existing intent matches created intent %s", id)
				return nil, nil
			},
		}

		svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))
		intent, err := svc.CreateIntentForOrder(context.Background(), "o-conflict")
		require.NoError(t, err)
		require.Equal(t, "pi_same", intent.ID)
	})
}

func TestCreateIntent_UnauthorizedCallerCannotJoinSingleflight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	q := &stubOrderQuery{
		getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
			return &orderModel.Order{
				ID:         id,
				UserID:     "owner-1",
				Status:     orderModel.OrderStatusPendingPayment,
				FinalPrice: 30,
			}, nil
		},
	}
	repo := &stubRepo{
		getFn:    func(_ context.Context, _ string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound },
		createFn: func(_ context.Context, _ *model.Payment) error { return nil },
	}
	prov := &stubProvider{
		createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
			close(started)
			<-release
			return &payment.Intent{ID: "pi_owner", Amount: p.Amount, Currency: p.Currency}, nil
		},
	}

	svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))

	ownerDone := make(chan struct {
		intent *payment.Intent
		err    error
	}, 1)
	go func() {
		intent, err := svc.CreateIntentForActor(context.Background(), "o-idor", "owner-1", "customer")
		ownerDone <- struct {
			intent *payment.Intent
			err    error
		}{intent: intent, err: err}
	}()

	<-started

	// While owner-1 is blocked mid-Stripe HTTP inside singleflight, an unauthorized caller
	// must be rejected immediately with ErrForbidden without waiting on or joining singleflight.
	intruderDone := make(chan error, 1)
	go func() {
		_, err := svc.CreateIntentForActor(context.Background(), "o-idor", "intruder", "customer")
		intruderDone <- err
	}()

	select {
	case err := <-intruderDone:
		require.ErrorIs(t, err, apperror.ErrForbidden)
	case <-time.After(500 * time.Millisecond):
		close(release)
		t.Fatal("unauthorized caller blocked on singleflight instead of failing immediately with ErrForbidden")
	}

	close(release)
	res := <-ownerDone
	require.NoError(t, res.err)
	require.Equal(t, "pi_owner", res.intent.ID)
}

func TestCreateIntent_OrderChangedDuringStripeCallAbortsTxWithoutDirtyWrite(t *testing.T) {
	t.Run("cancelled_during_stripe", func(t *testing.T) {
		createCalled := false
		q := &stubOrderQuery{
			getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
				return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 20}, nil
			},
			lockFn: func(_ context.Context, _ dbs.Database, id string) (*orderModel.Order, error) {
				return &orderModel.Order{ID: id, Status: orderModel.OrderStatusCancelled, FinalPrice: 20}, nil
			},
		}
		repo := &stubRepo{
			getFn: func(_ context.Context, _ string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound },
			createIdempotentFn: func(_ context.Context, _ *model.Payment) (bool, error) {
				createCalled = true
				return true, nil
			},
		}
		prov := &stubProvider{
			createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
				return &payment.Intent{ID: "pi_1", Amount: p.Amount, Currency: p.Currency}, nil
			},
		}
		svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))
		_, err := svc.CreateIntentForOrder(context.Background(), "o-cancel")
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot accept payment")
		require.False(t, createCalled)
	})

	t.Run("amount_changed_during_stripe", func(t *testing.T) {
		createCalled := false
		q := &stubOrderQuery{
			getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
				return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 20}, nil
			},
			lockFn: func(_ context.Context, _ dbs.Database, id string) (*orderModel.Order, error) {
				return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 15}, nil
			},
		}
		repo := &stubRepo{
			getFn: func(_ context.Context, _ string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound },
			createIdempotentFn: func(_ context.Context, _ *model.Payment) (bool, error) {
				createCalled = true
				return true, nil
			},
		}
		prov := &stubProvider{
			createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
				return &payment.Intent{ID: "pi_1", Amount: p.Amount, Currency: p.Currency}, nil
			},
		}
		svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))
		_, err := svc.CreateIntentForOrder(context.Background(), "o-reprice")
		require.Error(t, err)
		require.Contains(t, err.Error(), "amount changed")
		require.False(t, createCalled)
	})
}

func TestCreateIntent_WaiterRespectsContextCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	q := &stubOrderQuery{
		getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
			return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 10}, nil
		},
	}
	repo := &stubRepo{
		getFn:    func(_ context.Context, _ string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound },
		createFn: func(_ context.Context, _ *model.Payment) error { return nil },
	}
	prov := &stubProvider{
		createFn: func(_ context.Context, p payment.CreateIntentParams) (*payment.Intent, error) {
			close(started)
			<-release
			return &payment.Intent{ID: "pi_ok", Amount: p.Amount, Currency: p.Currency}, nil
		},
	}
	svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))

	leaderDone := make(chan error, 1)
	go func() {
		_, err := svc.CreateIntentForOrder(context.Background(), "o-wait-cancel")
		leaderDone <- err
	}()
	<-started

	waiterCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := svc.CreateIntentForOrder(waiterCtx, "o-wait-cancel")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	close(release)
	require.NoError(t, <-leaderDone)
}

func TestCreateIntent_LeaderPanicPropagatesErrorToWaiterAndRePanicsLeader(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})

	q := &stubOrderQuery{
		getFn: func(_ context.Context, id string) (*orderModel.Order, error) {
			return &orderModel.Order{ID: id, Status: orderModel.OrderStatusPendingPayment, FinalPrice: 10}, nil
		},
	}
	repo := &stubRepo{
		getFn: func(_ context.Context, _ string) (*model.Payment, error) { return nil, gorm.ErrRecordNotFound },
	}
	prov := &stubProvider{
		createFn: func(_ context.Context, _ payment.CreateIntentParams) (*payment.Intent, error) {
			close(started)
			<-release
			panic("unexpected provider crash")
		},
	}

	svc := NewPaymentService(prov, repo, q, newOrderSvcMock(t))

	leaderPanic := make(chan any, 1)
	go func() {
		defer func() {
			leaderPanic <- recover()
		}()
		_, _ = svc.CreateIntentForOrder(context.Background(), "o-panic")
	}()
	<-started

	type waiterResult struct {
		intent *payment.Intent
		err    error
	}
	waiterDone := make(chan waiterResult, 1)
	go func() {
		intent, err := svc.CreateIntentForOrder(context.Background(), "o-panic")
		waiterDone <- waiterResult{intent: intent, err: err}
	}()

	// Give the waiter a moment to attach to the in-flight singleflight call before triggering panic.
	time.Sleep(15 * time.Millisecond)
	close(release)

	recovered := <-leaderPanic
	require.Equal(t, "unexpected provider crash", recovered)

	res := <-waiterDone
	require.Nil(t, res.intent)
	require.Error(t, res.err)
	require.Contains(t, res.err.Error(), "unexpected provider crash")
}
