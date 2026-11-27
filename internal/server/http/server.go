package http

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/quangdangfit/gocommon/logger"
	"github.com/quangdangfit/gocommon/validation"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	_ "goshop/docs"
	agentHttp "goshop/internal/agent/port/http"
	notificationHttp "goshop/internal/notification/port/http"
	orderHttp "goshop/internal/order/port/http"
	paymentHttp "goshop/internal/payment/port/http"
	productHttp "goshop/internal/product/port/http"
	userHttp "goshop/internal/user/port/http"
	"goshop/pkg/config"
	"goshop/pkg/dbs"
	"goshop/pkg/middleware"
	"goshop/pkg/redis"
	"goshop/pkg/response"
)

// AgentDeps allows integration tests and evaluation harnesses to override
// LLM, embedding, GoRelay, or agent configuration dependencies before MapRoutes.
type AgentDeps = agentHttp.RouteOptions

type Server struct {
	engine    *gin.Engine
	httpSvr   *http.Server
	cfg       *config.Schema
	validator validation.Validation
	db        dbs.Database
	cache     redis.Redis
	agentDeps AgentDeps
}

func NewServer(validator validation.Validation, db dbs.Database, cache redis.Redis) *Server {
	return &Server{
		engine:    gin.Default(),
		cfg:       config.GetConfig(),
		validator: validator,
		db:        db,
		cache:     cache,
	}
}

// WithAgentDeps attaches optional Agent dependency overrides and returns the Server for chaining.
func (s *Server) WithAgentDeps(deps AgentDeps) *Server {
	s.agentDeps = deps
	return s
}

// SetAgentOptions configures optional Agent dependency overrides before MapRoutes.
func (s *Server) SetAgentOptions(deps AgentDeps) {
	s.agentDeps = deps
}

func (s *Server) Run() error {
	_ = s.engine.SetTrustedProxies(nil)
	if s.cfg.Environment == config.ProductionEnv {
		gin.SetMode(gin.ReleaseMode)
	}

	s.engine.Use(middleware.CORS())
	s.engine.Use(middleware.RateLimit(s.cache))

	if err := s.MapRoutes(); err != nil {
		log.Fatalf("MapRoutes Error: %v", err)
	}
	s.engine.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))
	s.engine.GET("/health", func(c *gin.Context) {
		response.JSON(c, http.StatusOK, nil)
	})

	s.httpSvr = &http.Server{
		Addr:              fmt.Sprintf(":%d", s.cfg.HttpPort),
		Handler:           s.engine,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Start http server
	logger.Info("HTTP server is listening on PORT: ", s.cfg.HttpPort)
	if err := s.httpSvr.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("Running HTTP server: %v", err)
	}

	return nil
}

func (s *Server) Shutdown(ctx context.Context) error {
	logger.Info("Shutting down HTTP server...")
	return s.httpSvr.Shutdown(ctx)
}

func (s *Server) GetEngine() *gin.Engine {
	return s.engine
}

func (s *Server) MapRoutes() error {
	v1 := s.engine.Group("/api/v1")
	userHttp.Routes(v1, s.db, s.validator)
	productHttp.Routes(v1, s.db, s.validator, s.cache)
	orderHttp.Routes(v1, s.db, s.validator)
	paymentHttp.Routes(v1, s.db, s.validator)
	notificationHttp.Routes(v1, s.db)

	agentDeps := s.agentDeps
	if agentDeps.Config == nil {
		resolved := config.WithAgentDefaults(s.cfg)
		agentDeps.Config = &resolved
	}
	if err := agentHttp.Routes(v1, s.db, s.validator, agentDeps); err != nil {
		return err
	}
	return nil
}
