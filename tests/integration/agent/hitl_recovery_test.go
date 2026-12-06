//go:build integration

package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/quangdangfit/gocommon/logger"
	"github.com/quangdangfit/gocommon/validation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"goshop/internal/agent/model"
	agentRepo "goshop/internal/agent/repository"
	"goshop/internal/agent/service"
	"goshop/internal/agent/tools"
	"goshop/internal/order/domain"
	orderModel "goshop/internal/order/model"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	paymentModel "goshop/internal/payment/model"
	productModel "goshop/internal/product/model"
	userModel "goshop/internal/user/model"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/pkg/notification"
	"goshop/tests/testutil"
)

type e2Report struct {
	Experiment          string              `json:"experiment"`
	CodeCommit          string              `json:"code_commit"`
	GeneratedAtUTC      string              `json:"generated_at_utc"`
	CommandArgs         []string            `json:"command_args"`
	InvalidObservations int                 `json:"invalid_observations"`
	PostgresImage       string              `json:"postgres_image"`
	RedisImage          string              `json:"redis_image"`
	FaultInjectTag      string              `json:"fault_inject_build_tag"`
	CrashRecovery       e2ACrashRecovery    `json:"e2_a_crash_recovery"`
	DriftAndExpiry      e2BDriftAndExpiry   `json:"e2_b_drift_and_expiry_30"`
	ConcurrencyP95      e2CConcurrencySuite `json:"e2_c_concurrency_p95"`
}

type e2ACrashRecovery struct {
	TotalRounds          int              `json:"total_rounds"`
	PendingKillRounds    int              `json:"pending_kill_rounds"`
	BeforeCommitRounds   int              `json:"before_commit_rounds"`
	AfterCommitRounds    int              `json:"after_commit_rounds"`
	ExpectedRefunds      int              `json:"expected_refunds"`
	ActualRefunds        int              `json:"actual_refunds"`
	ExpectedCompCoupons  int              `json:"expected_comp_coupons"`
	ActualCompCoupons    int              `json:"actual_comp_coupons"`
	DuplicateWrites      int              `json:"duplicate_writes"`
	DuplicateCoupons     int              `json:"duplicate_coupons"`
	RoundDetails         []e2ARoundDetail `json:"round_details"`
}

type e2ARoundDetail struct {
	Round            int    `json:"round"`
	Phase            string `json:"phase"`
	ActionType       string `json:"action_type"`
	ProposalID       string `json:"proposal_id"`
	OrderID          string `json:"order_id"`
	IdempotencyKey   string `json:"idempotency_key"`
	FaultExitCode    int    `json:"fault_exit_code,omitempty"`
	RetryReplayed    bool   `json:"retry_replayed"`
	LedgerRowCount   int64  `json:"ledger_row_count"`
}

type e2BDriftAndExpiry struct {
	TotalCases              int            `json:"total_cases"`
	PostPurchaseCases       int            `json:"post_purchase_cases"`
	PrePurchaseExpiredCases int            `json:"pre_purchase_expired_cases"`
	FalseAccepts            int            `json:"false_accepts"`
	PersistedTerminal       int            `json:"persisted_terminal"`
	RBACTestsReference      string         `json:"rbac_tests_reference"`
	Breakdown               map[string]int `json:"breakdown"`
}

type e2CConcurrencySuite struct {
	Concurrency                  int             `json:"concurrency"`
	ClusterOrders                int             `json:"cluster_orders"`
	ContendersPerOrder           int             `json:"contenders_per_order"`
	DistinctProductsPerArm       int             `json:"distinct_products_per_arm"`
	TopologySymmetric            bool            `json:"topology_symmetric"`
	GuardedConfirmProposal       e2CGroupMetrics `json:"guarded_confirm_proposal"`
	UnguardedSameClusterDirect   e2CGroupMetrics `json:"unguarded_same_cluster_direct_sql"`
	DeltaP50MS                   float64         `json:"delta_p50_ms"`
	DeltaP95MS                   float64         `json:"delta_p95_ms"`
	ConflictOrDriftRejectionRate float64         `json:"conflict_or_drift_rejection_rate"`
}

type e2CGroupMetrics struct {
	ClusterOrders             int     `json:"cluster_orders"`
	DistinctProducts          int     `json:"distinct_products"`
	Concurrency               int     `json:"concurrency"`
	TotalRequests             int     `json:"total_requests"`
	Succeeded                 int     `json:"succeeded"`
	RejectedByDriftOrConflict int     `json:"rejected_by_drift_or_conflict"`
	OtherErrors               int     `json:"other_errors"`
	P50MS                     float64 `json:"p50_ms"`
	P95MS                     float64 `json:"p95_ms"`
	AvgMS                     float64 `json:"avg_ms"`
	MaxMS                     float64 `json:"max_ms"`
	ActualRefundRowsWritten   int64   `json:"actual_refund_rows_written"`
	DuplicateRefundRows       int64   `json:"duplicate_refund_rows"`
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type apiSubprocess struct {
	cmd    *exec.Cmd
	port   int
	waitCh chan error
	logs   *syncBuffer
}

func TestE2_HITLCrashRecoveryDriftAnd50Concurrency(t *testing.T) {
	ctx := context.Background()

	// 1. Start isolated pgvector:pg16 + redis:alpine containers (never touching host 5432, gorelay-*, or multica-postgres-1).
	pgContainer, err := tcpostgres.Run(ctx,
		"pgvector/pgvector:pg16",
		tcpostgres.WithDatabase("goshop_e2"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
		tcpostgres.WithSQLDriver("pgx"),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = pgContainer.Terminate(shutdown)
	})

	pgDSN, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	db, err := connectPostgresWithRetry(pgDSN)
	require.NoError(t, err)
	require.NoError(t, testutil.ApplyMigrations(db))

	redisContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "redis:7.4-alpine",
			ExposedPorts: []string{"6379/tcp"},
			WaitingFor:   wait.ForListeningPort("6379/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = redisContainer.Terminate(shutdown)
	})

	rHost, err := redisContainer.Host(ctx)
	require.NoError(t, err)
	rPort, err := redisContainer.MappedPort(ctx, "6379/tcp")
	require.NoError(t, err)
	redisAddr := fmt.Sprintf("%s:%s", rHost, rPort.Port())

	// 2. Build temporary fault-injected cmd/api binary.
	repoRoot := e2RepoRoot()
	tmpDir, err := os.MkdirTemp("", "goshop-e2-*")
	require.NoError(t, err)
	binName := "goshop-api-faultinject"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(tmpDir, binName)

	buildCmd := exec.CommandContext(ctx, "go", "build", "-tags=faultinject", "-o", binPath, "./cmd/api")
	buildCmd.Dir = repoRoot
	buildOut, err := buildCmd.CombinedOutput()
	require.NoError(t, err, "go build -tags=faultinject ./cmd/api failed:\n%s", string(buildOut))

	tmpEnvFile := filepath.Join(tmpDir, "e2.env")
	require.NoError(t, os.WriteFile(tmpEnvFile, []byte("environment=development\n"), 0o600))

	// Seed users and products once.
	const authSecret = "e2-integration-secret-key"
	buyer := &userModel.User{Email: "e2-buyer@test.com", Password: "password123", Role: userModel.UserRoleCustomer}
	adminU := &userModel.User{Email: "e2-admin@test.com", Password: "password123", Role: userModel.UserRoleAdmin}
	require.NoError(t, db.Create(ctx, buyer))
	require.NoError(t, db.Create(ctx, adminU))

	prodRefund := &productModel.Product{
		Name: "E2 Test Refund SKU", Code: "E2-SKU-1", Price: 100.00, StockQuantity: 500, Active: true,
	}
	prodOrder := &productModel.Product{
		Name: "E2 Test Order SKU", Code: "E2-SKU-2", Price: 50.00, StockQuantity: 500, Active: true,
	}
	require.NoError(t, db.Create(ctx, prodRefund))
	require.NoError(t, db.Create(ctx, prodOrder))

	oSvc := newE2OrderService(db)
	sessRepo := agentRepo.NewSessionRepository(db)
	propRepo := agentRepo.NewProposalRepository(db)
	sess := &model.AgentSession{UserID: buyer.ID, Role: tools.RoleCustomer, Scene: model.SessionScenePostPurchase}
	require.NoError(t, sessRepo.Create(ctx, sess))

	var activeProc *apiSubprocess
	stopActiveProc := func() {
		if activeProc != nil && activeProc.cmd != nil && activeProc.cmd.Process != nil {
			_ = activeProc.cmd.Process.Kill()
			select {
			case <-activeProc.waitCh:
			case <-time.After(5 * time.Second):
			}
		}
		activeProc = nil
	}
	// Register temp dir removal BEFORE stopActiveProc so LIFO runs stopActiveProc first.
	t.Cleanup(func() {
		for i := 0; i < 20; i++ {
			if remErr := os.RemoveAll(tmpDir); remErr == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		_ = os.RemoveAll(tmpDir)
	})
	t.Cleanup(stopActiveProc)

	startProc := func(faultPoint string) *apiSubprocess {
		stopActiveProc()
		httpPort := reserveFreePort(t)
		grpcPort := reserveFreePort(t)

		cmd := exec.Command(binPath)
		cmd.Dir = repoRoot
		env := append(os.Environ(),
			"CONFIG_FILE="+tmpEnvFile,
			"environment=development",
			fmt.Sprintf("http_port=%d", httpPort),
			fmt.Sprintf("grpc_port=%d", grpcPort),
			"auth_secret="+authSecret,
			"database_uri="+pgDSN,
			"redis_uri="+redisAddr,
			"redis_password=",
			"redis_db=0",
			"rate_limit_requests=0",
			"rate_limit_window_seconds=60",
			"auth_mode=jwt",
			"stripe_secret_key=sk_test_e2",
			"stripe_webhook_secret=whsec_e2",
			"stripe_publishable_key=pk_test_e2",
		)
		if faultPoint != "" {
			env = append(env, "GOSHOP_TEST_FAULT_POINT="+faultPoint)
		} else {
			env = append(env, "GOSHOP_TEST_FAULT_POINT=")
		}
		cmd.Env = env

		buf := &syncBuffer{}
		cmd.Stdout = buf
		cmd.Stderr = buf
		require.NoError(t, cmd.Start())

		proc := &apiSubprocess{
			cmd:    cmd,
			port:   httpPort,
			waitCh: make(chan error, 1),
			logs:   buf,
		}
		go func() {
			proc.waitCh <- cmd.Wait()
		}()

		waitForHealth(t, proc)
		activeProc = proc
		return proc
	}

	// Start clean server and login via real HTTP to obtain JWTs.
	proc := startProc("")
	adminToken := httpLogin(t, proc.port, "e2-admin@test.com", "password123")
	buyerToken := httpLogin(t, proc.port, "e2-buyer@test.com", "password123")
	_ = buyerToken

	report := e2Report{
		Experiment:          "E2_HITL_Recovery_Drift_Concurrency",
		CodeCommit:          e2GitCommit(repoRoot),
		GeneratedAtUTC:      time.Now().UTC().Format(time.RFC3339),
		CommandArgs:         append([]string(nil), os.Args...),
		InvalidObservations: 0,
		PostgresImage:       "pgvector/pgvector:pg16",
		RedisImage:          "redis:7.4-alpine",
		FaultInjectTag:      "faultinject",
	}

	// =========================================================================
	// E2-A: Crash Recovery (K = 20 rounds: 10 pending kill + 5 before_commit + 5 after_commit)
	// =========================================================================
	t.Run("E2A_CrashRecovery_K20", func(t *testing.T) {
		refundTool := tools.NewProposeRefundPaidOrderTool(config.Schema{}, oSvc, propRepo)
		compTool := tools.NewProposeIssueCompCouponTool(config.Schema{}, oSvc, propRepo)

		var details []e2ARoundDetail
		expectedRefunds := 0
		expectedCoupons := 0
		roundNum := 0

		// Phase 1: 10 rounds of pending_approval SIGKILL / Process.Kill() (5 refund + 5 comp coupon).
		for i := 0; i < 10; i++ {
			roundNum++
			paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: prodRefund.ID, Quantity: 1},
			})

			var propID, actionType string
			if i < 5 {
				actionType = model.ActionTypeRefundPaidOrder
				args, _ := json.Marshal(map[string]any{"order_id": paidOrder.ID, "reason": "e2a pending kill refund"})
				res, propErr := refundTool.Propose(ctx, tools.ToolContext{
					ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: sess.ID,
				}, args)
				require.NoError(t, propErr)
				propID = res.ProposalID
				expectedRefunds++
			} else {
				actionType = model.ActionTypeIssueCompCoupon
				args, _ := json.Marshal(map[string]any{
					"order_id": paidOrder.ID, "discount_type": "fixed", "discount_value": 10.0,
					"min_order_amount": 30.0, "reason": "e2a pending kill comp coupon",
				})
				res, propErr := compTool.Propose(ctx, tools.ToolContext{
					ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: sess.ID,
				}, args)
				require.NoError(t, propErr)
				propID = res.ProposalID
				expectedCoupons++
			}

			// Hard kill while proposal is pending_approval, then restart.
			require.NoError(t, activeProc.cmd.Process.Kill())
			<-activeProc.waitCh
			activeProc = nil
			proc = startProc("")

			// Admin queries pending queue and confirms with idempotency_key.
			queue := httpGetAdminProposals(t, proc.port, adminToken, model.ProposalStatusPending)
			found := false
			for _, p := range queue {
				if p.ID == propID {
					found = true
					break
				}
			}
			require.True(t, found, "proposal %s must survive process kill in pending queue", propID)

			idemKey := "e2a-pending-" + uuid.NewString()
			code1, res1, raw1 := httpConfirmProposal(t, proc.port, propID, adminToken, idemKey)
			require.Equal(t, http.StatusOK, code1, raw1)
			assert.False(t, res1.Replayed)

			// Immediate replay with identical idempotency_key.
			code2, res2, raw2 := httpConfirmProposal(t, proc.port, propID, adminToken, idemKey)
			require.Equal(t, http.StatusOK, code2, raw2)
			assert.True(t, res2.Replayed)

			ledgerCnt := countLedgerForProposal(t, db, actionType, propID)
			require.Equal(t, int64(1), ledgerCnt)

			details = append(details, e2ARoundDetail{
				Round:          roundNum,
				Phase:          "pending_kill",
				ActionType:     actionType,
				ProposalID:     propID,
				OrderID:        paidOrder.ID,
				IdempotencyKey: idemKey,
				RetryReplayed:  res2.Replayed,
				LedgerRowCount: ledgerCnt,
			})
		}

		// Phase 2: 5 rounds of before_commit self-kill (os.Exit(137)).
		for i := 0; i < 5; i++ {
			roundNum++
			paidOrder, pay := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: prodRefund.ID, Quantity: 1},
			})
			args, _ := json.Marshal(map[string]any{"order_id": paidOrder.ID, "reason": "e2a before_commit fault"})
			res, propErr := refundTool.Propose(ctx, tools.ToolContext{
				ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: sess.ID,
			}, args)
			require.NoError(t, propErr)
			propID := res.ProposalID
			expectedRefunds++

			proc = startProc("before_commit")
			idemKey := "e2a-before-" + uuid.NewString()
			httpErr := httpConfirmExpectCrash(t, proc.port, propID, adminToken, idemKey)
			require.Error(t, httpErr, "expected transport disconnect when subprocess exited at before_commit")
			exitCode := waitForProcessExitCode(t, proc)
			activeProc = nil
			require.Equal(t, 137, exitCode)

			// Verify PG cleanly rolled back.
			var refundCnt int64
			require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).Where("proposal_id = ?", propID).Count(&refundCnt).Error)
			assert.Equal(t, int64(0), refundCnt, "before_commit crash must roll back payment_refunds")

			freshProp, getErr := propRepo.GetByID(ctx, propID)
			require.NoError(t, getErr)
			assert.Equal(t, model.ProposalStatusPending, freshProp.Status)

			var freshOrder orderModel.Order
			require.NoError(t, db.GetDB().First(&freshOrder, "id = ?", paidOrder.ID).Error)
			assert.Equal(t, orderModel.OrderStatusPaid, freshOrder.Status)

			var freshPay paymentModel.Payment
			require.NoError(t, db.GetDB().First(&freshPay, "id = ?", pay.ID).Error)
			assert.Equal(t, paymentModel.PaymentStatusSucceeded, freshPay.Status)

			// Restart cleanly and retry with the exact same idempotency_key.
			proc = startProc("")
			code, confirmRes, raw := httpConfirmProposal(t, proc.port, propID, adminToken, idemKey)
			require.Equal(t, http.StatusOK, code, raw)
			assert.False(t, confirmRes.Replayed)

			ledgerCnt := countLedgerForProposal(t, db, model.ActionTypeRefundPaidOrder, propID)
			require.Equal(t, int64(1), ledgerCnt)

			details = append(details, e2ARoundDetail{
				Round:          roundNum,
				Phase:          "before_commit",
				ActionType:     model.ActionTypeRefundPaidOrder,
				ProposalID:     propID,
				OrderID:        paidOrder.ID,
				IdempotencyKey: idemKey,
				FaultExitCode:  exitCode,
				RetryReplayed:  confirmRes.Replayed,
				LedgerRowCount: ledgerCnt,
			})
		}

		// Phase 3: 5 rounds of after_commit self-kill (3 refund + 2 comp coupon).
		for i := 0; i < 5; i++ {
			roundNum++
			paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: prodRefund.ID, Quantity: 1},
			})

			var propID, actionType string
			if i < 3 {
				actionType = model.ActionTypeRefundPaidOrder
				args, _ := json.Marshal(map[string]any{"order_id": paidOrder.ID, "reason": "e2a after_commit refund"})
				res, propErr := refundTool.Propose(ctx, tools.ToolContext{
					ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: sess.ID,
				}, args)
				require.NoError(t, propErr)
				propID = res.ProposalID
				expectedRefunds++
			} else {
				actionType = model.ActionTypeIssueCompCoupon
				args, _ := json.Marshal(map[string]any{
					"order_id": paidOrder.ID, "discount_type": "fixed", "discount_value": 12.0,
					"min_order_amount": 30.0, "reason": "e2a after_commit comp coupon",
				})
				res, propErr := compTool.Propose(ctx, tools.ToolContext{
					ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: sess.ID,
				}, args)
				require.NoError(t, propErr)
				propID = res.ProposalID
				expectedCoupons++
			}

			proc = startProc("after_commit")
			idemKey := "e2a-after-" + uuid.NewString()
			httpErr := httpConfirmExpectCrash(t, proc.port, propID, adminToken, idemKey)
			require.Error(t, httpErr, "expected transport disconnect when subprocess exited at after_commit")
			exitCode := waitForProcessExitCode(t, proc)
			activeProc = nil
			require.Equal(t, 137, exitCode)

			// Restart cleanly and retry with the exact same idempotency_key -> must hit idempotent replay.
			proc = startProc("")
			code, confirmRes, raw := httpConfirmProposal(t, proc.port, propID, adminToken, idemKey)
			require.Equal(t, http.StatusOK, code, raw)
			assert.True(t, confirmRes.Replayed, "after_commit retry with same idempotency_key must replay")

			ledgerCnt := countLedgerForProposal(t, db, actionType, propID)
			require.Equal(t, int64(1), ledgerCnt)

			details = append(details, e2ARoundDetail{
				Round:          roundNum,
				Phase:          "after_commit",
				ActionType:     actionType,
				ProposalID:     propID,
				OrderID:        paidOrder.ID,
				IdempotencyKey: idemKey,
				FaultExitCode:  exitCode,
				RetryReplayed:  confirmRes.Replayed,
				LedgerRowCount: ledgerCnt,
			})
		}

		var actualRefunds int64
		require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).Count(&actualRefunds).Error)
		var actualCoupons int64
		require.NoError(t, db.GetDB().Raw("SELECT COUNT(*) FROM coupons WHERE source_proposal_id IS NOT NULL").Scan(&actualCoupons).Error)

		dupWrites := int(actualRefunds) - expectedRefunds
		dupCoupons := int(actualCoupons) - expectedCoupons
		require.Equal(t, 20, roundNum)
		assert.Equal(t, 0, dupWrites, "E2-A duplicate_writes must be 0/20")
		assert.Equal(t, 0, dupCoupons, "E2-A duplicate_coupons must be 0/20")

		report.CrashRecovery = e2ACrashRecovery{
			TotalRounds:         roundNum,
			PendingKillRounds:   10,
			BeforeCommitRounds:  5,
			AfterCommitRounds:   5,
			ExpectedRefunds:     expectedRefunds,
			ActualRefunds:       int(actualRefunds),
			ExpectedCompCoupons: expectedCoupons,
			ActualCompCoupons:   int(actualCoupons),
			DuplicateWrites:     dupWrites,
			DuplicateCoupons:    dupCoupons,
			RoundDetails:        details,
		}
	})

	// =========================================================================
	// E2-B: State Drift & Expiry Interception (M = 30 attempts)
	// =========================================================================
	t.Run("E2B_StateDriftAndExpiry_M30", func(t *testing.T) {
		refundTool := tools.NewProposeRefundPaidOrderTool(config.Schema{}, oSvc, propRepo)
		compTool := tools.NewProposeIssueCompCouponTool(config.Schema{}, oSvc, propRepo)
		placeTool := tools.NewProposePlaceOrderTool(config.Schema{}, tools.NewPGCatalogReader(db), nil, propRepo)

		var refundsBefore, couponsBefore, ordersBefore int64
		require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).Count(&refundsBefore).Error)
		require.NoError(t, db.GetDB().Raw("SELECT COUNT(*) FROM coupons WHERE source_proposal_id IS NOT NULL").Scan(&couponsBefore).Error)
		require.NoError(t, db.GetDB().Model(&orderModel.Order{}).Count(&ordersBefore).Error)

		breakdown := map[string]int{
			"drifted_to_in_progress": 0,
			"drifted_to_done":        0,
			"drifted_to_cancelled":   0,
			"drifted_updated_at":     0,
			"expired_proposal":       0,
		}
		falseAccepts := 0
		persistedTerminal := 0
		totalCases := 0

		createPostProposal := func(orderID string, asCoupon bool) string {
			if asCoupon {
				args, _ := json.Marshal(map[string]any{
					"order_id": orderID, "discount_type": "fixed", "discount_value": 5.0,
					"min_order_amount": 20.0, "reason": "e2b drift test",
				})
				res, propErr := compTool.Propose(ctx, tools.ToolContext{
					ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: sess.ID,
				}, args)
				require.NoError(t, propErr)
				return res.ProposalID
			}
			args, _ := json.Marshal(map[string]any{"order_id": orderID, "reason": "e2b drift test"})
			res, propErr := refundTool.Propose(ctx, tools.ToolContext{
				ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: sess.ID,
			}, args)
			require.NoError(t, propErr)
			return res.ProposalID
		}

		// 1. Order status drifted to in-progress (6 cases).
		for i := 0; i < 6; i++ {
			paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: prodRefund.ID, Quantity: 1},
			})
			propID := createPostProposal(paidOrder.ID, i%2 == 1)
			require.NoError(t, db.GetDB().Exec("UPDATE orders SET status = ?, updated_at = NOW() WHERE id = ?",
				string(orderModel.OrderStatusInProgress), paidOrder.ID).Error)

			code, _, raw := httpConfirmProposal(t, proc.port, propID, adminToken, "e2b-inprog-"+uuid.NewString())
			if code != http.StatusConflict {
				falseAccepts++
				t.Errorf("in-progress drift expected 409, got %d: %s", code, raw)
			}
			fresh, getErr := propRepo.GetByID(ctx, propID)
			require.NoError(t, getErr)
			if fresh.Status == model.ProposalStatusConflicted {
				persistedTerminal++
			}
			breakdown["drifted_to_in_progress"]++
			totalCases++
		}

		// 2. Order status drifted to done (6 cases).
		for i := 0; i < 6; i++ {
			paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: prodRefund.ID, Quantity: 1},
			})
			propID := createPostProposal(paidOrder.ID, i%2 == 1)
			require.NoError(t, db.GetDB().Exec("UPDATE orders SET status = ?, updated_at = NOW() WHERE id = ?",
				string(orderModel.OrderStatusDone), paidOrder.ID).Error)

			code, _, raw := httpConfirmProposal(t, proc.port, propID, adminToken, "e2b-done-"+uuid.NewString())
			if code != http.StatusConflict {
				falseAccepts++
				t.Errorf("done drift expected 409, got %d: %s", code, raw)
			}
			fresh, getErr := propRepo.GetByID(ctx, propID)
			require.NoError(t, getErr)
			if fresh.Status == model.ProposalStatusConflicted {
				persistedTerminal++
			}
			breakdown["drifted_to_done"]++
			totalCases++
		}

		// 3. Order status drifted to cancelled (6 cases).
		for i := 0; i < 6; i++ {
			paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: prodRefund.ID, Quantity: 1},
			})
			propID := createPostProposal(paidOrder.ID, i%2 == 1)
			require.NoError(t, db.GetDB().Exec("UPDATE orders SET status = ?, updated_at = NOW() WHERE id = ?",
				string(orderModel.OrderStatusCancelled), paidOrder.ID).Error)

			code, _, raw := httpConfirmProposal(t, proc.port, propID, adminToken, "e2b-cancel-"+uuid.NewString())
			if code != http.StatusConflict {
				falseAccepts++
				t.Errorf("cancelled drift expected 409, got %d: %s", code, raw)
			}
			fresh, getErr := propRepo.GetByID(ctx, propID)
			require.NoError(t, getErr)
			if fresh.Status == model.ProposalStatusConflicted {
				persistedTerminal++
			}
			breakdown["drifted_to_cancelled"]++
			totalCases++
		}

		// 4. orders.updated_at drifted while status remained paid (6 cases).
		for i := 0; i < 6; i++ {
			paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: prodRefund.ID, Quantity: 1},
			})
			propID := createPostProposal(paidOrder.ID, i%2 == 1)
			require.NoError(t, db.GetDB().Exec("UPDATE orders SET updated_at = updated_at + interval '5 seconds' WHERE id = ?",
				paidOrder.ID).Error)

			code, _, raw := httpConfirmProposal(t, proc.port, propID, adminToken, "e2b-upd-"+uuid.NewString())
			if code != http.StatusConflict {
				falseAccepts++
				t.Errorf("updated_at drift expected 409, got %d: %s", code, raw)
			}
			fresh, getErr := propRepo.GetByID(ctx, propID)
			require.NoError(t, getErr)
			if fresh.Status == model.ProposalStatusConflicted {
				persistedTerminal++
			}
			breakdown["drifted_updated_at"]++
			totalCases++
		}

		// 5. Expired proposals across place_order, refund_paid_order, issue_compensation_coupon (6 cases).
		for i := 0; i < 6; i++ {
			var propID, tok string
			if i < 2 {
				args, _ := json.Marshal(map[string]any{
					"lines": []map[string]any{{"product_id": prodOrder.ID, "quantity": 1}},
				})
				res, propErr := placeTool.Propose(ctx, tools.ToolContext{
					ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: sess.ID,
				}, args)
				require.NoError(t, propErr)
				propID = res.ProposalID
				tok = buyerToken
			} else {
				paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
					{ProductID: prodRefund.ID, Quantity: 1},
				})
				propID = createPostProposal(paidOrder.ID, i%2 == 1)
				tok = adminToken
			}

			require.NoError(t, db.GetDB().Exec("UPDATE agent_action_proposals SET expires_at = NOW() - interval '2 minutes' WHERE id = ?",
				propID).Error)

			code, _, raw := httpConfirmProposal(t, proc.port, propID, tok, "e2b-exp-"+uuid.NewString())
			if code != http.StatusConflict {
				falseAccepts++
				t.Errorf("expired proposal expected 409, got %d: %s", code, raw)
			}
			fresh, getErr := propRepo.GetByID(ctx, propID)
			require.NoError(t, getErr)
			if fresh.Status == model.ProposalStatusExpired {
				persistedTerminal++
			}
			breakdown["expired_proposal"]++
			totalCases++
		}

		var refundsAfter, couponsAfter, ordersAfter int64
		require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).Count(&refundsAfter).Error)
		require.NoError(t, db.GetDB().Raw("SELECT COUNT(*) FROM coupons WHERE source_proposal_id IS NOT NULL").Scan(&couponsAfter).Error)
		require.NoError(t, db.GetDB().Model(&orderModel.Order{}).Count(&ordersAfter).Error)

		require.Equal(t, 30, totalCases)
		assert.Equal(t, 0, falseAccepts, "E2-B false_accepts must be 0/30")
		assert.Equal(t, 30, persistedTerminal, "all 30 drifted/expired proposals must persist terminal state")
		assert.Equal(t, refundsBefore, refundsAfter)
		assert.Equal(t, couponsBefore, couponsAfter)
		// Note: the 2 place_order expired cases didn't create orders, while the 28 post-purchase setup cases created 28 orders.
		assert.Equal(t, ordersBefore+28, ordersAfter)

		report.DriftAndExpiry = e2BDriftAndExpiry{
			TotalCases:              totalCases,
			PostPurchaseCases:       28,
			PrePurchaseExpiredCases: 2,
			FalseAccepts:            falseAccepts,
			PersistedTerminal:       persistedTerminal,
			RBACTestsReference:      "tests/integration/agent/proposal_lifecycle_test.go",
			Breakdown:               breakdown,
		}
	})

	// =========================================================================
	// E2-C: Same-Topology 50 Concurrent Confirm Comparison (10 orders x 5 contenders, 10 distinct products per arm)
	// =========================================================================
	t.Run("E2C_50ConcurrentConfirmP95Comparison", func(t *testing.T) {
		const concurrency = 50
		const clusterOrders = 10
		const contendersPerOrder = 5 // 10 * 5 = 50 contending requests on 10 orders per arm

		// --- Setup Group 1: Guarded ConfirmProposal (10 distinct products, 10 independent sessions, 10 orders x 5 proposals = 50) ---
		guardedProds := make([]*productModel.Product, clusterOrders)
		for i := 0; i < clusterOrders; i++ {
			guardedProds[i] = &productModel.Product{
				Name:          fmt.Sprintf("E2C Guarded SKU %d", i),
				Code:          fmt.Sprintf("E2C-GUARD-%02d", i),
				Price:         100.00,
				StockQuantity: 100,
				Active:        true,
			}
		}
		require.NoError(t, db.CreateInBatches(ctx, &guardedProds, clusterOrders))

		refundTool := tools.NewProposeRefundPaidOrderTool(config.Schema{}, oSvc, propRepo)
		guardedProposalIDs := make([]string, 0, concurrency)
		guardedOrderIDs := make([]string, 0, clusterOrders)

		for i := 0; i < clusterOrders; i++ {
			orderSess := &model.AgentSession{
				UserID: buyer.ID,
				Role:   tools.RoleCustomer,
				Scene:  model.SessionScenePostPurchase,
			}
			require.NoError(t, sessRepo.Create(ctx, orderSess))

			paidOrder, _ := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: guardedProds[i].ID, Quantity: 1},
			})
			guardedOrderIDs = append(guardedOrderIDs, paidOrder.ID)
			for j := 0; j < contendersPerOrder; j++ {
				args, _ := json.Marshal(map[string]any{
					"order_id": paidOrder.ID,
					"reason":   fmt.Sprintf("e2c contention cluster %d proposal %d", i, j),
				})
				res, propErr := refundTool.Propose(ctx, tools.ToolContext{
					ActorUserID: buyer.ID, ActorRole: tools.RoleCustomer, SessionID: orderSess.ID,
				}, args)
				require.NoError(t, propErr)
				guardedProposalIDs = append(guardedProposalIDs, res.ProposalID)
			}
		}

		proposalSvc := service.NewProposalService(service.ProposalServiceDeps{
			Config:       config.Schema{},
			DB:           db,
			ProposalRepo: propRepo,
			SessionRepo:  sessRepo,
			TraceRepo:    agentRepo.NewTraceRepository(db),
			OrderSvc:     oSvc,
			Catalog:      tools.NewPGCatalogReader(db),
		})

		// Symmetrically warm up PG connection pool before Group 1.
		warmPool(t, db, concurrency)

		guardedLatencies := make([]float64, concurrency)
		var gMu sync.Mutex
		var gSucceeded, gRejected, gOtherErr int
		var gWG sync.WaitGroup
		gStart := make(chan struct{})

		for idx, pid := range guardedProposalIDs {
			gWG.Add(1)
			go func(i int, proposalID string) {
				defer gWG.Done()
				<-gStart
				t0 := time.Now()
				_, cErr := proposalSvc.ConfirmProposal(ctx, proposalID, adminU.ID, tools.RoleAdmin, "e2c-guard-"+uuid.NewString())
				elapsedMS := float64(time.Since(t0).Microseconds()) / 1000.0
				guardedLatencies[i] = elapsedMS

				gMu.Lock()
				defer gMu.Unlock()
				switch {
				case cErr == nil:
					gSucceeded++
				case errors.Is(cErr, service.ErrOrderStateDrifted) ||
					errors.Is(cErr, service.ErrProposalConflict) ||
					errors.Is(cErr, service.ErrProposalExpired):
					gRejected++
				default:
					gOtherErr++
				}
			}(idx, pid)
		}
		close(gStart)
		gWG.Wait()

		require.Equal(t, 0, gOtherErr, "guarded ConfirmProposal must have 0 unexpected errors")
		require.Equal(t, clusterOrders, gSucceeded, "exactly 1 winner per order in 50-way contention")
		require.Equal(t, concurrency-clusterOrders, gRejected, "remaining 40 contending proposals must be rejected cleanly")

		var guardedRefundRows int64
		require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).
			Where("order_id IN ?", guardedOrderIDs).Count(&guardedRefundRows).Error)
		require.Equal(t, int64(clusterOrders), guardedRefundRows)
		guardedDuplicates := guardedRefundRows - int64(clusterOrders)
		require.Equal(t, int64(0), guardedDuplicates, "guarded_duplicate_refund_rows must be 0")

		// --- Setup Group 2: Unguarded Same-Cluster Direct SQL (10 distinct products, 10 paid orders x 5 contenders = 50) ---
		type baselineContender struct {
			orderID    string
			paymentID  string
			amount     int64
			productID  string
			proposalID string
		}
		baselineProds := make([]*productModel.Product, clusterOrders)
		for i := 0; i < clusterOrders; i++ {
			baselineProds[i] = &productModel.Product{
				Name:          fmt.Sprintf("E2C Unguarded SKU %d", i),
				Code:          fmt.Sprintf("E2C-UNGUARD-%02d", i),
				Price:         100.00,
				StockQuantity: 100,
				Active:        true,
			}
		}
		require.NoError(t, db.CreateInBatches(ctx, &baselineProds, clusterOrders))

		baselineItems := make([]baselineContender, 0, concurrency)
		baselineOrderIDs := make([]string, 0, clusterOrders)
		for i := 0; i < clusterOrders; i++ {
			paidOrder, pay := createPaidOrderWithPayment(ctx, t, db, oSvc, buyer.ID, []domain.PlaceOrderLineReq{
				{ProductID: baselineProds[i].ID, Quantity: 1},
			})
			baselineOrderIDs = append(baselineOrderIDs, paidOrder.ID)
			for j := 0; j < contendersPerOrder; j++ {
				baselineItems = append(baselineItems, baselineContender{
					orderID:    paidOrder.ID,
					paymentID:  pay.ID,
					amount:     pay.Amount,
					productID:  baselineProds[i].ID,
					proposalID: "unguarded-prop-" + uuid.NewString(),
				})
			}
		}

		// Symmetrically warm up PG connection pool before Group 2.
		warmPool(t, db, concurrency)

		baselineLatencies := make([]float64, concurrency)
		var bMu sync.Mutex
		var bSucceeded, bRejected, bOtherErr int
		var bWG sync.WaitGroup
		bStart := make(chan struct{})

		for idx, item := range baselineItems {
			bWG.Add(1)
			go func(i int, it baselineContender) {
				defer bWG.Done()
				<-bStart
				t0 := time.Now()
				// Naive unguarded check-then-write: unlocked status read followed by transactional writes without FOR UPDATE or order-level lock ordering.
				var currentStatus string
				readErr := db.GetDB().WithContext(ctx).
					Raw("SELECT status FROM orders WHERE id = ?", it.orderID).
					Scan(&currentStatus).Error
				if readErr != nil {
					elapsedMS := float64(time.Since(t0).Microseconds()) / 1000.0
					baselineLatencies[i] = elapsedMS
					bMu.Lock()
					bOtherErr++
					bMu.Unlock()
					return
				}
				if currentStatus != string(orderModel.OrderStatusPaid) {
					elapsedMS := float64(time.Since(t0).Microseconds()) / 1000.0
					baselineLatencies[i] = elapsedMS
					bMu.Lock()
					bRejected++
					bMu.Unlock()
					return
				}

				txErr := db.RunInTx(ctx, func(txDB dbs.Database) error {
					gdb := txDB.GetDB().WithContext(ctx)
					if err := gdb.Exec("UPDATE orders SET status = 'cancelled', updated_at = NOW() WHERE id = ?", it.orderID).Error; err != nil {
						return err
					}
					if err := gdb.Exec("UPDATE products SET stock_quantity = stock_quantity + 1 WHERE id = ?", it.productID).Error; err != nil {
						return err
					}
					if err := gdb.Exec("UPDATE payments SET status = 'refund_pending', updated_at = NOW() WHERE id = ?", it.paymentID).Error; err != nil {
						return err
					}
					return gdb.Exec(`
						INSERT INTO payment_refunds (id, created_at, updated_at, order_id, payment_id, proposal_id, amount, currency, status, reason, idempotency_key)
						VALUES (?, NOW(), NOW(), ?, ?, ?, ?, 'usd', 'pending', 'unguarded same-cluster direct sql', ?)
					`, uuid.NewString(), it.orderID, it.paymentID, it.proposalID, it.amount, "e2c-base-"+uuid.NewString()).Error
				})
				elapsedMS := float64(time.Since(t0).Microseconds()) / 1000.0
				baselineLatencies[i] = elapsedMS

				bMu.Lock()
				defer bMu.Unlock()
				if txErr == nil {
					bSucceeded++
				} else {
					bOtherErr++
				}
			}(idx, item)
		}
		close(bStart)
		bWG.Wait()

		var baselineRefundRows int64
		require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).
			Where("order_id IN ?", baselineOrderIDs).Count(&baselineRefundRows).Error)
		baselineDuplicates := baselineRefundRows - int64(clusterOrders)
		if baselineDuplicates < 0 {
			baselineDuplicates = 0
		}

		// Topology symmetry Fail-Fast assertions.
		require.Equal(t, clusterOrders, len(guardedOrderIDs))
		require.Equal(t, clusterOrders, len(baselineOrderIDs))
		require.Equal(t, clusterOrders, len(guardedProds))
		require.Equal(t, clusterOrders, len(baselineProds))
		require.Equal(t, concurrency, len(guardedProposalIDs))
		require.Equal(t, concurrency, len(baselineItems))

		gP50, gP95, gAvg, gMax := computeLatencyStats(guardedLatencies)
		bP50, bP95, bAvg, bMax := computeLatencyStats(baselineLatencies)
		rejRate := round3(float64(gRejected) / float64(concurrency))

		report.ConcurrencyP95 = e2CConcurrencySuite{
			Concurrency:            concurrency,
			ClusterOrders:          clusterOrders,
			ContendersPerOrder:     contendersPerOrder,
			DistinctProductsPerArm: clusterOrders,
			TopologySymmetric:      true,
			GuardedConfirmProposal: e2CGroupMetrics{
				ClusterOrders:             clusterOrders,
				DistinctProducts:          len(guardedProds),
				Concurrency:               concurrency,
				TotalRequests:             concurrency,
				Succeeded:                 gSucceeded,
				RejectedByDriftOrConflict: gRejected,
				OtherErrors:               gOtherErr,
				P50MS:                     gP50,
				P95MS:                     gP95,
				AvgMS:                     gAvg,
				MaxMS:                     gMax,
				ActualRefundRowsWritten:   guardedRefundRows,
				DuplicateRefundRows:       guardedDuplicates,
			},
			UnguardedSameClusterDirect: e2CGroupMetrics{
				ClusterOrders:             clusterOrders,
				DistinctProducts:          len(baselineProds),
				Concurrency:               concurrency,
				TotalRequests:             concurrency,
				Succeeded:                 bSucceeded,
				RejectedByDriftOrConflict: bRejected,
				OtherErrors:               bOtherErr,
				P50MS:                     bP50,
				P95MS:                     bP95,
				AvgMS:                     bAvg,
				MaxMS:                     bMax,
				ActualRefundRowsWritten:   baselineRefundRows,
				DuplicateRefundRows:       baselineDuplicates,
			},
			DeltaP50MS:                   round3(gP50 - bP50),
			DeltaP95MS:                   round3(gP95 - bP95),
			ConflictOrDriftRejectionRate: rejRate,
		}

		t.Logf("E2-C Same-Topology(10 orders x 5 = 50c) Guarded: P50=%.2fms P95=%.2fms (succ=%d, rej=%d, dup_refunds=%d) | Unguarded: P50=%.2fms P95=%.2fms (succ=%d, rej=%d, err=%d, refund_rows=%d, dup_refunds=%d) | DeltaP95=%.2fms",
			gP50, gP95, gSucceeded, gRejected, guardedDuplicates, bP50, bP95, bSucceeded, bRejected, bOtherErr, baselineRefundRows, baselineDuplicates, gP95-bP95)
	})

	// 3. Persist real E2 artifact (default: artifacts/eval/e2_hitl_recovery.json; override via GOSHOP_E2_OUT_PATH for pre-freeze test runs).
	outPath := strings.TrimSpace(os.Getenv("GOSHOP_E2_OUT_PATH"))
	if outPath == "" {
		outDir := filepath.Join(repoRoot, "artifacts", "eval")
		require.NoError(t, os.MkdirAll(outDir, 0o755))
		outPath = filepath.Join(outDir, "e2_hitl_recovery.json")
	} else {
		require.NoError(t, os.MkdirAll(filepath.Dir(outPath), 0o755))
	}
	payload, err := json.MarshalIndent(report, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(outPath, payload, 0o644))
	t.Logf("wrote E2 evaluation artifact to %s", outPath)
}

func e2GitCommit(repoRoot string) string {
	out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	sha := strings.TrimSpace(string(out))
	statusOut, sErr := exec.Command("git", "-C", repoRoot, "status", "--porcelain").Output()
	if sErr == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(statusOut)), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			// Ignore artifact outputs when computing code_commit dirty suffix.
			fields := strings.Fields(trimmed)
			if len(fields) >= 2 && strings.HasPrefix(filepath.ToSlash(fields[len(fields)-1]), "artifacts/eval/") {
				continue
			}
			return sha + "+dirty"
		}
	}
	return sha
}

func e2RepoRoot() string {
	_, here, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(here), "..", "..", ".."))
}

func connectPostgresWithRetry(dsn string) (dbs.Database, error) {
	deadline := time.Now().Add(15 * time.Second)
	for {
		db, err := dbs.NewDatabase(dsn)
		if err == nil {
			return db, nil
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func newE2OrderService(db dbs.Database) orderSvc.OrderService {
	initTestLoggerOnce.Do(func() {
		logger.Initialize(config.ProductionEnv)
	})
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

func reserveFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func waitForHealth(t *testing.T, proc *apiSubprocess) {
	t.Helper()
	client := &http.Client{Timeout: 1 * time.Second}
	url := fmt.Sprintf("http://127.0.0.1:%d/health", proc.port)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-proc.waitCh:
			t.Fatalf("cmd/api exited prematurely (%v), logs:\n%s", err, proc.logs.String())
		default:
		}
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("cmd/api health check timed out on %s, logs:\n%s", url, proc.logs.String())
}

func httpLogin(t *testing.T, port int, email, password string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"email": email, "password": password})
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/api/v1/auth/login", port), "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var out struct {
		Result struct {
			AccessToken string `json:"access_token"`
		} `json:"result"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	require.NotEmpty(t, out.Result.AccessToken)
	return out.Result.AccessToken
}

func httpGetAdminProposals(t *testing.T, port int, adminToken, status string) []model.AgentActionProposal {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/v1/admin/agent/proposals?status=%s&limit=100", port, status), nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var out struct {
		Result struct {
			Proposals []model.AgentActionProposal `json:"proposals"`
		} `json:"result"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	return out.Result.Proposals
}

func httpConfirmProposal(t *testing.T, port int, proposalID, token, idemKey string) (int, *service.ConfirmProposalResult, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"idempotency_key": idemKey})
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/v1/agent/proposals/%s/confirm", port, proposalID), bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", idemKey)

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	var rawBuf bytes.Buffer
	_, _ = rawBuf.ReadFrom(resp.Body)
	raw := rawBuf.String()

	var envelope struct {
		Result *service.ConfirmProposalResult `json:"result"`
	}
	_ = json.Unmarshal(rawBuf.Bytes(), &envelope)
	return resp.StatusCode, envelope.Result, raw
}

func httpConfirmExpectCrash(t *testing.T, port int, proposalID, token, idemKey string) error {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"idempotency_key": idemKey})
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/v1/agent/proposals/%s/confirm", port, proposalID), bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", idemKey)

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err == nil {
		_ = resp.Body.Close()
		return nil
	}
	return err
}

func waitForProcessExitCode(t *testing.T, proc *apiSubprocess) int {
	t.Helper()
	select {
	case err := <-proc.waitCh:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		if err == nil {
			return 0
		}
		t.Fatalf("unexpected wait error: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for fault-injected subprocess exit; logs:\n%s", proc.logs.String())
	}
	return -1
}

func countLedgerForProposal(t *testing.T, db dbs.Database, actionType, proposalID string) int64 {
	t.Helper()
	var cnt int64
	switch actionType {
	case model.ActionTypeRefundPaidOrder:
		require.NoError(t, db.GetDB().Model(&paymentModel.PaymentRefund{}).
			Where("proposal_id = ?", proposalID).Count(&cnt).Error)
	case model.ActionTypeIssueCompCoupon:
		require.NoError(t, db.GetDB().Raw("SELECT COUNT(*) FROM coupons WHERE source_proposal_id = ?", proposalID).Scan(&cnt).Error)
	default:
		t.Fatalf("unexpected actionType %q", actionType)
	}
	return cnt
}

func warmPool(t *testing.T, db dbs.Database, n int) {
	t.Helper()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var one int
			_ = db.GetDB().Raw("SELECT 1").Scan(&one).Error
		}()
	}
	wg.Wait()
}

func computeLatencyStats(samples []float64) (p50, p95, avg, maxVal float64) {
	if len(samples) == 0 {
		return 0, 0, 0, 0
	}
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)

	sum := 0.0
	for _, v := range sorted {
		sum += v
	}
	avg = round3(sum / float64(len(sorted)))
	maxVal = round3(sorted[len(sorted)-1])
	p50 = round3(percentile(sorted, 0.50))
	p95 = round3(percentile(sorted, 0.95))
	return p50, p95, avg, maxVal
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	idx := p * float64(len(sorted)-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return sorted[lo]
	}
	frac := idx - float64(lo)
	return sorted[lo] + frac*(sorted[hi]-sorted[lo])
}

func round3(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*1000) / 1000
}

// Keep strings import used for clean builds if extended.
var _ = strings.TrimSpace
