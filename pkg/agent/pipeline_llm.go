// Chagent - 超轻量级个人 AI agent

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/constants"
	runtimeevents "github.com/rlds/chagent/pkg/events"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/providers"
)

// errLLMCallFailed 标记重试耗尽后的 LLM 调用失败。
// 上层（如 autonomy 的 provider 错误检查点）用 errors.Is 稳定识别该失败，
// 而不是依赖对模型/用户可见错误文案的字符串匹配。
var errLLMCallFailed = errors.New("LLM 调用在重试后失败")

// CallLLM 执行一次带回退支持、hook 调用和重试逻辑的 LLM 调用。
// 它负责 PreLLM 准备、带重试的实际 LLM 调用，以及 AfterLLM 后处理。
// 返回 Control，指示协调器下一步该做什么。
func (p *Pipeline) CallLLM(
	ctx context.Context,
	turnCtx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
) (Control, error) {
	al := p.al
	maxMediaSize := p.Cfg.Agents.Defaults.GetMaxMediaSize()

	// PreLLM：解析媒体引用（第 1 轮除外，此时用户媒体已完成解析）
	if iteration > 1 {
		exec.messages = resolveMediaRefs(exec.messages, p.MediaStore, maxMediaSize, exec.currentTurnStart)
	}

	// PreLLM：优雅终止处理
	exec.gracefulTerminal, _ = ts.gracefulInterruptRequested()
	exec.providerToolDefs = ts.agent.Tools.ToProviderDefs()
	exec.providerToolDefs = filterToolsByTurnProfile(exec.providerToolDefs, ts.profile)

	// 原生 Web 搜索支持
	webSearchEnabled := al.GetConfig().Tools.IsToolEnabled("web_search") && turnProfileToolAllowed(ts.profile, "web_search")
	exec.useNativeSearch = webSearchEnabled && al.GetConfig().Tools.Web.PreferNative &&
		func() bool {
			if ns, ok := ts.agent.Provider.(providers.NativeSearchCapable); ok {
				return ns.SupportsNativeSearch()
			}
			return false
		}()
	if exec.useNativeSearch {
		filtered := make([]providers.ToolDefinition, 0, len(exec.providerToolDefs))
		for _, td := range exec.providerToolDefs {
			if td.Function.Name != "web_search" {
				filtered = append(filtered, td)
			}
		}
		exec.providerToolDefs = filtered
	}

	exec.callMessages = exec.messages
	if exec.gracefulTerminal {
		exec.callMessages = append(append([]providers.Message(nil), exec.messages...), ts.interruptHintMessage())
		exec.providerToolDefs = nil
		ts.markGracefulTerminalUsed()
	}
	if err := p.routeMediaTurn(ts, exec); err != nil {
		return ControlBreak, err
	}

	exec.llmOpts = map[string]any{
		"max_tokens":       ts.agent.MaxTokens,
		"temperature":      ts.agent.Temperature,
		"prompt_cache_key": ts.agent.ID,
	}
	if exec.useNativeSearch {
		exec.llmOpts["native_search"] = true
	}
	applyTurnThinkingOptions(exec, ts.agent, exec.activeProvider, true)

	exec.llmModel = exec.activeModel

	// BeforeLLM hook（LLM 调用前钩子）
	if p.Hooks != nil {
		llmReq, decision := p.Hooks.BeforeLLM(turnCtx, &LLMHookRequest{
			Meta:             ts.eventMeta("runTurn", "turn.llm.request"),
			Context:          cloneTurnContext(ts.turnCtx),
			Model:            exec.llmModel,
			Messages:         exec.callMessages,
			Tools:            exec.providerToolDefs,
			Options:          exec.llmOpts,
			GracefulTerminal: exec.gracefulTerminal,
		})
		switch decision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmReq != nil {
				prevModel := exec.llmModel
				exec.llmModel = llmReq.Model
				exec.callMessages = llmReq.Messages
				exec.providerToolDefs = filterToolsByTurnProfile(llmReq.Tools, ts.profile)
				exec.llmOpts = llmReq.Options
				nativeSearchAllowed := exec.useNativeSearch &&
					turnProfileToolAllowed(ts.profile, "web_search")
				if !nativeSearchAllowed {
					delete(exec.llmOpts, "native_search")
				}
				if strings.TrimSpace(exec.llmModel) != "" && exec.llmModel != prevModel {
					p.applyBeforeLLMModelRewrite(ts, exec)
					applyTurnThinkingOptions(exec, ts.agent, exec.activeProvider, true)
				}
			}
		case HookActionAbortTurn:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			exec.abortedByHook = true
			return ControlBreak, nil
		case HookActionHardAbort:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
	}

	// 回合内主动预算：每次请求前检查消息+工具定义+输出预留；超预算时先对工具结果做
	// 确定性裁剪（仅内存视图，spill 保留完整输出），仍超再走既有强压逻辑。
	p.enforceRequestBudget(ctx, ts, exec, iteration, maxMediaSize)

	al.emitEvent(
		runtimeevents.KindAgentLLMRequest,
		ts.eventMeta("runTurn", "turn.llm.request"),
		LLMRequestPayload{
			Model:         exec.llmModel,
			MessagesCount: len(exec.callMessages),
			ToolsCount:    len(exec.providerToolDefs),
			MaxTokens:     ts.agent.MaxTokens,
			Temperature:   ts.agent.Temperature,
		},
	)

	logger.DebugCF("agent", "LLM request",
		map[string]any{
			"agent_id":          ts.agent.ID,
			"iteration":         iteration,
			"model":             exec.llmModel,
			"messages_count":    len(exec.callMessages),
			"tools_count":       len(exec.providerToolDefs),
			"max_tokens":        ts.agent.MaxTokens,
			"temperature":       ts.agent.Temperature,
			"system_prompt_len": len(exec.callMessages[0].Content),
		})
	logger.DebugCF("agent", "Full LLM request",
		map[string]any{
			"iteration":     iteration,
			"messages_json": formatMessagesForLog(exec.callMessages),
			"tools_json":    formatToolsForLog(exec.providerToolDefs),
		})

	// 带回退支持的 LLM 调用闭包
	callLLM := func(messagesForCall []providers.Message, toolDefsForCall []providers.ToolDefinition) (*providers.LLMResponse, error) {
		providerCtx, providerCancel := context.WithCancel(turnCtx)
		ts.setProviderCancel(providerCancel)
		defer func() {
			providerCancel()
			ts.clearProviderCancel(providerCancel)
		}()

		al.activeRequestsInc()
		defer al.activeRequestsDec()

		if response, handled, streamErr := p.tryConfiguredStreamingLLM(
			providerCtx,
			ts,
			exec,
			messagesForCall,
			toolDefsForCall,
		); handled {
			return response, streamErr
		}

		runCandidate := func(
			ctx context.Context,
			candidate providers.FallbackCandidate,
		) (*providers.LLMResponse, error) {
			candidateProvider, err := providerForFallbackCandidate(
				ts.agent,
				exec.activeProvider,
				exec.activeCandidates,
				candidate.Provider,
				candidate.Model,
			)
			if err != nil {
				return nil, err
			}
			callOpts := shallowCloneLLMOptions(exec.llmOpts)
			delete(callOpts, "thinking_level")
			candidateCfg := resolveActiveModelConfig(
				p.Cfg,
				ts.agent.Workspace,
				[]providers.FallbackCandidate{candidate},
				candidate.Model,
				p.Cfg.Agents.Defaults.Provider,
			)
			candidateThinking := thinkingSettingsFromModelConfig(candidateCfg)
			applyThinkingOption(callOpts, candidateProvider, candidateThinking, true, ts.agent.ID)
			exec.suppressReasoning = shouldSuppressReasoningFor(candidateThinking)
			return candidateProvider.Chat(ctx, messagesForCall, toolDefsForCall, candidate.Model, callOpts)
		}

		logger.DebugCF("agent", "LLM candidate set", map[string]any{
			"agent_id": ts.agent.ID, "candidates": len(exec.activeCandidates),
			"fallback_chain": p.Fallback != nil,
		})
		if len(exec.activeCandidates) > 1 && p.Fallback != nil {
			var (
				fbResult *providers.FallbackResult
				fbErr    error
			)
			if hasMediaRefs(messagesForCall) {
				fbResult, fbErr = p.Fallback.ExecuteImage(
					providerCtx,
					exec.activeCandidates,
					func(ctx context.Context, provider, model string) (*providers.LLMResponse, error) {
						candidate := providers.FallbackCandidate{Provider: provider, Model: model}
						for _, configured := range exec.activeCandidates {
							if configured.Provider == provider && configured.Model == model {
								candidate = configured
								break
							}
						}
						return runCandidate(ctx, candidate)
					},
				)
			} else {
				fbResult, fbErr = p.Fallback.ExecuteCandidate(
					providerCtx,
					exec.activeCandidates,
					runCandidate,
				)
			}
			if fbErr != nil {
				return nil, fbErr
			}
			if fbResult.Provider != "" && len(fbResult.Attempts) > 0 {
				logger.InfoCF(
					"agent",
					fmt.Sprintf("Fallback: succeeded with %s/%s after %d attempts",
						fbResult.Provider, fbResult.Model, len(fbResult.Attempts)+1),
					map[string]any{"agent_id": ts.agent.ID, "iteration": iteration},
				)
			}
			for _, candidate := range exec.activeCandidates {
				if candidate.StableKey() != fbResult.IdentityKey {
					continue
				}
				exec.llmModelName = resolvedCandidateModelName(
					[]providers.FallbackCandidate{candidate},
					exec.llmModelName,
				)
				break
			}
			return fbResult.Response, nil
		}
		return exec.activeProvider.Chat(providerCtx, messagesForCall, toolDefsForCall, exec.llmModel, exec.llmOpts)
	}

	// 重试循环
	var err error
	// max_llm_retries <= 0 视为未配置并使用默认 6（历史兼容）。
	// llm_retry_backoff_secs=0 表示立即重试、不等待；缺省时加载器已填入 2。
	maxRetries := p.Cfg.Agents.Defaults.MaxLLMRetries
	if maxRetries <= 0 {
		maxRetries = 6
	}
	backoffSecs := p.Cfg.Agents.Defaults.LLMRetryBackoffSecs
	if backoffSecs < 0 {
		backoffSecs = 2
	}
	for retry := 0; retry <= maxRetries; retry++ {
		exec.response, err = callLLM(exec.callMessages, exec.providerToolDefs)
		if err == nil {
			break
		}
		if ts.hardAbortRequested() && errors.Is(err, context.Canceled) {
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
		if isConfiguredStreamingVisibleError(err) {
			break
		}

		if hasMediaRefs(exec.callMessages) && isVisionUnsupportedError(err) {
			return ControlBreak, visionUnsupportedModelError(
				exec.llmModelName,
				len(ts.agent.ImageCandidates) > 0,
			)
		}

		errMsg := strings.ToLower(err.Error())
		retryReason, isTransientError := transientLLMRetryReason(err)
		isContextError := !isTransientError && (strings.Contains(errMsg, "context_length_exceeded") ||
			strings.Contains(errMsg, "context window") ||
			strings.Contains(errMsg, "context_window") ||
			strings.Contains(errMsg, "maximum context length") ||
			strings.Contains(errMsg, "token limit") ||
			strings.Contains(errMsg, "too many tokens") ||
			strings.Contains(errMsg, "max_tokens") ||
			strings.Contains(errMsg, "invalidparameter") ||
			strings.Contains(errMsg, "prompt is too long") ||
			strings.Contains(errMsg, "request too large"))

		if isTransientError && retry < maxRetries {
			backoff := time.Duration(retry+1) * time.Duration(backoffSecs) * time.Second
			al.emitEvent(
				runtimeevents.KindAgentLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:    retry + 1,
					MaxRetries: maxRetries,
					Reason:     retryReason,
					Error:      err.Error(),
					Backoff:    backoff,
				},
			)
			logger.WarnCF("agent", "Transient LLM error, retrying after backoff", map[string]any{
				"error":   err.Error(),
				"reason":  retryReason,
				"retry":   retry,
				"backoff": backoff.String(),
			})
			if sleepErr := sleepWithContext(turnCtx, backoff); sleepErr != nil {
				if ts.hardAbortRequested() {
					_ = ts.requestHardAbort()
					return ControlBreak, nil
				}
				err = sleepErr
				break
			}
			continue
		}

		if isContextError && retry < maxRetries && !ts.opts.NoHistory {
			al.emitEvent(
				runtimeevents.KindAgentLLMRetry,
				ts.eventMeta("runTurn", "turn.llm.retry"),
				LLMRetryPayload{
					Attempt:    retry + 1,
					MaxRetries: maxRetries,
					Reason:     "context_limit",
					Error:      err.Error(),
				},
			)
			logger.WarnCF(
				"agent",
				"Context window error detected, attempting compression",
				map[string]any{
					"error": err.Error(),
					"retry": retry,
				},
			)

			if retry == 0 && !constants.IsInternalChannel(ts.channel) {
				al.bus.PublishOutbound(ctx, outboundMessageForTurn(
					ts,
					"上下文窗口已超限，正在压缩历史并重试…",
				))
			}

			if compactErr := p.ContextManager.Compact(ctx, &CompactRequest{
				SessionKey:     ts.sessionKey,
				Reason:         ContextCompressReasonRetry,
				Budget:         ts.agent.ContextWindow,
				OverheadTokens: p.requestFixedOverheadTokens(exec),
			}); compactErr != nil {
				logger.WarnCF("agent", "Context overflow compact failed", map[string]any{
					"session_key": ts.sessionKey,
					"error":       compactErr.Error(),
				})
			}
			ts.refreshRestorePointFromSession(ts.agent)
			if asmResp, asmErr := p.ContextManager.Assemble(ctx, &AssembleRequest{
				SessionKey: ts.sessionKey,
				Budget:     ts.agent.ContextWindow,
				MaxTokens:  ts.agent.MaxTokens,
			}); asmErr == nil && asmResp != nil {
				exec.history = asmResp.History
				exec.summary = asmResp.Summary
			}
			contextualSkills := ts.activeSkills
			if ts.agent.ContextBuilder != nil {
				contextualSkills = ts.agent.ContextBuilder.ResolveActiveSkillsForContext(ts.activeSkills)
			}
			ts.recordSkillContextSnapshot(skillContextTriggerContextRetryRebuild, contextualSkills)
			stableHistory, protectedTurnTail := splitHistoryForActiveTurn(
				exec.history,
				ts.persistedMessagesSnapshot(),
			)
			buildMessages := func(trimmedHistory []providers.Message) []providers.Message {
				fullHistory := append(append([]providers.Message(nil), trimmedHistory...), protectedTurnTail...)
				rebuildPromptReq := promptBuildRequestForTurn(ts, fullHistory, exec.summary, "", nil, p.Cfg)
				rebuildPromptReq.ActiveSkills = append([]string(nil), contextualSkills...)
				rebuilt := ts.agent.ContextBuilder.BuildMessagesFromPrompt(rebuildPromptReq)
				return resolveMediaRefs(
					rebuilt,
					p.MediaStore,
					maxMediaSize,
					len(rebuilt)-len(protectedTurnTail),
				)
			}
			originalHistoryCount := len(exec.history)
			var fit bool
			var trimmedStableHistory []providers.Message
			trimmedStableHistory, exec.callMessages, fit = trimHistoryToFitContextWindow(
				stableHistory,
				func(trimmedHistory []providers.Message) []providers.Message {
					rebuilt := buildMessages(trimmedHistory)
					if exec.gracefulTerminal {
						return append(append([]providers.Message(nil), rebuilt...), ts.interruptHintMessage())
					}
					return rebuilt
				},
				ts.agent.ContextWindow,
				exec.providerToolDefs,
				ts.agent.MaxTokens,
			)
			exec.history = append(trimmedStableHistory, protectedTurnTail...)
			exec.messages = buildMessages(trimmedStableHistory)
			exec.currentTurnStart = len(exec.messages) - len(protectedTurnTail)
			if exec.gracefulTerminal {
				msgs := append([]providers.Message(nil), exec.messages...)
				exec.callMessages = append(msgs, ts.interruptHintMessage())
			}
			if dropped := originalHistoryCount - len(exec.history); dropped > 0 {
				logger.WarnCF("agent", "Trimmed rebuilt history after context retry compaction", map[string]any{
					"session_key":     ts.sessionKey,
					"retry":           retry,
					"dropped_msgs":    dropped,
					"remaining_msgs":  len(exec.history),
					"context_window":  ts.agent.ContextWindow,
					"max_tokens":      ts.agent.MaxTokens,
					"still_overlimit": !fit,
				})
			} else if !fit {
				logger.WarnCF("agent", "Context still exceeds budget after retry compaction rebuild", map[string]any{
					"session_key":         ts.sessionKey,
					"retry":               retry,
					"history_msgs":        len(exec.history),
					"protected_turn_msgs": len(protectedTurnTail),
					"context_window":      ts.agent.ContextWindow,
					"max_tokens":          ts.agent.MaxTokens,
				})
			}
			if !fit {
				err = fmt.Errorf(
					"重试压缩后上下文窗口仍然超限；拒绝丢弃当前回合的消息：%w",
					err,
				)
				break
			}
			continue
		}
		break
	}

	// Provider 契约防御：callLLM 可能返回 (nil, nil)。不能让 nil response 进入
	// after-LLM 后处理（exec.response.FinishReason/Usage/Model 等会 nil deref，
	// 把回合变成 panic）。视为 provider 错误交给下面的统一错误路径
	// （emit KindAgentError + 返回错误，会话保持结构一致）。
	if err == nil && exec.response == nil {
		err = errors.New("模型服务返回了 nil 响应")
	}

	if err != nil {
		al.emitEvent(
			runtimeevents.KindAgentError,
			ts.eventMeta("runTurn", "turn.error"),
			ErrorPayload{
				Stage:   "llm",
				Message: err.Error(),
			},
		)
		logger.ErrorCF("agent", "LLM call failed",
			map[string]any{
				"agent_id":  ts.agent.ID,
				"iteration": iteration,
				"model":     exec.llmModel,
				"error":     err.Error(),
			})
		return ControlBreak, fmt.Errorf("%w：%w", errLLMCallFailed, err)
	}

	// AfterLLM hook（LLM 调用后钩子）
	if p.Hooks != nil {
		llmResp, decision := p.Hooks.AfterLLM(turnCtx, &LLMHookResponse{
			Meta:     ts.eventMeta("runTurn", "turn.llm.response"),
			Context:  cloneTurnContext(ts.turnCtx),
			Model:    exec.llmModel,
			Response: exec.response,
		})
		switch decision.normalizedAction() {
		case HookActionContinue, HookActionModify:
			if llmResp != nil && llmResp.Response != nil {
				exec.response = llmResp.Response
			}
		case HookActionAbortTurn:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			exec.abortedByHook = true
			return ControlBreak, nil
		case HookActionHardAbort:
			cancelConfiguredStreamingLLM(turnCtx, exec)
			_ = ts.requestHardAbort()
			exec.abortedByHardAbort = true
			return ControlBreak, nil
		}
	}

	// 把 finishReason 保存到 turnState，供 SubTurn 截断检测使用
	if innerTS := turnStateFromContext(ctx); innerTS != nil {
		innerTS.SetLastFinishReason(exec.response.FinishReason)
		if exec.response.Usage != nil {
			innerTS.SetLastUsage(exec.response.Usage)
			// 累计整个回合（含工具迭代）的用量，final 上报使用累计值。
			innerTS.accumulateUsage(exec.response.Usage)
			// 用量锚定的上下文计量器：把 provider 报告的 prompt 大小与产生该请求的启发式估算配对，
			// 使后续接近上限通知能按真实计费校准。
			innerTS.recordUsageAnchor(exec.response.Usage, exec.callMessages, exec.providerToolDefs)
		}
	}

	if exec.suppressReasoning {
		exec.response.Reasoning = ""
		exec.response.ReasoningContent = ""
		exec.response.ReasoningDetails = nil
	}
	// 优先采用 API 响应返回的模型名，而非配置中的模型名。
	// 这样上报的 model_name 反映实际服务该请求的模型
	// （例如 provider 侧路由、回退或带版本号的模型 ID）。
	if modelFromAPI := strings.TrimSpace(exec.response.Model); modelFromAPI != "" {
		exec.llmModelName = modelFromAPI
	}
	reasoningContent := responseReasoningContent(exec.response)
	shouldPublishPicoToolCallInterim := ts.channel == "pico" && len(exec.response.ToolCalls) > 0
	if shouldPublishPicoToolCallInterim {
		// Pico 的工具调用回合会在下面归一化工具调用负载之后，
		// 把其推理/内容/工具摘要作为结构化序列发布。
	} else if ts.channel == "pico" {
		if exec.streamingPublisher != nil && exec.streamingPublisher.ReasoningPublished() {
			if err := exec.streamingPublisher.FinalizeReasoning(turnCtx, reasoningContent); err != nil {
				logger.WarnCF("agent", "Failed to finalize streamed pico reasoning", map[string]any{
					"channel": ts.channel,
					"chat_id": ts.chatID,
					"error":   err.Error(),
				})
			}
		} else {
			// 在返回时回合上下文被取消之前发布 pico 思考内容。
			// 异步版本可能与回合拆除过程发生竞争，即使 LLM 已产生推理内容，
			// 在 CI 中也会间歇性丢失思考消息。
			al.publishPicoReasoning(turnCtx, reasoningContent, ts.chatID, ts.sessionKey, exec.llmModelName, exec.response.Usage)
		}
	} else {
		go al.handleReasoning(
			turnCtx,
			reasoningContent,
			ts.channel,
			al.targetReasoningChannelID(ts.channel),
		)
	}
	al.emitEvent(
		runtimeevents.KindAgentLLMResponse,
		ts.eventMeta("runTurn", "turn.llm.response"),
		LLMResponsePayload{
			ContentLen:   len(exec.response.Content),
			ToolCalls:    len(exec.response.ToolCalls),
			HasReasoning: exec.response.Reasoning != "" || exec.response.ReasoningContent != "",
		},
	)

	llmResponseFields := map[string]any{
		"agent_id":       ts.agent.ID,
		"iteration":      iteration,
		"content_chars":  len(exec.response.Content),
		"tool_calls":     len(exec.response.ToolCalls),
		"reasoning":      exec.response.Reasoning,
		"target_channel": al.targetReasoningChannelID(ts.channel),
		"channel":        ts.channel,
	}
	if exec.response.Usage != nil {
		llmResponseFields["prompt_tokens"] = exec.response.Usage.PromptTokens
		llmResponseFields["completion_tokens"] = exec.response.Usage.CompletionTokens
		llmResponseFields["total_tokens"] = exec.response.Usage.TotalTokens
	}
	logger.DebugCF("agent", "LLM response", llmResponseFields)

	// 无工具调用路径：先检查 steering 消息，否则直接返回响应
	if len(exec.response.ToolCalls) == 0 || exec.gracefulTerminal {
		responseContent := exec.response.Content
		if responseContent == "" && exec.response.ReasoningContent != "" && ts.channel != "pico" {
			responseContent = exec.response.ReasoningContent
		}
		if steerMsgs := al.dequeueSteeringMessagesForScope(ts.sessionKey); len(steerMsgs) > 0 {
			cancelConfiguredStreamingLLM(turnCtx, exec)
			logger.InfoCF("agent", "Steering arrived after direct LLM response; continuing turn",
				map[string]any{
					"agent_id":       ts.agent.ID,
					"iteration":      iteration,
					"steering_count": len(steerMsgs),
				})
			exec.pendingMessages = append(exec.pendingMessages, steerMsgs...)
			return ControlContinue, nil
		}

		exec.finalContent = responseContent
		logger.InfoCF("agent", "LLM response without tool calls (direct answer)",
			map[string]any{
				"agent_id":      ts.agent.ID,
				"iteration":     iteration,
				"content_chars": len(exec.finalContent),
			})
		return ControlBreak, nil
	}
	cancelConfiguredStreamingLLM(turnCtx, exec)

	// 工具调用路径：归一化并准备执行工具
	exec.normalizedToolCalls = make([]providers.ToolCall, 0, len(exec.response.ToolCalls))
	for _, tc := range exec.response.ToolCalls {
		exec.normalizedToolCalls = append(exec.normalizedToolCalls, providers.NormalizeToolCall(tc))
	}

	toolNames := make([]string, 0, len(exec.normalizedToolCalls))
	for _, tc := range exec.normalizedToolCalls {
		toolNames = append(toolNames, tc.Name)
	}
	logger.InfoCF("agent", "LLM requested tool calls",
		map[string]any{
			"agent_id":  ts.agent.ID,
			"tools":     toolNames,
			"count":     len(exec.normalizedToolCalls),
			"iteration": iteration,
		})

	exec.allResponsesHandled = len(exec.normalizedToolCalls) > 0
	assistantMsg := providers.Message{
		Role:             "assistant",
		Content:          exec.response.Content,
		ModelName:        exec.llmModelName,
		ReasoningContent: reasoningContent,
	}
	for _, tc := range exec.normalizedToolCalls {
		argumentsJSON, _ := json.Marshal(tc.Arguments)
		toolFeedbackExplanation := toolFeedbackExplanationForToolCall(
			exec.response,
			tc,
			exec.messages,
		)
		extraContent := tc.ExtraContent
		if strings.TrimSpace(toolFeedbackExplanation) != "" {
			if extraContent == nil {
				extraContent = &providers.ExtraContent{}
			}
			extraContent.ToolFeedbackExplanation = toolFeedbackExplanation
		}
		thoughtSignature := ""
		if tc.Function != nil {
			thoughtSignature = tc.Function.ThoughtSignature
		}
		assistantMsg.ToolCalls = append(assistantMsg.ToolCalls, providers.ToolCall{
			ID:   tc.ID,
			Type: "function",
			Name: tc.Name,
			Function: &providers.FunctionCall{
				Name:             tc.Name,
				Arguments:        string(argumentsJSON),
				ThoughtSignature: thoughtSignature,
			},
			ExtraContent:     extraContent,
			ThoughtSignature: thoughtSignature,
		})
	}
	exec.messages = append(exec.messages, assistantMsg)
	if !ts.opts.NoHistory {
		persistStart := time.Now()
		ts.agent.Sessions.AddFullMessage(ts.sessionKey, assistantMsg)
		if elapsed := time.Since(persistStart); elapsed >= time.Second {
			logger.WarnCF("agent", "Slow assistant session persist", map[string]any{
				"agent_id":   ts.agent.ID,
				"session":    ts.sessionKey,
				"elapsed":    elapsed.String(),
				"tool_calls": len(assistantMsg.ToolCalls),
			})
		}
		ts.recordPersistedMessage(assistantMsg)
		ingestStart := time.Now()
		ts.ingestMessage(turnCtx, al, assistantMsg)
		if elapsed := time.Since(ingestStart); elapsed >= time.Second {
			logger.WarnCF("agent", "Slow context ingest", map[string]any{
				"agent_id": ts.agent.ID,
				"session":  ts.sessionKey,
				"elapsed":  elapsed.String(),
			})
		}
	}
	if shouldPublishPicoToolCallInterim {
		al.publishPicoToolCallInterim(
			turnCtx,
			ts,
			exec.llmModelName,
			reasoningContent,
			exec.response.Content,
			assistantMsg.ToolCalls,
		)
	}

	return ControlToolLoop, nil
}

// enforceRequestBudget 在每次 LLM 调用前执行“请求预算检查 + 工具结果裁剪”。
//
// 顺序与契约：
//  1. 估算完整请求（messages + toolDefs + max_tokens）。未超窗口直接返回，保持默认行为。
//  2. 超窗口时用 PruneToolResultsWithSpill 裁剪工具结果中段（保留头尾 + spill 定位符）。
//     裁剪只改写内存请求视图（exec.messages/exec.callMessages），绝不改写已持久化的会话历史；
//     已带裁剪标记的内容会被跳过，因此重复执行是幂等的。
//  3. 裁剪后仍超预算，继续走既有强压逻辑（ContextManager.Compact），每回合最多一次；
//     强压会保护当前回合已持久化的尾部，并重建提示词。后续迭代仍会做幂等裁剪，
//     但不会每迭代重复丢弃历史。
//
// 若最终仍无法在保护当前回合的前提下回到预算内，只记录警告并继续调用 provider：
// 是否中止由既有的 provider 错误/重试路径决定，这里不改变默认失败语义。
func (p *Pipeline) enforceRequestBudget(
	ctx context.Context,
	ts *turnState,
	exec *turnExecution,
	iteration int,
	maxMediaSize int,
) {
	if p == nil || ts == nil || ts.agent == nil || exec == nil || p.ContextManager == nil {
		return
	}
	if ts.opts.NoHistory {
		return
	}
	if !isOverContextBudget(
		ts.agent.ContextWindow, exec.callMessages, exec.providerToolDefs, ts.agent.MaxTokens) {
		return
	}

	spill := NewSpillStore(ts.agent.Workspace)
	prunedCall, prunedCount, savedChars, spilledCount := PruneToolResultsWithSpill(
		exec.callMessages, DefaultToolResultPruneConfig(), spill, ts.sessionKey)
	if prunedCount > 0 {
		exec.callMessages = prunedCall
		if exec.gracefulTerminal && len(prunedCall) > 0 {
			// 优雅终止提示是临时追加的消息，不应写回长期消息视图。
			exec.messages = append([]providers.Message(nil), prunedCall[:len(prunedCall)-1]...)
		} else {
			exec.messages = prunedCall
		}
		logger.WarnCF("agent", "Pruned tool results to fit request budget", map[string]any{
			"agent_id":     ts.agent.ID,
			"session_key":  ts.sessionKey,
			"iteration":    iteration,
			"pruned_msgs":  prunedCount,
			"saved_chars":  savedChars,
			"spilled_msgs": spilledCount,
		})
	}
	if !isOverContextBudget(
		ts.agent.ContextWindow, exec.callMessages, exec.providerToolDefs, ts.agent.MaxTokens) {
		return
	}

	// 首次请求前的主动压缩已由 SetupTurn 负责；这里只处理回合内后续迭代，
	// 且每回合最多强压一次，避免工具结果增长时反复丢弃完整回合。
	if iteration <= 1 {
		return
	}
	if exec.requestBudgetCompacted {
		logger.WarnCF("agent", "Request still over context budget after tool-result pruning", map[string]any{
			"agent_id":       ts.agent.ID,
			"session_key":    ts.sessionKey,
			"iteration":      iteration,
			"context_window": ts.agent.ContextWindow,
			"max_tokens":     ts.agent.MaxTokens,
		})
		return
	}
	exec.requestBudgetCompacted = true
	if !p.compressAndRebuildRequest(ctx, ts, exec, maxMediaSize) {
		logger.WarnCF("agent", "Request still over context budget after forced compression", map[string]any{
			"agent_id":       ts.agent.ID,
			"session_key":    ts.sessionKey,
			"iteration":      iteration,
			"context_window": ts.agent.ContextWindow,
			"max_tokens":     ts.agent.MaxTokens,
			"messages_count": len(exec.callMessages),
			"protected_tail": len(exec.messages) - exec.currentTurnStart,
		})
	}
}

// compressAndRebuildRequest 执行既有强压逻辑（legacy forceCompression）并按新历史重建
// 提示词。它把当前回合已持久化的尾部拆出来单独保护，只允许裁剪更旧的稳定历史；
// 返回重建后的请求是否已回到上下文预算内。
func (p *Pipeline) compressAndRebuildRequest(
	ctx context.Context,
	ts *turnState,
	exec *turnExecution,
	maxMediaSize int,
) bool {
	if p == nil || p.ContextManager == nil || ts == nil || ts.agent == nil || exec == nil {
		return false
	}
	if err := p.ContextManager.Compact(ctx, &CompactRequest{
		SessionKey:     ts.sessionKey,
		Reason:         ContextCompressReasonProactive,
		Budget:         ts.agent.ContextWindow,
		OverheadTokens: p.requestFixedOverheadTokens(exec),
	}); err != nil {
		logger.WarnCF("agent", "Request budget forced compression returned error", map[string]any{
			"session_key": ts.sessionKey,
			"error":       err.Error(),
		})
	}
	ts.refreshRestorePointFromSession(ts.agent)
	resp, err := p.ContextManager.Assemble(ctx, &AssembleRequest{
		SessionKey: ts.sessionKey,
		Budget:     ts.agent.ContextWindow,
		MaxTokens:  ts.agent.MaxTokens,
	})
	if err != nil || resp == nil {
		logger.WarnCF("agent", "Request budget reassemble failed", map[string]any{
			"session_key": ts.sessionKey,
		})
		return !isOverContextBudget(
			ts.agent.ContextWindow, exec.callMessages, exec.providerToolDefs, ts.agent.MaxTokens)
	}
	exec.history = resp.History
	exec.summary = resp.Summary

	contextualSkills := ts.activeSkills
	if ts.agent.ContextBuilder != nil {
		contextualSkills = ts.agent.ContextBuilder.ResolveActiveSkillsForContext(ts.activeSkills)
	}
	ts.recordSkillContextSnapshot(skillContextTriggerContextRetryRebuild, contextualSkills)
	stableHistory, protectedTurnTail := splitHistoryForActiveTurn(
		exec.history,
		ts.persistedMessagesSnapshot(),
	)
	buildMessages := func(trimmedHistory []providers.Message) []providers.Message {
		fullHistory := append(append([]providers.Message(nil), trimmedHistory...), protectedTurnTail...)
		rebuildReq := promptBuildRequestForTurn(ts, fullHistory, exec.summary, "", nil, p.Cfg)
		rebuildReq.ActiveSkills = append([]string(nil), contextualSkills...)
		rebuilt := ts.agent.ContextBuilder.BuildMessagesFromPrompt(rebuildReq)
		return resolveMediaRefs(
			rebuilt,
			p.MediaStore,
			maxMediaSize,
			len(rebuilt)-len(protectedTurnTail),
		)
	}
	trimmedStableHistory, rebuiltMessages, fit := trimHistoryToFitContextWindow(
		stableHistory,
		buildMessages,
		ts.agent.ContextWindow,
		exec.providerToolDefs,
		ts.agent.MaxTokens,
	)
	exec.history = append(trimmedStableHistory, protectedTurnTail...)
	exec.messages = rebuiltMessages
	exec.currentTurnStart = len(exec.messages) - len(protectedTurnTail)
	if exec.gracefulTerminal {
		msgs := append([]providers.Message(nil), exec.messages...)
		exec.callMessages = append(msgs, ts.interruptHintMessage())
	} else {
		exec.callMessages = exec.messages
	}
	logger.WarnCF("agent", "Rebuilt prompt after request-budget compression", map[string]any{
		"session_key":         ts.sessionKey,
		"history_msgs":        len(exec.history),
		"protected_turn_msgs": len(protectedTurnTail),
		"request_msgs":        len(exec.callMessages),
		"context_window":      ts.agent.ContextWindow,
		"max_tokens":          ts.agent.MaxTokens,
		"fits_budget":         fit,
	})
	return fit
}

// requestFixedOverheadTokens 估算每次请求都存在的固定开销：工具定义 + 系统提示等
// 非历史前缀消息。强压预算必须把它计入，否则“消息本身没超、但完整请求已超”时
// 强压会误判为仍在窗口内，从而跳过必要的深度裁剪。
func (p *Pipeline) requestFixedOverheadTokens(exec *turnExecution) int {
	if exec == nil {
		return 0
	}
	overhead := EstimateToolDefsTokens(exec.providerToolDefs)
	for _, msg := range exec.callMessages {
		if msg.Role != "system" {
			continue
		}
		overhead += EstimateMessageTokens(msg)
	}
	return overhead
}

func (p *Pipeline) applyBeforeLLMModelRewrite(ts *turnState, exec *turnExecution) {
	if p == nil || ts == nil || ts.agent == nil || exec == nil {
		return
	}
	rawModel := strings.TrimSpace(exec.llmModel)
	if rawModel == "" {
		return
	}

	defaultProvider := "openai"
	if p.Cfg != nil {
		if provider := strings.TrimSpace(p.Cfg.Agents.Defaults.Provider); provider != "" {
			defaultProvider = provider
		}
	}
	defaultProvider = effectiveDefaultProvider(defaultProvider)
	candidates := resolveModelCandidates(p.Cfg, defaultProvider, rawModel, nil)
	exec.activeCandidates = candidates
	exec.activeModel = resolvedCandidateModel(candidates, rawModel)
	exec.llmModel = exec.activeModel
	exec.activeModelConfig = resolveActiveModelConfig(p.Cfg, ts.agent.Workspace, candidates, rawModel, defaultProvider)
}

func providerForFallbackCandidate(
	agent *AgentInstance,
	activeProvider providers.LLMProvider,
	activeCandidates []providers.FallbackCandidate,
	provider string,
	model string,
) (providers.LLMProvider, error) {
	if agent != nil {
		if cp, ok := agent.CandidateProviders[providers.ModelKey(provider, model)]; ok && cp != nil {
			return cp, nil
		}
	}
	if activeProvider == nil {
		return nil, fmt.Errorf("备用模型 %q 没有可用的 provider", model)
	}
	return activeProvider, nil
}

func transientLLMRetryReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}

	if failErr := providers.ClassifyError(err, "", ""); failErr != nil {
		switch failErr.Reason {
		case providers.FailoverTimeout:
			if failErr.Status >= 500 {
				return "server_error", true
			}
			return "timeout", true
		case providers.FailoverNetwork:
			return "network", true
		case providers.FailoverRateLimit, providers.FailoverOverloaded:
			return "rate_limit", true
		}
	}

	errMsg := strings.ToLower(err.Error())
	if errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(errMsg, "deadline exceeded") ||
		strings.Contains(errMsg, "client.timeout") ||
		strings.Contains(errMsg, "timed out") ||
		strings.Contains(errMsg, "timeout exceeded") {
		return "timeout", true
	}

	if strings.Contains(errMsg, "502 bad gateway") ||
		strings.Contains(errMsg, "503 service unavailable") ||
		strings.Contains(errMsg, "504 gateway") ||
		strings.Contains(errMsg, "gateway time-out") ||
		strings.Contains(errMsg, "gateway timeout") {
		return "server_error", true
	}

	if strings.Contains(errMsg, "connection reset") ||
		strings.Contains(errMsg, "connection refused") ||
		strings.Contains(errMsg, "broken pipe") ||
		strings.Contains(errMsg, "no such host") ||
		strings.Contains(errMsg, "network is unreachable") ||
		strings.Contains(errMsg, "read tcp") ||
		strings.Contains(errMsg, "write tcp") ||
		strings.Contains(errMsg, "eof") {
		return "network", true
	}

	return "", false
}
