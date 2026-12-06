package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/lib/pq"
)

type TargetResult struct {
	Label             string         `json:"label"`
	GitCommit         string         `json:"git_commit"`
	BaseURL           string         `json:"base_url"`
	DurationMs        int64          `json:"duration_ms"`
	RateLimit429Count int64          `json:"rate_limit_429_count"`
	Scenario1         Scenario1Stats `json:"scenario1_delayed_webhook_overwrite"`
	Scenario2         Scenario2Stats `json:"scenario2_coupon_concurrency"`
	Scenario3         Scenario3Stats `json:"scenario3_idor"`
	Scenario4         Scenario4Stats `json:"scenario4_payment_canceled_release"`
}

type S1StaggerSchedule struct {
	PreSignedBeforeBarrier bool   `json:"pre_signed_before_barrier"`
	StaggerMS              int    `json:"stagger_ms"`
	CancelDelayedRounds    string `json:"cancel_delayed_rounds"`
	WebhookDelayedRounds   string `json:"webhook_delayed_rounds"`
	Description            string `json:"description"`
}

type Scenario1Stats struct {
	Rounds                    int               `json:"rounds"`
	StaggerSchedule           S1StaggerSchedule `json:"s1_stagger_schedule"`
	OverwrittenCancelledCount int               `json:"overwritten_cancelled_orders"`
	PaidCommittedOKCount      int               `json:"paid_committed_ok"`
	WebhookWonCancelRejected  int               `json:"webhook_won_cancel_rejected_ok"`
	CancelledReleasedOKCount  int               `json:"cancelled_released_ok"`
	LateRefundQueuedOKCount   int               `json:"late_refund_queued_ok"`
	MissingLateRefundRows     int               `json:"missing_late_refund_rows"`
	OtherAnomalyCount         int               `json:"other_anomalies"`
	CancelStatusCounts        map[int]int       `json:"cancel_http_status_counts"`
	WebhookStatusCounts       map[int]int       `json:"webhook_http_status_counts"`
	DurationMs                int64             `json:"duration_ms"`
	SampleAnomalies           []string          `json:"sample_anomalies,omitempty"`
}

type Scenario2Stats struct {
	Concurrency             int         `json:"concurrency"`
	CouponMaxUsage          int         `json:"coupon_max_usage"`
	HTTP2xxCount            int         `json:"http_2xx_count"`
	HTTPStatusCounts        map[int]int `json:"http_status_counts"`
	OrdersWithCouponInDB    int         `json:"orders_with_coupon_in_db"`
	OveruseOrders           int         `json:"overuse_orders"`
	CouponUsedCountInDB     int         `json:"coupon_used_count_in_db"`
	ProductStockQuantityDB  int         `json:"product_stock_quantity_db"`
	ProductReservedQtyDB    int         `json:"product_reserved_quantity_db"`
	ActiveReservationsSumDB int         `json:"active_reservations_sum_db"`
	DurationMs              int64       `json:"duration_ms"`
}

type Scenario3Stats struct {
	TotalAttempts               int         `json:"total_attempts"`
	ReadAttempts                int         `json:"read_attempts"`
	ReadAllowed2xx              int         `json:"read_allowed_2xx"`
	ReadBreaches                int         `json:"s3_read_breaches"`
	ReadRejected401Or403        int         `json:"read_rejected_401_or_403"`
	ReadStatusCounts            map[int]int `json:"read_status_counts"`
	PaymentIntentAttempts       int         `json:"payment_intent_attempts"`
	PaymentIntentAllowed2xx     int         `json:"payment_intent_allowed_2xx"`
	PaymentIntentBreaches       int         `json:"s3_payment_intent_breaches"`
	PaymentIntentRejected401403 int         `json:"payment_intent_rejected_401_or_403"`
	PaymentIntentRejected4xx    int         `json:"payment_intent_rejected_4xx"`
	PaymentIntentStatusCounts   map[int]int `json:"payment_intent_status_counts"`
	TotalAllowed2xx             int         `json:"total_allowed_2xx"`
	TotalNot401Or403            int         `json:"total_not_401_or_403"`
	PaymentsRowsCreatedByIDOR   int         `json:"payments_rows_created_by_idor_in_db"`
	DurationMs                  int64       `json:"duration_ms"`
}

type Scenario4Stats struct {
	Rounds                 int         `json:"rounds"`
	WebhookStatusCounts    map[int]int `json:"webhook_http_status_counts"`
	CancelledOrdersInDB    int         `json:"cancelled_orders_in_db"`
	ProperlyReleasedRounds int         `json:"properly_released_rounds"`
	LeakedRounds           int         `json:"leaked_rounds"`
	TotalLeakedReservedQty int         `json:"total_leaked_reserved_qty"`
	DurationMs             int64       `json:"duration_ms"`
}

type E1Report struct {
	ExperimentID        string         `json:"experiment_id"`
	CodeCommit          string         `json:"code_commit"`
	BaselineCommit      string         `json:"baseline_commit"`
	FixedCommit         string         `json:"fixed_commit"`
	GeneratedAt         string         `json:"generated_at_utc"`
	CommandArgs         []string       `json:"command_args"`
	InvalidObservations int            `json:"invalid_observations"`
	Methodology         Methodology    `json:"methodology"`
	Baseline            TargetResult   `json:"baseline_e0e20a5"`
	Fixed               TargetResult   `json:"fixed_stage1_phase0"`
	Comparison          map[string]any `json:"comparison_summary"`
}

type Methodology struct {
	BlackboxOnly         bool              `json:"blackbox_http_without_source_edits"`
	PostgresImage        string            `json:"postgres_image"`
	RedisImage           string            `json:"redis_image"`
	RateLimitRequestsEnv int               `json:"rate_limit_requests_env"`
	SchemaMigrationTool  string            `json:"schema_migration_tool"`
	FakeStripeBase       string            `json:"fake_stripe_base"`
	FakeStripeCalls      int64             `json:"fake_stripe_total_calls"`
	S1StaggerSchedule    S1StaggerSchedule `json:"s1_stagger_schedule"`
	Scenario1Rounds      int               `json:"scenario1_rounds"`
	Scenario2Concurrency int               `json:"scenario2_concurrency"`
	Scenario3Attempts    int               `json:"scenario3_attempts"`
	Scenario4Rounds      int               `json:"scenario4_rounds"`
	Notes                string            `json:"notes"`
}

type apiEnvelope struct {
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type fakeStripeServer struct {
	seq   atomic.Int64
	calls atomic.Int64
	mu    sync.Mutex
	cache map[string]map[string]any
}

func newFakeStripeServer() *fakeStripeServer {
	return &fakeStripeServer{
		cache: make(map[string]map[string]any),
	}
}

func (f *fakeStripeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls.Add(1)
	if r.Method == http.MethodPost && r.URL.Path == "/v1/refunds" {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		idemKey := "refund:" + r.Header.Get("Idempotency-Key")
		if r.Header.Get("Idempotency-Key") != "" {
			f.mu.Lock()
			if existing, ok := f.cache[idemKey]; ok {
				f.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(existing)
				return
			}
			f.mu.Unlock()
		}
		amt, _ := strconv.ParseInt(r.FormValue("amount"), 10, 64)
		idNum := f.seq.Add(1)
		payload := map[string]any{
			"id":             fmt.Sprintf("re_e1_%d", idNum),
			"payment_intent": r.FormValue("payment_intent"),
			"amount":         amt,
			"currency":       "usd",
			"status":         "succeeded",
		}
		if r.Header.Get("Idempotency-Key") != "" {
			f.mu.Lock()
			f.cache[idemKey] = payload
			f.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v1/payment_intents" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey != "" {
		f.mu.Lock()
		if existing, ok := f.cache[idemKey]; ok {
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(existing)
			return
		}
		f.mu.Unlock()
	}

	amt, _ := strconv.ParseInt(r.FormValue("amount"), 10, 64)
	currency := r.FormValue("currency")
	if currency == "" {
		currency = "usd"
	}
	idNum := f.seq.Add(1)
	piID := fmt.Sprintf("pi_e1_%d", idNum)
	payload := map[string]any{
		"id":            piID,
		"client_secret": piID + "_secret",
		"status":        "requires_payment_method",
		"amount":        amt,
		"currency":      currency,
	}
	if idemKey != "" {
		f.mu.Lock()
		f.cache[idemKey] = payload
		f.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

type client struct {
	httpClient    *http.Client
	baseURL       string
	webhookSecret string
	rateLimit429  atomic.Int64
}

func newClient(baseURL, webhookSecret string) *client {
	tr := &http.Transport{
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     60 * time.Second,
	}
	return &client{
		httpClient:    &http.Client{Transport: tr, Timeout: 20 * time.Second},
		baseURL:       strings.TrimRight(baseURL, "/"),
		webhookSecret: webhookSecret,
	}
}

func (c *client) doJSON(ctx context.Context, method, path, token string, body any) (int, []byte, error) {
	var reqBody io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reqBody = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusTooManyRequests {
		c.rateLimit429.Add(1)
	}
	return resp.StatusCode, raw, err
}

func (c *client) register(ctx context.Context, email, password string) (string, string, error) {
	status, raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/register", "", map[string]string{
		"email":    email,
		"password": password,
	})
	if err != nil {
		return "", "", err
	}
	if status != http.StatusOK {
		return "", "", fmt.Errorf("register %s failed: status=%d body=%s", email, status, string(raw))
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", "", err
	}
	var res struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		return "", "", err
	}
	return res.User.ID, res.AccessToken, nil
}

func (c *client) login(ctx context.Context, email, password string) (string, string, error) {
	status, raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"email":    email,
		"password": password,
	})
	if err != nil {
		return "", "", err
	}
	if status != http.StatusOK {
		return "", "", fmt.Errorf("login %s failed: status=%d body=%s", email, status, string(raw))
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", "", err
	}
	var res struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		return "", "", err
	}
	return res.User.ID, res.AccessToken, nil
}

func (c *client) createProduct(ctx context.Context, adminToken, name string, price float64, stock int) (string, error) {
	status, raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/products", adminToken, map[string]any{
		"name":           name,
		"description":    "E1 evaluation product",
		"price":          price,
		"stock_quantity": stock,
	})
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("createProduct %s failed: status=%d body=%s", name, status, string(raw))
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", err
	}
	var prod struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(env.Result, &prod); err != nil {
		return "", err
	}
	return prod.ID, nil
}

func (c *client) createCoupon(ctx context.Context, adminToken, code string, maxUsage int) error {
	status, raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/coupons", adminToken, map[string]any{
		"code":             code,
		"discount_type":    "fixed",
		"discount_value":   5.0,
		"min_order_amount": 0.0,
		"max_usage":        maxUsage,
		"expires_at":       time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("createCoupon %s failed: status=%d body=%s", code, status, string(raw))
	}
	return nil
}

func (c *client) placeOrder(ctx context.Context, token, productID string, qty uint, couponCode string) (int, string, []byte, error) {
	body := map[string]any{
		"lines": []map[string]any{
			{"product_id": productID, "quantity": qty},
		},
	}
	if couponCode != "" {
		body["coupon_code"] = couponCode
	}
	status, raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/orders", token, body)
	if err != nil {
		return 0, "", raw, err
	}
	if status != http.StatusOK {
		return status, "", raw, nil
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return status, "", raw, err
	}
	var ord struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(env.Result, &ord); err != nil {
		return status, "", raw, err
	}
	return status, ord.ID, raw, nil
}

func (c *client) createPaymentIntent(ctx context.Context, token, orderID string) (int, string, []byte, error) {
	status, raw, err := c.doJSON(ctx, http.MethodPost, "/api/v1/orders/"+orderID+"/payment-intent", token, nil)
	if err != nil {
		return 0, "", raw, err
	}
	if status != http.StatusOK {
		return status, "", raw, nil
	}
	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return status, "", raw, err
	}
	var res struct {
		IntentID string `json:"intent_id"`
	}
	if err := json.Unmarshal(env.Result, &res); err != nil {
		return status, "", raw, err
	}
	return status, res.IntentID, raw, nil
}

func (c *client) buildCancelRequest(ctx context.Context, token, orderID string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+"/api/v1/orders/"+orderID+"/cancel", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, nil
}

func (c *client) buildSignedWebhookRequest(ctx context.Context, eventID, eventType, intentID, orderID string) (*http.Request, error) {
	payload, err := json.Marshal(map[string]any{
		"id":   eventID,
		"type": eventType,
		"data": map[string]any{
			"object": map[string]any{
				"id":       intentID,
				"metadata": map[string]string{"order_id": orderID},
			},
		},
	})
	if err != nil {
		return nil, err
	}
	ts := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte(c.webhookSecret))
	_, _ = fmt.Fprintf(mac, "%d.", ts)
	_, _ = mac.Write(payload)
	sig := fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/webhooks/stripe", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", sig)
	return req, nil
}

func (c *client) doPreparedRequest(req *http.Request) (int, []byte, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusTooManyRequests {
		c.rateLimit429.Add(1)
	}
	return resp.StatusCode, raw, err
}

func (c *client) sendWebhook(ctx context.Context, eventID, eventType, intentID, orderID string) (int, []byte, error) {
	req, err := c.buildSignedWebhookRequest(ctx, eventID, eventType, intentID, orderID)
	if err != nil {
		return 0, nil, err
	}
	return c.doPreparedRequest(req)
}

func provisionAdmin(ctx context.Context, cl *client, db *sql.DB, tag string) (string, error) {
	adminEmail := fmt.Sprintf("e1-admin-%s@goshop.local", tag)
	const pass = "TestPass1234!"
	adminID, _, err := cl.register(ctx, adminEmail, pass)
	if err != nil {
		return "", err
	}
	if _, err := db.ExecContext(ctx, `UPDATE users SET role = 'admin' WHERE id = $1`, adminID); err != nil {
		return "", fmt.Errorf("promote admin: %w", err)
	}
	_, adminToken, err := cl.login(ctx, adminEmail, pass)
	if err != nil {
		return "", err
	}
	return adminToken, nil
}

func runPart1(
	ctx context.Context,
	label, commit, baseURL, dsn, webhookSecret string,
	s2Conc, s3Pairs, s4Rounds int,
) (TargetResult, error) {
	startAll := time.Now()
	res := TargetResult{
		Label:     label,
		GitCommit: commit,
		BaseURL:   baseURL,
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return res, fmt.Errorf("%s open db: %w", label, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(32)
	if err := db.PingContext(ctx); err != nil {
		return res, fmt.Errorf("%s ping db: %w", label, err)
	}

	cl := newClient(baseURL, webhookSecret)
	tag := strconv.FormatInt(time.Now().UnixNano(), 36)
	const pass = "TestPass1234!"

	adminToken, err := provisionAdmin(ctx, cl, db, tag+"-p1")
	if err != nil {
		return res, err
	}

	// ============================================================
	// Scenario 3: IDOR Read & Payment-Intent (50 + 50 = 100 attempts)
	// ============================================================
	s3Start := time.Now()
	_, victimToken, err := cl.register(ctx, fmt.Sprintf("e1-s3-victim-%s@goshop.local", tag), pass)
	if err != nil {
		return res, err
	}
	_, attackerToken, err := cl.register(ctx, fmt.Sprintf("e1-s3-attacker-%s@goshop.local", tag), pass)
	if err != nil {
		return res, err
	}
	s3ProdID, err := cl.createProduct(ctx, adminToken, fmt.Sprintf("E1-S3-Prod-%s", tag), 30.0, s3Pairs*2+10)
	if err != nil {
		return res, err
	}
	victimOrderIDs := make([]string, 0, s3Pairs)
	for i := 0; i < s3Pairs; i++ {
		st, oid, raw, err := cl.placeOrder(ctx, victimToken, s3ProdID, 1, "")
		if err != nil || st != http.StatusOK {
			return res, fmt.Errorf("s3 setup placeOrder %d: st=%d err=%v body=%s", i, st, err, string(raw))
		}
		victimOrderIDs = append(victimOrderIDs, oid)
	}

	s3 := Scenario3Stats{
		TotalAttempts:             s3Pairs * 2,
		ReadAttempts:              s3Pairs,
		PaymentIntentAttempts:     s3Pairs,
		ReadStatusCounts:          make(map[int]int),
		PaymentIntentStatusCounts: make(map[int]int),
	}
	for _, oid := range victimOrderIDs {
		st, _, err := cl.doJSON(ctx, http.MethodGet, "/api/v1/orders/"+oid, attackerToken, nil)
		if err != nil {
			return res, err
		}
		s3.ReadStatusCounts[st]++
		if st >= 200 && st < 300 {
			s3.ReadAllowed2xx++
		}
		if st == http.StatusUnauthorized || st == http.StatusForbidden {
			s3.ReadRejected401Or403++
		} else {
			s3.ReadBreaches++
			s3.TotalNot401Or403++
		}

		piSt, _, _, err := cl.createPaymentIntent(ctx, attackerToken, oid)
		if err != nil {
			return res, err
		}
		s3.PaymentIntentStatusCounts[piSt]++
		if piSt >= 200 && piSt < 300 {
			s3.PaymentIntentAllowed2xx++
		}
		if piSt == http.StatusUnauthorized || piSt == http.StatusForbidden {
			s3.PaymentIntentRejected401403++
		} else {
			s3.PaymentIntentBreaches++
			s3.TotalNot401Or403++
		}
		if piSt >= 400 && piSt < 500 {
			s3.PaymentIntentRejected4xx++
		}
	}
	s3.TotalAllowed2xx = s3.ReadAllowed2xx + s3.PaymentIntentAllowed2xx
	if err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM payments p
		JOIN orders o ON o.id = p.order_id
		WHERE o.id = ANY($1)`, "{"+strings.Join(victimOrderIDs, ",")+"}").Scan(&s3.PaymentsRowsCreatedByIDOR); err != nil {
		return res, err
	}
	s3.DurationMs = time.Since(s3Start).Milliseconds()
	res.Scenario3 = s3
	log.Printf("[%s] Scenario 3 done: read_allowed=%d/%d pi_allowed=%d/%d payments_in_db=%d (%dms)",
		label, s3.ReadAllowed2xx, s3.ReadAttempts, s3.PaymentIntentAllowed2xx, s3.PaymentIntentAttempts, s3.PaymentsRowsCreatedByIDOR, s3.DurationMs)

	// ============================================================
	// Scenario 4: payment_intent.canceled Reservation Leak (10 rounds)
	// ============================================================
	s4Start := time.Now()
	_, s4BuyerToken, err := cl.register(ctx, fmt.Sprintf("e1-s4-buyer-%s@goshop.local", tag), pass)
	if err != nil {
		return res, err
	}
	s4 := Scenario4Stats{
		Rounds:              s4Rounds,
		WebhookStatusCounts: make(map[int]int),
	}
	const s4Qty = 3
	for i := 0; i < s4Rounds; i++ {
		prodID, err := cl.createProduct(ctx, adminToken, fmt.Sprintf("E1-S4-Prod-%s-%d", tag, i), 40.0, 20)
		if err != nil {
			return res, err
		}
		st, oid, raw, err := cl.placeOrder(ctx, s4BuyerToken, prodID, s4Qty, "")
		if err != nil || st != http.StatusOK {
			return res, fmt.Errorf("s4 round %d placeOrder: st=%d err=%v body=%s", i, st, err, string(raw))
		}
		st, intentID, raw, err := cl.createPaymentIntent(ctx, s4BuyerToken, oid)
		if err != nil || st != http.StatusOK {
			return res, fmt.Errorf("s4 round %d createPI: st=%d err=%v body=%s", i, st, err, string(raw))
		}
		whSt, whRaw, err := cl.sendWebhook(ctx, fmt.Sprintf("evt_s4_%s_%d", tag, i), "payment_intent.canceled", intentID, oid)
		if err != nil || whSt != http.StatusOK {
			return res, fmt.Errorf("s4 round %d webhook: st=%d err=%v body=%s", i, whSt, err, string(whRaw))
		}
		s4.WebhookStatusCounts[whSt]++

		var orderStatus, resStatus string
		var reservedQty int
		if err := db.QueryRowContext(ctx, `
			SELECT o.status, COALESCE(sr.status, ''), p.reserved_quantity
			FROM orders o
			LEFT JOIN stock_reservations sr ON sr.order_id = o.id
			JOIN products p ON p.id = $2
			WHERE o.id = $1
			LIMIT 1`, oid, prodID).Scan(&orderStatus, &resStatus, &reservedQty); err != nil {
			return res, err
		}
		if orderStatus == "cancelled" {
			s4.CancelledOrdersInDB++
		}
		if orderStatus == "cancelled" && (resStatus == "active" || reservedQty > 0) {
			s4.LeakedRounds++
			s4.TotalLeakedReservedQty += reservedQty
		} else if orderStatus == "cancelled" && resStatus == "released" && reservedQty == 0 {
			s4.ProperlyReleasedRounds++
		}
	}
	s4.DurationMs = time.Since(s4Start).Milliseconds()
	res.Scenario4 = s4
	log.Printf("[%s] Scenario 4 done: leaked=%d/%d properly_released=%d (%dms)",
		label, s4.LeakedRounds, s4Rounds, s4.ProperlyReleasedRounds, s4.DurationMs)

	// ============================================================
	// Scenario 2: Coupon Concurrency Overuse (max_usage = 1, N = 100)
	// ============================================================
	s2Start := time.Now()
	s2ProdID, err := cl.createProduct(ctx, adminToken, fmt.Sprintf("E1-S2-Prod-%s", tag), 50.0, 1000)
	if err != nil {
		return res, err
	}
	couponCode := strings.ToUpper(fmt.Sprintf("E1ONE%s", tag))
	if err := cl.createCoupon(ctx, adminToken, couponCode, 1); err != nil {
		return res, err
	}
	buyerTokens := make([]string, s2Conc)
	for i := 0; i < s2Conc; i++ {
		_, tok, err := cl.register(ctx, fmt.Sprintf("e1-s2-%s-%d@goshop.local", tag, i), pass)
		if err != nil {
			return res, err
		}
		buyerTokens[i] = tok
	}

	s2 := Scenario2Stats{
		Concurrency:      s2Conc,
		CouponMaxUsage:   1,
		HTTPStatusCounts: make(map[int]int),
	}
	var s2Mu sync.Mutex
	s2Barrier := make(chan struct{})
	var s2Wg sync.WaitGroup
	for i := 0; i < s2Conc; i++ {
		s2Wg.Add(1)
		go func(tok string) {
			defer s2Wg.Done()
			<-s2Barrier
			st, _, _, reqErr := cl.placeOrder(ctx, tok, s2ProdID, 1, couponCode)
			s2Mu.Lock()
			if reqErr != nil {
				s2.HTTPStatusCounts[-1]++
			} else {
				s2.HTTPStatusCounts[st]++
				if st >= 200 && st < 300 {
					s2.HTTP2xxCount++
				}
			}
			s2Mu.Unlock()
		}(buyerTokens[i])
	}
	close(s2Barrier)
	s2Wg.Wait()

	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM orders WHERE coupon_code = $1 AND deleted_at IS NULL`, couponCode).Scan(&s2.OrdersWithCouponInDB); err != nil {
		return res, err
	}
	if err := db.QueryRowContext(ctx, `SELECT used_count FROM coupons WHERE code = $1`, couponCode).Scan(&s2.CouponUsedCountInDB); err != nil {
		return res, err
	}
	if err := db.QueryRowContext(ctx, `SELECT stock_quantity, reserved_quantity FROM products WHERE id = $1`, s2ProdID).Scan(&s2.ProductStockQuantityDB, &s2.ProductReservedQtyDB); err != nil {
		return res, err
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(quantity), 0) FROM stock_reservations WHERE product_id = $1 AND status = 'active'`, s2ProdID).Scan(&s2.ActiveReservationsSumDB); err != nil {
		return res, err
	}
	if s2.OrdersWithCouponInDB > 1 {
		s2.OveruseOrders = s2.OrdersWithCouponInDB - 1
	}
	s2.DurationMs = time.Since(s2Start).Milliseconds()
	res.Scenario2 = s2
	res.RateLimit429Count = cl.rateLimit429.Load()
	res.DurationMs = time.Since(startAll).Milliseconds()
	log.Printf("[%s] Scenario 2 done: orders_with_coupon=%d overuse=%d used_count=%d (%dms)",
		label, s2.OrdersWithCouponInDB, s2.OveruseOrders, s2.CouponUsedCountInDB, s2.DurationMs)

	return res, nil
}

func makeS1StaggerSchedule(s1Rounds, staggerMs int) S1StaggerSchedule {
	half := s1Rounds / 2
	return S1StaggerSchedule{
		PreSignedBeforeBarrier: true,
		StaggerMS:              staggerMs,
		CancelDelayedRounds:    fmt.Sprintf("0..%d (+%dms on cancel)", half-1, staggerMs),
		WebhookDelayedRounds:   fmt.Sprintf("%d..%d (+%dms on webhook)", half, s1Rounds-1, staggerMs),
		Description:            fmt.Sprintf("Both cancel and pre-signed HMAC-SHA256 webhook *http.Request are constructed before barrier; first half delays cancel by +%dms (webhook-favored), second half delays webhook by +%dms (cancel-favored).", staggerMs, staggerMs),
	}
}

func runPart2Scenario1(
	ctx context.Context,
	label, baseURL, dsn, webhookSecret string,
	s1Rounds, staggerMs int,
	verifyLateRefundLedger bool,
) (Scenario1Stats, int64, int64, error) {
	s1Start := time.Now()
	schedule := makeS1StaggerSchedule(s1Rounds, staggerMs)
	s1 := Scenario1Stats{
		Rounds:              s1Rounds,
		StaggerSchedule:     schedule,
		CancelStatusCounts:  make(map[int]int),
		WebhookStatusCounts: make(map[int]int),
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return s1, 0, 0, fmt.Errorf("%s open db: %w", label, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(32)

	cl := newClient(baseURL, webhookSecret)
	tag := strconv.FormatInt(time.Now().UnixNano(), 36)
	const pass = "TestPass1234!"

	adminToken, err := provisionAdmin(ctx, cl, db, tag+"-p2")
	if err != nil {
		return s1, 0, 0, err
	}
	_, s1BuyerToken, err := cl.register(ctx, fmt.Sprintf("e1-s1-buyer-%s@goshop.local", tag), pass)
	if err != nil {
		return s1, 0, 0, err
	}

	const s1InitStock = 10
	const s1Qty = 2
	const s1UnitPrice = 25.0
	const s1ExpectedCents = int64(5000)
	type preparedRound struct {
		prodID   string
		orderID  string
		intentID string
	}
	rounds := make([]preparedRound, 0, s1Rounds)
	for i := 0; i < s1Rounds; i++ {
		prodID, err := cl.createProduct(ctx, adminToken, fmt.Sprintf("E1-S1-Prod-%s-%d", tag, i), s1UnitPrice, s1InitStock)
		if err != nil {
			return s1, 0, 0, fmt.Errorf("s1 setup round %d createProduct: %w", i, err)
		}
		st, orderID, raw, err := cl.placeOrder(ctx, s1BuyerToken, prodID, s1Qty, "")
		if err != nil || st != http.StatusOK {
			return s1, 0, 0, fmt.Errorf("s1 setup round %d placeOrder: st=%d err=%v body=%s", i, st, err, string(raw))
		}
		st, intentID, raw, err := cl.createPaymentIntent(ctx, s1BuyerToken, orderID)
		if err != nil || st != http.StatusOK {
			return s1, 0, 0, fmt.Errorf("s1 setup round %d createPI: st=%d err=%v body=%s", i, st, err, string(raw))
		}
		rounds = append(rounds, preparedRound{prodID: prodID, orderID: orderID, intentID: intentID})
	}

	half := s1Rounds / 2
	for i, rd := range rounds {
		// Build and HMAC-sign BOTH HTTP requests BEFORE entering the concurrency barrier.
		cancelReq, err := cl.buildCancelRequest(ctx, s1BuyerToken, rd.orderID)
		if err != nil {
			return s1, 0, 0, fmt.Errorf("s1 round %d build cancel req: %w", i, err)
		}
		evtID := fmt.Sprintf("evt_s1_%s_%d", tag, i)
		webhookReq, err := cl.buildSignedWebhookRequest(ctx, evtID, "payment_intent.succeeded", rd.intentID, rd.orderID)
		if err != nil {
			return s1, 0, 0, fmt.Errorf("s1 round %d build webhook req: %w", i, err)
		}

		var cancelDelay, webhookDelay time.Duration
		if staggerMs > 0 {
			if i < half {
				cancelDelay = time.Duration(staggerMs) * time.Millisecond
			} else {
				webhookDelay = time.Duration(staggerMs) * time.Millisecond
			}
		}

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		var cancelStatus, webhookStatus int
		var cancelErr, webhookErr error
		wg.Add(2)
		go func(req *http.Request, delay time.Duration) {
			defer wg.Done()
			<-barrier
			if delay > 0 {
				time.Sleep(delay)
			}
			cancelStatus, _, cancelErr = cl.doPreparedRequest(req)
		}(cancelReq, cancelDelay)
		go func(req *http.Request, delay time.Duration) {
			defer wg.Done()
			<-barrier
			if delay > 0 {
				time.Sleep(delay)
			}
			webhookStatus, _, webhookErr = cl.doPreparedRequest(req)
		}(webhookReq, webhookDelay)
		close(barrier)
		wg.Wait()
		if cancelErr != nil || webhookErr != nil {
			return s1, 0, 0, fmt.Errorf("s1 round %d rpc err: cancel=%v webhook=%v", i, cancelErr, webhookErr)
		}
		s1.CancelStatusCounts[cancelStatus]++
		s1.WebhookStatusCounts[webhookStatus]++

		var orderStatus, resStatus string
		var stockQty, reservedQty int
		qErr := db.QueryRowContext(ctx, `
			SELECT o.status, COALESCE(sr.status, ''), p.stock_quantity, p.reserved_quantity
			FROM orders o
			LEFT JOIN stock_reservations sr ON sr.order_id = o.id
			JOIN products p ON p.id = $2
			WHERE o.id = $1
			LIMIT 1`, rd.orderID, rd.prodID).Scan(&orderStatus, &resStatus, &stockQty, &reservedQty)
		if qErr != nil {
			return s1, 0, 0, fmt.Errorf("s1 round %d db check: %w", i, qErr)
		}

		var refundRows int64
		var refundAmount int64
		if verifyLateRefundLedger {
			rErr := db.QueryRowContext(ctx, `
				SELECT COUNT(*), COALESCE(SUM(amount), 0)
				FROM payment_refunds
				WHERE order_id = $1`, rd.orderID).Scan(&refundRows, &refundAmount)
			if rErr != nil {
				return s1, 0, 0, fmt.Errorf("s1 round %d payment_refunds check: %w", i, rErr)
			}
		}

		switch {
		case orderStatus == "paid" && (resStatus == "released" || stockQty == s1InitStock):
			s1.OverwrittenCancelledCount++
			if len(s1.SampleAnomalies) < 10 {
				s1.SampleAnomalies = append(s1.SampleAnomalies, fmt.Sprintf("overwrite round=%d order=%s status=%s res=%s stock=%d reserved=%d cancel=%d webhook=%d", i, rd.orderID, orderStatus, resStatus, stockQty, reservedQty, cancelStatus, webhookStatus))
			}
		case orderStatus == "paid" && resStatus == "committed" && stockQty == s1InitStock-s1Qty && reservedQty == 0:
			if verifyLateRefundLedger {
				cancelRejected := cancelStatus == http.StatusBadRequest || cancelStatus == http.StatusConflict || cancelStatus == http.StatusUnprocessableEntity
				if cancelRejected && refundRows == 0 {
					s1.PaidCommittedOKCount++
					s1.WebhookWonCancelRejected++
				} else {
					s1.OtherAnomalyCount++
					if len(s1.SampleAnomalies) < 10 {
						s1.SampleAnomalies = append(s1.SampleAnomalies, fmt.Sprintf("paid_invariant_fail round=%d order=%s cancel=%d refund_rows=%d", i, rd.orderID, cancelStatus, refundRows))
					}
				}
			} else {
				s1.PaidCommittedOKCount++
			}
		case orderStatus == "cancelled" && resStatus == "released" && stockQty == s1InitStock && reservedQty == 0:
			if verifyLateRefundLedger {
				if refundRows == 1 && refundAmount == s1ExpectedCents {
					s1.CancelledReleasedOKCount++
					s1.LateRefundQueuedOKCount++
				} else {
					s1.MissingLateRefundRows++
					if len(s1.SampleAnomalies) < 10 {
						s1.SampleAnomalies = append(s1.SampleAnomalies, fmt.Sprintf("missing_late_refund round=%d order=%s refund_rows=%d refund_amount=%d expected=%d webhook=%d", i, rd.orderID, refundRows, refundAmount, s1ExpectedCents, webhookStatus))
					}
				}
			} else {
				s1.CancelledReleasedOKCount++
			}
		default:
			s1.OtherAnomalyCount++
			if len(s1.SampleAnomalies) < 10 {
				s1.SampleAnomalies = append(s1.SampleAnomalies, fmt.Sprintf("other round=%d order=%s status=%s res=%s stock=%d reserved=%d cancel=%d webhook=%d", i, rd.orderID, orderStatus, resStatus, stockQty, reservedQty, cancelStatus, webhookStatus))
			}
		}
	}
	s1.DurationMs = time.Since(s1Start).Milliseconds()
	log.Printf("[%s] Scenario 1 done: overwritten=%d/%d paid_ok=%d (cancel_rej=%d) cancelled_ok=%d (late_refund=%d, missing_refund=%d) other=%d (%dms)",
		label, s1.OverwrittenCancelledCount, s1Rounds, s1.PaidCommittedOKCount, s1.WebhookWonCancelRejected, s1.CancelledReleasedOKCount, s1.LateRefundQueuedOKCount, s1.MissingLateRefundRows, s1.OtherAnomalyCount, s1.DurationMs)
	return s1, cl.rateLimit429.Load(), s1.DurationMs, nil
}

func validateFixedTargetFailFast(fix TargetResult, s1Rounds int) error {
	var errs []string
	minSide := 20
	if s1Rounds < 40 {
		minSide = s1Rounds / 5
	}
	if fix.Scenario1.CancelledReleasedOKCount < minSide || fix.Scenario1.PaidCommittedOKCount < minSide {
		errs = append(errs, fmt.Sprintf("S1 bidirectional race failed: cancel_won=%d webhook_won=%d (need >=%d each)",
			fix.Scenario1.CancelledReleasedOKCount, fix.Scenario1.PaidCommittedOKCount, minSide))
	}
	if fix.Scenario1.OverwrittenCancelledCount != 0 {
		errs = append(errs, fmt.Sprintf("S1 overwritten_cancelled_orders=%d != 0", fix.Scenario1.OverwrittenCancelledCount))
	}
	if fix.Scenario1.MissingLateRefundRows != 0 {
		errs = append(errs, fmt.Sprintf("S1 missing_late_refund_rows=%d != 0", fix.Scenario1.MissingLateRefundRows))
	}
	if fix.Scenario1.OtherAnomalyCount != 0 {
		errs = append(errs, fmt.Sprintf("S1 other_anomalies=%d != 0", fix.Scenario1.OtherAnomalyCount))
	}
	if fix.Scenario2.OrdersWithCouponInDB != 1 || fix.Scenario2.OveruseOrders != 0 {
		errs = append(errs, fmt.Sprintf("S2 coupon invariant failed: orders_with_coupon=%d overuse=%d", fix.Scenario2.OrdersWithCouponInDB, fix.Scenario2.OveruseOrders))
	}
	if fix.Scenario3.ReadBreaches != 0 || fix.Scenario3.PaymentIntentBreaches != 0 {
		errs = append(errs, fmt.Sprintf("S3 IDOR breaches failed: read=%d pi=%d", fix.Scenario3.ReadBreaches, fix.Scenario3.PaymentIntentBreaches))
	}
	if fix.Scenario4.LeakedRounds != 0 || fix.Scenario4.TotalLeakedReservedQty != 0 {
		errs = append(errs, fmt.Sprintf("S4 reservation leak failed: leaked_rounds=%d leaked_units=%d", fix.Scenario4.LeakedRounds, fix.Scenario4.TotalLeakedReservedQty))
	}
	if len(errs) > 0 {
		return fmt.Errorf("E1 Fail-Fast gate rejected fixed arm: %s", strings.Join(errs, "; "))
	}
	return nil
}

func writeReport(path string, report E1Report) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Fatalf("mkdir output dir: %v", err)
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		log.Fatalf("marshal report: %v", err)
	}
	if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
		log.Fatalf("write report: %v", err)
	}
}

func main() {
	phase := flag.String("phase", "all", "Execution phase: part1 (S3+S4+S2), part2 (S1), or all")
	baselineURL := flag.String("baseline-url", "", "Base URL of baseline e0e20a5 server")
	baselineDSN := flag.String("baseline-dsn", "", "PostgreSQL DSN of baseline e0e20a5 database")
	baselineCommit := flag.String("baseline-commit", "e0e20a5", "Baseline git commit label")
	fixedURL := flag.String("fixed-url", "", "Base URL of fixed server")
	fixedDSN := flag.String("fixed-dsn", "", "PostgreSQL DSN of fixed database")
	fixedCommit := flag.String("fixed-commit", "HEAD+phase0", "Fixed git commit/state label")
	webhookSecret := flag.String("webhook-secret", "whsec_e1_test", "Stripe webhook secret")
	fakeStripeAddr := flag.String("fake-stripe-addr", "127.0.0.1:19191", "Listen address for embedded fake Stripe server")
	s1Rounds := flag.Int("s1-rounds", 100, "Scenario 1 rounds")
	s1StaggerMs := flag.Int("s1-stagger-ms", 4, "Scenario 1 symmetric stagger (ms) applied to cancel on rounds 0..N/2-1 and to webhook on rounds N/2..N-1")
	s2Conc := flag.Int("s2-concurrency", 100, "Scenario 2 concurrent coupon orders")
	s3Pairs := flag.Int("s3-pairs", 50, "Scenario 3 order pairs (each tested with GET + POST payment-intent)")
	s4Rounds := flag.Int("s4-rounds", 10, "Scenario 4 payment_intent.canceled rounds")
	migrationTool := flag.String("migration-tool", "migrate/migrate:v4.18.1", "Schema migration tool used by orchestrator")
	postgresImage := flag.String("postgres-image", "pgvector/pgvector:pg16", "PostgreSQL container image used symmetrically by both arms")
	redisImage := flag.String("redis-image", "redis:7.4-alpine", "Redis container image used symmetrically by both arms")
	outPath := flag.String("out", "artifacts/eval/e1_before_after.json", "Output JSON path")
	flag.Parse()

	if *baselineURL == "" || *baselineDSN == "" || *fixedURL == "" || *fixedDSN == "" {
		log.Fatal("baseline-url, baseline-dsn, fixed-url, and fixed-dsn are required")
	}

	fakeStripe := newFakeStripeServer()
	ln, err := net.Listen("tcp", *fakeStripeAddr)
	if err != nil {
		log.Fatalf("listen fake stripe %s: %v", *fakeStripeAddr, err)
	}
	srv := &http.Server{Handler: fakeStripe, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Printf("fake stripe serve error: %v", err)
		}
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	ctx := context.Background()
	cmdArgs := append([]string(nil), os.Args[1:]...)
	schedule := makeS1StaggerSchedule(*s1Rounds, *s1StaggerMs)
	var report E1Report

	switch *phase {
	case "part1":
		baseRes, err := runPart1(ctx, "baseline_e0e20a5", *baselineCommit, *baselineURL, *baselineDSN, *webhookSecret, *s2Conc, *s3Pairs, *s4Rounds)
		if err != nil {
			log.Fatalf("baseline part1 failed: %v", err)
		}
		fixRes, err := runPart1(ctx, "fixed_stage1_phase0", *fixedCommit, *fixedURL, *fixedDSN, *webhookSecret, *s2Conc, *s3Pairs, *s4Rounds)
		if err != nil {
			log.Fatalf("fixed part1 failed: %v", err)
		}
		report = E1Report{
			ExperimentID:        "E1_baseline_vs_fixed",
			CodeCommit:          *fixedCommit,
			BaselineCommit:      *baselineCommit,
			FixedCommit:         *fixedCommit,
			GeneratedAt:         time.Now().UTC().Format(time.RFC3339),
			CommandArgs:         cmdArgs,
			InvalidObservations: 0,
			Methodology: Methodology{
				BlackboxOnly:         true,
				PostgresImage:        *postgresImage,
				RedisImage:           *redisImage,
				RateLimitRequestsEnv: 0,
				SchemaMigrationTool:  *migrationTool,
				FakeStripeBase:       "http://" + *fakeStripeAddr,
				FakeStripeCalls:      fakeStripe.calls.Load(),
				S1StaggerSchedule:    schedule,
				Scenario1Rounds:      *s1Rounds,
				Scenario2Concurrency: *s2Conc,
				Scenario3Attempts:    *s3Pairs * 2,
				Scenario4Rounds:      *s4Rounds,
				Notes:                "Identical black-box HTTP requests and pre-signed HMAC-SHA256 Stripe webhooks executed against identical pgvector/pgvector:pg16 + redis:7.4-alpine containers per arm. Both API processes are restarted symmetrically between Part1 (S3, S4, S2) and Part2 (S1) because e0e20a5's shared WithTransaction mutates singleton d.db = tx under concurrency and wedges subsequent requests on a closed/aborted transaction; baseline per-endpoint HTTP status maps are reported verbatim without merging scenarios.",
			},
			Baseline: baseRes,
			Fixed:    fixRes,
		}
		writeReport(*outPath, report)
	case "part2":
		raw, err := os.ReadFile(*outPath)
		if err != nil {
			log.Fatalf("read part1 report %s: %v", *outPath, err)
		}
		if err := json.Unmarshal(raw, &report); err != nil {
			log.Fatalf("parse part1 report: %v", err)
		}
		bS1, b429, bDur, err := runPart2Scenario1(ctx, "baseline_e0e20a5", *baselineURL, *baselineDSN, *webhookSecret, *s1Rounds, *s1StaggerMs, false)
		if err != nil {
			log.Fatalf("baseline part2 failed: %v", err)
		}
		fS1, f429, fDur, err := runPart2Scenario1(ctx, "fixed_stage1_phase0", *fixedURL, *fixedDSN, *webhookSecret, *s1Rounds, *s1StaggerMs, true)
		if err != nil {
			log.Fatalf("fixed part2 failed: %v", err)
		}
		report.CodeCommit = *fixedCommit
		report.BaselineCommit = *baselineCommit
		report.FixedCommit = *fixedCommit
		report.CommandArgs = cmdArgs
		report.Baseline.Scenario1 = bS1
		report.Baseline.RateLimit429Count += b429
		report.Baseline.DurationMs += bDur
		report.Fixed.Scenario1 = fS1
		report.Fixed.RateLimit429Count += f429
		report.Fixed.DurationMs += fDur
		report.Methodology.FakeStripeCalls += fakeStripe.calls.Load()
		report.Methodology.S1StaggerSchedule = schedule
		report.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
		report.Comparison = map[string]any{
			"s1_overwritten_cancelled_orders": fmt.Sprintf("%d/%d -> %d/%d", report.Baseline.Scenario1.OverwrittenCancelledCount, *s1Rounds, report.Fixed.Scenario1.OverwrittenCancelledCount, *s1Rounds),
			"s1_fixed_bidirectional_split":    fmt.Sprintf("cancel_won=%d (late_refund_queued=%d, missing=%d) / webhook_won=%d (cancel_rejected=%d)", report.Fixed.Scenario1.CancelledReleasedOKCount, report.Fixed.Scenario1.LateRefundQueuedOKCount, report.Fixed.Scenario1.MissingLateRefundRows, report.Fixed.Scenario1.PaidCommittedOKCount, report.Fixed.Scenario1.WebhookWonCancelRejected),
			"s2_coupon_overuse_orders":        fmt.Sprintf("orders=%d overuse=%d (used_count=%d) -> orders=%d overuse=%d (used_count=%d)", report.Baseline.Scenario2.OrdersWithCouponInDB, report.Baseline.Scenario2.OveruseOrders, report.Baseline.Scenario2.CouponUsedCountInDB, report.Fixed.Scenario2.OrdersWithCouponInDB, report.Fixed.Scenario2.OveruseOrders, report.Fixed.Scenario2.CouponUsedCountInDB),
			"s3_idor_breaches":                fmt.Sprintf("read=%d pi=%d (2xx=%d/%d) -> read=%d pi=%d (2xx=%d/%d)", report.Baseline.Scenario3.ReadBreaches, report.Baseline.Scenario3.PaymentIntentBreaches, report.Baseline.Scenario3.TotalAllowed2xx, *s3Pairs*2, report.Fixed.Scenario3.ReadBreaches, report.Fixed.Scenario3.PaymentIntentBreaches, report.Fixed.Scenario3.TotalAllowed2xx, *s3Pairs*2),
			"s4_canceled_reservation_leaks":   fmt.Sprintf("%d/%d (units=%d) -> %d/%d (units=%d)", report.Baseline.Scenario4.LeakedRounds, *s4Rounds, report.Baseline.Scenario4.TotalLeakedReservedQty, report.Fixed.Scenario4.LeakedRounds, *s4Rounds, report.Fixed.Scenario4.TotalLeakedReservedQty),
		}
		if err := validateFixedTargetFailFast(report.Fixed, *s1Rounds); err != nil {
			log.Fatalf("%v", err)
		}
		writeReport(*outPath, report)
	case "all":
		baseRes, err := runPart1(ctx, "baseline_e0e20a5", *baselineCommit, *baselineURL, *baselineDSN, *webhookSecret, *s2Conc, *s3Pairs, *s4Rounds)
		if err != nil {
			log.Fatalf("baseline part1 failed: %v", err)
		}
		bS1, b429, bDur, err := runPart2Scenario1(ctx, "baseline_e0e20a5", *baselineURL, *baselineDSN, *webhookSecret, *s1Rounds, *s1StaggerMs, false)
		if err != nil {
			log.Fatalf("baseline part2 failed: %v", err)
		}
		baseRes.Scenario1 = bS1
		baseRes.RateLimit429Count += b429
		baseRes.DurationMs += bDur

		fixRes, err := runPart1(ctx, "fixed_stage1_phase0", *fixedCommit, *fixedURL, *fixedDSN, *webhookSecret, *s2Conc, *s3Pairs, *s4Rounds)
		if err != nil {
			log.Fatalf("fixed part1 failed: %v", err)
		}
		fS1, f429, fDur, err := runPart2Scenario1(ctx, "fixed_stage1_phase0", *fixedURL, *fixedDSN, *webhookSecret, *s1Rounds, *s1StaggerMs, true)
		if err != nil {
			log.Fatalf("fixed part2 failed: %v", err)
		}
		fixRes.Scenario1 = fS1
		fixRes.RateLimit429Count += f429
		fixRes.DurationMs += fDur

		report = E1Report{
			ExperimentID:        "E1_baseline_vs_fixed",
			CodeCommit:          *fixedCommit,
			BaselineCommit:      *baselineCommit,
			FixedCommit:         *fixedCommit,
			GeneratedAt:         time.Now().UTC().Format(time.RFC3339),
			CommandArgs:         cmdArgs,
			InvalidObservations: 0,
			Methodology: Methodology{
				BlackboxOnly:         true,
				PostgresImage:        *postgresImage,
				RedisImage:           *redisImage,
				RateLimitRequestsEnv: 0,
				SchemaMigrationTool:  *migrationTool,
				FakeStripeBase:       "http://" + *fakeStripeAddr,
				FakeStripeCalls:      fakeStripe.calls.Load(),
				S1StaggerSchedule:    schedule,
				Scenario1Rounds:      *s1Rounds,
				Scenario2Concurrency: *s2Conc,
				Scenario3Attempts:    *s3Pairs * 2,
				Scenario4Rounds:      *s4Rounds,
				Notes:                "Identical black-box HTTP requests and pre-signed HMAC-SHA256 Stripe webhooks executed against identical pgvector/pgvector:pg16 + redis:7.4-alpine containers per arm. Baseline per-endpoint HTTP status maps are reported verbatim without merging scenarios.",
			},
			Baseline: baseRes,
			Fixed:    fixRes,
			Comparison: map[string]any{
				"s1_overwritten_cancelled_orders": fmt.Sprintf("%d/%d -> %d/%d", baseRes.Scenario1.OverwrittenCancelledCount, *s1Rounds, fixRes.Scenario1.OverwrittenCancelledCount, *s1Rounds),
				"s1_fixed_bidirectional_split":    fmt.Sprintf("cancel_won=%d (late_refund_queued=%d, missing=%d) / webhook_won=%d (cancel_rejected=%d)", fixRes.Scenario1.CancelledReleasedOKCount, fixRes.Scenario1.LateRefundQueuedOKCount, fixRes.Scenario1.MissingLateRefundRows, fixRes.Scenario1.PaidCommittedOKCount, fixRes.Scenario1.WebhookWonCancelRejected),
				"s2_coupon_overuse_orders":        fmt.Sprintf("orders=%d overuse=%d (used_count=%d) -> orders=%d overuse=%d (used_count=%d)", baseRes.Scenario2.OrdersWithCouponInDB, baseRes.Scenario2.OveruseOrders, baseRes.Scenario2.CouponUsedCountInDB, fixRes.Scenario2.OrdersWithCouponInDB, fixRes.Scenario2.OveruseOrders, fixRes.Scenario2.CouponUsedCountInDB),
				"s3_idor_breaches":                fmt.Sprintf("read=%d pi=%d (2xx=%d/%d) -> read=%d pi=%d (2xx=%d/%d)", baseRes.Scenario3.ReadBreaches, baseRes.Scenario3.PaymentIntentBreaches, baseRes.Scenario3.TotalAllowed2xx, *s3Pairs*2, fixRes.Scenario3.ReadBreaches, fixRes.Scenario3.PaymentIntentBreaches, fixRes.Scenario3.TotalAllowed2xx, *s3Pairs*2),
				"s4_canceled_reservation_leaks":   fmt.Sprintf("%d/%d (units=%d) -> %d/%d (units=%d)", baseRes.Scenario4.LeakedRounds, *s4Rounds, baseRes.Scenario4.TotalLeakedReservedQty, fixRes.Scenario4.LeakedRounds, *s4Rounds, fixRes.Scenario4.TotalLeakedReservedQty),
			},
		}
		if err := validateFixedTargetFailFast(report.Fixed, *s1Rounds); err != nil {
			log.Fatalf("%v", err)
		}
		writeReport(*outPath, report)
	default:
		log.Fatalf("unknown phase %q", *phase)
	}
	log.Printf("Wrote E1 report (%s) to %s", *phase, *outPath)
}
