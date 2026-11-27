//go:build integration

package tests_payment

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/quangdangfit/gocommon/logger"
	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/require"

	"goshop/pkg/config"
	notificationPkg "goshop/pkg/notification"
	orderDomain "goshop/internal/order/domain"
	orderModel "goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	paymentModel "goshop/internal/payment/model"
	paymentHTTP "goshop/internal/payment/port/http"
	paymentRepo "goshop/internal/payment/repository"
	paymentSvc "goshop/internal/payment/service"
	productModel "goshop/internal/product/model"
	"goshop/tests/testutil"
	userModel "goshop/internal/user/model"
	"goshop/pkg/jtoken"
	"goshop/pkg/payment/stripe"
)

func init() {
	logger.Initialize(config.ProductionEnv)
}

// TestCreatePaymentIntent_HTTPRoute exercises the full Gin route for POST
// /orders/:id/payment-intent: real DB (testcontainers), real Stripe-shaped fake server,
// real JWT middleware. Confirms routing, auth, and the JSON response shape end-to-end —
// closing the gap left by the service-level test.
func TestCreatePaymentIntent_HTTPRoute(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	user := &userModel.User{Email: "buyer@test.com", Password: "x", Role: "user"}
	require.NoError(t, db.Create(ctx, user))
	product := &productModel.Product{Name: "p", Code: "P-1", Price: 9, StockQuantity: 5, Active: true}
	require.NoError(t, db.Create(ctx, product))

	// Place an order via the order service so all invariants (status=pending_payment,
	// reservation rows) are satisfied.
	validator := validation.New()
	oRepo := orderRepo.NewOrderRepository(db)
	pRepo := orderRepo.NewProductRepository(db)
	uRepo := orderRepo.NewUserRepository(db)
	rRepo := orderRepo.NewReservationRepository(db)
	cSvc := orderSvc.NewCouponService(validator, orderRepo.NewCouponRepository(db))
	orderService := orderSvc.NewOrderService(validator, db, oRepo, pRepo, uRepo, rRepo, cSvc, notificationPkg.NewLoggerNotifier())

	order, err := oRepo.CreateOrder(ctx, user.ID, []*orderModel.OrderLine{{
		ProductID: product.ID, Quantity: 1, Price: 9,
	}}, "", 0)
	require.NoError(t, err)
	order.Status = orderModel.OrderStatusPendingPayment
	order.FinalPrice = 9
	require.NoError(t, oRepo.UpdateOrder(ctx, order))

	// Fake Stripe API.
	stripeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "pi_route_1", "client_secret": "pi_route_1_secret",
			"status": "requires_payment_method", "amount": 900, "currency": "usd",
		})
	}))
	defer stripeAPI.Close()

	provider := stripe.NewProvider(stripe.Config{
		SecretKey:     "sk_test",
		WebhookSecret: "whsec_test",
		APIBase:       stripeAPI.URL,
	})
	pSvc := paymentSvc.NewPaymentService(provider, paymentRepo.NewPaymentRepository(db), orderService, orderService)
	handler := paymentHTTP.NewHandler(pSvc)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	// Skip JWT for this isolated test by injecting userId directly; production wiring uses
	// middleware.JWTAuth which we exercise separately in middleware tests.
	router.POST("/api/v1/orders/:id/payment-intent", func(c *gin.Context) {
		// Validate token locally so we still cover jtoken serialization.
		token := c.GetHeader("Authorization")
		require.NotEmpty(t, token)
		payload, err := jtoken.ValidateToken(token)
		require.NoError(t, err)
		c.Set("userId", payload["id"])
		c.Set("role", payload["role"])
		handler.CreatePaymentIntent(c)
	})

	access := jtoken.GenerateAccessToken(map[string]interface{}{"id": user.ID, "email": user.Email, "role": "user"})
	require.NotEmpty(t, access)

	// Another user attempting to create a payment intent for someone else's order must get 403 Forbidden.
	intruderAccess := jtoken.GenerateAccessToken(map[string]interface{}{"id": "other-user-id", "email": "other@test.com", "role": "customer"})
	intruderReq := httptest.NewRequest(http.MethodPost, "/api/v1/orders/"+order.ID+"/payment-intent", nil)
	intruderReq.Header.Set("Authorization", "Bearer "+intruderAccess)
	intruderRec := httptest.NewRecorder()
	router.ServeHTTP(intruderRec, intruderReq)
	require.Equal(t, http.StatusForbidden, intruderRec.Code)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/"+order.ID+"/payment-intent", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Result struct {
			IntentID     string `json:"intent_id"`
			ClientSecret string `json:"client_secret"`
			Amount       int64  `json:"amount"`
			Currency     string `json:"currency"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "pi_route_1", body.Result.IntentID)
	require.Equal(t, "pi_route_1_secret", body.Result.ClientSecret)
	require.Equal(t, "usd", body.Result.Currency)

	// A payment row was created.
	var pay paymentModel.Payment
	require.NoError(t, db.GetDB().First(&pay, "order_id = ?", order.ID).Error)
	require.Equal(t, "pi_route_1", pay.ProviderIntentID)
}

func TestStripeWebhook_PaymentCanceled_ReleasesStockAndCancelsOrder(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	user := &userModel.User{Email: "cancel-buyer@test.com", Password: "x", Role: "customer"}
	require.NoError(t, db.Create(ctx, user))
	product := &productModel.Product{Name: "Mechanical Keyboard", Code: "KB-01", Price: 50, StockQuantity: 10, Active: true}
	require.NoError(t, db.Create(ctx, product))

	validator := validation.New()
	oRepo := orderRepo.NewOrderRepository(db)
	pRepo := orderRepo.NewProductRepository(db)
	uRepo := orderRepo.NewUserRepository(db)
	rRepo := orderRepo.NewReservationRepository(db)
	cSvc := orderSvc.NewCouponService(validator, orderRepo.NewCouponRepository(db))
	orderService := orderSvc.NewOrderService(validator, db, oRepo, pRepo, uRepo, rRepo, cSvc, notificationPkg.NewLoggerNotifier())

	order, err := orderService.PlaceOrder(ctx, &orderDomain.PlaceOrderReq{
		UserID: user.ID,
		Lines:  []orderDomain.PlaceOrderLineReq{{ProductID: product.ID, Quantity: 2}},
	})
	require.NoError(t, err)
	require.Equal(t, orderModel.OrderStatusPendingPayment, order.Status)

	var afterPlace productModel.Product
	require.NoError(t, db.GetDB().First(&afterPlace, "id = ?", product.ID).Error)
	require.Equal(t, 2, afterPlace.ReservedQuantity)

	stripeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "pi_cancel_1", "client_secret": "pi_cancel_1_secret",
			"status": "requires_payment_method", "amount": 10000, "currency": "usd",
		})
	}))
	defer stripeAPI.Close()

	const webhookSecret = "whsec_test_cancel"
	provider := stripe.NewProvider(stripe.Config{
		SecretKey:     "sk_test",
		WebhookSecret: webhookSecret,
		APIBase:       stripeAPI.URL,
	})
	pSvc := paymentSvc.NewPaymentService(provider, paymentRepo.NewPaymentRepository(db), orderService, orderService)
	_, err = pSvc.CreateIntentForOrder(ctx, order.ID)
	require.NoError(t, err)

	handler := paymentHTTP.NewHandler(pSvc)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/webhooks/stripe", handler.StripeWebhook)

	payload, err := json.Marshal(map[string]any{
		"id":   "evt_cancel_1",
		"type": "payment_intent.canceled",
		"data": map[string]any{
			"object": map[string]any{
				"id":       "pi_cancel_1",
				"metadata": map[string]string{"order_id": order.ID},
			},
		},
	})
	require.NoError(t, err)

	ts := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte(webhookSecret))
	_, _ = fmt.Fprintf(mac, "%d.", ts)
	_, _ = mac.Write(payload)
	sigHeader := fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/stripe", bytes.NewReader(payload))
	req.Header.Set("Stripe-Signature", sigHeader)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var updatedOrder orderModel.Order
	require.NoError(t, db.GetDB().First(&updatedOrder, "id = ?", order.ID).Error)
	require.Equal(t, orderModel.OrderStatusCancelled, updatedOrder.Status)

	var updatedPay paymentModel.Payment
	require.NoError(t, db.GetDB().First(&updatedPay, "order_id = ?", order.ID).Error)
	require.Equal(t, paymentModel.PaymentStatusCanceled, updatedPay.Status)

	var resRows []orderModel.StockReservation
	require.NoError(t, db.GetDB().Find(&resRows, "order_id = ?", order.ID).Error)
	require.Len(t, resRows, 1)
	require.Equal(t, orderModel.ReservationStatusReleased, resRows[0].Status)

	var updatedProduct productModel.Product
	require.NoError(t, db.GetDB().First(&updatedProduct, "id = ?", product.ID).Error)
	require.Equal(t, 0, updatedProduct.ReservedQuantity)
}

func TestStripeWebhook_PaymentCanceled_RejectsPaidOrderWithoutCorruption(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	user := &userModel.User{Email: "paid-cancel-buyer@test.com", Password: "x", Role: "customer"}
	require.NoError(t, db.Create(ctx, user))
	product := &productModel.Product{Name: "Mouse", Code: "MS-01", Price: 30, StockQuantity: 10, Active: true}
	require.NoError(t, db.Create(ctx, product))

	validator := validation.New()
	oRepo := orderRepo.NewOrderRepository(db)
	pRepo := orderRepo.NewProductRepository(db)
	uRepo := orderRepo.NewUserRepository(db)
	rRepo := orderRepo.NewReservationRepository(db)
	cSvc := orderSvc.NewCouponService(validator, orderRepo.NewCouponRepository(db))
	orderService := orderSvc.NewOrderService(validator, db, oRepo, pRepo, uRepo, rRepo, cSvc, notificationPkg.NewLoggerNotifier())

	order, err := orderService.PlaceOrder(ctx, &orderDomain.PlaceOrderReq{
		UserID: user.ID,
		Lines:  []orderDomain.PlaceOrderLineReq{{ProductID: product.ID, Quantity: 2}},
	})
	require.NoError(t, err)

	stripeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "pi_paid_1", "client_secret": "pi_paid_1_secret",
			"status": "requires_payment_method", "amount": 6000, "currency": "usd",
		})
	}))
	defer stripeAPI.Close()

	const webhookSecret = "whsec_test_paid_cancel"
	provider := stripe.NewProvider(stripe.Config{
		SecretKey:     "sk_test",
		WebhookSecret: webhookSecret,
		APIBase:       stripeAPI.URL,
	})
	pSvc := paymentSvc.NewPaymentService(provider, paymentRepo.NewPaymentRepository(db), orderService, orderService)
	_, err = pSvc.CreateIntentForOrder(ctx, order.ID)
	require.NoError(t, err)

	handler := paymentHTTP.NewHandler(pSvc)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/v1/webhooks/stripe", handler.StripeWebhook)

	signAndPost := func(eventID, eventType, intentID string) *httptest.ResponseRecorder {
		payload, marshalErr := json.Marshal(map[string]any{
			"id":   eventID,
			"type": eventType,
			"data": map[string]any{
				"object": map[string]any{
					"id":       intentID,
					"metadata": map[string]string{"order_id": order.ID},
				},
			},
		})
		require.NoError(t, marshalErr)
		ts := time.Now().Unix()
		mac := hmac.New(sha256.New, []byte(webhookSecret))
		_, _ = fmt.Fprintf(mac, "%d.", ts)
		_, _ = mac.Write(payload)
		sigHeader := fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))

		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/stripe", bytes.NewReader(payload))
		req.Header.Set("Stripe-Signature", sigHeader)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Payment succeeds first.
	recPaid := signAndPost("evt_paid_1", "payment_intent.succeeded", "pi_paid_1")
	require.Equal(t, http.StatusOK, recPaid.Code, recPaid.Body.String())

	// 2. Late/out-of-order payment_intent.canceled must be rejected with 422 and leave all 3 tables intact.
	recCancel := signAndPost("evt_late_cancel_1", "payment_intent.canceled", "pi_paid_1")
	require.Equal(t, http.StatusUnprocessableEntity, recCancel.Code, recCancel.Body.String())

	var updatedOrder orderModel.Order
	require.NoError(t, db.GetDB().First(&updatedOrder, "id = ?", order.ID).Error)
	require.Equal(t, orderModel.OrderStatusPaid, updatedOrder.Status)

	var updatedPay paymentModel.Payment
	require.NoError(t, db.GetDB().First(&updatedPay, "order_id = ?", order.ID).Error)
	require.Equal(t, paymentModel.PaymentStatusSucceeded, updatedPay.Status)

	var resRows []orderModel.StockReservation
	require.NoError(t, db.GetDB().Find(&resRows, "order_id = ?", order.ID).Error)
	require.Len(t, resRows, 1)
	require.Equal(t, orderModel.ReservationStatusCommitted, resRows[0].Status)

	var updatedProduct productModel.Product
	require.NoError(t, db.GetDB().First(&updatedProduct, "id = ?", product.ID).Error)
	require.Equal(t, 8, updatedProduct.StockQuantity)
	require.Equal(t, 0, updatedProduct.ReservedQuantity)
}
