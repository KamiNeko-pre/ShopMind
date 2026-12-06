package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"goshop/internal/agent/tools"
	"goshop/pkg/config"
	"goshop/pkg/llm"
)

type mockChatClient struct {
	mu         sync.Mutex
	configured bool
	requests   []llm.ChatRequest
	streamFn   func(ctx context.Context, callIdx int, req llm.ChatRequest) (<-chan llm.StreamEvent, error)
}

func (m *mockChatClient) Configured() bool {
	return m.configured
}

func (m *mockChatClient) CompleteChat(_ context.Context, _ llm.ChatRequest) (*llm.ChatResponse, error) {
	return nil, errors.New("unexpected CompleteChat call")
}

func (m *mockChatClient) StreamChat(ctx context.Context, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
	m.mu.Lock()
	idx := len(m.requests)
	m.requests = append(m.requests, req)
	m.mu.Unlock()
	return m.streamFn(ctx, idx, req)
}

func (m *mockChatClient) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *mockChatClient) requestAt(i int) llm.ChatRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[i]
}

type fakeReadOnlyTool struct {
	name   string
	roles  []string
	schema map[string]any
	execFn func(ctx context.Context, tctx tools.ToolContext, args json.RawMessage) (*tools.ToolResult, error)

	mu    sync.Mutex
	calls []json.RawMessage
}

func (f *fakeReadOnlyTool) Name() string                { return f.name }
func (f *fakeReadOnlyTool) Description() string         { return "fake read-only tool" }
func (f *fakeReadOnlyTool) InputSchema() map[string]any { return f.schema }
func (f *fakeReadOnlyTool) AllowedRoles() []string      { return f.roles }
func (f *fakeReadOnlyTool) IsReadOnly() bool            { return true }
func (f *fakeReadOnlyTool) Execute(ctx context.Context, tctx tools.ToolContext, args json.RawMessage) (*tools.ToolResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]byte(nil), args...))
	f.mu.Unlock()
	if f.execFn != nil {
		return f.execFn(ctx, tctx, args)
	}
	return &tools.ToolResult{Content: `{"ok":true}`}, nil
}

func (f *fakeReadOnlyTool) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeProposalTool struct {
	name      string
	roles     []string
	schema    map[string]any
	proposeFn func(ctx context.Context, tctx tools.ToolContext, args json.RawMessage) (*tools.ToolResult, error)

	mu    sync.Mutex
	calls int
}

func (f *fakeProposalTool) Name() string                { return f.name }
func (f *fakeProposalTool) Description() string         { return "fake proposal tool" }
func (f *fakeProposalTool) InputSchema() map[string]any { return f.schema }
func (f *fakeProposalTool) AllowedRoles() []string      { return f.roles }
func (f *fakeProposalTool) IsProposal() bool            { return true }
func (f *fakeProposalTool) Propose(ctx context.Context, tctx tools.ToolContext, args json.RawMessage) (*tools.ToolResult, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return f.proposeFn(ctx, tctx, args)
}

func searchSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"query"},
		"properties": map[string]any{
			"query": map[string]any{"type": "string", "minLength": 1},
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 20},
		},
	}
}

func bundleSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"a", "b"},
		"properties": map[string]any{
			"a": map[string]any{"type": "integer"},
			"b": map[string]any{"type": "integer"},
			"nested": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"x": map[string]any{"type": "string"},
					"y": map[string]any{"type": "boolean"},
				},
			},
		},
	}
}

func intPtr(v int) *int { return &v }

func streamEvents(events ...llm.StreamEvent) <-chan llm.StreamEvent {
	ch := make(chan llm.StreamEvent, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch
}

func TestCanonicalArgsHash(t *testing.T) {
	h1 := CanonicalArgsHash(json.RawMessage(`{"b": 1, "a": 2}`))
	h2 := CanonicalArgsHash(json.RawMessage(`{"a":2,"b":1}`))
	require.Equal(t, h1, h2)
	require.Len(t, h1, 64)

	// Nested objects sorted recursively; array order preserved.
	n1 := CanonicalArgsHash(json.RawMessage(`{"z": [1, {"d": 4, "c": 3}], "a": {"y": "x&y", "x": true}}`))
	n2 := CanonicalArgsHash(json.RawMessage(`{"a":{"x":true,"y":"x&y"},"z":[1,{"c":3,"d":4}]}`))
	require.Equal(t, n1, n2)

	arrReversed := CanonicalArgsHash(json.RawMessage(`{"a":{"x":true,"y":"x&y"},"z":[{"c":3,"d":4},1]}`))
	require.NotEqual(t, n1, arrReversed)

	// Invalid JSON falls back to trimmed raw input SHA-256 hex.
	badRaw := `  {"b":1,  `
	expectedSum := sha256.Sum256([]byte(`{"b":1,`))
	require.Equal(t, hex.EncodeToString(expectedSum[:]), CanonicalArgsHash(json.RawMessage(badRaw)))
}

func TestRunner_NotConfigured(t *testing.T) {
	reg := tools.NewRegistry()
	runner := NewRunner(&mockChatClient{configured: false}, reg, config.Schema{})

	res, err := runner.Run(context.Background(), RunRequest{
		ActorUserID: "u-1",
		ActorRole:   tools.RoleCustomer,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: "hello"}},
	})
	require.ErrorIs(t, err, llm.ErrLLMNotConfigured)
	require.Nil(t, res)

	nilRunner := NewRunner(nil, reg, config.Schema{})
	res, err = nilRunner.Run(context.Background(), RunRequest{ActorRole: tools.RoleCustomer})
	require.ErrorIs(t, err, llm.ErrLLMNotConfigured)
	require.Nil(t, res)
}

func TestRunner_MultiStepReadOnlyToAnswer(t *testing.T) {
	reg := tools.NewRegistry()
	searchTool := &fakeReadOnlyTool{
		name:   "search_catalog",
		roles:  []string{tools.RoleCustomer},
		schema: searchSchema(),
		execFn: func(_ context.Context, tctx tools.ToolContext, args json.RawMessage) (*tools.ToolResult, error) {
			require.Equal(t, "user-1", tctx.ActorUserID)
			require.Equal(t, tools.RoleCustomer, tctx.ActorRole)
			require.Equal(t, "sess-1", tctx.SessionID)
			require.Equal(t, "trace-1", tctx.TraceID)
			return &tools.ToolResult{
				Content:   `<untrusted_catalog_data>{"sku":"WH-1000XM5","price":1999}</untrusted_catalog_data>`,
				Untrusted: true,
				Metadata:  map[string]any{"hits": 1},
			}, nil
		},
	}
	require.NoError(t, reg.RegisterReadOnly(searchTool))

	client := &mockChatClient{
		configured: true,
		streamFn: func(_ context.Context, callIdx int, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
			switch callIdx {
			case 0:
				require.Len(t, req.Tools, 1)
				return streamEvents(
					llm.StreamEvent{Type: llm.StreamEventDelta, Delta: "正在检索", ModelUsed: "gpt-4o-mini"},
					llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
						Index:    intPtr(0),
						ID:       "call_search_1",
						Type:     "function",
						Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":`},
					}}},
					llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
						Index:    intPtr(0),
						Function: llm.FunctionCall{Arguments: `"WH-1000XM5","limit":3}`},
					}}},
					llm.StreamEvent{
						Type:         llm.StreamEventDone,
						FinishReason: "tool_calls",
						UsedProvider: llm.ProviderPrimary,
						ModelUsed:    "gpt-4o-mini",
						Usage:        &llm.Usage{PromptTokens: 100, CompletionTokens: 25, TotalTokens: 125},
					},
				), nil
			case 1:
				// Verify tool result was appended to conversation history.
				last := req.Messages[len(req.Messages)-1]
				require.Equal(t, llm.RoleTool, last.Role)
				require.Equal(t, "call_search_1", last.ToolCallID)
				require.Contains(t, last.Content, "WH-1000XM5")
				return streamEvents(
					llm.StreamEvent{Type: llm.StreamEventDelta, Delta: "为您找到 ", ModelUsed: "gpt-4o-mini"},
					llm.StreamEvent{Type: llm.StreamEventDelta, Delta: "WH-1000XM5。", ModelUsed: "gpt-4o-mini"},
					llm.StreamEvent{
						Type:         llm.StreamEventDone,
						FinishReason: "stop",
						UsedProvider: llm.ProviderPrimary,
						ModelUsed:    "gpt-4o-mini",
						Usage:        &llm.Usage{PromptTokens: 150, CompletionTokens: 30, TotalTokens: 180},
					},
				), nil
			default:
				return nil, errors.New("unexpected extra LLM call")
			}
		},
	}

	runner := NewRunner(client, reg, config.Schema{})
	var events []Event
	res, err := runner.Run(context.Background(), RunRequest{
		SessionID:   "sess-1",
		TraceID:     "trace-1",
		ActorUserID: "user-1",
		ActorRole:   tools.RoleCustomer,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: "查一下 WH-1000XM5"}},
		OnEvent: func(ev Event) {
			events = append(events, ev)
		},
	})
	require.NoError(t, err)
	require.Equal(t, StatusAnswered, res.FinalStatus)
	require.Equal(t, "为您找到 WH-1000XM5。", res.Answer)
	require.Equal(t, 2, res.TotalSteps)
	require.Equal(t, 250, res.PromptTokens)
	require.Equal(t, 55, res.CompletionTokens)
	require.Equal(t, "gpt-4o-mini", res.ModelUsed)
	require.Equal(t, 1, searchTool.callCount())
	require.Len(t, res.NewMessages, 3) // assistant(tool_call), tool, assistant(answer)
	require.Len(t, res.Spans, 3)       // llm, tool, llm
	require.Equal(t, SpanTypeTool, res.Spans[1].SpanType)
	require.Equal(t, SpanStatusOK, res.Spans[1].Status)
	require.NotEmpty(t, res.Spans[1].ArgsHash)

	var eventTypes []EventType
	for _, ev := range events {
		eventTypes = append(eventTypes, ev.Type)
	}
	require.Equal(t, []EventType{
		EventDelta, EventToolCall, EventToolResult, EventDelta, EventDelta, EventDone,
	}, eventTypes)
}

func TestRunner_RejectsIncompleteModelTurn(t *testing.T) {
	for _, finishReason := range []string{"length", "content_filter", ""} {
		t.Run("reason="+finishReason, func(t *testing.T) {
			reg := tools.NewRegistry()
			tool := &fakeReadOnlyTool{name: "search_catalog", schema: searchSchema(), roles: []string{tools.RoleCustomer}}
			require.NoError(t, reg.RegisterReadOnly(tool))
			client := &mockChatClient{configured: true, streamFn: func(_ context.Context, _ int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				events := []llm.StreamEvent{{Type: llm.StreamEventDelta, Delta: "partial"}}
				if finishReason != "" {
					events = append(events, llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: finishReason})
				} else {
					events = append(events, llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
						ID: "partial", Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"mouse"}`},
					}}})
				}
				return streamEvents(events...), nil
			}}
			var emitted []Event
			res, err := NewRunner(client, reg, config.Schema{}).Run(context.Background(), RunRequest{
				ActorRole: tools.RoleCustomer,
				OnEvent:   func(ev Event) { emitted = append(emitted, ev) },
			})
			require.Error(t, err)
			require.Equal(t, StatusError, res.FinalStatus)
			require.Empty(t, res.NewMessages)
			require.Zero(t, tool.callCount())
			require.NotEmpty(t, emitted)
			require.Equal(t, EventError, emitted[len(emitted)-1].Type)
		})
	}
}

func TestRunner_ProposalToolSuspendsImmediately(t *testing.T) {
	reg := tools.NewRegistry()
	propTool := &fakeProposalTool{
		name:   "propose_place_order",
		roles:  []string{tools.RoleCustomer},
		schema: searchSchema(),
		proposeFn: func(_ context.Context, _ tools.ToolContext, _ json.RawMessage) (*tools.ToolResult, error) {
			return &tools.ToolResult{
				Content:    "已生成下单确认卡片，请确认下单。",
				ProposalID: "prop-order-99",
				Proposal:   map[string]any{"final_price": 1899.0},
				Metadata:   map[string]any{"action_type": "place_order"},
			}, nil
		},
	}
	require.NoError(t, reg.RegisterProposal(propTool))

	client := &mockChatClient{
		configured: true,
		streamFn: func(_ context.Context, callIdx int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
			if callIdx > 0 {
				return nil, errors.New("runner MUST NOT call LLM again after ProposalTool succeeds")
			}
			return streamEvents(
				llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
					ID:       "call_prop_1",
					Type:     "function",
					Function: llm.FunctionCall{Name: "propose_place_order", Arguments: `{"query":"checkout"}`},
				}}},
				llm.StreamEvent{
					Type:         llm.StreamEventDone,
					FinishReason: "tool_calls",
					ModelUsed:    "gpt-4o-mini",
					Usage:        &llm.Usage{PromptTokens: 80, CompletionTokens: 20},
				},
			), nil
		},
	}

	runner := NewRunner(client, reg, config.Schema{})
	var proposalEvents []Event
	res, err := runner.Run(context.Background(), RunRequest{
		SessionID:   "sess-2",
		TraceID:     "trace-2",
		ActorUserID: "user-1",
		ActorRole:   tools.RoleCustomer,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: "帮我下单"}},
		OnEvent: func(ev Event) {
			if ev.Type == EventProposal {
				proposalEvents = append(proposalEvents, ev)
			}
		},
	})
	require.NoError(t, err)
	require.Equal(t, StatusPendingApproval, res.FinalStatus)
	require.Equal(t, "prop-order-99", res.ProposalID)
	require.Equal(t, map[string]any{"final_price": 1899.0}, res.Proposal)
	require.Equal(t, 1, client.callCount())
	require.Equal(t, 1, propTool.calls)
	require.Len(t, proposalEvents, 1)
	require.Equal(t, "prop-order-99", proposalEvents[0].ProposalID)
	require.Len(t, res.NewMessages, 2) // assistant(tool_calls) + paired tool result
	require.Equal(t, SpanTypeHITL, res.Spans[len(res.Spans)-1].SpanType)
	require.Equal(t, SpanStatusOK, res.Spans[len(res.Spans)-1].Status)
}

func TestRunner_SchemaValidationSelfCorrection(t *testing.T) {
	t.Run("recovers on 1st and 2nd schema self-correction", func(t *testing.T) {
		reg := tools.NewRegistry()
		ro := &fakeReadOnlyTool{
			name:   "search_catalog",
			roles:  []string{tools.RoleCustomer},
			schema: searchSchema(),
		}
		require.NoError(t, reg.RegisterReadOnly(ro))

		client := &mockChatClient{
			configured: true,
			streamFn: func(_ context.Context, callIdx int, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				switch callIdx {
				case 0:
					// 1st failure: missing required "query" and wrong type for "limit".
					return streamEvents(
						llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
							ID:       "call_bad_1",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"limit":"ten"}`},
						}}},
						llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
					), nil
				case 1:
					// Verify validation feedback reached LLM; send 2nd bad call (limit out of range).
					last := req.Messages[len(req.Messages)-1]
					require.Equal(t, llm.RoleTool, last.Role)
					require.Contains(t, last.Content, "schema_validation_error")
					return streamEvents(
						llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
							ID:       "call_bad_2",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"mouse","limit":99}`},
						}}},
						llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
					), nil
				case 2:
					// 3rd attempt (within max 2 retries): valid args!
					last := req.Messages[len(req.Messages)-1]
					require.Equal(t, llm.RoleTool, last.Role)
					require.Contains(t, last.Content, "schema_validation_error")
					return streamEvents(
						llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
							ID:       "call_good_3",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"mouse","limit":5}`},
						}}},
						llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
					), nil
				case 3:
					return streamEvents(
						llm.StreamEvent{Type: llm.StreamEventDelta, Delta: "已纠正参数并完成搜索。"},
						llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "stop"},
					), nil
				default:
					return nil, errors.New("unexpected call")
				}
			},
		}

		runner := NewRunner(client, reg, config.Schema{})
		res, err := runner.Run(context.Background(), RunRequest{
			ActorUserID: "u-1",
			ActorRole:   tools.RoleCustomer,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: "搜鼠标"}},
		})
		require.NoError(t, err)
		require.Equal(t, StatusAnswered, res.FinalStatus)
		require.Equal(t, 1, ro.callCount())

		var retrySpans int
		for _, sp := range res.Spans {
			if sp.Status == SpanStatusSchemaRetry {
				retrySpans++
			}
		}
		require.Equal(t, 2, retrySpans)
	})

	t.Run("intercepts when exceeding AgentMaxSchemaRetries", func(t *testing.T) {
		reg := tools.NewRegistry()
		ro := &fakeReadOnlyTool{
			name:   "search_catalog",
			roles:  []string{tools.RoleCustomer},
			schema: searchSchema(),
		}
		require.NoError(t, reg.RegisterReadOnly(ro))

		client := &mockChatClient{
			configured: true,
			streamFn: func(_ context.Context, callIdx int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				return streamEvents(
					llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
						ID:       makeToolCallID(callIdx+1, 0),
						Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"limit":999}`},
					}}},
					llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
				), nil
			},
		}

		runner := NewRunner(client, reg, config.Schema{AgentMaxSchemaRetries: 2})
		res, err := runner.Run(context.Background(), RunRequest{
			ActorUserID: "u-1",
			ActorRole:   tools.RoleCustomer,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: "搜耳机"}},
		})
		require.NoError(t, err)
		require.Equal(t, StatusError, res.FinalStatus)
		require.Contains(t, res.ErrorMessage, "search_catalog")
		require.Equal(t, 0, ro.callCount())
		require.Equal(t, 3, client.callCount()) // 2 schema_retry + 3rd exceeded
		lastSpan := res.Spans[len(res.Spans)-1]
		require.Equal(t, SpanTypeGuard, lastSpan.SpanType)
		require.Equal(t, SpanStatusError, lastSpan.Status)
	})
}

func TestRunner_LoopBreakerEquivalentJSON(t *testing.T) {
	reg := tools.NewRegistry()
	bundleTool := &fakeReadOnlyTool{
		name:   "compute_bundle",
		roles:  []string{tools.RoleCustomer},
		schema: bundleSchema(),
	}
	require.NoError(t, reg.RegisterReadOnly(bundleTool))

	client := &mockChatClient{
		configured: true,
		streamFn: func(_ context.Context, callIdx int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
			args := `{"b": 1, "a": 2, "nested": {"y": true, "x": "hi"}}`
			if callIdx == 1 {
				// Different key order & whitespace, semantically identical JSON!
				args = `{"nested":{"x":"hi","y":true},"a":2,"b":1}`
			}
			return streamEvents(
				llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
					ID:       makeToolCallID(callIdx+1, 0),
					Function: llm.FunctionCall{Name: "compute_bundle", Arguments: args},
				}}},
				llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
			), nil
		},
	}

	runner := NewRunner(client, reg, config.Schema{})
	res, err := runner.Run(context.Background(), RunRequest{
		ActorUserID: "u-1",
		ActorRole:   tools.RoleCustomer,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: "凑单"}},
	})
	require.NoError(t, err)
	require.Equal(t, StatusBlocked, res.FinalStatus)
	require.Contains(t, res.Answer, "compute_bundle")
	require.Equal(t, 1, bundleTool.callCount()) // 2nd equivalent call blocked before execution

	lastSpan := res.Spans[len(res.Spans)-1]
	require.Equal(t, SpanTypeGuard, lastSpan.SpanType)
	require.Equal(t, SpanStatusLoopBroken, lastSpan.Status)
	require.Equal(t, CanonicalArgsHash(json.RawMessage(`{"a":2,"b":1,"nested":{"x":"hi","y":true}}`)), lastSpan.ArgsHash)
}

func TestRunner_MaxStepsTruncation(t *testing.T) {
	reg := tools.NewRegistry()
	ro := &fakeReadOnlyTool{
		name:   "search_catalog",
		roles:  []string{tools.RoleCustomer},
		schema: searchSchema(),
	}
	require.NoError(t, reg.RegisterReadOnly(ro))

	client := &mockChatClient{
		configured: true,
		streamFn: func(_ context.Context, callIdx int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
			// Distinct query per step so loop breaker does not trigger.
			args, _ := json.Marshal(map[string]any{"query": "item-" + string(rune('a'+callIdx))})
			return streamEvents(
				llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
					ID:       makeToolCallID(callIdx+1, 0),
					Function: llm.FunctionCall{Name: "search_catalog", Arguments: string(args)},
				}}},
				llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
			), nil
		},
	}

	runner := NewRunner(client, reg, config.Schema{AgentMaxSteps: 3})
	res, err := runner.Run(context.Background(), RunRequest{
		ActorUserID: "u-1",
		ActorRole:   tools.RoleCustomer,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: "一直找"}},
	})
	require.NoError(t, err)
	require.Equal(t, StatusMaxSteps, res.FinalStatus)
	require.Equal(t, 3, res.TotalSteps)
	require.Equal(t, 3, ro.callCount())
	require.Equal(t, 3, client.callCount())
	lastSpan := res.Spans[len(res.Spans)-1]
	require.Equal(t, SpanTypeGuard, lastSpan.SpanType)
	require.Equal(t, "max_steps", lastSpan.Name)
}

func TestRunner_AdminRoleZeroToolsAndGuard(t *testing.T) {
	reg := tools.NewRegistry()
	ro := &fakeReadOnlyTool{
		name:   "search_catalog",
		roles:  []string{tools.RoleCustomer, tools.RoleAdmin},
		schema: searchSchema(),
	}
	require.NoError(t, reg.RegisterReadOnly(ro))

	client := &mockChatClient{
		configured: true,
		streamFn: func(_ context.Context, callIdx int, req llm.ChatRequest) (<-chan llm.StreamEvent, error) {
			// Admin MUST receive 0 tools on every LLM call.
			require.Empty(t, req.Tools)
			if callIdx == 0 {
				// Simulate a hallucinated tool call by the LLM despite empty Tools.
				return streamEvents(
					llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
						ID:       "call_admin_hallucinated",
						Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"secret"}`},
					}}},
					llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
				), nil
			}
			last := req.Messages[len(req.Messages)-1]
			require.Equal(t, llm.RoleTool, last.Role)
			require.Contains(t, last.Content, "permission_denied")
			return streamEvents(
				llm.StreamEvent{Type: llm.StreamEventDelta, Delta: "管理员后台无聊天工具可用。"},
				llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "stop"},
			), nil
		},
	}

	runner := NewRunner(client, reg, config.Schema{})
	res, err := runner.Run(context.Background(), RunRequest{
		ActorUserID: "admin-1",
		ActorRole:   tools.RoleAdmin,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: "查商品"}},
	})
	require.NoError(t, err)
	require.Equal(t, StatusAnswered, res.FinalStatus)
	require.Equal(t, 0, ro.callCount())

	var foundGuard bool
	for _, sp := range res.Spans {
		if sp.SpanType == SpanTypeGuard && sp.Name == "search_catalog" && sp.Status == SpanStatusError {
			foundGuard = true
		}
	}
	require.True(t, foundGuard)
}

func TestRunner_ContextCancellation(t *testing.T) {
	t.Run("already canceled context", func(t *testing.T) {
		reg := tools.NewRegistry()
		client := &mockChatClient{
			configured: true,
			streamFn: func(_ context.Context, _ int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				t.Fatal("StreamChat must not be called when ctx is already canceled")
				return nil, nil
			},
		}
		runner := NewRunner(client, reg, config.Schema{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		res, err := runner.Run(ctx, RunRequest{
			ActorUserID: "u-1",
			ActorRole:   tools.RoleCustomer,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, res)
		require.Equal(t, StatusError, res.FinalStatus)
	})

	t.Run("canceled mid-stream", func(t *testing.T) {
		reg := tools.NewRegistry()
		ctx, cancel := context.WithCancel(context.Background())

		client := &mockChatClient{
			configured: true,
			streamFn: func(sctx context.Context, _ int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				ch := make(chan llm.StreamEvent, 2)
				go func() {
					defer close(ch)
					ch <- llm.StreamEvent{Type: llm.StreamEventDelta, Delta: "部分"}
					cancel()
					<-sctx.Done()
				}()
				return ch, nil
			},
		}

		runner := NewRunner(client, reg, config.Schema{})
		res, err := runner.Run(ctx, RunRequest{
			ActorUserID: "u-1",
			ActorRole:   tools.RoleCustomer,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: "hi"}},
		})
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, res)
		require.Equal(t, StatusError, res.FinalStatus)
	})

	t.Run("canceled during tool execution", func(t *testing.T) {
		reg := tools.NewRegistry()
		ctx, cancel := context.WithCancel(context.Background())
		ro := &fakeReadOnlyTool{
			name:   "search_catalog",
			roles:  []string{tools.RoleCustomer},
			schema: searchSchema(),
			execFn: func(tctx context.Context, _ tools.ToolContext, _ json.RawMessage) (*tools.ToolResult, error) {
				cancel()
				return nil, tctx.Err()
			},
		}
		require.NoError(t, reg.RegisterReadOnly(ro))

		client := &mockChatClient{
			configured: true,
			streamFn: func(_ context.Context, _ int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				return streamEvents(
					llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
						ID:       "call_1",
						Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"tv"}`},
					}}},
					llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
				), nil
			},
		}

		runner := NewRunner(client, reg, config.Schema{})
		res, err := runner.Run(ctx, RunRequest{
			ActorUserID: "u-1",
			ActorRole:   tools.RoleCustomer,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: "搜电视"}},
		})
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, res)
		require.Equal(t, StatusError, res.FinalStatus)
		requireToolCallPairing(t, res.NewMessages)
	})
}

// requireToolCallPairing asserts every assistant message with ToolCalls is
// immediately followed by 1:1 matching role=tool messages in order.
func requireToolCallPairing(t *testing.T, msgs []llm.Message) {
	t.Helper()
	for i := 0; i < len(msgs); i++ {
		msg := msgs[i]
		if msg.Role != llm.RoleAssistant || len(msg.ToolCalls) == 0 {
			continue
		}
		require.LessOrEqual(t, i+len(msg.ToolCalls), len(msgs), "assistant tool_calls at msg[%d] missing paired tool responses", i)
		for j, tc := range msg.ToolCalls {
			toolMsg := msgs[i+1+j]
			require.Equal(t, llm.RoleTool, toolMsg.Role, "expected role=tool after assistant tool_calls at msg[%d]", i)
			require.Equal(t, tc.ID, toolMsg.ToolCallID, "tool_call_id mismatch at msg[%d]", i+1+j)
		}
		i += len(msg.ToolCalls)
	}
}

func TestRunner_EarlyTerminationToolCallPairing(t *testing.T) {
	t.Run("breakLoop with trailing tool calls preserves 1:1 pairing", func(t *testing.T) {
		reg := tools.NewRegistry()
		ro := &fakeReadOnlyTool{
			name:   "search_catalog",
			roles:  []string{tools.RoleCustomer},
			schema: searchSchema(),
		}
		require.NoError(t, reg.RegisterReadOnly(ro))

		client := &mockChatClient{
			configured: true,
			streamFn: func(_ context.Context, callIdx int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				if callIdx == 0 {
					return streamEvents(
						llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
							ID:       "call_step1",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"mouse","limit":5}`},
						}}},
						llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
					), nil
				}
				return streamEvents(
					llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{
						{
							ID:       "call_step2_repeat",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"limit":5,"query":"mouse"}`},
						},
						{
							ID:       "call_step2_trailing",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"keyboard"}`},
						},
					}},
					llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
				), nil
			},
		}

		runner := NewRunner(client, reg, config.Schema{})
		res, err := runner.Run(context.Background(), RunRequest{
			ActorUserID: "u-1",
			ActorRole:   tools.RoleCustomer,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: "搜外设"}},
		})
		require.NoError(t, err)
		require.Equal(t, StatusBlocked, res.FinalStatus)
		require.Equal(t, 1, ro.callCount())
		requireToolCallPairing(t, res.NewMessages)
		require.Len(t, res.NewMessages, 5) // step1: asst+tool, step2: asst+2*tool
	})

	t.Run("schema_retry_limit_exceeded with trailing tool calls preserves 1:1 pairing", func(t *testing.T) {
		reg := tools.NewRegistry()
		ro := &fakeReadOnlyTool{
			name:   "search_catalog",
			roles:  []string{tools.RoleCustomer},
			schema: searchSchema(),
		}
		require.NoError(t, reg.RegisterReadOnly(ro))

		client := &mockChatClient{
			configured: true,
			streamFn: func(_ context.Context, callIdx int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				if callIdx < 2 {
					return streamEvents(
						llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{{
							ID:       makeToolCallID(callIdx+1, 0),
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"limit":999}`},
						}}},
						llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
					), nil
				}
				return streamEvents(
					llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{
						{
							ID:       "call_exceed_0",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"limit":999}`},
						},
						{
							ID:       "call_exceed_trailing",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"mouse"}`},
						},
					}},
					llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
				), nil
			},
		}

		runner := NewRunner(client, reg, config.Schema{AgentMaxSchemaRetries: 2})
		res, err := runner.Run(context.Background(), RunRequest{
			ActorUserID: "u-1",
			ActorRole:   tools.RoleCustomer,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: "搜耳机"}},
		})
		require.NoError(t, err)
		require.Equal(t, StatusError, res.FinalStatus)
		require.Equal(t, 0, ro.callCount())
		requireToolCallPairing(t, res.NewMessages)
		require.Len(t, res.NewMessages, 7) // step1:2, step2:2, step3:asst+2*tool
	})

	t.Run("ProposalTool with trailing tool calls skips trailing and preserves 1:1 pairing", func(t *testing.T) {
		reg := tools.NewRegistry()
		ro := &fakeReadOnlyTool{
			name:   "search_catalog",
			roles:  []string{tools.RoleCustomer},
			schema: searchSchema(),
		}
		prop := &fakeProposalTool{
			name:   "propose_place_order",
			roles:  []string{tools.RoleCustomer},
			schema: searchSchema(),
			proposeFn: func(_ context.Context, _ tools.ToolContext, _ json.RawMessage) (*tools.ToolResult, error) {
				return &tools.ToolResult{
					Content:    "已生成下单提案",
					ProposalID: "prop-paired-1",
				}, nil
			},
		}
		require.NoError(t, reg.RegisterReadOnly(ro))
		require.NoError(t, reg.RegisterProposal(prop))

		client := &mockChatClient{
			configured: true,
			streamFn: func(_ context.Context, _ int, _ llm.ChatRequest) (<-chan llm.StreamEvent, error) {
				return streamEvents(
					llm.StreamEvent{Type: llm.StreamEventToolCall, ToolCalls: []llm.ToolCall{
						{
							ID:       "call_prop_first",
							Function: llm.FunctionCall{Name: "propose_place_order", Arguments: `{"query":"checkout"}`},
						},
						{
							ID:       "call_ro_trailing",
							Function: llm.FunctionCall{Name: "search_catalog", Arguments: `{"query":"extra"}`},
						},
					}},
					llm.StreamEvent{Type: llm.StreamEventDone, FinishReason: "tool_calls"},
				), nil
			},
		}

		runner := NewRunner(client, reg, config.Schema{})
		res, err := runner.Run(context.Background(), RunRequest{
			ActorUserID: "u-1",
			ActorRole:   tools.RoleCustomer,
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: "下单"}},
		})
		require.NoError(t, err)
		require.Equal(t, StatusPendingApproval, res.FinalStatus)
		require.Equal(t, "prop-paired-1", res.ProposalID)
		require.Equal(t, 1, prop.calls)
		require.Equal(t, 0, ro.callCount())
		requireToolCallPairing(t, res.NewMessages)
		require.Len(t, res.NewMessages, 3) // assistant(2 calls) + proposal tool msg + skipped trailing tool msg
	})
}
