package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"goshop/internal/agent/loop"
	"goshop/internal/agent/model"
	agentRepo "goshop/internal/agent/repository"
	"goshop/internal/agent/solver"
	"goshop/internal/agent/tools"
	"goshop/internal/order/domain"
	orderModel "goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	paymentModel "goshop/internal/payment/model"
	paymentRepo "goshop/internal/payment/repository"
	"goshop/pkg/apperror"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/pkg/llm"
	"goshop/pkg/paging"
)

// --- Lightweight in-memory fakes for unit testing ---

type fakeDB struct {
	mu       sync.Mutex
	onCommit func()
}

func (f *fakeDB) GetDB() *gorm.DB                                             { return nil }
func (f *fakeDB) AutoMigrate(...any) error                                    { return nil }
func (f *fakeDB) WithTransaction(fn func() error) error                       { return fn() }
func (f *fakeDB) Create(context.Context, any) error                           { return nil }
func (f *fakeDB) CreateInBatches(context.Context, any, int) error             { return nil }
func (f *fakeDB) Update(context.Context, any) error                           { return nil }
func (f *fakeDB) Delete(context.Context, any, ...dbs.FindOption) error        { return nil }
func (f *fakeDB) FindById(context.Context, string, any) error                 { return nil }
func (f *fakeDB) FindOne(context.Context, any, ...dbs.FindOption) error       { return nil }
func (f *fakeDB) Find(context.Context, any, ...dbs.FindOption) error          { return nil }
func (f *fakeDB) Count(context.Context, any, *int64, ...dbs.FindOption) error { return nil }
func (f *fakeDB) RunInTx(_ context.Context, fn func(txDB dbs.Database) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := fn(f)
	if err == nil && f.onCommit != nil {
		f.onCommit()
	}
	return err
}

type fakeProposalRepo struct {
	mu        sync.Mutex
	proposals map[string]*model.AgentActionProposal
	seq       int
}

func newFakeProposalRepo() *fakeProposalRepo {
	return &fakeProposalRepo{proposals: make(map[string]*model.AgentActionProposal)}
}

func (r *fakeProposalRepo) Create(_ context.Context, p *model.AgentActionProposal) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.ID == "" {
		r.seq++
		p.ID = "prop-" + string(rune('0'+r.seq))
	}
	cp := *p
	r.proposals[p.ID] = &cp
	return nil
}

func (r *fakeProposalRepo) CreateInTx(ctx context.Context, _ dbs.Database, p *model.AgentActionProposal) error {
	return r.Create(ctx, p)
}

func (r *fakeProposalRepo) GetByID(_ context.Context, id string) (*model.AgentActionProposal, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.proposals[id]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *p
	return &cp, nil
}

func (r *fakeProposalRepo) GetByIDForUpdate(_ context.Context, _ dbs.Database, id string) (*model.AgentActionProposal, error) {
	return r.GetByID(context.Background(), id)
}

func (r *fakeProposalRepo) UpdateInTx(_ context.Context, _ dbs.Database, p *model.AgentActionProposal) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *p
	r.proposals[p.ID] = &cp
	return nil
}

func (r *fakeProposalRepo) ListBySession(_ context.Context, sessionID string) ([]*model.AgentActionProposal, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*model.AgentActionProposal
	for _, p := range r.proposals {
		if p.SessionID == sessionID {
			cp := *p
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *fakeProposalRepo) ListAdminQueue(_ context.Context, status string, limit, offset int) ([]*model.AgentActionProposal, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if status == "" {
		status = model.ProposalStatusPending
	}
	var out []*model.AgentActionProposal
	for _, p := range r.proposals {
		if p.RequiredRole == model.RequiredRoleAdmin && p.Status == status {
			cp := *p
			out = append(out, &cp)
		}
	}
	return out, int64(len(out)), nil
}

type fakeSessionRepo struct {
	mu       sync.Mutex
	sessions map[string]*model.AgentSession
	messages map[string][]*model.AgentMessage
	seq      int
}

func newFakeSessionRepo() *fakeSessionRepo {
	return &fakeSessionRepo{
		sessions: make(map[string]*model.AgentSession),
		messages: make(map[string][]*model.AgentMessage),
	}
}

func (r *fakeSessionRepo) Create(_ context.Context, s *model.AgentSession) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.ID == "" {
		r.seq++
		s.ID = "sess-" + string(rune('0'+r.seq))
	}
	if s.Scene == "" {
		s.Scene = model.SessionSceneGeneral
	}
	if s.Status == "" {
		s.Status = model.SessionStatusActive
	}
	cp := *s
	r.sessions[s.ID] = &cp
	return nil
}

func (r *fakeSessionRepo) GetByID(_ context.Context, id string) (*model.AgentSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[id]
	if !ok {
		return nil, gorm.ErrRecordNotFound
	}
	cp := *s
	return &cp, nil
}

func (r *fakeSessionRepo) UpdateStatus(_ context.Context, id, status string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[id]; ok {
		s.Status = status
	}
	return nil
}

func (r *fakeSessionRepo) UpdateActiveOrder(_ context.Context, id string, activeOrderID *string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.sessions[id]; ok {
		s.ActiveOrderID = activeOrderID
	}
	return nil
}

func (r *fakeSessionRepo) AppendMessage(_ context.Context, m *model.AgentMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m.Seq <= 0 {
		m.Seq = len(r.messages[m.SessionID]) + 1
	}
	cp := *m
	r.messages[m.SessionID] = append(r.messages[m.SessionID], &cp)
	return nil
}

func (r *fakeSessionRepo) AppendMessages(ctx context.Context, _ string, messages []*model.AgentMessage) error {
	for _, msg := range messages {
		if err := r.AppendMessage(ctx, msg); err != nil {
			return err
		}
	}
	return nil
}

func (r *fakeSessionRepo) ListMessages(_ context.Context, sessionID string) ([]*model.AgentMessage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*model.AgentMessage(nil), r.messages[sessionID]...), nil
}

type fakeTraceRepo struct {
	mu     sync.Mutex
	traces map[string]*model.AgentTrace
	spans  map[string][]*model.AgentSpan
	seq    int
}

func newFakeTraceRepo() *fakeTraceRepo {
	return &fakeTraceRepo{
		traces: make(map[string]*model.AgentTrace),
		spans:  make(map[string][]*model.AgentSpan),
	}
}

func (r *fakeTraceRepo) CreateTrace(_ context.Context, t *model.AgentTrace) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.ID == "" {
		r.seq++
		t.ID = "trace-" + string(rune('0'+r.seq))
	}
	cp := *t
	r.traces[t.ID] = &cp
	return nil
}

func (r *fakeTraceRepo) UpdateTrace(_ context.Context, t *model.AgentTrace) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *t
	r.traces[t.ID] = &cp
	return nil
}

func (r *fakeTraceRepo) AppendSpans(_ context.Context, spans []*model.AgentSpan) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sp := range spans {
		cp := *sp
		r.spans[sp.TraceID] = append(r.spans[sp.TraceID], &cp)
	}
	return nil
}

func (r *fakeTraceRepo) ListTraces(_ context.Context, limit, offset int) ([]*model.AgentTrace, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*model.AgentTrace
	for _, tr := range r.traces {
		cp := *tr
		out = append(out, &cp)
	}
	return out, int64(len(out)), nil
}

func (r *fakeTraceRepo) GetTraceWithSpans(_ context.Context, traceID string) (*model.AgentTrace, []*model.AgentSpan, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tr, ok := r.traces[traceID]
	if !ok {
		return nil, nil, gorm.ErrRecordNotFound
	}
	cp := *tr
	return &cp, append([]*model.AgentSpan(nil), r.spans[traceID]...), nil
}

type fakeOrderSvc struct {
	placeOrderInTxFn      func(ctx context.Context, txDB dbs.Database, req *domain.PlaceOrderReq) (*orderModel.Order, error)
	executePaidCancelInTx func(ctx context.Context, txDB dbs.Database, orderID string, expectedUpdatedAt *time.Time) (*orderModel.Order, error)
	getOrderForActorFn    func(ctx context.Context, orderID, actorID, actorRole string) (*orderModel.Order, error)
}

func (f *fakeOrderSvc) PlaceOrder(context.Context, *domain.PlaceOrderReq) (*orderModel.Order, error) {
	return nil, nil
}
func (f *fakeOrderSvc) PlaceOrderInTx(ctx context.Context, txDB dbs.Database, req *domain.PlaceOrderReq) (*orderModel.Order, error) {
	return f.placeOrderInTxFn(ctx, txDB, req)
}
func (f *fakeOrderSvc) GetOrderByID(context.Context, string) (*orderModel.Order, error) {
	return nil, nil
}
func (f *fakeOrderSvc) GetOrderForActor(ctx context.Context, orderID, actorID, actorRole string) (*orderModel.Order, error) {
	if f.getOrderForActorFn != nil {
		return f.getOrderForActorFn(ctx, orderID, actorID, actorRole)
	}
	return nil, apperror.ErrNotFound
}
func (f *fakeOrderSvc) GetMyOrders(context.Context, *domain.ListOrderReq) ([]*orderModel.Order, *paging.Pagination, error) {
	return nil, nil, nil
}
func (f *fakeOrderSvc) GetAllOrders(context.Context, *domain.ListOrderReq) ([]*orderModel.Order, *paging.Pagination, error) {
	return nil, nil, nil
}
func (f *fakeOrderSvc) CancelOrder(context.Context, string, string) (*orderModel.Order, error) {
	return nil, nil
}
func (f *fakeOrderSvc) CancelUnpaidOrderSystem(context.Context, string) (*orderModel.Order, error) {
	return nil, nil
}
func (f *fakeOrderSvc) ExecutePaidCancelInTx(ctx context.Context, txDB dbs.Database, orderID string, expectedUpdatedAt *time.Time) (*orderModel.Order, error) {
	return f.executePaidCancelInTx(ctx, txDB, orderID, expectedUpdatedAt)
}
func (f *fakeOrderSvc) UpdateOrderStatus(context.Context, string, orderModel.OrderStatus) (*orderModel.Order, error) {
	return nil, nil
}
func (f *fakeOrderSvc) MarkOrderPaid(context.Context, string) (*orderModel.Order, error) {
	return nil, nil
}
func (f *fakeOrderSvc) SweepExpiredReservations(context.Context, int) (int, error) { return 0, nil }

type fakeOrderRepo struct {
	orderRepo.OrderRepository
	order *orderModel.Order
	err   error
}

func (f *fakeOrderRepo) GetOrderByIDForUpdate(_ context.Context, _ string) (*orderModel.Order, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.order, nil
}

type fakePaymentRepo struct {
	paymentRepo.PaymentRepository
	calls int
}

func (f *fakePaymentRepo) MarkRefundPendingInTx(_ context.Context, orderID, proposalID, idempotencyKey, reason string) (*paymentModel.PaymentRefund, error) {
	f.calls++
	return &paymentModel.PaymentRefund{
		ID:             "ref-1",
		OrderID:        orderID,
		ProposalID:     proposalID,
		IdempotencyKey: idempotencyKey,
		Status:         paymentModel.RefundStatusPending,
	}, nil
}

type fakeCouponRepo struct {
	orderRepo.CouponRepository
	issued []*orderModel.Coupon
}

func (f *fakeCouponRepo) IssueCompensationCouponInTx(_ context.Context, c *orderModel.Coupon) error {
	c.ID = "coup-1"
	c.Code = "CMP-12345678"
	f.issued = append(f.issued, c)
	return nil
}

type fakeReplanner struct {
	sol *solver.BundleSolution
	err error
}

func (f *fakeReplanner) ReplanAfterInsufficientStock(_ context.Context, _ solver.ReplanInput) (*solver.BundleSolution, error) {
	return f.sol, f.err
}

type fakeChatClient struct {
	configured bool
	requests   []llm.ChatRequest
	reply      string
}

func (f *fakeChatClient) Configured() bool { return f.configured }
func (f *fakeChatClient) CompleteChat(context.Context, llm.ChatRequest) (*llm.ChatResponse, error) {
	return nil, errors.New("unused")
}
func (f *fakeChatClient) StreamChat(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	f.requests = append(f.requests, req)
	ch := make(chan llm.StreamEvent, 3)
	ch <- llm.StreamEvent{Type: llm.StreamEventDelta, Delta: f.reply, ModelUsed: "mock-model"}
	ch <- llm.StreamEvent{Type: llm.StreamEventUsage, Usage: &llm.Usage{PromptTokens: 10, CompletionTokens: 5}}
	ch <- llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "stop"}
	close(ch)
	return ch, nil
}

// --- Tests ---

func TestProposalService_ConfirmPlaceOrderIdempotencyAndInsufficientStockReplan(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{}
	propRepo := newFakeProposalRepo()
	sessRepo := newFakeSessionRepo()
	traceRepo := newFakeTraceRepo()

	sess := &model.AgentSession{ID: "sess-1", UserID: "user-1", Role: tools.RoleCustomer, Status: model.SessionStatusWaitingApproval}
	require.NoError(t, sessRepo.Create(ctx, sess))

	payloadBytes, _ := json.Marshal(model.PlaceOrderPayload{
		Lines:           []model.PlaceOrderLinePayload{{ProductID: "prod-1", Quantity: 1, UnitPrice: 100}},
		CouponCode:      "SAVE10",
		ShippingAddress: "100 Main Street",
		Note:            "Leave at the door",
	})
	dryRunBytes, _ := json.Marshal(tools.PlaceOrderDryRun{
		Budget:     100,
		TotalPrice: 100,
		FinalPrice: 90,
	})
	p1 := &model.AgentActionProposal{
		ID:               "prop-order-1",
		SessionID:        "sess-1",
		ActorUserID:      "user-1",
		RequiredRole:     model.RequiredRoleCustomer,
		ActionType:       model.ActionTypePlaceOrder,
		PayloadJSON:      payloadBytes,
		DryRunResultJSON: dryRunBytes,
		Status:           model.ProposalStatusPending,
		ExpiresAt:        time.Now().UTC().Add(15 * time.Minute),
	}
	require.NoError(t, propRepo.Create(ctx, p1))

	placeCalls := 0
	ordSvc := &fakeOrderSvc{
		placeOrderInTxFn: func(_ context.Context, _ dbs.Database, req *domain.PlaceOrderReq) (*orderModel.Order, error) {
			placeCalls++
			assert.Equal(t, 100.0, derefPrice(req.MaxFinalPrice))
			assert.Equal(t, 90.0, derefPrice(req.ExpectedFinalPrice))
			assert.Equal(t, "100 Main Street", req.ShippingAddress)
			assert.Equal(t, "Leave at the door", req.Note)
			return &orderModel.Order{ID: "ord-new-1", UserID: req.UserID, FinalPrice: 90, Status: orderModel.OrderStatusPendingPayment}, nil
		},
	}

	svc := NewProposalService(ProposalServiceDeps{
		Config:       config.Schema{},
		DB:           db,
		ProposalRepo: propRepo,
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
		OrderSvc:     ordSvc,
	})

	// Missing idempotency key -> 400
	_, err := svc.ConfirmProposal(ctx, "prop-order-1", "user-1", "customer", "")
	var appErr *apperror.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, 400, appErr.HTTPStatus)

	// Wrong user -> 403
	_, err = svc.ConfirmProposal(ctx, "prop-order-1", "user-2", "customer", "idem-1")
	require.ErrorIs(t, err, apperror.ErrForbidden)

	// First confirm succeeds
	res1, err := svc.ConfirmProposal(ctx, "prop-order-1", "user-1", "customer", "idem-1")
	require.NoError(t, err)
	assert.False(t, res1.Replayed)
	assert.Equal(t, model.ProposalStatusExecuted, res1.Proposal.Status)
	require.NotNil(t, res1.Order)
	assert.Equal(t, 1, placeCalls)

	// Idempotent replay with same key -> 0 extra writes
	res2, err := svc.ConfirmProposal(ctx, "prop-order-1", "user-1", "customer", "idem-1")
	require.NoError(t, err)
	assert.True(t, res2.Replayed)
	assert.Equal(t, 1, placeCalls)
	// An idempotent response also has to recover session metadata for proposals
	// committed before the instance could synchronize its session.
	require.NoError(t, sessRepo.UpdateStatus(ctx, sess.ID, model.SessionStatusWaitingApproval))
	require.NoError(t, sessRepo.UpdateActiveOrder(ctx, sess.ID, nil))
	_, err = svc.ConfirmProposal(ctx, "prop-order-1", "user-1", "customer", "idem-1")
	require.NoError(t, err)
	recoveredSession, err := sessRepo.GetByID(ctx, sess.ID)
	require.NoError(t, err)
	assert.Equal(t, model.SessionStatusActive, recoveredSession.Status)
	assert.Equal(t, &res1.Order.ID, recoveredSession.ActiveOrderID)
	assert.Equal(t, 1, placeCalls)

	// Different idempotency key on executed proposal -> 409 conflict
	_, err = svc.ConfirmProposal(ctx, "prop-order-1", "user-1", "customer", "idem-different")
	require.ErrorIs(t, err, ErrProposalConflict)

	// 409 InsufficientStock triggers ReplanAfterInsufficientStock and creates new pending proposal
	p2 := &model.AgentActionProposal{
		ID:               "prop-order-2",
		SessionID:        "sess-1",
		ActorUserID:      "user-1",
		RequiredRole:     model.RequiredRoleCustomer,
		ActionType:       model.ActionTypePlaceOrder,
		PayloadJSON:      payloadBytes,
		DryRunResultJSON: dryRunBytes,
		Status:           model.ProposalStatusPending,
		ExpiresAt:        time.Now().UTC().Add(15 * time.Minute),
	}
	require.NoError(t, propRepo.Create(ctx, p2))

	ordSvc.placeOrderInTxFn = func(_ context.Context, _ dbs.Database, _ *domain.PlaceOrderReq) (*orderModel.Order, error) {
		return nil, &orderSvc.InsufficientStockError{ProductID: "prod-1", Requested: 1}
	}
	svcWithReplan := NewProposalService(ProposalServiceDeps{
		Config:       config.Schema{},
		DB:           db,
		ProposalRepo: propRepo,
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
		OrderSvc:     ordSvc,
		Replanner: &fakeReplanner{
			sol: &solver.BundleSolution{
				Lines:                    []solver.BundleLine{{ProductID: "prod-alt", Name: "Alt Item", Quantity: 1, UnitPrice: 85}},
				TotalPrice:               85,
				FinalPrice:               85,
				FreeShipping:             true,
				SubstitutedFromProductID: "prod-1",
				SubstitutedToProductID:   "prod-alt",
				SavingsReason:            "replaced",
			},
		},
	})
	_, err = svcWithReplan.ConfirmProposal(ctx, "prop-order-2", "user-1", "customer", "idem-2")
	var stockConflict *InsufficientStockConflictError
	require.ErrorAs(t, err, &stockConflict)
	require.NotNil(t, stockConflict.ReplanProposal)
	assert.Equal(t, model.ProposalStatusPending, stockConflict.ReplanProposal.Status)
	origAfter, _ := propRepo.GetByID(ctx, "prop-order-2")
	assert.Equal(t, model.ProposalStatusConflicted, origAfter.Status)

	// Losing the first 409 must not lose the already-created replacement.
	_, err = svcWithReplan.ConfirmProposal(ctx, "prop-order-2", "user-1", "customer", "idem-2")
	var replayedConflict *InsufficientStockConflictError
	require.ErrorAs(t, err, &replayedConflict)
	require.NotNil(t, replayedConflict.ReplanProposal)
	assert.Equal(t, stockConflict.ReplanProposal.ID, replayedConflict.ReplanProposal.ID)
	_, err = svcWithReplan.ConfirmProposal(ctx, "prop-order-2", "user-1", "customer", "another-key")
	assert.ErrorIs(t, err, ErrProposalConflict)
}

func derefPrice(v *float64) float64 {
	if v != nil {
		return *v
	}
	return -1
}

func TestProposalService_PostPurchaseGatesDriftExpiryAndActions(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{}
	propRepo := newFakeProposalRepo()
	sessRepo := newFakeSessionRepo()
	traceRepo := newFakeTraceRepo()

	updatedAt := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	oid := "ord-paid-1"
	refundPayload, _ := json.Marshal(model.RefundPaidOrderPayload{OrderID: oid, Reason: "damaged"})

	// 1. Expired proposal persists terminal expired status
	expiredProp := &model.AgentActionProposal{
		ID:                     "prop-exp",
		SessionID:              "sess-1",
		ActorUserID:            "user-1",
		RequiredRole:           model.RequiredRoleAdmin,
		ActionType:             model.ActionTypeRefundPaidOrder,
		OrderID:                &oid,
		ExpectedOrderStatus:    "paid",
		ExpectedOrderUpdatedAt: &updatedAt,
		PayloadJSON:            refundPayload,
		Status:                 model.ProposalStatusPending,
		ExpiresAt:              time.Now().UTC().Add(-1 * time.Minute),
	}
	require.NoError(t, propRepo.Create(ctx, expiredProp))

	svc := NewProposalService(ProposalServiceDeps{
		Config:       config.Schema{},
		DB:           db,
		ProposalRepo: propRepo,
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
		OrderSvc:     &fakeOrderSvc{},
	})

	// Customer cannot confirm admin proposal
	_, err := svc.ConfirmProposal(ctx, "prop-exp", "user-1", "customer", "idem-exp")
	require.ErrorIs(t, err, apperror.ErrForbidden)

	// Admin confirms expired proposal -> 409 ErrProposalExpired AND status persisted as expired!
	_, err = svc.ConfirmProposal(ctx, "prop-exp", "admin-1", "admin", "idem-exp")
	require.ErrorIs(t, err, ErrProposalExpired)
	gotExp, _ := propRepo.GetByID(ctx, "prop-exp")
	assert.Equal(t, model.ProposalStatusExpired, gotExp.Status)

	// 2. Drifted order state persists terminal conflicted status
	driftedProp := &model.AgentActionProposal{
		ID:                     "prop-drift",
		SessionID:              "sess-1",
		ActorUserID:            "user-1",
		RequiredRole:           model.RequiredRoleAdmin,
		ActionType:             model.ActionTypeRefundPaidOrder,
		OrderID:                &oid,
		ExpectedOrderStatus:    "paid",
		ExpectedOrderUpdatedAt: &updatedAt,
		PayloadJSON:            refundPayload,
		Status:                 model.ProposalStatusPending,
		ExpiresAt:              time.Now().UTC().Add(15 * time.Minute),
	}
	require.NoError(t, propRepo.Create(ctx, driftedProp))

	ps := svc.(*proposalService)
	ps.txOrderRepoFn = func(_ dbs.Database) orderRepo.OrderRepository {
		return &fakeOrderRepo{order: &orderModel.Order{ID: oid, Status: orderModel.OrderStatusInProgress, UpdatedAt: updatedAt.Add(time.Minute)}}
	}
	_, err = svc.ConfirmProposal(ctx, "prop-drift", "admin-1", "admin", "idem-drift")
	require.ErrorIs(t, err, ErrOrderStateDrifted)
	gotDrift, _ := propRepo.GetByID(ctx, "prop-drift")
	assert.Equal(t, model.ProposalStatusConflicted, gotDrift.Status)

	// 3. Successful refund_paid_order + issue_compensation_coupon
	validRefund := &model.AgentActionProposal{
		ID:                     "prop-ref-ok",
		SessionID:              "sess-1",
		ActorUserID:            "user-1",
		RequiredRole:           model.RequiredRoleAdmin,
		ActionType:             model.ActionTypeRefundPaidOrder,
		OrderID:                &oid,
		ExpectedOrderStatus:    "paid",
		ExpectedOrderUpdatedAt: &updatedAt,
		PayloadJSON:            refundPayload,
		Status:                 model.ProposalStatusPending,
		ExpiresAt:              time.Now().UTC().Add(15 * time.Minute),
	}
	require.NoError(t, propRepo.Create(ctx, validRefund))

	payRepo := &fakePaymentRepo{}
	coupRepo := &fakeCouponRepo{}
	ps.orderSvc = &fakeOrderSvc{
		executePaidCancelInTx: func(_ context.Context, _ dbs.Database, orderID string, _ *time.Time) (*orderModel.Order, error) {
			return &orderModel.Order{ID: orderID, Status: orderModel.OrderStatusCancelled}, nil
		},
	}
	ps.txOrderRepoFn = func(_ dbs.Database) orderRepo.OrderRepository {
		return &fakeOrderRepo{order: &orderModel.Order{ID: oid, Status: orderModel.OrderStatusPaid, UpdatedAt: updatedAt}}
	}
	ps.txPaymentRepoFn = func(_ dbs.Database) paymentRepo.PaymentRepository { return payRepo }
	ps.txCouponRepoFn = func(_ dbs.Database) orderRepo.CouponRepository { return coupRepo }

	refRes, err := svc.ConfirmProposal(ctx, "prop-ref-ok", "admin-1", "admin", "idem-ref-ok")
	require.NoError(t, err)
	assert.Equal(t, 1, payRepo.calls)
	require.NotNil(t, refRes.PaymentRefund)
	assert.Equal(t, paymentModel.RefundStatusPending, refRes.PaymentRefund.Status)

	compPayload, _ := json.Marshal(model.IssueCompCouponPayload{
		OrderID:       oid,
		TargetUserID:  "user-1",
		DiscountType:  "fixed",
		DiscountValue: 20,
		Reason:        "price match",
	})
	compProp := &model.AgentActionProposal{
		ID:                     "prop-comp-ok",
		SessionID:              "sess-1",
		ActorUserID:            "user-1",
		RequiredRole:           model.RequiredRoleAdmin,
		ActionType:             model.ActionTypeIssueCompCoupon,
		OrderID:                &oid,
		ExpectedOrderStatus:    "paid",
		ExpectedOrderUpdatedAt: &updatedAt,
		PayloadJSON:            compPayload,
		Status:                 model.ProposalStatusPending,
		ExpiresAt:              time.Now().UTC().Add(15 * time.Minute),
	}
	require.NoError(t, propRepo.Create(ctx, compProp))
	compRes, err := svc.ConfirmProposal(ctx, "prop-comp-ok", "admin-1", "admin", "idem-comp-ok")
	require.NoError(t, err)
	require.NotNil(t, compRes.Coupon)
	require.Len(t, coupRepo.issued, 1)
	assert.Equal(t, "user-1", *coupRepo.issued[0].AssignedUserID)
	assert.Equal(t, "prop-comp-ok", *coupRepo.issued[0].SourceProposalID)
}

func TestChatService_SystemPromptIsolationAndUnconfiguredLLM503(t *testing.T) {
	ctx := context.Background()
	sessRepo := newFakeSessionRepo()
	traceRepo := newFakeTraceRepo()
	propRepo := newFakeProposalRepo()

	// 1. Unconfigured LLM returns llm.ErrLLMNotConfigured (503)
	unconfiguredChat := NewChatService(ChatServiceDeps{
		Config:       config.Schema{},
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
		ProposalRepo: propRepo,
		LLMClient:    &fakeChatClient{configured: false},
		Runner:       loop.NewRunner(&fakeChatClient{configured: false}, tools.NewRegistry(), config.Schema{}),
	})
	sess, err := unconfiguredChat.CreateSession(ctx, CreateSessionRequest{UserID: "user-1", Role: tools.RoleCustomer, Scene: model.SessionScenePrePurchase})
	require.NoError(t, err)

	_, err = unconfiguredChat.StreamChat(ctx, StreamChatRequest{SessionID: sess.ID, ActorID: "user-1", Message: "recommend headphones"}, nil)
	require.ErrorIs(t, err, llm.ErrLLMNotConfigured)

	// 2. Configured LLM receives system prompt declaring untrusted tags and persists trace + spans + messages
	client := &fakeChatClient{configured: true, reply: "Here are the top headphones."}
	reg := tools.NewRegistry()
	runner := loop.NewRunner(client, reg, config.Schema{})
	chatSvc := NewChatService(ChatServiceDeps{
		Config:       config.Schema{},
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
		ProposalRepo: propRepo,
		LLMClient:    client,
		Runner:       runner,
	})

	var events []loop.Event
	res, err := chatSvc.StreamChat(ctx, StreamChatRequest{
		SessionID: sess.ID,
		ActorID:   "user-1",
		Message:   "find ANC headphones",
	}, func(ev loop.Event) {
		events = append(events, ev)
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, loop.StatusAnswered, res.RunResult.FinalStatus)
	require.NotEmpty(t, client.requests)
	sysPrompt := client.requests[0].Messages[0].Content
	assert.True(t, strings.Contains(sysPrompt, "<untrusted_catalog_data>"))
	assert.True(t, strings.Contains(sysPrompt, "<untrusted_external_price_data>"))

	detail, err := chatSvc.GetSession(ctx, sess.ID, "user-1", tools.RoleCustomer)
	require.NoError(t, err)
	assert.Len(t, detail.Messages, 2)
	_, spans, err := traceRepo.GetTraceWithSpans(ctx, res.TraceID)
	require.NoError(t, err)
	assert.NotEmpty(t, spans)
	assert.GreaterOrEqual(t, len(events), 3) // meta, delta, done
}

func TestProposalService_RejectProposalAndOwnership(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{}
	propRepo := newFakeProposalRepo()
	sessRepo := newFakeSessionRepo()
	traceRepo := newFakeTraceRepo()

	sess := &model.AgentSession{ID: "sess-r", UserID: "user-1", Role: tools.RoleCustomer, Status: model.SessionStatusWaitingApproval}
	require.NoError(t, sessRepo.Create(ctx, sess))
	p := &model.AgentActionProposal{
		ID:           "prop-rej",
		SessionID:    "sess-r",
		ActorUserID:  "user-1",
		RequiredRole: model.RequiredRoleCustomer,
		ActionType:   model.ActionTypePlaceOrder,
		PayloadJSON:  json.RawMessage(`{}`),
		Status:       model.ProposalStatusPending,
		ExpiresAt:    time.Now().UTC().Add(10 * time.Minute),
	}
	require.NoError(t, propRepo.Create(ctx, p))

	svc := NewProposalService(ProposalServiceDeps{
		Config:       config.Schema{},
		DB:           db,
		ProposalRepo: propRepo,
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
	})
	rej, err := svc.RejectProposal(ctx, "prop-rej", "user-1", "customer", "changed mind")
	require.NoError(t, err)
	assert.Equal(t, model.ProposalStatusRejected, rej.Status)
	require.NotNil(t, rej.RejectedReason)
	assert.Equal(t, "changed mind", *rej.RejectedReason)
	afterSess, _ := sessRepo.GetByID(ctx, "sess-r")
	assert.Equal(t, model.SessionStatusActive, afterSess.Status)
	assert.True(t, errors.Is(ErrProposalConflict, ErrProposalConflict))
	_ = agentRepo.ErrDuplicateCompensationProposal
}

type failCommitDB struct {
	fakeDB
	txErr error
}

func (f *failCommitDB) RunInTx(ctx context.Context, fn func(txDB dbs.Database) error) error {
	if err := f.fakeDB.RunInTx(ctx, fn); err != nil {
		return err
	}
	return f.txErr
}

type countingReplanner struct {
	calls int
	sol   *solver.BundleSolution
	err   error
}

func (c *countingReplanner) ReplanAfterInsufficientStock(_ context.Context, _ solver.ReplanInput) (*solver.BundleSolution, error) {
	c.calls++
	return c.sol, c.err
}

func TestProposalService_AuthorizationBeforeIdempotencyAndStatusDisclosure(t *testing.T) {
	ctx := context.Background()
	db := &fakeDB{}
	propRepo := newFakeProposalRepo()
	sessRepo := newFakeSessionRepo()
	traceRepo := newFakeTraceRepo()

	custKey := "idem-cust-executed"
	adminKey := "idem-admin-executed"
	require.NoError(t, propRepo.Create(ctx, &model.AgentActionProposal{
		ID:                    "prop-cust-exec",
		SessionID:             "sess-1",
		ActorUserID:           "user-alice",
		RequiredRole:          model.RequiredRoleCustomer,
		ActionType:            model.ActionTypePlaceOrder,
		PayloadJSON:           json.RawMessage(`{}`),
		Status:                model.ProposalStatusExecuted,
		ConfirmIdempotencyKey: &custKey,
		ResultJSON:            json.RawMessage(`{"order":{"id":"ord-secret"}}`),
		ExpiresAt:             time.Now().UTC().Add(10 * time.Minute),
	}))
	require.NoError(t, propRepo.Create(ctx, &model.AgentActionProposal{
		ID:                    "prop-admin-exec",
		SessionID:             "sess-1",
		ActorUserID:           "user-alice",
		RequiredRole:          model.RequiredRoleAdmin,
		ActionType:            model.ActionTypeRefundPaidOrder,
		PayloadJSON:           json.RawMessage(`{}`),
		Status:                model.ProposalStatusExecuted,
		ConfirmIdempotencyKey: &adminKey,
		ResultJSON:            json.RawMessage(`{"payment_refund":{"id":"ref-secret"}}`),
		ExpiresAt:             time.Now().UTC().Add(10 * time.Minute),
	}))
	require.NoError(t, propRepo.Create(ctx, &model.AgentActionProposal{
		ID:           "prop-cust-conflicted",
		SessionID:    "sess-1",
		ActorUserID:  "user-alice",
		RequiredRole: model.RequiredRoleCustomer,
		ActionType:   model.ActionTypePlaceOrder,
		PayloadJSON:  json.RawMessage(`{}`),
		Status:       model.ProposalStatusConflicted,
		ExpiresAt:    time.Now().UTC().Add(10 * time.Minute),
	}))

	svc := NewProposalService(ProposalServiceDeps{
		Config:       config.Schema{},
		DB:           db,
		ProposalRepo: propRepo,
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
	})

	// Unauthorized customer with matching executed idempotency key -> 403 Forbidden (not 200 replay)
	res, err := svc.ConfirmProposal(ctx, "prop-cust-exec", "user-mallory", tools.RoleCustomer, custKey)
	require.Nil(t, res)
	require.ErrorIs(t, err, apperror.ErrForbidden)

	// Admin cannot replay customer's place_order proposal either -> 403 Forbidden
	res, err = svc.ConfirmProposal(ctx, "prop-cust-exec", "admin-1", tools.RoleAdmin, custKey)
	require.Nil(t, res)
	require.ErrorIs(t, err, apperror.ErrForbidden)

	// Customer (even creator) with matching executed admin idempotency key -> 403 Forbidden
	res, err = svc.ConfirmProposal(ctx, "prop-admin-exec", "user-alice", tools.RoleCustomer, adminKey)
	require.Nil(t, res)
	require.ErrorIs(t, err, apperror.ErrForbidden)

	// Unauthorized probing of terminal conflicted proposal -> 403 Forbidden (not 409)
	_, err = svc.ConfirmProposal(ctx, "prop-cust-conflicted", "user-mallory", tools.RoleCustomer, "any-key")
	require.ErrorIs(t, err, apperror.ErrForbidden)

	// Authorized owner still gets idempotent replay
	res, err = svc.ConfirmProposal(ctx, "prop-cust-exec", "user-alice", tools.RoleCustomer, custKey)
	require.NoError(t, err)
	assert.True(t, res.Replayed)
	require.NotNil(t, res.Order)
	assert.Equal(t, "ord-secret", res.Order.ID)
}

func TestProposalService_CommitErrorAndInsufficientStockConflictGuards(t *testing.T) {
	ctx := context.Background()
	propRepo := newFakeProposalRepo()
	sessRepo := newFakeSessionRepo()
	traceRepo := newFakeTraceRepo()

	// 1. Commit error when persisting terminal expired state must NOT be swallowed by terminalErr
	require.NoError(t, propRepo.Create(ctx, &model.AgentActionProposal{
		ID:           "prop-commit-fail",
		SessionID:    "sess-1",
		ActorUserID:  "user-1",
		RequiredRole: model.RequiredRoleCustomer,
		ActionType:   model.ActionTypePlaceOrder,
		PayloadJSON:  json.RawMessage(`{}`),
		Status:       model.ProposalStatusPending,
		ExpiresAt:    time.Now().UTC().Add(-1 * time.Minute),
	}))
	commitErr := errors.New("simulated pg commit failure")
	svcFailCommit := NewProposalService(ProposalServiceDeps{
		Config:       config.Schema{},
		DB:           &failCommitDB{txErr: commitErr},
		ProposalRepo: propRepo,
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
	})
	_, err := svcFailCommit.ConfirmProposal(ctx, "prop-commit-fail", "user-1", tools.RoleCustomer, "idem-cf")
	require.ErrorIs(t, err, commitErr)

	// 2. Concurrent / already-conflicted proposal in handleInsufficientStockConflict must return ErrProposalConflict with 0 duplicate replans
	require.NoError(t, propRepo.Create(ctx, &model.AgentActionProposal{
		ID:           "prop-already-conflicted",
		SessionID:    "sess-1",
		ActorUserID:  "user-1",
		RequiredRole: model.RequiredRoleCustomer,
		ActionType:   model.ActionTypePlaceOrder,
		PayloadJSON:  json.RawMessage(`{"lines":[{"product_id":"p1","quantity":1}]}`),
		Status:       model.ProposalStatusConflicted,
		ExpiresAt:    time.Now().UTC().Add(10 * time.Minute),
	}))
	replanner := &countingReplanner{
		sol: &solver.BundleSolution{Lines: []solver.BundleLine{{ProductID: "p2", Quantity: 1}}, TotalPrice: 50, FinalPrice: 50},
	}
	ps := NewProposalService(ProposalServiceDeps{
		Config:       config.Schema{},
		DB:           &fakeDB{},
		ProposalRepo: propRepo,
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
		Replanner:    replanner,
	}).(*proposalService)

	beforeProps, _ := propRepo.ListBySession(ctx, "sess-1")
	err = ps.handleInsufficientStockConflict(ctx, "prop-already-conflicted", "idem-stock", &orderSvc.InsufficientStockError{ProductID: "p1", Requested: 1})
	require.ErrorIs(t, err, ErrProposalConflict)
	assert.Equal(t, 0, replanner.calls)
	afterProps, _ := propRepo.ListBySession(ctx, "sess-1")
	assert.Len(t, afterProps, len(beforeProps))

	// 3. A commit failure must win over the prepared stock conflict response.
	require.NoError(t, propRepo.Create(ctx, &model.AgentActionProposal{
		ID:           "prop-mark-fail",
		SessionID:    "sess-1",
		ActorUserID:  "user-1",
		RequiredRole: model.RequiredRoleCustomer,
		ActionType:   model.ActionTypePlaceOrder,
		PayloadJSON:  json.RawMessage(`{"lines":[{"product_id":"p1","quantity":1}]}`),
		Status:       model.ProposalStatusPending,
		ExpiresAt:    time.Now().UTC().Add(10 * time.Minute),
	}))
	psFailMark := NewProposalService(ProposalServiceDeps{
		Config:       config.Schema{},
		DB:           &failCommitDB{txErr: commitErr},
		ProposalRepo: propRepo,
		SessionRepo:  sessRepo,
		TraceRepo:    traceRepo,
		Replanner:    replanner,
	}).(*proposalService)
	err = psFailMark.handleInsufficientStockConflict(ctx, "prop-mark-fail", "idem-mark", &orderSvc.InsufficientStockError{ProductID: "p1", Requested: 1})
	require.ErrorIs(t, err, commitErr)
	previousCalls := replanner.calls

	// 4. Malformed payload_json surfaces decode error cleanly without invoking replanner
	require.NoError(t, propRepo.Create(ctx, &model.AgentActionProposal{
		ID:           "prop-bad-json",
		SessionID:    "sess-1",
		ActorUserID:  "user-1",
		RequiredRole: model.RequiredRoleCustomer,
		ActionType:   model.ActionTypePlaceOrder,
		PayloadJSON:  json.RawMessage(`{invalid`),
		Status:       model.ProposalStatusPending,
		ExpiresAt:    time.Now().UTC().Add(10 * time.Minute),
	}))
	err = ps.handleInsufficientStockConflict(ctx, "prop-bad-json", "idem-json", &orderSvc.InsufficientStockError{ProductID: "p1", Requested: 1})
	var stockConflict *InsufficientStockConflictError
	require.ErrorAs(t, err, &stockConflict)
	assert.Contains(t, stockConflict.ReplanError, "decode original payload")
	assert.Equal(t, previousCalls, replanner.calls)
}
