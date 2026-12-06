package config

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
)

// repoRoot returns the repository root so tests can locate the top-level
// config.yaml regardless of the directory `go test` is invoked from.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, filename, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(filename), "..", "..")
}

func TestLoadConfig(t *testing.T) {
	t.Setenv("CONFIG_FILE", filepath.Join(repoRoot(t), "config.yaml"))
	cfg := LoadConfig()
	assert.NotNil(t, cfg)
}

func TestGetConfig(t *testing.T) {
	t.Setenv("CONFIG_FILE", filepath.Join(repoRoot(t), "config.yaml"))
	LoadConfig()
	cfg := GetConfig()
	assert.NotNil(t, cfg)
}

func TestLoadConfig_PopulatesFromYAML(t *testing.T) {
	t.Setenv("CONFIG_FILE", filepath.Join(repoRoot(t), "config.yaml"))
	cfg := LoadConfig()

	assert.Equal(t, ProductionEnv, cfg.Environment)
	assert.Equal(t, 8888, cfg.HttpPort)
	assert.Equal(t, 8889, cfg.GrpcPort)
	assert.Equal(t, "localhost:6379", cfg.RedisURI)
	assert.Equal(t, 0, cfg.RedisDB)
}

func TestLoadConfig_AppliesDefaultsForUnsetFields(t *testing.T) {
	t.Setenv("CONFIG_FILE", filepath.Join(repoRoot(t), "config.yaml"))
	t.Setenv("cors_allowed_origins", "")
	t.Setenv("rate_limit_requests", "")
	t.Setenv("rate_limit_window_seconds", "")

	cfg := LoadConfig()

	assert.Equal(t, "*", cfg.CORSAllowedOrigins)
	assert.Equal(t, 100, cfg.RateLimitRequests)
	assert.Equal(t, 60, cfg.RateLimitWindowSeconds)
}

func TestLoadConfig_OverridesFromEnv(t *testing.T) {
	t.Setenv("CONFIG_FILE", filepath.Join(repoRoot(t), "config.yaml"))
	t.Setenv("cors_allowed_origins", "https://example.com")
	t.Setenv("rate_limit_requests", "250")
	t.Setenv("rate_limit_window_seconds", "30")
	t.Setenv("EMBEDDING_DIMENSIONS", "1536")

	cfg := LoadConfig()

	assert.Equal(t, "https://example.com", cfg.CORSAllowedOrigins)
	assert.Equal(t, 250, cfg.RateLimitRequests)
	assert.Equal(t, 30, cfg.RateLimitWindowSeconds)
	assert.Equal(t, 1536, cfg.EmbeddingDimensions)
}

func TestGetConfig_ReturnsSingleton(t *testing.T) {
	t.Setenv("CONFIG_FILE", filepath.Join(repoRoot(t), "config.yaml"))
	LoadConfig()
	a := GetConfig()
	b := GetConfig()
	assert.Same(t, a, b, "GetConfig should return the same package-level instance")
}

func TestAuthIgnoreMethods(t *testing.T) {
	assert.Contains(t, AuthIgnoreMethods, "/user.UserService/Login")
	assert.Contains(t, AuthIgnoreMethods, "/user.UserService/Register")
}

// Exercises the godotenv.Load error branch by pointing at a missing file.
// LoadConfig must still succeed because env.Parse can populate the schema
// from environment variables alone.
func TestLoadConfig_GodotenvLoadError(t *testing.T) {
	t.Setenv("CONFIG_FILE", "/nonexistent/path/config.yaml")
	cfg := LoadConfig()
	assert.NotNil(t, cfg)
}

func TestWithAgentDefaults_ZeroSchema(t *testing.T) {
	// Zero-value Schema{} (such as NewHTTPEnv skipping LoadConfig) must populate
	// every agent/LLM/RAG/GoRelay default without panicking or leaving 0 bounds.
	zero := Schema{}
	got := WithAgentDefaults(&zero)

	assert.Equal(t, "", got.LLMPrimaryBaseURL)
	assert.Equal(t, "", got.LLMPrimaryAPIKey)
	assert.Equal(t, "gpt-4o-mini", got.LLMPrimaryModel)
	assert.Equal(t, "", got.LLMFallbackBaseURL)
	assert.Equal(t, "", got.LLMFallbackAPIKey)
	assert.Equal(t, "", got.LLMFallbackModel)
	assert.Equal(t, 45, got.LLMRequestTimeoutSec)
	assert.Equal(t, 1, got.LLMMaxRetriesPerProvider)

	assert.Equal(t, "", got.EmbeddingBaseURL)
	assert.Equal(t, "", got.EmbeddingAPIKey)
	assert.Equal(t, "text-embedding-3-small", got.EmbeddingModel)
	assert.Equal(t, 512, got.EmbeddingDimensions)

	assert.Equal(t, 8, got.AgentMaxSteps)
	assert.Equal(t, 2, got.AgentRepeatToolLimit)
	assert.Equal(t, 2, got.AgentMaxSchemaRetries)
	assert.Equal(t, 15, got.AgentProposalTTLMinutes)
	assert.Equal(t, 5, got.AgentMaxBundleLines)

	assert.Equal(t, 20, got.RAGVectorTopK)
	assert.Equal(t, 20, got.RAGFTSTopK)
	assert.Equal(t, 6, got.RAGFinalTopK)
	assert.Equal(t, 60, got.RAGRRFK)
	assert.Equal(t, 64, got.RAGHNSWEfSearch)

	assert.Equal(t, "", got.GoRelayMCPEndpoint)
	assert.Equal(t, "", got.GoRelayBearerToken)
	assert.Equal(t, 8000, got.GoRelayTimeoutMS)
	assert.Equal(t, "scripts/eval/snapshots", got.GoRelaySnapshotDir)

	// nil Schema pointer must also be safe and identical to zero Schema{}.
	fromNil := WithAgentDefaults(nil)
	assert.Equal(t, got, fromNil)

	// Explicit -1 disables retries and must be preserved; negative values <= -2 or
	// negative numeric fields fall back to safe defaults.
	noRetry := Schema{
		LLMMaxRetriesPerProvider: -1,
		AgentMaxSteps:            -3,
		RAGHNSWEfSearch:          -10,
		EmbeddingDimensions:      -512,
	}
	gotNoRetry := WithAgentDefaults(&noRetry)
	assert.Equal(t, -1, gotNoRetry.LLMMaxRetriesPerProvider)
	assert.Equal(t, 8, gotNoRetry.AgentMaxSteps)
	assert.Equal(t, 64, gotNoRetry.RAGHNSWEfSearch)
	assert.Equal(t, 512, gotNoRetry.EmbeddingDimensions)

	invalidNegRetry := Schema{LLMMaxRetriesPerProvider: -2}
	assert.Equal(t, 1, WithAgentDefaults(&invalidNegRetry).LLMMaxRetriesPerProvider)

	// Custom positive/non-empty values must be preserved verbatim.
	custom := Schema{
		LLMPrimaryBaseURL:        "https://api.example.com/v1",
		LLMPrimaryAPIKey:         "sk-primary",
		LLMPrimaryModel:          "custom-model",
		LLMFallbackBaseURL:       "https://backup.example.com/v1",
		LLMFallbackAPIKey:        "sk-fallback",
		LLMFallbackModel:         "backup-model",
		LLMRequestTimeoutSec:     30,
		LLMMaxRetriesPerProvider: 3,
		EmbeddingBaseURL:         "https://embed.example.com/v1",
		EmbeddingAPIKey:          "sk-embed",
		EmbeddingModel:           "text-embedding-3-large",
		EmbeddingDimensions:      1536,
		AgentMaxSteps:            12,
		AgentRepeatToolLimit:     4,
		AgentMaxSchemaRetries:    3,
		AgentProposalTTLMinutes:  20,
		AgentMaxBundleLines:      3,
		RAGVectorTopK:            30,
		RAGFTSTopK:               25,
		RAGFinalTopK:             10,
		RAGRRFK:                  50,
		RAGHNSWEfSearch:          128,
		GoRelayMCPEndpoint:       "http://127.0.0.1:8080/mcp/v3",
		GoRelayBearerToken:       "token-123",
		GoRelayTimeoutMS:         5000,
		GoRelaySnapshotDir:       "custom/snapshots",
	}
	assert.Equal(t, custom, WithAgentDefaults(&custom))
}
