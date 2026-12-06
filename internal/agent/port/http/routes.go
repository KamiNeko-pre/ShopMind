package http

import (
	"context"
	"errors"

	"github.com/gin-gonic/gin"
	"github.com/quangdangfit/gocommon/validation"

	"goshop/internal/agent/loop"
	"goshop/internal/agent/rag"
	agentRepo "goshop/internal/agent/repository"
	"goshop/internal/agent/service"
	"goshop/internal/agent/solver"
	"goshop/internal/agent/tools"
	notificationRepo "goshop/internal/notification/repository"
	notificationSvc "goshop/internal/notification/service"
	orderRepo "goshop/internal/order/repository"
	orderSvc "goshop/internal/order/service"
	userRepo "goshop/internal/user/repository"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/pkg/llm"
	"goshop/pkg/middleware"
	"goshop/pkg/notification"
)

// RouteOptions provides optional dependency overrides for integration tests and Phase 5 cmd/eval.
type RouteOptions struct {
	Config               *config.Schema
	ChatClient           llm.ChatClient
	Embedder             rag.Embedder
	ExternalPriceFetcher tools.ExternalPriceFetcher
}

type llmEmbedderAdapter struct {
	client llm.EmbeddingClient
}

func (a *llmEmbedderAdapter) Embed(ctx context.Context, text string) ([]float32, error) {
	vecs, err := a.client.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, errors.New("embedding response contained no vector")
	}
	return vecs[0], nil
}

// Routes wires all agent services, tools, and HTTP/SSE endpoints under /api/v1.
// It avoids calling db.GetDB() during registration so zero-expectation mock DBs in
// server unit tests and zero-value Schema{} configs work without panicking.
func Routes(r *gin.RouterGroup, db dbs.Database, validator validation.Validation, opts ...RouteOptions) error {
	var opt RouteOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	rawCfg := config.GetConfig()
	if opt.Config != nil {
		rawCfg = opt.Config
	}
	cfg := config.WithAgentDefaults(rawCfg)

	// Wire order + coupon domain dependencies (same pattern as order/port/http/routes.go).
	productRepo := orderRepo.NewProductRepository(db)
	oRepo := orderRepo.NewOrderRepository(db)
	couponRepo := orderRepo.NewCouponRepository(db)
	uRepo := orderRepo.NewUserRepository(db)
	resRepo := orderRepo.NewReservationRepository(db)
	couponSvc := orderSvc.NewCouponService(validator, couponRepo)
	prefChecker := notificationSvc.NewDBPreferenceChecker(
		notificationSvc.NewUserRepoLookup(userRepo.NewUserRepository(db)),
		notificationRepo.NewPreferenceRepository(db),
	)
	notifier := notification.BuildDefault(notification.Settings{
		SMTPHost:     cfg.SMTPHost,
		SMTPPort:     cfg.SMTPPort,
		SMTPUser:     cfg.SMTPUser,
		SMTPPassword: cfg.SMTPPassword,
		EmailFrom:    cfg.EmailFrom,
		Prefs:        prefChecker,
		DLQ:          notificationRepo.NewDeadLetterSink(db),
	})
	oSvc := orderSvc.NewOrderService(validator, db, oRepo, productRepo, uRepo, resRepo, couponSvc, notifier)

	catalogReader := tools.NewPGCatalogReader(db)

	embedder := opt.Embedder
	if embedder == nil {
		embClient := llm.NewEmbeddingClientFromSchema(&cfg)
		if embClient.Configured() {
			embedder = &llmEmbedderAdapter{client: embClient}
		}
	}

	retriever := rag.NewRetriever(db, embedder, rag.RetrieverConfig{
		VectorTopK:          cfg.RAGVectorTopK,
		FTSTopK:             cfg.RAGFTSTopK,
		FinalTopK:           cfg.RAGFinalTopK,
		RRFK:                cfg.RAGRRFK,
		HNSWEfSearch:        cfg.RAGHNSWEfSearch,
		EmbeddingDimensions: cfg.EmbeddingDimensions,
	})

	bundleSolver, err := solver.NewSolver(solver.SolverConfig{
		MaxBundleLines: cfg.AgentMaxBundleLines,
	}, catalogReader, couponSvc)
	if err != nil {
		return err
	}

	priceFetcher := opt.ExternalPriceFetcher
	if priceFetcher == nil {
		priceFetcher = tools.NewGoRelayClient(cfg)
	}

	chatClient := opt.ChatClient
	if chatClient == nil {
		chatClient = llm.NewClientFromSchema(&cfg)
	}

	sessionRepo := agentRepo.NewSessionRepository(db)
	traceRepo := agentRepo.NewTraceRepository(db)
	proposalRepo := agentRepo.NewProposalRepository(db)

	registry := tools.NewRegistry()
	if err := tools.RegisterCustomerTools(registry, tools.BuiltinDeps{
		Config:       cfg,
		Retriever:    retriever,
		Solver:       bundleSolver,
		Catalog:      catalogReader,
		Coupons:      couponSvc,
		Orders:       oSvc,
		PriceFetcher: priceFetcher,
		Proposals:    proposalRepo,
	}); err != nil {
		return err
	}

	runner := loop.NewRunner(chatClient, registry, cfg)
	chatSvc := service.NewChatService(service.ChatServiceDeps{
		Config:       cfg,
		SessionRepo:  sessionRepo,
		TraceRepo:    traceRepo,
		ProposalRepo: proposalRepo,
		Orders:       oSvc,
		LLMClient:    chatClient,
		Runner:       runner,
	})
	proposalSvc := service.NewProposalService(service.ProposalServiceDeps{
		Config:       cfg,
		DB:           db,
		ProposalRepo: proposalRepo,
		SessionRepo:  sessionRepo,
		TraceRepo:    traceRepo,
		OrderSvc:     oSvc,
		Replanner:    bundleSolver,
		Catalog:      catalogReader,
	})

	handler := NewHandler(chatSvc, proposalSvc)

	authMiddleware := middleware.JWTAuth()
	adminMiddleware := middleware.AdminOnly()

	agentRoutes := r.Group("/agent", authMiddleware)
	{
		agentRoutes.POST("/sessions", handler.CreateSession)
		agentRoutes.GET("/sessions/:id", handler.GetSession)
		agentRoutes.POST("/chat/stream", handler.StreamChat)
		agentRoutes.POST("/proposals/:id/confirm", handler.ConfirmProposal)
		agentRoutes.POST("/proposals/:id/reject", handler.RejectProposal)
	}

	adminAgentRoutes := r.Group("/admin/agent", authMiddleware, adminMiddleware)
	{
		adminAgentRoutes.GET("/proposals", handler.ListAdminProposals)
		adminAgentRoutes.GET("/traces", handler.ListTraces)
		adminAgentRoutes.GET("/traces/:id", handler.GetTraceDetail)
	}

	return nil
}
