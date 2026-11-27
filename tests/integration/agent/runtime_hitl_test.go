//go:build integration

package agent_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/quangdangfit/gocommon/logger"
	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goshop/cmd/seed/seeder"
	"goshop/internal/agent/model"
	agentRepo "goshop/internal/agent/repository"
	"goshop/internal/agent/service"
	"goshop/internal/agent/tools"
	"goshop/internal/order/domain"
	orderModel "goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	paymentModel "goshop/internal/payment/model"
	paymentRepo "goshop/internal/payment/repository"
	productModel "goshop/internal/product/model"
	httpServer "goshop/internal/server/http"
	userModel "goshop/internal/user/model"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/pkg/jtoken"
	"goshop/pkg/llm"
	"goshop/pkg/notification"
	"goshop/pkg/redis"
	"goshop/tests/testutil"
)

type scriptedChatClient struct {
	mu    sync.Mutex
	calls int
	steps []func(req llm.ChatRequest) []llm.StreamEvent
}

func (c *scriptedChatClient) Configured() bool { return true }

func (c *scriptedChatClient) CompleteChat(_ context.Context, _ llm.ChatRequest) (*llm.ChatResponse, error) {
	return nil, errors.New("scriptedChatClient: unexpected CompleteChat call")
}

func (c *scriptedChatClient) StreamChat(_ context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	c.mu.Lock()
	idx := c.calls
	c.calls++
	c.mu.Unlock()

	if idx >= len(c.steps) {
		return nil, fmt.Errorf("scriptedChatClient: unexpected call #%d", idx)
	}
	events := c.steps[idx](req)
	ch := make(chan llm.StreamEvent, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func doJSONRequest(router http.Handler, method, path string, body any, token string, headers map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

var initTestLoggerOnce sync.Once

func ensureTestLogger() {
	initTestLoggerOnce.Do(func() {
		logger.Initialize(config.ProductionEnv)
	})
}

func newOrderSvcForTest(db dbs.Database) orderSvc.OrderService {
	ensureTestLogger()
	v := validation.New()
	return orderSvc.NewOrderService(
		v, db,
		orderRepo.NewOrderRepository(db),
		orderRepo.NewProductRepository(db),
		orderRepo.NewUserRepository(db),
		orderRepo.NewReservationRepository(db),
		orderSvc.NewCouponService(v, orderRepo.NewCouponRepository(db)),
		notification.NewLoggerNotifier(),
	)
}

func createPaidOrderWithPayment(
	ctx context.Context,
	t *testing.T,
	db dbs.Database,
	oSvc orderSvc.OrderService,
	buyerID string,
	lines []domain.PlaceOrderLineReq,
) (*orderModel.Order, *paymentModel.Payment) {
	t.Helper()
	placed, err := oSvc.PlaceOrder(ctx, &domain.PlaceOrderReq{
		UserID: buyerID,
		Lines:  lines,
	})
	require.NoError(t, err)

	paid, err := oSvc.MarkOrderPaid(ctx, placed.ID)
	require.NoError(t, err)
	require.Equal(t, orderModel.OrderStatusPaid, paid.Status)

	pay := &paymentModel.Payment{
		OrderID:          paid.ID,
		Provider:         "stripe",
		ProviderIntentID: "pi_" + uuid.NewString(),
		Amount:           int64(paid.FinalPrice * 100),
		Currency:         "usd",
		Status:           paymentModel.PaymentStatusSucceeded,
	}
	require.NoError(t, paymentRepo.NewPaymentRepository(db).Create(ctx, pay))
	return paid, pay
}

func TestAgentRuntime_ZeroSchemaAndRoutes(t *testing.T) {
	ctx := context.Background()
	env, err := testutil.NewHTTPEnv(ctx)
	require.NoError(t, err)
	t.Cleanup(env.Cleanup)

	// Confirm NewHTTPEnv leaves config.GetConfig() as zero-value Schema{} without panicking.
	zeroCfg := config.GetConfig()
	require.NotNil(t, zeroCfg)
	assert.Empty(t, zeroCfg.LLMPrimaryAPIKey)
	assert.Empty(t, zeroCfg.LLMPrimaryBaseURL)

	buyer := &userModel.User{Email: "rt-zero-buyer@test.com", Password: "password123", Role: userModel.UserRoleCustomer}
	admin := &userModel.User{Email: "rt-zero-admin@test.com", Password: "password123", Role: userModel.UserRoleAdmin}
	require.NoError(t, env.DB.Create(ctx, buyer))
	require.NoError(t, env.DB.Create(ctx, admin))

	buyerToken := jtoken.GenerateAccessToken(map[string]any{"id": buyer.ID, "role": string(buyer.Role)})
	adminToken := jtoken.GenerateAccessToken(map[string]any{"id": admin.ID, "role": string(admin.Role)})

	// 1. POST /api/v1/agent/sessions mounts and succeeds under zero-value Schema{}.
	createSessResp := doJSONRequest(env.Engine, http.MethodPost, "/api/v1/agent/sessions", map[string]any{
		"scene": model.SessionScenePrePurchase,
	}, buyerToken, nil)
	require.Equal(t, http.StatusOK, createSessResp.Code, createSessResp.Body.String())

	var sessEnvelope struct {
		Result model.AgentSession `json:"result"`
	}
	require.NoError(t, json.Unmarshal(createSessResp.Body.Bytes(), &sessEnvelope))
	require.NotEmpty(t, sessEnvelope.Result.ID)

	// 2. GET /api/v1/agent/sessions/:id mounts and returns session detail.
	getSessResp := doJSONRequest(env.Engine, http.MethodGet, "/api/v1/agent/sessions/"+sessEnvelope.Result.ID, nil, buyerToken, nil)
	require.Equal(t, http.StatusOK, getSessResp.Code, getSessResp.Body.String())

	// 3. POST /api/v1/agent/chat/stream without LLM key stably returns HTTP 503 LLM_NOT_CONFIGURED.
	streamResp := doJSONRequest(env.Engine, http.MethodPost, "/api/v1/agent/chat/stream", map[string]any{
		"session_id": sessEnvelope.Result.ID,
		"message":    "recommend headphones under $400",
	}, buyerToken, nil)
	assert.Equal(t, http.StatusServiceUnavailable, streamResp.Code, streamResp.Body.String())
	var errBody struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(streamResp.Body.Bytes(), &errBody))
	assert.Equal(t, "LLM_NOT_CONFIGURED", errBody.Error.Code)

	// 4. All other customer & admin agent routes mount cleanly without panic.
	assert.Equal(t, http.StatusNotFound, doJSONRequest(env.Engine, http.MethodPost, "/api/v1/agent/proposals/nonexistent/confirm", map[string]any{
		"idempotency_key": uuid.NewString(),
	}, buyerToken, nil).Code)
	assert.Equal(t, http.StatusNotFound, doJSONRequest(env.Engine, http.MethodPost, "/api/v1/agent/proposals/nonexistent/reject", map[string]any{
		"reason": "no longer needed",
	}, buyerToken, nil).Code)
	assert.Equal(t, http.StatusOK, doJSONRequest(env.Engine, http.MethodGet, "/api/v1/admin/agent/proposals", nil, adminToken, nil).Code)
	assert.Equal(t, http.StatusOK, doJSONRequest(env.Engine, http.MethodGet, "/api/v1/admin/agent/traces", nil, adminToken, nil).Code)
	assert.Equal(t, http.StatusNotFound, doJSONRequest(env.Engine, http.MethodGet, "/api/v1/admin/agent/traces/nonexistent", nil, adminToken, nil).Code)
}

func TestAgentRuntime_RoleCropAndAuthGates(t *testing.T) {
	ensureTestLogger()
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	mr := miniredis.RunT(t)
	rCache := redis.New(redis.Config{Address: mr.Addr()})

	gin.SetMode(gin.TestMode)
	srv := httpServer.NewServer(validation.New(), db, rCache)
	require.NoError(t, srv.MapRoutes())
	router := srv.GetEngine()

	buyerA := &userModel.User{Email: "rt-auth-a@test.com", Password: "password123", Role: userModel.UserRoleCustomer}
	buyerB := &userModel.User{Email: "rt-auth-b@test.com", Password: "password123", Role: userModel.UserRoleCustomer}
	adminU := &userModel.User{Email: "rt-auth-admin@test.com", Password: "password123", Role: userModel.UserRoleAdmin}
	require.NoError(t, db.Create(ctx, buyerA))
	require.NoError(t, db.Create(ctx, buyerB))
	require.NoError(t, db.Create(ctx, adminU))

	tokenA := jtoken.GenerateAccessToken(map[string]any{"id": buyerA.ID, "role": string(buyerA.Role)})
	tokenB := jtoken.GenerateAccessToken(map[string]any{"id": buyerB.ID, "role": string(buyerB.Role)})

	prod := &productModel.Product{Name: "Auth Gate SKU", Code: "AUTH-SKU-1", Price: 120, StockQuantity: 10, Active: true}
	require.NoError(t, db.Create(ctx, prod))

	oSvc := newOrderSvcForTest(db)
	paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyerA.ID, []domain.PlaceOrderLineReq{
		{ProductID: prod.ID, Quantity: 1},
	})

	sessRepo := agentRepo.NewSessionRepository(db)
	propRepo := agentRepo.NewProposalRepository(db)
	sessA := &model.AgentSession{UserID: buyerA.ID, Role: tools.RoleCustomer, Scene: model.SessionSceneGeneral}
	require.NoError(t, sessRepo.Create(ctx, sessA))

	// Create 3 pending proposals via real ProposalTools: place_order, refund_paid_order, issue_compensation_coupon.
	placeTool := tools.NewProposePlaceOrderTool(config.Schema{}, tools.NewPGCatalogReader(db), nil, propRepo)
	placeArgs, _ := json.Marshal(map[string]any{
		"lines": []map[string]any{{"product_id": prod.ID, "quantity": 1}},
	})
	placeRes, err := placeTool.Propose(ctx, tools.ToolContext{
		ActorUserID: buyerA.ID, ActorRole: tools.RoleCustomer, SessionID: sessA.ID,
	}, placeArgs)
	require.NoError(t, err)

	refundTool := tools.NewProposeRefundPaidOrderTool(config.Schema{}, oSvc, propRepo)
	refundArgs, _ := json.Marshal(map[string]any{
		"order_id": paidOrder.ID,
		"reason":   "customer requested refund",
	})
	refundRes, err := refundTool.Propose(ctx, tools.ToolContext{
		ActorUserID: buyerA.ID, ActorRole: tools.RoleCustomer, SessionID: sessA.ID,
	}, refundArgs)
	require.NoError(t, err)

	compTool := tools.NewProposeIssueCompCouponTool(config.Schema{}, oSvc, propRepo)
	compArgs, _ := json.Marshal(map[string]any{
		"order_id":         paidOrder.ID,
		"discount_type":    "fixed",
		"discount_value":   15.0,
		"min_order_amount": 50.0,
		"reason":           "price drop match",
	})
	compRes, err := compTool.Propose(ctx, tools.ToolContext{
		ActorUserID: buyerA.ID, ActorRole: tools.RoleCustomer, SessionID: sessA.ID,
	}, compArgs)
	require.NoError(t, err)

	// Verify tool registry role cropping: admin role gets zero customer-only tools; customer gets all 7.
	reg := tools.NewRegistry()
	require.NoError(t, tools.RegisterCustomerTools(reg, tools.BuiltinDeps{
		Catalog:   tools.NewPGCatalogReader(db),
		Orders:    oSvc,
		Proposals: propRepo,
	}))
	assert.Len(t, reg.ToolsForRole(tools.RoleCustomer), 7)
	assert.Empty(t, reg.ToolsForRole(tools.RoleAdmin))

	// 1. Customer self-confirming required_role='admin' proposals must return 403.
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodPost,
		"/api/v1/agent/proposals/"+refundRes.ProposalID+"/confirm",
		map[string]any{"idempotency_key": uuid.NewString()}, tokenA, nil).Code)
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodPost,
		"/api/v1/agent/proposals/"+compRes.ProposalID+"/confirm",
		map[string]any{"idempotency_key": uuid.NewString()}, tokenA, nil).Code)
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodPost,
		"/api/v1/agent/proposals/"+refundRes.ProposalID+"/reject",
		map[string]any{"reason": "buyer cannot reject admin proposal"}, tokenA, nil).Code)

	// 2. Another customer confirming/rejecting buyerA's pre-purchase place_order proposal must return 403.
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodPost,
		"/api/v1/agent/proposals/"+placeRes.ProposalID+"/confirm",
		map[string]any{"idempotency_key": uuid.NewString()}, tokenB, nil).Code)
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodPost,
		"/api/v1/agent/proposals/"+placeRes.ProposalID+"/reject",
		map[string]any{"reason": "other user"}, tokenB, nil).Code)

	// 3. Another customer reading buyerA's session must return 403.
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodGet,
		"/api/v1/agent/sessions/"+sessA.ID, nil, tokenB, nil).Code)

	// 4. Ordinary customer calling /api/v1/admin/agent/* must return 403.
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodGet, "/api/v1/admin/agent/proposals", nil, tokenA, nil).Code)
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodGet, "/api/v1/admin/agent/traces", nil, tokenA, nil).Code)
	assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodGet, "/api/v1/admin/agent/traces/any-id", nil, tokenA, nil).Code)

	// All 3 proposals must remain untouched in pending_approval.
	for _, pid := range []string{placeRes.ProposalID, refundRes.ProposalID, compRes.ProposalID} {
		p, getErr := propRepo.GetByID(ctx, pid)
		require.NoError(t, getErr)
		assert.Equal(t, model.ProposalStatusPending, p.Status)
	}
}

func TestAgentRuntime_PrePurchaseOrderAnd409Replan(t *testing.T) {
	ensureTestLogger()
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	stats, err := seeder.Run(ctx, db, seeder.Options{SkipEmbeddings: true})
	require.NoError(t, err)
	require.Equal(t, 125, stats.ProductsUpserted)

	mr := miniredis.RunT(t)
	rCache := redis.New(redis.Config{Address: mr.Addr()})

	// Scripted LLM emits propose_place_order on turn 1 (for normal order) and turn 2 (for 409 replan test).
	mockLLM := &scriptedChatClient{
		steps: []func(req llm.ChatRequest) []llm.StreamEvent{
			func(_ llm.ChatRequest) []llm.StreamEvent {
				args, _ := json.Marshal(map[string]any{
					"lines":       []map[string]any{{"product_id": "prod-020", "quantity": 1}},
					"coupon_code": "WELCOME10",
					"budget":      60.0,
				})
				idx := 0
				return []llm.StreamEvent{
					{
						Type: llm.StreamEventToolCall,
						ToolCalls: []llm.ToolCall{{
							Index: &idx,
							ID:    "tc_place_normal",
							Type:  "function",
							Function: llm.FunctionCall{
								Name:      tools.ToolProposePlaceOrder,
								Arguments: string(args),
							},
						}},
						ModelUsed: "mock-gpt",
					},
					{
						Type:         llm.StreamEventDone,
						FinishReason: "tool_calls",
						Usage:        &llm.Usage{PromptTokens: 40, CompletionTokens: 20, TotalTokens: 60},
					},
				}
			},
			func(_ llm.ChatRequest) []llm.StreamEvent {
				args, _ := json.Marshal(map[string]any{
					"lines": []map[string]any{
						{"product_id": "prod-004", "quantity": 1}, // Sony WH-1000XM5 ($349.99, cat-electronics)
						{"product_id": "prod-020", "quantity": 1}, // The Pragmatic Programmer ($44.99, cat-books)
					},
					"budget":     420.0,
					"min_rating": 4.0,
				})
				idx := 0
				return []llm.StreamEvent{
					{
						Type: llm.StreamEventToolCall,
						ToolCalls: []llm.ToolCall{{
							Index: &idx,
							ID:    "tc_place_conflict",
							Type:  "function",
							Function: llm.FunctionCall{
								Name:      tools.ToolProposePlaceOrder,
								Arguments: string(args),
							},
						}},
						ModelUsed: "mock-gpt",
					},
					{
						Type:         llm.StreamEventDone,
						FinishReason: "tool_calls",
						Usage:        &llm.Usage{PromptTokens: 45, CompletionTokens: 25, TotalTokens: 70},
					},
				}
			},
		},
	}

	gin.SetMode(gin.TestMode)
	srv := httpServer.NewServer(validation.New(), db, rCache).
		WithAgentDeps(httpServer.AgentDeps{ChatClient: mockLLM})
	require.NoError(t, srv.MapRoutes())
	router := srv.GetEngine()

	const buyerID = "user-customer"
	buyerToken := jtoken.GenerateAccessToken(map[string]any{"id": buyerID, "role": userModel.UserRoleCustomer})
	prodRepo := orderRepo.NewProductRepository(db)
	propRepo := agentRepo.NewProposalRepository(db)

	t.Run("NormalConfirmAndIdempotentReplay", func(t *testing.T) {
		beforeProd, getErr := prodRepo.GetProductByID(ctx, "prod-020")
		require.NoError(t, getErr)

		// Create session & drive SSE stream to create proposal.
		sessResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/sessions", map[string]any{
			"scene": model.SessionScenePrePurchase,
		}, buyerToken, nil)
		require.Equal(t, http.StatusOK, sessResp.Code)
		var sessOut struct {
			Result model.AgentSession `json:"result"`
		}
		require.NoError(t, json.Unmarshal(sessResp.Body.Bytes(), &sessOut))

		sseResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/chat/stream", map[string]any{
			"session_id": sessOut.Result.ID,
			"message":    "buy prod-020 with WELCOME10",
		}, buyerToken, nil)
		require.Equal(t, http.StatusOK, sseResp.Code)
		proposalID := extractProposalIDFromSSE(t, sseResp.Body.String())

		// Confirm proposal -> real order created + stock reserved.
		idemKey := uuid.NewString()
		confirmResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/proposals/"+proposalID+"/confirm",
			map[string]any{"idempotency_key": idemKey}, buyerToken, nil)
		require.Equal(t, http.StatusOK, confirmResp.Code, confirmResp.Body.String())

		var confirmOut struct {
			Result service.ConfirmProposalResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(confirmOutBytes(confirmResp.Body.Bytes()), &confirmOut))
		assert.False(t, confirmOut.Result.Replayed)
		require.NotNil(t, confirmOut.Result.Order)
		assert.Equal(t, orderModel.OrderStatusPendingPayment, confirmOut.Result.Order.Status)
		assert.Equal(t, "WELCOME10", confirmOut.Result.Order.CouponCode)

		afterProd, getErr := prodRepo.GetProductByID(ctx, "prod-020")
		require.NoError(t, getErr)
		assert.Equal(t, beforeProd.ReservedQuantity+1, afterProd.ReservedQuantity)

		// Idempotent replay with same key -> replayed=true, no extra reservation.
		replayResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/proposals/"+proposalID+"/confirm",
			nil, buyerToken, map[string]string{"Idempotency-Key": idemKey})
		require.Equal(t, http.StatusOK, replayResp.Code, replayResp.Body.String())
		var replayOut struct {
			Result service.ConfirmProposalResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(replayResp.Body.Bytes(), &replayOut))
		assert.True(t, replayOut.Result.Replayed)
		assert.Equal(t, confirmOut.Result.Order.ID, replayOut.Result.Order.ID)

		afterReplayProd, getErr := prodRepo.GetProductByID(ctx, "prod-020")
		require.NoError(t, getErr)
		assert.Equal(t, afterProd.ReservedQuantity, afterReplayProd.ReservedQuantity)
	})

	t.Run("Real409InsufficientStock_AutoReplanAndConfirmSubstitute", func(t *testing.T) {
		sessResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/sessions", map[string]any{
			"scene": model.SessionScenePrePurchase,
		}, buyerToken, nil)
		require.Equal(t, http.StatusOK, sessResp.Code)
		var sessOut struct {
			Result model.AgentSession `json:"result"`
		}
		require.NoError(t, json.Unmarshal(sessResp.Body.Bytes(), &sessOut))

		sseResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/chat/stream", map[string]any{
			"session_id": sessOut.Result.ID,
			"message":    "order WH-1000XM5 and Pragmatic Programmer",
		}, buyerToken, nil)
		require.Equal(t, http.StatusOK, sseResp.Code)
		origProposalID := extractProposalIDFromSSE(t, sseResp.Body.String())

		// Simulate concurrent buyer grabbing all remaining sellable stock of prod-004 before Confirm.
		p004Before, getErr := prodRepo.GetProductByID(ctx, "prod-004")
		require.NoError(t, getErr)
		avail004 := p004Before.StockQuantity - p004Before.ReservedQuantity
		require.Greater(t, avail004, 0)
		require.NoError(t, prodRepo.ReserveStock(ctx, "prod-004", avail004))

		p020Before, getErr := prodRepo.GetProductByID(ctx, "prod-020")
		require.NoError(t, getErr)
		var ordersBefore int64
		require.NoError(t, db.GetDB().Raw("SELECT COUNT(*) FROM orders").Scan(&ordersBefore).Error)

		// Confirm original proposal -> 409 INSUFFICIENT_STOCK + replan_proposal.
		conflictResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/proposals/"+origProposalID+"/confirm",
			map[string]any{"idempotency_key": uuid.NewString()}, buyerToken, nil)
		require.Equal(t, http.StatusConflict, conflictResp.Code, conflictResp.Body.String())

		var conflictOut struct {
			ReplanProposal *model.AgentActionProposal `json:"replan_proposal"`
			Error          struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(conflictResp.Body.Bytes(), &conflictOut))
		assert.Equal(t, "INSUFFICIENT_STOCK", conflictOut.Error.Code)
		require.NotNil(t, conflictOut.ReplanProposal)
		assert.Equal(t, model.ProposalStatusPending, conflictOut.ReplanProposal.Status)
		assert.NotEqual(t, origProposalID, conflictOut.ReplanProposal.ID)

		// Verify original proposal is conflicted and zero stock/order leak occurred.
		origProp, getErr := propRepo.GetByID(ctx, origProposalID)
		require.NoError(t, getErr)
		assert.Equal(t, model.ProposalStatusConflicted, origProp.Status)

		p020AfterConflict, getErr := prodRepo.GetProductByID(ctx, "prod-020")
		require.NoError(t, getErr)
		assert.Equal(t, p020Before.ReservedQuantity, p020AfterConflict.ReservedQuantity, "prod-020 reservation must not leak on 409")

		var ordersAfterConflict int64
		require.NoError(t, db.GetDB().Raw("SELECT COUNT(*) FROM orders").Scan(&ordersAfterConflict).Error)
		assert.Equal(t, ordersBefore, ordersAfterConflict, "no order may be created on 409")

		// Confirm the replan_proposal -> succeeds and places an order within budget.
		replanConfirmResp := doJSONRequest(router, http.MethodPost,
			"/api/v1/agent/proposals/"+conflictOut.ReplanProposal.ID+"/confirm",
			map[string]any{"idempotency_key": uuid.NewString()}, buyerToken, nil)
		require.Equal(t, http.StatusOK, replanConfirmResp.Code, replanConfirmResp.Body.String())

		var replanConfirmOut struct {
			Result service.ConfirmProposalResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(replanConfirmResp.Body.Bytes(), &replanConfirmOut))
		require.NotNil(t, replanConfirmOut.Result.Order)
		assert.Equal(t, orderModel.OrderStatusPendingPayment, replanConfirmOut.Result.Order.Status)
		assert.LessOrEqual(t, replanConfirmOut.Result.Order.FinalPrice, 420.0)

		var hasSubstitute bool
		for _, line := range replanConfirmOut.Result.Order.Lines {
			assert.NotEqual(t, "prod-004", line.ProductID)
			if line.ProductID != "prod-020" {
				hasSubstitute = true
			}
		}
		assert.True(t, hasSubstitute, "replanned order must contain a substitute product")
	})
}

func TestAgentRuntime_PostPurchaseRefundAndCompCoupon(t *testing.T) {
	ensureTestLogger()
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	mr := miniredis.RunT(t)
	rCache := redis.New(redis.Config{Address: mr.Addr()})

	gin.SetMode(gin.TestMode)
	srv := httpServer.NewServer(validation.New(), db, rCache)
	require.NoError(t, srv.MapRoutes())
	router := srv.GetEngine()

	buyerA := &userModel.User{Email: "rt-post-a@test.com", Password: "password123", Role: userModel.UserRoleCustomer}
	buyerB := &userModel.User{Email: "rt-post-b@test.com", Password: "password123", Role: userModel.UserRoleCustomer}
	adminU := &userModel.User{Email: "rt-post-admin@test.com", Password: "password123", Role: userModel.UserRoleAdmin}
	require.NoError(t, db.Create(ctx, buyerA))
	require.NoError(t, db.Create(ctx, buyerB))
	require.NoError(t, db.Create(ctx, adminU))

	tokenA := jtoken.GenerateAccessToken(map[string]any{"id": buyerA.ID, "role": string(buyerA.Role)})
	tokenB := jtoken.GenerateAccessToken(map[string]any{"id": buyerB.ID, "role": string(buyerB.Role)})
	adminToken := jtoken.GenerateAccessToken(map[string]any{"id": adminU.ID, "role": string(adminU.Role)})

	prod1 := &productModel.Product{Name: "Post SKU 1", Code: "POST-1", Price: 80, StockQuantity: 15, Active: true}
	prod2 := &productModel.Product{Name: "Post SKU 2", Code: "POST-2", Price: 40, StockQuantity: 10, Active: true}
	require.NoError(t, db.Create(ctx, prod1))
	require.NoError(t, db.Create(ctx, prod2))

	oSvc := newOrderSvcForTest(db)
	sessRepo := agentRepo.NewSessionRepository(db)
	propRepo := agentRepo.NewProposalRepository(db)
	sessA := &model.AgentSession{UserID: buyerA.ID, Role: tools.RoleCustomer, Scene: model.SessionScenePostPurchase}
	require.NoError(t, sessRepo.Create(ctx, sessA))

	t.Run("RefundPaidOrder_RestoresStockAndMarksRefundPending_IdempotentReplay", func(t *testing.T) {
		paidOrder, pay := createPaidOrderWithPayment(ctx, t, db, oSvc, buyerA.ID, []domain.PlaceOrderLineReq{
			{ProductID: prod1.ID, Quantity: 2},
			{ProductID: prod2.ID, Quantity: 3},
		})

		refundTool := tools.NewProposeRefundPaidOrderTool(config.Schema{}, oSvc, propRepo)
		args, _ := json.Marshal(map[string]any{
			"order_id": paidOrder.ID,
			"reason":   "defective packaging",
		})
		res, err := refundTool.Propose(ctx, tools.ToolContext{
			ActorUserID: buyerA.ID, ActorRole: tools.RoleCustomer, SessionID: sessA.ID,
		}, args)
		require.NoError(t, err)

		// Admin lists pending queue and sees the proposal.
		queueResp := doJSONRequest(router, http.MethodGet, "/api/v1/admin/agent/proposals?status=pending_approval", nil, adminToken, nil)
		require.Equal(t, http.StatusOK, queueResp.Code)
		var queueOut struct {
			Result struct {
				Proposals []model.AgentActionProposal `json:"proposals"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(queueResp.Body.Bytes(), &queueOut))
		foundInQueue := false
		for _, p := range queueOut.Result.Proposals {
			if p.ID == res.ProposalID {
				foundInQueue = true
				break
			}
		}
		assert.True(t, foundInQueue)

		idemKey := uuid.NewString()
		confirmResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/proposals/"+res.ProposalID+"/confirm",
			map[string]any{"idempotency_key": idemKey}, adminToken, nil)
		require.Equal(t, http.StatusOK, confirmResp.Code, confirmResp.Body.String())

		var confirmOut struct {
			Result service.ConfirmProposalResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(confirmResp.Body.Bytes(), &confirmOut))
		assert.False(t, confirmOut.Result.Replayed)
		require.NotNil(t, confirmOut.Result.Order)
		assert.Equal(t, orderModel.OrderStatusCancelled, confirmOut.Result.Order.Status)
		require.NotNil(t, confirmOut.Result.PaymentRefund)
		assert.Equal(t, paymentModel.RefundStatusPending, confirmOut.Result.PaymentRefund.Status)

		// Verify DB state: stock restored, payment=refund_pending, exactly 1 payment_refunds row.
		var freshP1, freshP2 productModel.Product
		require.NoError(t, db.GetDB().First(&freshP1, "id = ?", prod1.ID).Error)
		require.NoError(t, db.GetDB().First(&freshP2, "id = ?", prod2.ID).Error)
		assert.Equal(t, 15, freshP1.StockQuantity)
		assert.Equal(t, 10, freshP2.StockQuantity)

		var freshPay paymentModel.Payment
		require.NoError(t, db.GetDB().First(&freshPay, "id = ?", pay.ID).Error)
		assert.Equal(t, paymentModel.PaymentStatusRefundPending, freshPay.Status)

		var refundCount int64
		require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).
			Where("proposal_id = ?", res.ProposalID).Count(&refundCount).Error)
		assert.Equal(t, int64(1), refundCount)

		// Replay with identical idempotency_key -> cached result, 0 duplicate writes.
		replayResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/proposals/"+res.ProposalID+"/confirm",
			map[string]any{"idempotency_key": idemKey}, adminToken, nil)
		require.Equal(t, http.StatusOK, replayResp.Code, replayResp.Body.String())
		var replayOut struct {
			Result service.ConfirmProposalResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(replayResp.Body.Bytes(), &replayOut))
		assert.True(t, replayOut.Result.Replayed)
		assert.Equal(t, confirmOut.Result.PaymentRefund.ID, replayOut.Result.PaymentRefund.ID)

		require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).
			Where("proposal_id = ?", res.ProposalID).Count(&refundCount).Error)
		assert.Equal(t, int64(1), refundCount)

		require.NoError(t, db.GetDB().First(&freshP1, "id = ?", prod1.ID).Error)
		assert.Equal(t, 15, freshP1.StockQuantity, "replay must not restore stock twice")
	})

	t.Run("IssueCompCoupon_PartialUniqueIndexAndTargetedOwnership", func(t *testing.T) {
		paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyerA.ID, []domain.PlaceOrderLineReq{
			{ProductID: prod1.ID, Quantity: 1},
		})

		compTool := tools.NewProposeIssueCompCouponTool(config.Schema{}, oSvc, propRepo)
		args, _ := json.Marshal(map[string]any{
			"order_id":         paidOrder.ID,
			"discount_type":    "fixed",
			"discount_value":   20.0,
			"min_order_amount": 50.0,
			"reason":           "competitor price lower",
		})

		// 8 concurrent attempts for the same order -> partial unique index allows strictly 1.
		const workers = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		var winners []*tools.ToolResult
		var dupErrors int
		var otherErrors []error

		startCh := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				res, propErr := compTool.Propose(ctx, tools.ToolContext{
					ActorUserID: buyerA.ID, ActorRole: tools.RoleCustomer, SessionID: sessA.ID,
				}, args)
				mu.Lock()
				defer mu.Unlock()
				if propErr == nil {
					winners = append(winners, res)
				} else if errors.Is(propErr, agentRepo.ErrDuplicateCompensationProposal) {
					dupErrors++
				} else {
					otherErrors = append(otherErrors, propErr)
				}
			}()
		}
		close(startCh)
		wg.Wait()

		require.Empty(t, otherErrors)
		require.Len(t, winners, 1)
		assert.Equal(t, workers-1, dupErrors)

		// Sequential duplicate must also fail with ErrDuplicateCompensationProposal.
		_, seqErr := compTool.Propose(ctx, tools.ToolContext{
			ActorUserID: buyerA.ID, ActorRole: tools.RoleCustomer, SessionID: sessA.ID,
		}, args)
		require.ErrorIs(t, seqErr, agentRepo.ErrDuplicateCompensationProposal)

		// Admin confirms winning compensation coupon proposal.
		winProposalID := winners[0].ProposalID
		confirmResp := doJSONRequest(router, http.MethodPost, "/api/v1/agent/proposals/"+winProposalID+"/confirm",
			map[string]any{"idempotency_key": uuid.NewString()}, adminToken, nil)
		require.Equal(t, http.StatusOK, confirmResp.Code, confirmResp.Body.String())

		var confirmOut struct {
			Result service.ConfirmProposalResult `json:"result"`
		}
		require.NoError(t, json.Unmarshal(confirmResp.Body.Bytes(), &confirmOut))
		require.NotNil(t, confirmOut.Result.Coupon)
		couponCode := confirmOut.Result.Coupon.Code
		assert.True(t, strings.HasPrefix(couponCode, "CMP-"))
		require.NotNil(t, confirmOut.Result.Coupon.AssignedUserID)
		assert.Equal(t, buyerA.ID, *confirmOut.Result.Coupon.AssignedUserID)

		// Non-owner GET /api/v1/coupons/:code and POST /api/v1/orders with targeted coupon must be rejected (403).
		assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodGet, "/api/v1/coupons/"+couponCode, nil, tokenB, nil).Code)
		assert.Equal(t, http.StatusForbidden, doJSONRequest(router, http.MethodPost, "/api/v1/orders", domain.PlaceOrderReq{
			CouponCode: couponCode,
			Lines:      []domain.PlaceOrderLineReq{{ProductID: prod1.ID, Quantity: 1}},
		}, tokenB, nil).Code)

		// Non-owner active coupon list must not include buyerA's targeted coupon.
		activeBResp := doJSONRequest(router, http.MethodGet, "/api/v1/coupons/active", nil, tokenB, nil)
		require.Equal(t, http.StatusOK, activeBResp.Code)
		assert.NotContains(t, activeBResp.Body.String(), couponCode)

		// Owner GET, active list, and order placement with targeted coupon must all succeed.
		assert.Equal(t, http.StatusOK, doJSONRequest(router, http.MethodGet, "/api/v1/coupons/"+couponCode, nil, tokenA, nil).Code)
		activeAResp := doJSONRequest(router, http.MethodGet, "/api/v1/coupons/active", nil, tokenA, nil)
		require.Equal(t, http.StatusOK, activeAResp.Code)
		assert.Contains(t, activeAResp.Body.String(), couponCode)

		placeWithCompResp := doJSONRequest(router, http.MethodPost, "/api/v1/orders", domain.PlaceOrderReq{
			CouponCode: couponCode,
			Lines:      []domain.PlaceOrderLineReq{{ProductID: prod1.ID, Quantity: 1}},
		}, tokenA, nil)
		require.Equal(t, http.StatusOK, placeWithCompResp.Code, placeWithCompResp.Body.String())
	})
}

func extractProposalIDFromSSE(t *testing.T, body string) string {
	t.Helper()
	scanner := bufio.NewScanner(strings.NewReader(body))
	var currentEvent string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			currentEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		} else if strings.HasPrefix(line, "data: ") && currentEvent == "proposal" {
			var ev struct {
				ProposalID string `json:"proposal_id"`
			}
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev))
			require.NotEmpty(t, ev.ProposalID)
			return ev.ProposalID
		}
	}
	t.Fatalf("no proposal SSE event found in body:\n%s", body)
	return ""
}

func confirmOutBytes(b []byte) []byte { return b }
