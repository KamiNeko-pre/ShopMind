package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"goshop/internal/agent/tools"
	"goshop/pkg/config"
	"goshop/pkg/llm"
)

// Runner executes a bounded, schema-validated, loop-protected agent turn.
type Runner struct {
	llm      llm.ChatClient
	registry *tools.Registry
	cfg      config.Schema
}

// NewRunner constructs a Runner backed by llmClient, registry, and cfg
// (normalized via config.WithAgentDefaults).
func NewRunner(llmClient llm.ChatClient, registry *tools.Registry, cfg config.Schema) *Runner {
	resolved := config.WithAgentDefaults(&cfg)
	if registry == nil {
		registry = tools.NewRegistry()
	}
	return &Runner{
		llm:      llmClient,
		registry: registry,
		cfg:      resolved,
	}
}

// Run executes the bounded agent loop for a single user turn.
func (r *Runner) Run(ctx context.Context, req RunRequest) (*RunResult, error) {
	if r == nil || r.llm == nil || !r.llm.Configured() {
		return nil, llm.ErrLLMNotConfigured
	}
	if err := ctx.Err(); err != nil {
		return &RunResult{
			FinalStatus:  StatusError,
			ErrorMessage: err.Error(),
		}, err
	}

	runStart := time.Now()
	result := &RunResult{
		NewMessages: make([]llm.Message, 0, 8),
		Spans:       make([]SpanRecord, 0, 8),
	}

	emit := func(ev Event) {
		if req.OnEvent != nil {
			req.OnEvent(ev)
		}
	}

	messages := make([]llm.Message, len(req.Messages))
	copy(messages, req.Messages)

	toolDefs := r.registry.ToolsForRole(req.ActorRole)
	schemaRetries := make(map[string]int)
	var lastRepeatKey string
	var repeatCount int

	for step := 1; step <= r.cfg.AgentMaxSteps; step++ {
		if err := ctx.Err(); err != nil {
			return finishWithCtxError(result, runStart, emit, err)
		}

		result.TotalSteps = step
		llmResp, llmLatency, err := r.invokeLLM(ctx, step, messages, toolDefs, req, emit)
		if err == nil && (llmResp.FinishReason == "length" || llmResp.FinishReason == "content_filter") {
			err = fmt.Errorf("模型未生成完整回复（%s）", llmResp.FinishReason)
		}
		if err != nil {
			result.Spans = append(result.Spans, SpanRecord{
				StepNo:    step,
				SpanType:  SpanTypeLLM,
				Name:      "chat_completion",
				Status:    SpanStatusError,
				LatencyMS: llmLatency,
				Detail: map[string]any{
					"error": err.Error(),
				},
			})
			if ctx.Err() != nil {
				return finishWithCtxError(result, runStart, emit, ctx.Err())
			}
			result.FinalStatus = StatusError
			result.ErrorMessage = err.Error()
			result.LatencyMS = time.Since(runStart).Milliseconds()
			emit(Event{
				Type:        EventError,
				StepNo:      step,
				FinalStatus: StatusError,
				Error:       err.Error(),
			})
			return result, err
		}

		result.PromptTokens += llmResp.Usage.PromptTokens
		result.CompletionTokens += llmResp.Usage.CompletionTokens
		if llmResp.ModelUsed != "" {
			result.ModelUsed = llmResp.ModelUsed
		}

		llmSpanStatus := SpanStatusOK
		if llmResp.FailoverUsed {
			llmSpanStatus = SpanStatusFallback
		}
		result.Spans = append(result.Spans, SpanRecord{
			StepNo:    step,
			SpanType:  SpanTypeLLM,
			Name:      "chat_completion",
			Status:    llmSpanStatus,
			LatencyMS: llmLatency,
			TokensIn:  llmResp.Usage.PromptTokens,
			TokensOut: llmResp.Usage.CompletionTokens,
			Detail: map[string]any{
				"used_provider":       llmResp.UsedProvider,
				"model_used":          llmResp.ModelUsed,
				"failover_used":       llmResp.FailoverUsed,
				"failover_latency_ms": llmResp.FailoverLatencyMS,
				"tool_calls":          len(llmResp.ToolCalls),
			},
		})

		if len(llmResp.ToolCalls) == 0 {
			assistantMsg := llm.Message{
				Role:    llm.RoleAssistant,
				Content: llmResp.Content,
			}
			messages = append(messages, assistantMsg)
			result.NewMessages = append(result.NewMessages, assistantMsg)
			result.FinalStatus = StatusAnswered
			result.Answer = llmResp.Content
			result.LatencyMS = time.Since(runStart).Milliseconds()
			emit(Event{
				Type:        EventDone,
				StepNo:      step,
				FinalStatus: StatusAnswered,
				Content:     llmResp.Content,
			})
			return result, nil
		}

		assistantMsg := llm.Message{
			Role:      llm.RoleAssistant,
			Content:   llmResp.Content,
			ToolCalls: llmResp.ToolCalls,
		}
		messages = append(messages, assistantMsg)
		result.NewMessages = append(result.NewMessages, assistantMsg)

		for tcIdx, tc := range llmResp.ToolCalls {
			if err := ctx.Err(); err != nil {
				appendSkippedToolResponses(result, llmResp.ToolCalls[tcIdx:], "context_canceled", err.Error())
				return finishWithCtxError(result, runStart, emit, err)
			}

			toolName := strings.TrimSpace(tc.Function.Name)
			rawArgs := json.RawMessage(tc.Function.Arguments)
			guardStart := time.Now()
			argsHash := CanonicalArgsHash(rawArgs)

			// 1. Role permission check.
			tool, authErr := r.registry.AuthorizeForRole(req.ActorRole, toolName)
			if authErr != nil {
				result.GuardOverheadMS += float64(time.Since(guardStart).Microseconds()) / 1000.0
				result.Spans = append(result.Spans, SpanRecord{
					StepNo:   step,
					SpanType: SpanTypeGuard,
					Name:     toolName,
					ArgsHash: argsHash,
					Status:   SpanStatusError,
					Detail: map[string]any{
						"reason": authErr.Error(),
						"role":   req.ActorRole,
					},
				})

				repeatKey := toolName + ":" + argsHash
				if repeatKey == lastRepeatKey {
					repeatCount++
				} else {
					lastRepeatKey = repeatKey
					repeatCount = 1
				}
				if repeatCount >= r.cfg.AgentRepeatToolLimit {
					return r.breakLoop(result, runStart, step, toolName, argsHash, repeatCount, llmResp.ToolCalls[tcIdx:], emit)
				}

				toolMsg := llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: tc.ID,
					Name:       toolName,
					Content:    formatToolErrorPayload("permission_denied", authErr.Error()),
				}
				messages = append(messages, toolMsg)
				result.NewMessages = append(result.NewMessages, toolMsg)
				continue
			}

			// 2. Pre-compiled JSON Schema validation & self-correction retry cap.
			if valErr := r.registry.ValidateArgs(toolName, rawArgs); valErr != nil {
				result.GuardOverheadMS += float64(time.Since(guardStart).Microseconds()) / 1000.0
				schemaRetries[toolName]++
				attempt := schemaRetries[toolName]
				if attempt > r.cfg.AgentMaxSchemaRetries {
					result.Spans = append(result.Spans, SpanRecord{
						StepNo:   step,
						SpanType: SpanTypeGuard,
						Name:     toolName,
						ArgsHash: argsHash,
						Status:   SpanStatusError,
						Detail: map[string]any{
							"reason":      "schema_retry_limit_exceeded",
							"attempts":    attempt,
							"max_retries": r.cfg.AgentMaxSchemaRetries,
							"error":       valErr.Error(),
						},
					})
					msg := fmt.Sprintf("工具 %s 参数连续校验失败超过上限（%d 次）：%s", toolName, r.cfg.AgentMaxSchemaRetries, valErr.Error())
					appendSkippedToolResponses(result, llmResp.ToolCalls[tcIdx:], "schema_retry_limit_exceeded", msg)
					result.FinalStatus = StatusError
					result.ErrorMessage = msg
					result.Answer = msg
					result.LatencyMS = time.Since(runStart).Milliseconds()
					emit(Event{
						Type:        EventError,
						StepNo:      step,
						ToolCallID:  tc.ID,
						ToolName:    toolName,
						ArgsHash:    argsHash,
						FinalStatus: StatusError,
						Error:       msg,
					})
					return result, nil
				}

				result.Spans = append(result.Spans, SpanRecord{
					StepNo:   step,
					SpanType: SpanTypeGuard,
					Name:     toolName,
					ArgsHash: argsHash,
					Status:   SpanStatusSchemaRetry,
					Detail: map[string]any{
						"attempt":     attempt,
						"max_retries": r.cfg.AgentMaxSchemaRetries,
						"error":       valErr.Error(),
					},
				})
				toolMsg := llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: tc.ID,
					Name:       toolName,
					Content:    formatToolErrorPayload("schema_validation_error", valErr.Error()),
				}
				messages = append(messages, toolMsg)
				result.NewMessages = append(result.NewMessages, toolMsg)
				continue
			}

			// 3. Consecutive repeat-tool loop breaker.
			repeatKey := toolName + ":" + argsHash
			if repeatKey == lastRepeatKey {
				repeatCount++
			} else {
				lastRepeatKey = repeatKey
				repeatCount = 1
			}
			if repeatCount >= r.cfg.AgentRepeatToolLimit {
				result.GuardOverheadMS += float64(time.Since(guardStart).Microseconds()) / 1000.0
				return r.breakLoop(result, runStart, step, toolName, argsHash, repeatCount, llmResp.ToolCalls[tcIdx:], emit)
			}
			result.GuardOverheadMS += float64(time.Since(guardStart).Microseconds()) / 1000.0

			// 4. Physically isolated dispatch: ReadOnlyTool vs ProposalTool.
			emit(Event{
				Type:       EventToolCall,
				StepNo:     step,
				ToolCallID: tc.ID,
				ToolName:   toolName,
				ArgsHash:   argsHash,
			})

			tctx := tools.ToolContext{
				ActorUserID:   req.ActorUserID,
				ActorRole:     req.ActorRole,
				SessionID:     req.SessionID,
				TraceID:       req.TraceID,
				ActiveOrderID: req.ActiveOrderID,
			}

			switch typed := tool.(type) {
			case tools.ReadOnlyTool:
				tStart := time.Now()
				res, execErr := typed.Execute(ctx, tctx, rawArgs)
				tLatency := time.Since(tStart).Milliseconds()
				if execErr != nil {
					result.Spans = append(result.Spans, SpanRecord{
						StepNo:    step,
						SpanType:  SpanTypeTool,
						Name:      toolName,
						ArgsHash:  argsHash,
						Status:    SpanStatusError,
						LatencyMS: tLatency,
						Detail: map[string]any{
							"error": execErr.Error(),
						},
					})
					if ctx.Err() != nil {
						appendSkippedToolResponses(result, llmResp.ToolCalls[tcIdx:], "context_canceled", ctx.Err().Error())
						return finishWithCtxError(result, runStart, emit, ctx.Err())
					}
					errContent := formatToolErrorPayload("tool_execution_error", execErr.Error())
					emit(Event{
						Type:       EventToolResult,
						StepNo:     step,
						ToolCallID: tc.ID,
						ToolName:   toolName,
						ArgsHash:   argsHash,
						Content:    errContent,
						Error:      execErr.Error(),
					})
					toolMsg := llm.Message{
						Role:       llm.RoleTool,
						ToolCallID: tc.ID,
						Name:       toolName,
						Content:    errContent,
					}
					messages = append(messages, toolMsg)
					result.NewMessages = append(result.NewMessages, toolMsg)
					continue
				}

				if res == nil {
					res = &tools.ToolResult{}
				}
				result.Spans = append(result.Spans, SpanRecord{
					StepNo:    step,
					SpanType:  SpanTypeTool,
					Name:      toolName,
					ArgsHash:  argsHash,
					Status:    SpanStatusOK,
					LatencyMS: tLatency,
					Detail: map[string]any{
						"untrusted": res.Untrusted,
						"metadata":  res.Metadata,
					},
				})
				emit(Event{
					Type:       EventToolResult,
					StepNo:     step,
					ToolCallID: tc.ID,
					ToolName:   toolName,
					ArgsHash:   argsHash,
					Content:    res.Content,
					Metadata:   res.Metadata,
					Untrusted:  res.Untrusted,
				})
				toolMsg := llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: tc.ID,
					Name:       toolName,
					Content:    res.Content,
				}
				messages = append(messages, toolMsg)
				result.NewMessages = append(result.NewMessages, toolMsg)

			case tools.ProposalTool:
				tStart := time.Now()
				res, propErr := typed.Propose(ctx, tctx, rawArgs)
				propDur := time.Since(tStart)
				tLatency := propDur.Milliseconds()
				result.GuardOverheadMS += float64(propDur.Microseconds()) / 1000.0
				if propErr != nil {
					result.Spans = append(result.Spans, SpanRecord{
						StepNo:    step,
						SpanType:  SpanTypeHITL,
						Name:      toolName,
						ArgsHash:  argsHash,
						Status:    SpanStatusError,
						LatencyMS: tLatency,
						Detail: map[string]any{
							"error": propErr.Error(),
						},
					})
					if ctx.Err() != nil {
						appendSkippedToolResponses(result, llmResp.ToolCalls[tcIdx:], "context_canceled", ctx.Err().Error())
						return finishWithCtxError(result, runStart, emit, ctx.Err())
					}
					errContent := formatToolErrorPayload("proposal_error", propErr.Error())
					emit(Event{
						Type:       EventToolResult,
						StepNo:     step,
						ToolCallID: tc.ID,
						ToolName:   toolName,
						ArgsHash:   argsHash,
						Content:    errContent,
						Error:      propErr.Error(),
					})
					toolMsg := llm.Message{
						Role:       llm.RoleTool,
						ToolCallID: tc.ID,
						Name:       toolName,
						Content:    errContent,
					}
					messages = append(messages, toolMsg)
					result.NewMessages = append(result.NewMessages, toolMsg)
					continue
				}

				if res == nil || strings.TrimSpace(res.ProposalID) == "" {
					errMsg := fmt.Sprintf("proposal tool %q returned empty proposal_id", toolName)
					result.Spans = append(result.Spans, SpanRecord{
						StepNo:    step,
						SpanType:  SpanTypeHITL,
						Name:      toolName,
						ArgsHash:  argsHash,
						Status:    SpanStatusError,
						LatencyMS: tLatency,
						Detail: map[string]any{
							"error": errMsg,
						},
					})
					errContent := formatToolErrorPayload("proposal_error", errMsg)
					toolMsg := llm.Message{
						Role:       llm.RoleTool,
						ToolCallID: tc.ID,
						Name:       toolName,
						Content:    errContent,
					}
					messages = append(messages, toolMsg)
					result.NewMessages = append(result.NewMessages, toolMsg)
					continue
				}

				result.Spans = append(result.Spans, SpanRecord{
					StepNo:    step,
					SpanType:  SpanTypeHITL,
					Name:      toolName,
					ArgsHash:  argsHash,
					Status:    SpanStatusOK,
					LatencyMS: tLatency,
					Detail: map[string]any{
						"proposal_id": res.ProposalID,
						"metadata":    res.Metadata,
					},
				})
				toolMsg := llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: tc.ID,
					Name:       toolName,
					Content:    res.Content,
				}
				result.NewMessages = append(result.NewMessages, toolMsg)
				appendSkippedToolResponses(
					result,
					llmResp.ToolCalls[tcIdx+1:],
					"suspended_pending_approval",
					"skipped because an earlier proposal tool suspended the turn for approval",
				)

				emit(Event{
					Type:        EventProposal,
					StepNo:      step,
					ToolCallID:  tc.ID,
					ToolName:    toolName,
					ArgsHash:    argsHash,
					Content:     res.Content,
					ProposalID:  res.ProposalID,
					Proposal:    res.Proposal,
					Metadata:    res.Metadata,
					FinalStatus: StatusPendingApproval,
				})

				result.FinalStatus = StatusPendingApproval
				result.ProposalID = res.ProposalID
				result.Proposal = res.Proposal
				if strings.TrimSpace(res.Content) != "" {
					result.Answer = res.Content
				} else {
					result.Answer = llmResp.Content
				}
				result.LatencyMS = time.Since(runStart).Milliseconds()
				return result, nil

			default:
				errMsg := fmt.Sprintf("tool %q implements neither ReadOnlyTool nor ProposalTool", toolName)
				result.Spans = append(result.Spans, SpanRecord{
					StepNo:   step,
					SpanType: SpanTypeGuard,
					Name:     toolName,
					ArgsHash: argsHash,
					Status:   SpanStatusError,
					Detail: map[string]any{
						"error": errMsg,
					},
				})
				toolMsg := llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: tc.ID,
					Name:       toolName,
					Content:    formatToolErrorPayload("unsupported_tool", errMsg),
				}
				messages = append(messages, toolMsg)
				result.NewMessages = append(result.NewMessages, toolMsg)
			}
		}
	}

	maxStepsMsg := fmt.Sprintf("已达到单轮最大执行步数上限（%d 步），已停止继续调用工具。请精简需求后重试。", r.cfg.AgentMaxSteps)
	result.Spans = append(result.Spans, SpanRecord{
		StepNo:   r.cfg.AgentMaxSteps,
		SpanType: SpanTypeGuard,
		Name:     "max_steps",
		Status:   SpanStatusError,
		Detail: map[string]any{
			"max_steps": r.cfg.AgentMaxSteps,
		},
	})
	result.FinalStatus = StatusMaxSteps
	result.Answer = maxStepsMsg
	result.LatencyMS = time.Since(runStart).Milliseconds()
	emit(Event{
		Type:        EventDone,
		StepNo:      r.cfg.AgentMaxSteps,
		FinalStatus: StatusMaxSteps,
		Content:     maxStepsMsg,
	})
	return result, nil
}

func (r *Runner) breakLoop(
	result *RunResult,
	runStart time.Time,
	step int,
	toolName string,
	argsHash string,
	repeatCount int,
	remainingCalls []llm.ToolCall,
	emit func(Event),
) (*RunResult, error) {
	msg := fmt.Sprintf("检测到工具 %s 使用相同参数连续重复调用 %d 次，已触发防循环熔断并终止本轮执行。", toolName, repeatCount)
	appendSkippedToolResponses(result, remainingCalls, "loop_broken", msg)
	result.Spans = append(result.Spans, SpanRecord{
		StepNo:   step,
		SpanType: SpanTypeGuard,
		Name:     toolName,
		ArgsHash: argsHash,
		Status:   SpanStatusLoopBroken,
		Detail: map[string]any{
			"repeat_count": repeatCount,
			"repeat_limit": r.cfg.AgentRepeatToolLimit,
		},
	})
	result.FinalStatus = StatusBlocked
	result.Answer = msg
	result.LatencyMS = time.Since(runStart).Milliseconds()
	emit(Event{
		Type:        EventDone,
		StepNo:      step,
		ToolName:    toolName,
		ArgsHash:    argsHash,
		FinalStatus: StatusBlocked,
		Content:     msg,
	})
	return result, nil
}

func appendSkippedToolResponses(result *RunResult, remaining []llm.ToolCall, reasonCode, reasonMsg string) {
	if len(remaining) == 0 {
		return
	}
	payload := formatToolErrorPayload(reasonCode, reasonMsg)
	for _, tc := range remaining {
		result.NewMessages = append(result.NewMessages, llm.Message{
			Role:       llm.RoleTool,
			ToolCallID: tc.ID,
			Name:       strings.TrimSpace(tc.Function.Name),
			Content:    payload,
		})
	}
}

func (r *Runner) invokeLLM(
	ctx context.Context,
	stepNo int,
	messages []llm.Message,
	toolDefs []llm.ToolDefinition,
	req RunRequest,
	emit func(Event),
) (*llm.ChatResponse, int64, error) {
	chatReq := llm.ChatRequest{
		Model:       req.Model,
		Messages:    messages,
		Tools:       toolDefs,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	}

	start := time.Now()
	ch, err := r.llm.StreamChat(ctx, chatReq)
	if err != nil {
		return nil, time.Since(start).Milliseconds(), err
	}
	if ch == nil {
		resp, compErr := r.llm.CompleteChat(ctx, chatReq)
		return resp, time.Since(start).Milliseconds(), compErr
	}

	var (
		contentBuf        strings.Builder
		accToolCalls      []llm.ToolCall
		indexToSlot       = make(map[int]int)
		usage             llm.Usage
		usedProvider      string
		modelUsed         string
		failoverUsed      bool
		failoverLatencyMS int64
		finishReason      string
		sawDone           bool
	)

	for ev := range ch {
		if ev.UsedProvider != "" {
			usedProvider = ev.UsedProvider
		}
		if ev.ModelUsed != "" {
			modelUsed = ev.ModelUsed
		}
		if ev.FailoverUsed {
			failoverUsed = true
		}
		if ev.FailoverLatencyMS > 0 {
			failoverLatencyMS = ev.FailoverLatencyMS
		}
		if ev.FinishReason != "" {
			finishReason = ev.FinishReason
		}
		if ev.Usage != nil {
			usage = *ev.Usage
		}

		switch ev.Type {
		case llm.StreamEventDelta:
			if ev.Delta != "" {
				contentBuf.WriteString(ev.Delta)
				emit(Event{
					Type:   EventDelta,
					StepNo: stepNo,
					Delta:  ev.Delta,
				})
			}
		case llm.StreamEventToolCall:
			accToolCalls = mergeToolCallDeltas(accToolCalls, indexToSlot, ev.ToolCalls)
		case llm.StreamEventUsage:
			// Usage already captured above.
		case llm.StreamEventDone:
			sawDone = true
		case llm.StreamEventError:
			streamErr := ev.Err
			if streamErr == nil {
				streamErr = errors.New("llm stream error")
			}
			return nil, time.Since(start).Milliseconds(), streamErr
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, time.Since(start).Milliseconds(), err
	}
	if !sawDone {
		return nil, time.Since(start).Milliseconds(), errors.New("llm stream ended without completion event")
	}

	for i := range accToolCalls {
		if accToolCalls[i].Type == "" {
			accToolCalls[i].Type = "function"
		}
		if strings.TrimSpace(accToolCalls[i].ID) == "" {
			accToolCalls[i].ID = makeToolCallID(stepNo, i)
		}
	}

	return &llm.ChatResponse{
		Content:           contentBuf.String(),
		ToolCalls:         accToolCalls,
		FinishReason:      finishReason,
		Usage:             usage,
		UsedProvider:      usedProvider,
		ModelUsed:         modelUsed,
		FailoverUsed:      failoverUsed,
		FailoverLatencyMS: failoverLatencyMS,
	}, time.Since(start).Milliseconds(), nil
}

func mergeToolCallDeltas(acc []llm.ToolCall, indexToSlot map[int]int, deltas []llm.ToolCall) []llm.ToolCall {
	for _, tc := range deltas {
		slotIdx := -1
		if tc.Index != nil {
			if existing, ok := indexToSlot[*tc.Index]; ok {
				slotIdx = existing
			} else {
				slotIdx = len(acc)
				indexToSlot[*tc.Index] = slotIdx
				acc = append(acc, llm.ToolCall{Index: tc.Index})
			}
		} else if tc.ID != "" {
			for i := range acc {
				if acc[i].ID == tc.ID {
					slotIdx = i
					break
				}
			}
			if slotIdx < 0 {
				slotIdx = len(acc)
				acc = append(acc, llm.ToolCall{})
			}
		} else if len(acc) > 0 && tc.Function.Name == "" {
			slotIdx = len(acc) - 1
		} else {
			slotIdx = len(acc)
			acc = append(acc, llm.ToolCall{})
		}

		if tc.ID != "" {
			acc[slotIdx].ID = tc.ID
		}
		if tc.Type != "" {
			acc[slotIdx].Type = tc.Type
		}
		if tc.Function.Name != "" && acc[slotIdx].Function.Name != tc.Function.Name {
			acc[slotIdx].Function.Name += tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			acc[slotIdx].Function.Arguments += tc.Function.Arguments
		}
	}
	return acc
}

func finishWithCtxError(result *RunResult, runStart time.Time, emit func(Event), err error) (*RunResult, error) {
	result.FinalStatus = StatusError
	result.ErrorMessage = err.Error()
	result.LatencyMS = time.Since(runStart).Milliseconds()
	emit(Event{
		Type:        EventError,
		FinalStatus: StatusError,
		Error:       err.Error(),
	})
	return result, err
}

func formatToolErrorPayload(code, message string) string {
	b, err := json.Marshal(map[string]string{
		"error":   code,
		"message": message,
	})
	if err != nil {
		return fmt.Sprintf(`{"error":%q,"message":%q}`, code, message)
	}
	return string(b)
}
