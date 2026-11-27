package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"google.golang.org/grpc/codes"

	"goshop/pkg/apperror"
)

const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"

	ProviderPrimary  = "primary"
	ProviderFallback = "fallback"
)

// ErrLLMNotConfigured is returned when no LLM/Embedding provider credentials
// are configured, mapping to HTTP 503 via apperror.
var ErrLLMNotConfigured = apperror.New(
	"LLM_NOT_CONFIGURED",
	"LLM provider is not configured",
	http.StatusServiceUnavailable,
	codes.Unavailable,
)

// ChatClient defines the minimal OpenAI-compatible chat interface with streaming
// and non-streaming completion support.
type ChatClient interface {
	StreamChat(ctx context.Context, req ChatRequest) (<-chan StreamEvent, error)
	CompleteChat(ctx context.Context, req ChatRequest) (*ChatResponse, error)
	Configured() bool
}

// EmbeddingClient defines the OpenAI-compatible embedding interface.
type EmbeddingClient interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Configured() bool
}

// Message represents a chat message in OpenAI-compatible format.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	Name       string     `json:"name,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolDefinition declares a function tool available to the model.
type ToolDefinition struct {
	Type     string             `json:"type"`
	Function FunctionDefinition `json:"function"`
}

// FunctionDefinition describes a callable function schema.
type FunctionDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolCall represents a model-issued tool invocation or streaming delta.
type ToolCall struct {
	Index    *int         `json:"index,omitempty"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
}

// FunctionCall carries the function name and JSON arguments string.
type FunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// ChatRequest configures a chat completion or streaming request.
type ChatRequest struct {
	Model       string           `json:"model,omitempty"`
	Messages    []Message        `json:"messages"`
	Tools       []ToolDefinition `json:"tools,omitempty"`
	ToolChoice  any              `json:"tool_choice,omitempty"`
	Temperature *float64         `json:"temperature,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"`
}

// Usage captures token accounting returned by the provider.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatResponse holds a complete non-streaming chat result and failover trace metadata.
type ChatResponse struct {
	Content           string     `json:"content"`
	ToolCalls         []ToolCall `json:"tool_calls,omitempty"`
	FinishReason      string     `json:"finish_reason,omitempty"`
	Usage             Usage      `json:"usage"`
	UsedProvider      string     `json:"used_provider"`
	ModelUsed         string     `json:"model_used"`
	FailoverUsed      bool       `json:"failover_used"`
	FailoverLatencyMS int64      `json:"failover_latency_ms"`
}

// StreamEventType classifies events emitted on the StreamChat channel.
type StreamEventType string

const (
	StreamEventDelta    StreamEventType = "delta"
	StreamEventToolCall StreamEventType = "tool_call"
	StreamEventUsage    StreamEventType = "usage"
	StreamEventDone     StreamEventType = "done"
	StreamEventError    StreamEventType = "error"
)

// StreamEvent represents a single streaming chunk, completion marker, or terminal error.
type StreamEvent struct {
	Type              StreamEventType `json:"type"`
	Delta             string          `json:"delta,omitempty"`
	ToolCalls         []ToolCall      `json:"tool_calls,omitempty"`
	FinishReason      string          `json:"finish_reason,omitempty"`
	Usage             *Usage          `json:"usage,omitempty"`
	Err               error           `json:"-"`
	UsedProvider      string          `json:"used_provider,omitempty"`
	ModelUsed         string          `json:"model_used,omitempty"`
	FailoverUsed      bool            `json:"failover_used,omitempty"`
	FailoverLatencyMS int64           `json:"failover_latency_ms,omitempty"`
}

// ProviderConfig holds credentials and model settings for one OpenAI-compatible endpoint.
type ProviderConfig struct {
	Name    string
	BaseURL string
	APIKey  string
	Model   string
}

// ClientConfig configures the stateless primary->fallback chat client.
type ClientConfig struct {
	Primary               ProviderConfig
	Fallback              ProviderConfig
	RequestTimeout        time.Duration
	MaxRetriesPerProvider int
	RetryBaseDelay        time.Duration
	HTTPClient            *http.Client
}

// EmbeddingConfig configures the OpenAI-compatible embedding client.
type EmbeddingConfig struct {
	BaseURL        string
	APIKey         string
	Model          string
	RequestTimeout time.Duration
	MaxRetries     int
	RetryBaseDelay time.Duration
	HTTPClient     *http.Client
}

// ProviderError represents a non-2xx HTTP error returned by an upstream provider.
type ProviderError struct {
	Provider   string
	StatusCode int
	Type       string
	Code       string
	Message    string
}

func (e *ProviderError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("llm provider %s returned HTTP %d: %s", e.Provider, e.StatusCode, e.Message)
	}
	return fmt.Sprintf("llm provider %s returned HTTP %d", e.Provider, e.StatusCode)
}

// IsRetryable reports whether the HTTP status code warrants retry/failover (429 or 5xx).
func (e *ProviderError) IsRetryable() bool {
	return e.StatusCode == http.StatusTooManyRequests || (e.StatusCode >= 500 && e.StatusCode <= 599)
}
