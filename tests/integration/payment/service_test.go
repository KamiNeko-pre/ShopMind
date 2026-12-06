//go:build integration

package tests_payment

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/require"

	orderModel "goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	paymentModel "goshop/internal/payment/model"
	paymentRepo "goshop/internal/payment/repository"
	paymentSvc "goshop/internal/payment/service"
	productModel "goshop/internal/product/model"
	userModel "goshop/internal/user/model"
	"goshop/pkg/dbs"
	notificationPkg "goshop/pkg/notification"
	"goshop/pkg/payment"
	"goshop/pkg/payment/stripe"
	"goshop/tests/testutil"
)

// TestStripeWebhook_PaidFlow exercises: place order (pending_payment + reservation) →
// create intent (against an httptest server impersonating Stripe) → simulate
// payment_intent.succeeded webhook → commit stock → refund and reconcile provider status.
//
// Runs against a real Postgres (testcontainers) and a fake Stripe (httptest.Server) so the
// HMAC signing path and DB transactions are both real.
func TestStripeWebhook_PaidFlow(t *testing.T) {
	ctx := context.Background()
	db := testutil.StartPostgres(ctx, t)
	require.NoError(t, testutil.ApplyMigrations(db))

	// Seed a user + product.
	user := &userModel.User{Email: "buyer@test.com", Password: "x"}
	require.NoError(t, db.Create(ctx, user))
	product := &productModel.Product{Name: "p1", Code: "P-1", Price: 10, StockQuantity: 5, Active: true}
	require.NoError(t, db.Create(ctx, product))

	stripeAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "pi_test_1", "client_secret": "pi_test_1_secret",
				"status": "requires_payment_method", "amount": 2000, "currency": "usd",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
			if err := r.ParseForm(); err != nil || r.Form.Get("payment_intent") != "pi_test_1" || r.Form.Get("amount") != "2000" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			localID := r.Form.Get("metadata[goshop_refund_id]")
			if localID == "" || r.Header.Get("Idempotency-Key") != "goshop_refund_"+localID {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(payment.Refund{ID: "re_test_1", PaymentIntentID: "pi_test_1", Status: "pending", Amount: 2000, Currency: "usd"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/refunds/re_test_1":
			_ = json.NewEncoder(w).Encode(payment.Refund{ID: "re_test_1", PaymentIntentID: "pi_test_1", Status: "succeeded", Amount: 2000, Currency: "usd"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer stripeAPI.Close()

	provider := stripe.NewProvider(stripe.Config{
		SecretKey:     "sk_test",
		WebhookSecret: "whsec_test",
		APIBase:       stripeAPI.URL,
	})

	// Build the order service stack and place an order.
	validator := validation.New()
	oRepo := orderRepo.NewOrderRepository(db)
	pRepo := orderRepo.NewProductRepository(db)
	uRepo := orderRepo.NewUserRepository(db)
	rRepo := orderRepo.NewReservationRepository(db)
	cSvc := orderSvc.NewCouponService(validator, orderRepo.NewCouponRepository(db))
	orderService := orderSvc.NewOrderService(validator, db, oRepo, pRepo, uRepo, rRepo, cSvc, notificationPkg.NewLoggerNotifier())

	order, err := oRepo.CreateOrder(ctx, user.ID, []*orderModel.OrderLine{{
		ProductID: product.ID, Quantity: 2, Price: 20,
	}}, "", 0)
	require.NoError(t, err)
	order.Status = orderModel.OrderStatusPendingPayment
	order.FinalPrice = 20
	require.NoError(t, oRepo.UpdateOrder(ctx, order))
	// Reserve manually since we bypassed the full service for setup brevity.
	require.NoError(t, pRepo.ReserveStock(ctx, product.ID, 2))
	require.NoError(t, rRepo.CreateMany(ctx, []*orderModel.StockReservation{{
		OrderID: order.ID, ProductID: product.ID, Quantity: 2,
		Status: orderModel.ReservationStatusActive, ExpiresAt: time.Now().Add(15 * time.Minute),
	}}))

	pSvc := paymentSvc.NewPaymentService(provider, paymentRepo.NewPaymentRepository(db), orderService, orderService)

	intent, err := pSvc.CreateIntentForOrder(ctx, order.ID)
	require.NoError(t, err)
	require.Equal(t, "pi_test_1", intent.ID)

	// Build a signed webhook for payment_intent.succeeded.
	body := []byte(fmt.Sprintf(`{"id":"evt_1","type":"payment_intent.succeeded","data":{"object":{"id":"pi_test_1","metadata":{"order_id":"%s"}}}}`, order.ID))
	sign := func(payload []byte) string {
		ts := time.Now().Unix()
		mac := hmac.New(sha256.New, []byte("whsec_test"))
		_, _ = fmt.Fprintf(mac, "%d.", ts)
		_, _ = mac.Write(payload)
		return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
	}
	header := sign(body)

	require.NoError(t, pSvc.HandleWebhook(ctx, body, header))

	// Replaying the same event must be a no-op (idempotency).
	require.NoError(t, pSvc.HandleWebhook(ctx, body, header))

	// Assertions: order paid, stock decremented, reserved cleared, payment succeeded.
	var fresh orderModel.Order
	require.NoError(t, db.GetDB().First(&fresh, "id = ?", order.ID).Error)
	require.Equal(t, orderModel.OrderStatusPaid, fresh.Status)

	var freshProd productModel.Product
	require.NoError(t, db.GetDB().First(&freshProd, "id = ?", product.ID).Error)
	require.Equal(t, 3, freshProd.StockQuantity, "stock decreased by committed qty")
	require.Equal(t, 0, freshProd.ReservedQuantity, "reservation released into commit")

	var pay paymentModel.Payment
	require.NoError(t, db.GetDB().First(&pay, "order_id = ?", order.ID).Error)
	require.Equal(t, paymentModel.PaymentStatusSucceeded, pay.Status)

	require.NoError(t, db.RunInTx(ctx, func(txDB dbs.Database) error {
		if _, err := orderService.ExecutePaidCancelInTx(ctx, txDB, order.ID, nil); err != nil {
			return err
		}
		_, err := paymentRepo.NewPaymentRepository(txDB).MarkRefundPendingInTx(ctx, order.ID, "approval-1", "approval-key-1", "test refund")
		return err
	}))
	refundRepo := paymentRepo.NewRefundRepository(db)
	require.NoError(t, paymentSvc.ProcessPendingRefunds(ctx, refundRepo, provider))
	var refund paymentModel.PaymentRefund
	require.NoError(t, db.GetDB().First(&refund, "order_id = ?", order.ID).Error)
	require.Equal(t, paymentModel.RefundStatusPending, refund.Status)
	require.NotNil(t, refund.ProviderRefundID)
	require.Equal(t, "re_test_1", *refund.ProviderRefundID)

	require.NoError(t, paymentSvc.ProcessPendingRefunds(ctx, refundRepo, provider))
	require.NoError(t, db.GetDB().First(&refund, "id = ?", refund.ID).Error)
	require.Equal(t, paymentModel.RefundStatusSucceeded, refund.Status)
	require.NoError(t, db.GetDB().First(&pay, "id = ?", pay.ID).Error)
	require.Equal(t, paymentModel.PaymentStatusRefunded, pay.Status)
	require.NoError(t, db.GetDB().First(&fresh, "id = ?", order.ID).Error)
	require.Equal(t, orderModel.OrderStatusCancelled, fresh.Status)
	require.NoError(t, db.GetDB().First(&freshProd, "id = ?", product.ID).Error)
	require.Equal(t, 5, freshProd.StockQuantity)
	require.Zero(t, freshProd.ReservedQuantity)

	failed := []byte(fmt.Sprintf(`{"id":"evt_refund_failed","type":"refund.failed","data":{"object":{"id":"re_test_1","payment_intent":"pi_test_1","amount":2000,"currency":"usd","status":"failed","metadata":{"goshop_refund_id":"%s"}}}}`, refund.ID))
	require.NoError(t, pSvc.HandleWebhook(ctx, failed, sign(failed)))
	require.NoError(t, pSvc.HandleWebhook(ctx, failed, sign(failed)))
	olderSuccess := []byte(fmt.Sprintf(`{"id":"evt_refund_created","type":"refund.created","data":{"object":{"id":"re_test_1","payment_intent":"pi_test_1","amount":2000,"currency":"usd","status":"succeeded","metadata":{"goshop_refund_id":"%s"}}}}`, refund.ID))
	require.NoError(t, pSvc.HandleWebhook(ctx, olderSuccess, sign(olderSuccess)))
	require.NoError(t, db.GetDB().First(&refund, "id = ?", refund.ID).Error)
	require.Equal(t, paymentModel.RefundStatusFailed, refund.Status)
	require.NoError(t, db.GetDB().First(&pay, "id = ?", pay.ID).Error)
	require.Equal(t, paymentModel.PaymentStatusRefundFailed, pay.Status)
	require.NoError(t, db.GetDB().First(&freshProd, "id = ?", product.ID).Error)
	require.Equal(t, 5, freshProd.StockQuantity)
	require.Zero(t, freshProd.ReservedQuantity)

	// drain a body to silence unused-io warning
	_, _ = io.Discard.Write(nil)
}
