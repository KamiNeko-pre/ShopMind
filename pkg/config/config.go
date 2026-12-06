package config

import (
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/caarlos0/env"
	"github.com/joho/godotenv"
)

const (
	ProductionEnv = "production"

	DatabaseTimeout    = 5 * time.Second
	ProductCachingTime = 1 * time.Minute
)

// AuthMode selects which authentication scheme the server runs in.
type AuthMode string

const (
	AuthModeJWT  AuthMode = "jwt"  // legacy email + bcrypt + HS256 JWT
	AuthModeOIDC AuthMode = "oidc" // OIDC via Authentik
)

var AuthIgnoreMethods = []string{
	"/user.UserService/Login",
	"/user.UserService/Register",
}

type Schema struct {
	Environment   string `env:"environment"`
	HttpPort      int    `env:"http_port"`
	GrpcPort      int    `env:"grpc_port"`
	AuthSecret    string `env:"auth_secret"`
	DatabaseURI   string `env:"database_uri"`
	RedisURI      string `env:"redis_uri"`
	RedisPassword string `env:"redis_password"`
	RedisDB       int    `env:"redis_db"`

	CORSAllowedOrigins     string `env:"cors_allowed_origins" envDefault:"*"`
	RateLimitRequests      int    `env:"rate_limit_requests" envDefault:"100"`
	RateLimitWindowSeconds int    `env:"rate_limit_window_seconds" envDefault:"60"`

	StripeSecretKey      string `env:"stripe_secret_key"`
	StripeWebhookSecret  string `env:"stripe_webhook_secret"`
	StripePublishableKey string `env:"stripe_publishable_key"`
	StripeAPIBase        string `env:"stripe_api_base"` // override for stripe-mock in tests

	SMTPHost     string `env:"smtp_host"`
	SMTPPort     int    `env:"smtp_port" envDefault:"25"`
	SMTPUser     string `env:"smtp_user"`
	SMTPPassword string `env:"smtp_password"`
	EmailFrom    string `env:"email_from"`

	// OIDC / Authentik
	AuthMode         AuthMode `env:"auth_mode" envDefault:"jwt"`
	OIDCIssuer       string   `env:"oidc_issuer"`
	OIDCClientID     string   `env:"oidc_client_id"`
	OIDCClientSecret string   `env:"oidc_client_secret"`
	OIDCRedirectURL  string   `env:"oidc_redirect_url"`
	OIDCJWKSURL      string   `env:"oidc_jwks_url"`
	OIDCScopes       string   `env:"oidc_scopes" envDefault:"openid,email,profile"`

	// Headless Authentik (only used when auth_mode=oidc). AuthentikAPIBase is
	// the Authentik server URL (no trailing slash); AuthentikAdminToken is a
	// long-lived API token for /api/v3 user provisioning (CreateUser +
	// LookupUserByEmail in headless OIDC mode). FlowSlug names the
	// authentication flow used for headless password verification via the
	// flow executor API (Identification + Password stages only — no MFA).
	AuthentikAPIBase    string `env:"authentik_api_base"`
	AuthentikAdminToken string `env:"authentik_admin_token"`
	AuthentikFlowSlug   string `env:"authentik_flow_slug" envDefault:"goshop-ropg"`
	// FrontendBaseURL is where the OIDC callback redirects the browser to after
	// minting the GoShop JWT pair (e.g. https://goshop.example.com). The FE must
	// expose a /auth/callback route that reads access_token + refresh_token
	// from the query string.
	FrontendBaseURL string `env:"frontend_base_url" envDefault:"http://localhost:5173"`

	// LLM & Embedding
	LLMPrimaryBaseURL        string `env:"llm_primary_base_url"`
	LLMPrimaryAPIKey         string `env:"llm_primary_api_key"`
	LLMPrimaryModel          string `env:"llm_primary_model" envDefault:"gpt-4o-mini"`
	LLMFallbackBaseURL       string `env:"llm_fallback_base_url"`
	LLMFallbackAPIKey        string `env:"llm_fallback_api_key"`
	LLMFallbackModel         string `env:"llm_fallback_model"`
	LLMRequestTimeoutSec     int    `env:"llm_request_timeout_sec" envDefault:"45"`
	LLMMaxRetriesPerProvider int    `env:"llm_max_retries_per_provider" envDefault:"1"`
	EmbeddingBaseURL         string `env:"embedding_base_url"`
	EmbeddingAPIKey          string `env:"embedding_api_key"`
	EmbeddingModel           string `env:"embedding_model" envDefault:"text-embedding-3-small"`
	EmbeddingDimensions      int    `env:"EMBEDDING_DIMENSIONS" envDefault:"512" yaml:"embedding_dimensions"`

	// Agent loop & proposal bounds
	AgentMaxSteps           int `env:"agent_max_steps" envDefault:"8"`
	AgentRepeatToolLimit    int `env:"agent_repeat_tool_limit" envDefault:"2"`
	AgentMaxSchemaRetries   int `env:"agent_max_schema_retries" envDefault:"2"`
	AgentProposalTTLMinutes int `env:"agent_proposal_ttl_minutes" envDefault:"15"`
	AgentMaxBundleLines     int `env:"agent_max_bundle_lines" envDefault:"5"`

	// RAG retrieval parameters
	RAGVectorTopK   int `env:"rag_vector_top_k" envDefault:"20"`
	RAGFTSTopK      int `env:"rag_fts_top_k" envDefault:"20"`
	RAGFinalTopK    int `env:"rag_final_top_k" envDefault:"6"`
	RAGRRFK         int `env:"rag_rrf_k" envDefault:"60"`
	RAGHNSWEfSearch int `env:"rag_hnsw_ef_search" envDefault:"64"`

	// GoRelay MCP & offline snapshot fallback
	GoRelayMCPEndpoint string `env:"gorelay_mcp_endpoint"`
	GoRelayBearerToken string `env:"gorelay_bearer_token"`
	GoRelayTimeoutMS   int    `env:"gorelay_timeout_ms" envDefault:"8000"`
	GoRelaySnapshotDir string `env:"gorelay_snapshot_dir" envDefault:"scripts/eval/snapshots"`
}

var (
	cfg Schema
)

// ConfigFile is the path (relative to working dir or absolute) to load before
// env-var parsing. Override by setting CONFIG_FILE in the environment.
var ConfigFile = "config.yaml"

func LoadConfig() *Schema {
	path := ConfigFile
	if v := os.Getenv("CONFIG_FILE"); v != "" {
		path = v
	}

	if err := godotenv.Load(path); err != nil {
		log.Printf("Error on load configuration file, error: %v", err)
	}

	if err := env.Parse(&cfg); err != nil {
		log.Fatalf("Error on parsing configuration file, error: %v", err)
	}

	if _, hasUpper := os.LookupEnv("EMBEDDING_DIMENSIONS"); !hasUpper {
		if raw := strings.TrimSpace(os.Getenv("embedding_dimensions")); raw != "" {
			if dims, err := strconv.Atoi(raw); err == nil {
				cfg.EmbeddingDimensions = dims
			}
		}
	}

	return &cfg
}

func GetConfig() *Schema {
	return &cfg
}

// WithAgentDefaults returns a copy of cfg (or a zero Schema when cfg is nil)
// with all LLM, Agent, RAG, and GoRelay fields populated with safe Table 2.5
// defaults whenever numeric fields are <= 0 or string defaults are empty.
// LLMMaxRetriesPerProvider == -1 is preserved to allow explicitly disabling retries.
func WithAgentDefaults(cfg *Schema) Schema {
	var out Schema
	if cfg != nil {
		out = *cfg
	}

	if out.LLMPrimaryModel == "" {
		out.LLMPrimaryModel = "gpt-4o-mini"
	}
	if out.LLMRequestTimeoutSec <= 0 {
		out.LLMRequestTimeoutSec = 45
	}
	if out.LLMMaxRetriesPerProvider == 0 || out.LLMMaxRetriesPerProvider < -1 {
		out.LLMMaxRetriesPerProvider = 1
	}
	if out.EmbeddingModel == "" {
		out.EmbeddingModel = "text-embedding-3-small"
	}
	if out.EmbeddingDimensions <= 0 {
		out.EmbeddingDimensions = 512
	}

	if out.AgentMaxSteps <= 0 {
		out.AgentMaxSteps = 8
	}
	if out.AgentRepeatToolLimit <= 0 {
		out.AgentRepeatToolLimit = 2
	}
	if out.AgentMaxSchemaRetries <= 0 {
		out.AgentMaxSchemaRetries = 2
	}
	if out.AgentProposalTTLMinutes <= 0 {
		out.AgentProposalTTLMinutes = 15
	}
	if out.AgentMaxBundleLines <= 0 {
		out.AgentMaxBundleLines = 5
	}

	if out.RAGVectorTopK <= 0 {
		out.RAGVectorTopK = 20
	}
	if out.RAGFTSTopK <= 0 {
		out.RAGFTSTopK = 20
	}
	if out.RAGFinalTopK <= 0 {
		out.RAGFinalTopK = 6
	}
	if out.RAGRRFK <= 0 {
		out.RAGRRFK = 60
	}
	if out.RAGHNSWEfSearch <= 0 {
		out.RAGHNSWEfSearch = 64
	}

	if out.GoRelayTimeoutMS <= 0 {
		out.GoRelayTimeoutMS = 8000
	}
	if out.GoRelaySnapshotDir == "" {
		out.GoRelaySnapshotDir = "scripts/eval/snapshots"
	}

	return out
}
