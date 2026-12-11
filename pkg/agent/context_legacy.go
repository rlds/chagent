package agent

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	runtimeevents "github.com/rlds/chagent/pkg/events"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/providers/protocoltypes"
)

// legacyContextManager 把现有的摘要/压缩逻辑包装成
// ContextManager 实现。当没有配置其他
// ContextManager 时，它是默认实现。
type legacyContextManager struct {
	al          *AgentLoop
	summarizing sync.Map // 异步 Compact（轮次之后）的去重

	// writeMu 串行化强制压缩与异步摘要最终应用对会话的
	// 读-改-写序列。轮次进行中的上下文追加（AddFullMessage）保持无锁；
	// 摘要应用通过重新读取会话、只重写稳定前缀来兼顾这些追加（OPEN-04）。
	writeMu sync.Mutex
}

func (m *legacyContextManager) Assemble(_ context.Context, req *AssembleRequest) (*AssembleResponse, error) {
	// 旧实现：从会话读取历史并原样返回。
	// 预算限制由 BuildMessages 调用方通过
	// isOverContextBudget + forceCompression 完成。
	agent := m.al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		return &AssembleResponse{}, nil
	}
	history := agent.Sessions.GetHistory(req.SessionKey)
	summary := agent.Sessions.GetSummary(req.SessionKey)
	return &AssembleResponse{
		History: history,
		Summary: summary,
	}, nil
}

func (m *legacyContextManager) Compact(_ context.Context, req *CompactRequest) error {
	switch req.Reason {
	case ContextCompressReasonProactive, ContextCompressReasonRetry:
		// 同步紧急压缩——已超出预算。OverheadTokens 让强压判断与真实请求口径一致
		// （消息 + 工具定义 + 输出预留），避免“消息没超但请求已超”时跳过压缩。
		result, ok := m.forceCompressionWithOverhead(req.SessionKey, req.OverheadTokens)
		if ok {
			m.al.emitEvent(
				runtimeevents.KindAgentContextCompress,
				m.al.newTurnEventScope("", req.SessionKey, nil).meta(0, "forceCompression", "turn.context.compress"),
				ContextCompressPayload{
					Reason:            req.Reason,
					DroppedMessages:   result.DroppedMessages,
					RemainingMessages: result.RemainingMessages,
				},
			)
		}
		// 无法在保护当前回合的前提下压缩时，返回可操作错误；是否中止回合由调用方决定。
		return result.Err
	case ContextCompressReasonSummarize:
		m.maybeSummarize(req.SessionKey)
	}
	return nil
}

func (m *legacyContextManager) Ingest(_ context.Context, _ *IngestRequest) error {
	// 旧实现：空操作。消息由 Sessions 的 JSONL 持久化。
	return nil
}

func (m *legacyContextManager) Clear(_ context.Context, sessionKey string) error {
	agent := m.al.GetRegistry().GetDefaultAgent()
	if agent == nil || agent.Sessions == nil {
		return fmt.Errorf("sessions not initialized")
	}
	agent.Sessions.SetHistory(sessionKey, []providers.Message{})
	agent.Sessions.SetSummary(sessionKey, "")
	return agent.Sessions.Save(sessionKey)
}

// maybeSummarize 在会话历史超过阈值时触发摘要。
// 它在 goroutine 中异步运行。
func (m *legacyContextManager) maybeSummarize(sessionKey string) {
	agent := m.al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		return
	}

	newHistory := agent.Sessions.GetHistory(sessionKey)
	tokenEstimate := m.estimateTokens(newHistory)
	threshold := agent.ContextWindow * agent.SummarizeTokenPercent / 100

	if len(newHistory) > agent.SummarizeMessageThreshold || tokenEstimate > threshold {
		summarizeKey := agent.ID + ":" + sessionKey
		if _, loading := m.summarizing.LoadOrStore(summarizeKey, true); !loading {
			go func() {
				defer m.summarizing.Delete(summarizeKey)
				defer func() {
					if r := recover(); r != nil {
						logger.WarnCF("agent", "Summarization panic recovered", map[string]any{
							"session_key": sessionKey,
							"panic":       r,
						})
					}
				}()
				logger.Debug("Memory threshold reached. Optimizing conversation history...")
				m.summarizeSession(agent, sessionKey)
			}()
		}
	}
}

type compressionResult struct {
	DroppedMessages   int
	RemainingMessages int
	// ProtectedMessages 是当前回合中受保护、绝不因强压被丢弃的已持久化消息数。
	ProtectedMessages int
	// PrunedToolResults 是本轮额外深度裁剪的工具结果消息数（不丢弃任何消息）。
	PrunedToolResults int
	// StillOverBudget 表示在保护当前回合的前提下仍无法把上下文压回窗口内。
	StillOverBudget bool
	// Err 是无法安全压缩时给调用方的可操作错误（例如当前回合尾部不可丢弃）。
	Err error
}

// aggressiveToolResultPruneConfig 是强压阶段的深度裁剪策略：在丢弃任何完整回合之前，
// 先把工具结果收缩到更小的头尾（仍写入 spill 并保留可读定位符）。
func aggressiveToolResultPruneConfig() ToolResultPruneConfig {
	return ToolResultPruneConfig{ThresholdChars: 600, HeadChars: 300, TailChars: 100}
}

// forceCompression 在触及上限时激进地缩减上下文。
// 它先运行确定性、无模型参与的工具结果裁剪（PruneToolResults）。
// 工具输出是最容易买回的上下文：保留每个回合、只丢弃超大工具结果的中间段，
// 可以保住对话结构。当裁剪本身就让估算请求回到 agent 上下文窗口内时，
// 只持久化裁剪后的历史，不丢弃任何回合。否则从裁剪后的历史中丢弃最旧的约 50% 回合
// （回合是完整的用户→LLM→响应循环，定义见 #1316），
// 因此工具调用序列绝不会被切开，注入上下文消息也绝不会被误认为用户回合。
//
// 强压顺序：标准工具结果裁剪 → 仍超时的深度工具结果裁剪 → 按完整回合丢弃最旧；
// 当前回合已持久化的尾部（turnState.persistedMessages 匹配到的历史尾部）始终受保护。
// 单回合且无可保护尾部时，保底保留“当前用户消息 + 最近工具结果摘要”，绝不退化为只剩首条 user。
func (m *legacyContextManager) forceCompression(sessionKey string) (compressionResult, bool) {
	return m.forceCompressionWithOverhead(sessionKey, 0)
}

// forceCompressionWithOverhead 是 forceCompression 的带固定请求开销版本。
// overheadTokens 通常是工具定义占用的 token；把它计入预算才能保证强压后的请求真正回到窗口内。
func (m *legacyContextManager) forceCompressionWithOverhead(
	sessionKey string,
	overheadTokens int,
) (compressionResult, bool) {
	agent := m.al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		return compressionResult{}, false
	}

	// 与异步摘要的最终应用串行化：两者都会重写摘要和历史，
	// 因此它们的读-改-写序列不能交错。
	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	originalHistory := agent.Sessions.GetHistory(sessionKey)
	if len(originalHistory) <= 2 {
		return compressionResult{}, false
	}

	existingSummary := agent.Sessions.GetSummary(sessionKey)
	overBudget := func(messages []providers.Message) bool {
		return m.isHistoryOverBudgetWithOverhead(agent, messages, existingSummary, overheadTokens)
	}

	// 把每个被裁剪工具结果的完整文本溢出保存，使模型能读回或 grep；
	// 替换标记携带定位符。nil 存储（无工作区）回退到无定位符标记，
	// 溢出失败时保持结果 inline，而不是宣传不存在的文件。
	spill := NewSpillStore(agent.Workspace)
	prunedHistory, prunedCount, savedChars, spilledCount := PruneToolResultsWithSpill(
		originalHistory, DefaultToolResultPruneConfig(), spill, sessionKey)

	if prunedCount > 0 && !overBudget(prunedHistory) {
		// 仅裁剪就够了：保留每个回合并持久化更小的工具结果，
		// 让收益在重启后仍然存在。
		agent.Sessions.SetHistory(sessionKey, prunedHistory)
		agent.Sessions.Save(sessionKey)
		logger.WarnCF("agent", "Forced compression pruned tool results without dropping turns", map[string]any{
			"session_key":  sessionKey,
			"pruned_msgs":  prunedCount,
			"saved_chars":  savedChars,
			"spilled_msgs": spilledCount,
			"new_count":    len(prunedHistory),
		})
		return compressionResult{
			DroppedMessages:   0,
			RemainingMessages: len(prunedHistory),
		}, true
	}

	history := prunedHistory
	deepPrunedCount := 0
	deepSavedChars := 0
	deepSpilledCount := 0
	historyOverBudget := agent.ContextWindow > 0 && overBudget(history)
	if historyOverBudget {
		// 仍然超预算：在丢弃任何回合之前，先把工具结果进一步收缩到更小的头尾。
		// 深度裁剪从原始（未标记）历史出发，因此不会被标准裁剪留下的标记短路。
		deepHistory, deepPruned, deepSaved, deepSpilled := PruneToolResultsWithSpill(
			originalHistory, aggressiveToolResultPruneConfig(), spill, sessionKey)
		if deepPruned > 0 {
			history = deepHistory
			deepPrunedCount = deepPruned
			deepSavedChars = deepSaved
			deepSpilledCount = deepSpilled
			historyOverBudget = overBudget(history)
		}
		if deepPrunedCount > 0 && !historyOverBudget {
			// 深度裁剪就够了：保留全部回合，只持久化更小的工具结果视图。
			plan := compressionPlan{
				kept:               history,
				keptTurns:          len(parseTurnBoundaries(history)),
				protected:          len(m.protectedTurnTail(sessionKey, history)),
				prunedToolResults:  deepPrunedCount,
				droppedToolResults: prunedCount,
			}
			summary := buildStructuredCompressionSummary(existingSummary, plan)
			agent.Sessions.SetSummary(sessionKey, summary)
			agent.Sessions.SetHistory(sessionKey, history)
			agent.Sessions.Save(sessionKey)
			logger.WarnCF("agent", "Forced compression deeply pruned tool results without dropping turns", map[string]any{
				"session_key":  sessionKey,
				"deep_pruned":  deepPrunedCount,
				"deep_saved":   deepSavedChars,
				"deep_spilled": deepSpilledCount,
				"pruned_msgs":  prunedCount,
				"saved_chars":  savedChars,
				"spilled_msgs": spilledCount,
				"new_count":    len(history),
				"overhead":     overheadTokens,
			})
			return compressionResult{
				DroppedMessages:   0,
				RemainingMessages: len(history),
				ProtectedMessages: plan.protected,
				PrunedToolResults: deepPrunedCount,
			}, true
		}
	}

	plan := m.planCompression(sessionKey, history, overBudget, historyOverBudget)
	plan.prunedToolResults = deepPrunedCount
	plan.droppedToolResults = prunedCount
	if len(plan.dropped) == 0 && plan.prunedToolResults == 0 && !plan.stillOver {
		// 没有任何可安全压缩的内容（例如受保护的当前回合已覆盖全部历史）。
		return compressionResult{}, false
	}
	if plan.stillOver && plan.err != nil {
		// 无法在保护当前回合已持久化尾部的前提下压回窗口内：不落盘破坏性历史，
		// 保留会话原状并返回可操作错误，由调用方决定是否中止回合。
		logger.WarnCF("agent", "Forced compression refused to drop protected current turn", map[string]any{
			"session_key":    sessionKey,
			"history_msgs":   len(history),
			"protected_msgs": plan.protected,
			"context_window": agent.ContextWindow,
			"max_tokens":     agent.MaxTokens,
			"overhead":       overheadTokens,
		})
		return compressionResult{
			DroppedMessages:   0,
			RemainingMessages: len(history),
			ProtectedMessages: plan.protected,
			StillOverBudget:   true,
			Err:               plan.err,
		}, true
	}

	compressionNote := buildStructuredCompressionSummary(existingSummary, plan)
	agent.Sessions.SetSummary(sessionKey, compressionNote)
	agent.Sessions.SetHistory(sessionKey, plan.kept)
	agent.Sessions.Save(sessionKey)

	logger.WarnCF("agent", "Forced compression executed", map[string]any{
		"session_key":    sessionKey,
		"dropped_msgs":   len(plan.dropped),
		"dropped_turns":  plan.droppedTurns,
		"pruned_msgs":    prunedCount,
		"deep_pruned":    deepPrunedCount,
		"saved_chars":    savedChars,
		"spilled_msgs":   spilledCount,
		"protected_msgs": plan.protected,
		"new_count":      len(plan.kept),
		"still_over":     plan.stillOver,
		"overhead":       overheadTokens,
	})

	return compressionResult{
		DroppedMessages:   len(plan.dropped),
		RemainingMessages: len(plan.kept),
		ProtectedMessages: plan.protected,
		PrunedToolResults: deepPrunedCount,
		StillOverBudget:   plan.stillOver,
		Err:               plan.err,
	}, true
}

// compressionPlan 描述一次强压的“保留/丢弃”决策。
type compressionPlan struct {
	kept               []providers.Message
	dropped            []providers.Message
	droppedTurns       int
	keptTurns          int
	protected          int
	prunedToolResults  int
	droppedToolResults int
	stillOver          bool
	err                error
}

// activeTurnPersisted 返回会话活动回合已持久化消息的快照；没有活动回合时返回 nil。
// 强压据此保护当前回合的尾部，绝不在回合进行中丢弃它。
func (m *legacyContextManager) activeTurnPersisted(sessionKey string) []providers.Message {
	if m == nil || m.al == nil {
		return nil
	}
	ts := m.al.getActiveTurnState(sessionKey)
	if ts == nil {
		return nil
	}
	return ts.persistedMessagesSnapshot()
}

// protectedTurnTail 返回强压时必须保留的当前回合尾部。
//
// splitHistoryForActiveTurn 匹配会话历史尾部与 turnState.persistedMessages；
// 若匹配到的尾部从回合中段开始，则向前扩展到最近的回合边界，
// 确保当前用户消息和完整工具调用序列都被保护。
func (m *legacyContextManager) protectedTurnTail(
	sessionKey string,
	history []providers.Message,
) []providers.Message {
	persisted := m.activeTurnPersisted(sessionKey)
	if len(persisted) == 0 || len(history) == 0 {
		return nil
	}
	_, protected := splitHistoryForActiveTurn(history, persisted)
	if len(protected) == 0 {
		return nil
	}
	start := len(history) - len(protected)
	for start > 0 && !isTurnBoundary(history[start]) {
		start--
	}
	return append([]providers.Message(nil), history[start:]...)
}

// planCompression 决定保留哪些消息、丢弃哪些消息。
// 超预算时按“最旧完整回合优先丢弃”收敛；未超预算的强制压缩沿用旧语义
// （丢弃最旧约一半回合），但两种情况下都绝不丢弃受保护的当前回合尾部。
func (m *legacyContextManager) planCompression(
	sessionKey string,
	history []providers.Message,
	overBudget func([]providers.Message) bool,
	historyOverBudget bool,
) compressionPlan {
	plan := compressionPlan{kept: append([]providers.Message(nil), history...)}
	fullTurns := parseTurnBoundaries(history)
	protected := m.protectedTurnTail(sessionKey, history)
	stable := history
	if len(protected) > 0 {
		stable = append([]providers.Message(nil), history[:len(history)-len(protected)]...)
	}

	if historyOverBudget {
		// 仍超预算：按完整回合丢弃最旧，受保护的当前回合尾部绝不丢弃。
		if len(protected) == 0 && len(fullTurns) <= 1 {
			return m.planSingleTurnFallback(history, overBudget)
		}
		if len(protected) == 0 {
			// 先按完整回合丢弃最旧；若最后一个回合本身就超限，
			// 再在该回合内部保底压缩（保留其用户消息 + 最近工具组），绝不把历史丢空。
			lastTurnStart := fullTurns[len(fullTurns)-1]
			for _, start := range fullTurns[1:] {
				candidate := append([]providers.Message(nil), history[start:]...)
				if !overBudget(candidate) {
					plan.kept = candidate
					plan.dropped = append([]providers.Message(nil), history[:start]...)
					plan.droppedTurns = len(parseTurnBoundaries(plan.dropped))
					plan.keptTurns = len(parseTurnBoundaries(plan.kept))
					return plan
				}
			}
			single := m.planSingleTurnFallback(history[lastTurnStart:], overBudget)
			plan.kept = single.kept
			plan.dropped = append([]providers.Message(nil), history[:lastTurnStart]...)
			plan.dropped = append(plan.dropped, single.dropped...)
			plan.droppedTurns = len(parseTurnBoundaries(history[:lastTurnStart]))
			plan.keptTurns = single.keptTurns
			plan.stillOver = single.stillOver
			plan.err = single.err
			return plan
		}
		kept, dropped, droppedTurns := dropOldestTurnsUntilFit(stable, protected, overBudget)
		plan.kept = kept
		plan.dropped = dropped
		plan.droppedTurns = droppedTurns
		plan.protected = len(protected)
		plan.keptTurns = len(parseTurnBoundaries(kept))
		if !overBudget(kept) {
			return plan
		}
		// 当前回合尾部受保护且不可丢弃：返回可操作错误，而不是悄悄丢掉它。
		plan.stillOver = true
		plan.err = fmt.Errorf(
			"上下文仍超出窗口：当前回合的 %d 条已持久化消息受保护，不能通过丢弃历史压缩；"+
				"请增大 context_window、降低 max_tokens，或减小单次工具输出后重试",
			len(protected))
		return plan
	}

	// 未超预算但被强制要求压缩：保留旧语义，同时绝不丢弃受保护的当前回合尾部。
	if len(protected) > 0 {
		dropTurns := 0
		if len(fullTurns) >= 2 {
			dropTurns = len(fullTurns) / 2
		}
		if stableTurns := len(parseTurnBoundaries(stable)); dropTurns > stableTurns {
			dropTurns = stableTurns
		}
		keptStable, dropped, droppedTurns := dropOldestTurns(stable, dropTurns)
		plan.kept = append(keptStable, protected...)
		plan.dropped = dropped
		plan.droppedTurns = droppedTurns
		plan.protected = len(protected)
		plan.keptTurns = len(parseTurnBoundaries(plan.kept))
		return plan
	}

	var mid int
	if len(fullTurns) >= 2 {
		mid = fullTurns[len(fullTurns)/2]
	} else {
		mid = findSafeBoundary(history, len(history)/2)
	}
	if mid <= 0 {
		// 单回合（或找不到安全切点）时旧实现会退化为“只剩首条 user”；
		// 改为保底保留当前用户消息 + 最近的回合尾部/工具结果摘要。
		return m.planSingleTurnFallback(history, overBudget)
	}
	plan.kept = append([]providers.Message(nil), history[mid:]...)
	plan.dropped = append([]providers.Message(nil), history[:mid]...)
	plan.droppedTurns = len(parseTurnBoundaries(plan.dropped))
	plan.keptTurns = len(parseTurnBoundaries(plan.kept))
	return plan
}

// planSingleTurnFallback 处理“无法按完整回合切分”的单回合压缩：
// 保留当前用户消息（首条）与最近的回合尾部，优先保留最近的完整工具组；
// 若仍放不下，则保底保留当前用户消息 + 最近工具结果摘要，绝不只剩首条 user。
func (m *legacyContextManager) planSingleTurnFallback(
	history []providers.Message,
	overBudget func([]providers.Message) bool,
) compressionPlan {
	plan := compressionPlan{kept: append([]providers.Message(nil), history...)}
	if len(history) == 0 {
		return plan
	}
	if kept, cut, ok := bestSingleTurnKeep(history, overBudget); ok {
		plan.kept = kept
		plan.dropped = append([]providers.Message(nil), history[:cut]...)
		plan.keptTurns = len(parseTurnBoundaries(kept))
		return plan
	}
	// 保底：当前用户消息 + 最近工具结果摘要（不是只剩首条 user）。
	digest := singleTurnDigestKeep(history)
	if !overBudget(digest) {
		plan.kept = digest
		if len(history) > 1 {
			plan.dropped = append([]providers.Message(nil), history[1:]...)
		}
		plan.keptTurns = len(parseTurnBoundaries(digest))
		return plan
	}
	if len(history) > 1 {
		plan.dropped = append([]providers.Message(nil), history[1:]...)
	}
	plan.stillOver = true
	plan.err = fmt.Errorf(
		"上下文仍超出窗口：无法在不丢弃当前用户消息的前提下压缩单回合历史；" +
			"请增大 context_window、降低 max_tokens，或减小单次工具输出后重试")
	return plan
}

// bestSingleTurnKeep 选择单回合内最激进的合法切点：保留首条用户消息与一个后缀。
// 切点只落在 assistant 消息上，避免把 assistant(tool_calls) 与其 tool 结果拆开。
// 优先保留最近的完整工具组（含 tool 结果），其次保留最近一条 assistant 文本。
func bestSingleTurnKeep(
	history []providers.Message,
	overBudget func([]providers.Message) bool,
) ([]providers.Message, int, bool) {
	if len(history) <= 1 {
		return nil, 0, false
	}
	head := history[:1]
	for i := len(history) - 1; i >= 1; i-- {
		if history[i].Role != "assistant" || len(history[i].ToolCalls) == 0 {
			continue
		}
		candidate := append(append([]providers.Message(nil), head...), history[i:]...)
		if !overBudget(candidate) {
			return candidate, i, true
		}
	}
	for i := len(history) - 1; i >= 1; i-- {
		if history[i].Role != "assistant" || len(history[i].ToolCalls) > 0 {
			continue
		}
		candidate := append(append([]providers.Message(nil), head...), history[i:]...)
		if !overBudget(candidate) {
			return candidate, i, true
		}
	}
	return nil, 0, false
}

// singleTurnDigestKeep 构造单回合的保底视图：当前用户消息 + 工具结果摘要。
func singleTurnDigestKeep(history []providers.Message) []providers.Message {
	kept := append([]providers.Message(nil), history[:1]...)
	if digest := buildToolResultDigest(history); digest != "" {
		kept = append(kept, providers.Message{Role: "assistant", Content: digest})
	}
	return kept
}

// dropOldestTurnsUntilFit 从 stable 中按完整回合从旧到新丢弃，直到 protected+剩余内容
// 回到预算内；受保护的 protected 尾部绝不进入候选丢弃范围。
func dropOldestTurnsUntilFit(
	stable, protected []providers.Message,
	overBudget func([]providers.Message) bool,
) (kept, dropped []providers.Message, droppedTurns int) {
	keptProtected := append([]providers.Message(nil), protected...)
	if len(stable) == 0 {
		return keptProtected, nil, 0
	}
	turns := parseTurnBoundaries(stable)
	if len(turns) == 0 {
		// stable 可能不含任何完整回合边界（例如只剩 assistant/tool 消息）；
		// 此时无法安全丢弃，保留 stable + protected，避免对空 turns 取 [1:] 触发 panic。
		kept := append([]providers.Message(nil), stable...)
		kept = append(kept, keptProtected...)
		return kept, nil, 0
	}
	for _, start := range turns[1:] {
		candidate := append(append([]providers.Message(nil), stable[start:]...), keptProtected...)
		if !overBudget(candidate) {
			droppedPrefix := append([]providers.Message(nil), stable[:start]...)
			return candidate, droppedPrefix, len(parseTurnBoundaries(droppedPrefix))
		}
	}
	return keptProtected, append([]providers.Message(nil), stable...), len(turns)
}

// dropOldestTurns 丢弃 stable 中最旧的 dropTurns 个完整回合。
func dropOldestTurns(
	stable []providers.Message,
	dropTurns int,
) (kept, dropped []providers.Message, droppedTurns int) {
	if dropTurns <= 0 || len(stable) == 0 {
		return append([]providers.Message(nil), stable...), nil, 0
	}
	turns := parseTurnBoundaries(stable)
	if len(turns) == 0 || dropTurns >= len(turns) {
		return nil, append([]providers.Message(nil), stable...), len(turns)
	}
	cut := turns[dropTurns]
	return append([]providers.Message(nil), stable[cut:]...),
		append([]providers.Message(nil), stable[:cut]...),
		dropTurns
}

// buildStructuredCompressionSummary 生成强压后的结构化摘要：
// 丢弃条数/回合数 + 已丢弃关键内容摘要 + 保留要点 + 受保护当前回合说明，
// 并与已有摘要拼接。它取代旧实现里只有“已丢弃 N 条”的一句 note。
func buildStructuredCompressionSummary(existing string, plan compressionPlan) string {
	var b strings.Builder
	if existing != "" {
		b.WriteString(existing)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "【紧急压缩】因超出上下文上限，已丢弃最早的 %d 条消息（%d 个完整回合）。",
		len(plan.dropped), plan.droppedTurns)
	b.WriteString("\n【压缩摘要】")
	if plan.protected > 0 {
		fmt.Fprintf(&b, "\n- 保护：当前回合的 %d 条已持久化消息保留在上下文中，未被丢弃。", plan.protected)
	}
	if plan.prunedToolResults > 0 || plan.droppedToolResults > 0 {
		fmt.Fprintf(&b, "\n- 工具输出：中段已裁剪并写入 spill（完整输出可按定位符回读）；深度裁剪 %d 条、标准裁剪 %d 条。",
			plan.prunedToolResults, plan.droppedToolResults)
	}
	fmt.Fprintf(&b, "\n- 保留：最近 %d 个完整回合、共 %d 条消息。", plan.keptTurns, len(plan.kept))
	if len(plan.dropped) > 0 {
		b.WriteString("\n- 关键内容（已丢弃部分）：")
		const (
			maxSummaryEntries = 8
			maxEntryRunes     = 80
		)
		for i, msg := range plan.dropped {
			if i >= maxSummaryEntries {
				fmt.Fprintf(&b, "\n  - …（其余 %d 条省略）", len(plan.dropped)-maxSummaryEntries)
				break
			}
			content := strings.TrimSpace(msg.Content)
			if content == "" && len(msg.ToolCalls) > 0 {
				content = fmt.Sprintf("[%d 个工具调用]", len(msg.ToolCalls))
			}
			fmt.Fprintf(&b, "\n  - %s: %s", msg.Role, truncateSummaryText(content, maxEntryRunes))
		}
	}
	b.WriteString("\n【保留要点】")
	if userContent := lastRoleContent(plan.kept, "user"); userContent != "" {
		fmt.Fprintf(&b, "\n- 最近用户消息：%s", truncateSummaryText(userContent, 120))
	}
	if toolContent := lastRoleContent(plan.kept, "tool"); toolContent != "" {
		fmt.Fprintf(&b, "\n- 最近工具结果：%s", truncateSummaryText(toolContent, 120))
	}
	if b.Len() == 0 {
		b.WriteString("无")
	}
	return b.String()
}

// buildToolResultDigest 汇总一组消息中的工具结果，供单回合保底视图与摘要使用。
func buildToolResultDigest(messages []providers.Message) string {
	toolCount := 0
	last := ""
	for _, msg := range messages {
		if msg.Role != "tool" || strings.TrimSpace(msg.Content) == "" {
			continue
		}
		toolCount++
		last = msg.Content
	}
	if toolCount == 0 {
		return ""
	}
	return fmt.Sprintf(
		"【压缩摘要】为控制上下文，本回合中段的工具输出已折叠；共 %d 条工具结果，最后一条摘要：%s",
		toolCount, truncateSummaryText(last, 400))
}

// lastRoleContent 返回 messages 中最后一个指定 role 的非空内容。
func lastRoleContent(messages []providers.Message, role string) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != role {
			continue
		}
		if content := strings.TrimSpace(messages[i].Content); content != "" {
			return content
		}
	}
	return ""
}

// truncateSummaryText 按 Unicode 码点截断摘要文本。
func truncateSummaryText(text string, maxRunes int) string {
	runes := []rune(text)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes]) + "…"
}

// isHistoryOverBudget 估算持久历史加摘要和输出预留是否会超出 agent 的上下文窗口。
// 该层拿不到工具定义，因此估算只覆盖消息侧；完整请求检查仍由 isOverContextBudget 负责。
func (m *legacyContextManager) isHistoryOverBudget(
	agent *AgentInstance,
	history []providers.Message,
	summary string,
) bool {
	return m.isHistoryOverBudgetWithOverhead(agent, history, summary, 0)
}

// isHistoryOverBudgetWithOverhead 在消息侧估算之外加入固定请求开销
// （通常是工具定义 token），使强压判断与真实请求口径一致。
func (m *legacyContextManager) isHistoryOverBudgetWithOverhead(
	agent *AgentInstance,
	history []providers.Message,
	summary string,
	overheadTokens int,
) bool {
	messages := make([]providers.Message, 0, len(history)+1)
	if summary != "" {
		messages = append(messages, providers.Message{Role: "system", Content: summary})
	}
	messages = append(messages, history...)
	return estimateMessagesTokens(messages)+overheadTokens+agent.MaxTokens > agent.ContextWindow
}

func (m *legacyContextManager) summarizeSession(agent *AgentInstance, sessionKey string) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	history := agent.Sessions.GetHistory(sessionKey)
	summary := agent.Sessions.GetSummary(sessionKey)

	if len(history) <= 4 {
		return
	}

	safeCut := findSafeBoundary(history, len(history)-4)
	if safeCut <= 0 {
		return
	}
	keepCount := len(history) - safeCut
	toSummarize := history[:safeCut]

	maxMessageTokens := agent.ContextWindow / 2
	validMessages := make([]providers.Message, 0)
	omitted := false

	for _, msg := range toSummarize {
		if msg.Role != "user" && msg.Role != "assistant" {
			continue
		}
		if isSummarizableContextMessage(msg) {
			continue
		}
		msgTokens := len(msg.Content) / 2
		if msgTokens > maxMessageTokens {
			omitted = true
			continue
		}
		validMessages = append(validMessages, msg)
	}

	if len(validMessages) == 0 {
		return
	}

	const (
		maxSummarizationMessages = 10
		llmMaxRetries            = 3
	)

	var finalSummary string
	if len(validMessages) > maxSummarizationMessages {
		mid := len(validMessages) / 2
		mid = m.findNearestUserMessage(validMessages, mid)
		// findNearestUserMessage 可能返回 0：当 validMessages[0] 是唯一
		// 的 user turn、且到中点之间没有新的 user 边界时，向后搜索会
		// 回到 0。直接切分会产生空的 part1，summarizeBatch 只发送
		// “对话内容：”而无任何消息（线上 48-token 空摘要请求的根因）。
		// 这里保证两段均非空；无法找到 user 边界时按中点切分。
		if mid <= 0 || mid >= len(validMessages) {
			mid = len(validMessages) / 2
		}
		if mid <= 0 {
			mid = 1
		}
		if mid >= len(validMessages) {
			mid = len(validMessages) - 1
		}

		part1 := validMessages[:mid]
		part2 := validMessages[mid:]

		s1, _ := m.summarizeBatch(ctx, agent, part1, "")
		s2, _ := m.summarizeBatch(ctx, agent, part2, "")

		mergePrompt := fmt.Sprintf(
			"把以下两段对话摘要合并为一段连贯摘要：\n\n1：%s\n\n2：%s",
			s1, s2,
		)

		resp, err := m.retryLLMCall(ctx, agent, mergePrompt, llmMaxRetries)
		if err == nil && resp.Content != "" {
			finalSummary = resp.Content
		} else {
			finalSummary = s1 + " " + s2
		}
	} else {
		finalSummary, _ = m.summarizeBatch(ctx, agent, validMessages, summary)
	}

	if omitted && finalSummary != "" {
		finalSummary += "\n[说明：为提升效率，部分过长消息未纳入本摘要。]"
	}

	if finalSummary != "" {
		applied, kept := m.applySummaryIfUnchanged(
			agent, sessionKey, history, summary, finalSummary, keepCount)
		if applied {
			m.al.emitEvent(
				runtimeevents.KindAgentSessionSummarize,
				m.al.newTurnEventScope(agent.ID, sessionKey, nil).meta(0, "summarizeSession", "turn.session.summarize"),
				SessionSummarizePayload{
					SummarizedMessages: len(validMessages),
					KeptMessages:       kept,
					SummaryLen:         len(finalSummary),
					OmittedOversized:   omitted,
				},
			)
		}
	}
}

// applySummaryIfUnchanged 仅在会话仍与其（耗时数秒的）LLM 调用之前
// 所取的快照一致时，才应用摘要器的结果。
//
// OPEN-04：持久上下文注入（ContextSource / supersede / task-state）
// 会在摘要器等待模型期间追加消息。此时简单的
// TruncateHistory(keepCount) 会切进保留的尾部，静默丢弃
// 最近最旧的一个回合或刚刚注入的上下文消息。因此
// 我们改在 writeMu 下重新读取会话：
//   - 如果摘要或稳定前缀发生变化（压缩/摘要发生竞争），则
//     放弃过期的摘要（较新的写入者胜出；下一轮会重试）；
//   - 如果只是追加了新消息，则按追加增量偏移截断位置，
//     从而恰好丢弃已摘要的前缀，并完整保留
//     保留的尾部（包括调用期间追加的上下文）。
func (m *legacyContextManager) applySummaryIfUnchanged(
	agent *AgentInstance,
	sessionKey string,
	snapshotHistory []providers.Message,
	snapshotSummary string,
	finalSummary string,
	keepCount int,
) (bool, int) {
	if agent == nil || keepCount <= 0 {
		return false, 0
	}

	m.writeMu.Lock()
	defer m.writeMu.Unlock()

	current := agent.Sessions.GetHistory(sessionKey)
	currentSummary := agent.Sessions.GetSummary(sessionKey)
	if currentSummary != snapshotSummary {
		logger.DebugCF("agent", "Summarize apply abandoned: summary changed during LLM call", map[string]any{
			"session_key":      sessionKey,
			"snapshot_summary": len(snapshotSummary),
			"current_summary":  len(currentSummary),
		})
		return false, 0
	}
	if len(current) < len(snapshotHistory) || !sameMessagePrefix(current, snapshotHistory) {
		logger.DebugCF("agent", "Summarize apply abandoned: history changed during LLM call", map[string]any{
			"session_key":    sessionKey,
			"snapshot_count": len(snapshotHistory),
			"current_count":  len(current),
		})
		return false, 0
	}

	appended := len(current) - len(snapshotHistory)
	kept := keepCount + appended
	if kept <= 0 || kept > len(current) {
		return false, 0
	}

	agent.Sessions.SetSummary(sessionKey, finalSummary)
	agent.Sessions.TruncateHistory(sessionKey, kept)
	agent.Sessions.Save(sessionKey)
	return true, kept
}

// sameMessagePrefix 报告 current[:len(prefix)] 是否与
// prefix 完全相同。两个切片都来自同一个会话存储；JSONL 重放会产生
// 相等的值，因此深度相等是最廉价且可靠的版本检查。
func sameMessagePrefix(current, prefix []providers.Message) bool {
	if len(current) < len(prefix) {
		return false
	}
	return reflect.DeepEqual(current[:len(prefix)], prefix)
}

// isSummarizableContextMessage 报告 msg 是否为运行时注入、必须排除在对话摘要之外的上下文。
// 上下文消息携带大型、瞬态的指令/任务/状态块，上下文投影器本来就会重建它们，
// 把它们写进摘要只会让摘要充斥非对话材料。
// 自主任务轮次消息是真实的用户可见轮次起点，因此保留在摘要中。
func isSummarizableContextMessage(msg providers.Message) bool {
	return msg.IsContextMessage() && msg.Context.Kind != protocoltypes.ContextKindTaskRound
}

func (m *legacyContextManager) findNearestUserMessage(messages []providers.Message, mid int) int {
	originalMid := mid

	for mid > 0 && !isTurnBoundary(messages[mid]) {
		mid--
	}

	if isTurnBoundary(messages[mid]) {
		return mid
	}

	mid = originalMid
	for mid < len(messages) && !isTurnBoundary(messages[mid]) {
		mid++
	}

	if mid < len(messages) {
		return mid
	}

	return originalMid
}

func (m *legacyContextManager) retryLLMCall(
	ctx context.Context,
	agent *AgentInstance,
	prompt string,
	maxRetries int,
) (*providers.LLMResponse, error) {
	const llmTemperature = 0.3

	var resp *providers.LLMResponse
	var err error

	for attempt := 0; attempt < maxRetries; attempt++ {
		m.al.activeRequestsInc()
		resp, err = func() (*providers.LLMResponse, error) {
			defer m.al.activeRequestsDec()
			return agent.Provider.Chat(
				ctx,
				[]providers.Message{{Role: "user", Content: prompt}},
				nil,
				agent.Model,
				map[string]any{
					"max_tokens":       agent.MaxTokens,
					"temperature":      llmTemperature,
					"prompt_cache_key": agent.ID,
				},
			)
		}()

		if err == nil && resp != nil && resp.Content != "" {
			return resp, nil
		}
		if attempt < maxRetries-1 {
			time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
		}
	}

	return resp, err
}

func (m *legacyContextManager) summarizeBatch(
	ctx context.Context,
	agent *AgentInstance,
	batch []providers.Message,
	existingSummary string,
) (string, error) {
	const (
		llmMaxRetries             = 3
		fallbackMinContentLength  = 200
		fallbackMaxContentPercent = 10
	)

	if len(batch) == 0 {
		// 防御：空 batch 不能生成只有提示前缀的摘要请求。
		return existingSummary, nil
	}

	var sb strings.Builder
	sb.WriteString("为以下对话片段生成简明摘要，保留核心上下文与关键要点。\n")
	if existingSummary != "" {
		sb.WriteString("已有上下文：")
		sb.WriteString(existingSummary)
		sb.WriteString("\n")
	}
	sb.WriteString("\n对话内容：\n")
	for _, msg := range batch {
		fmt.Fprintf(&sb, "%s: %s\n", msg.Role, msg.Content)
	}
	prompt := sb.String()

	response, err := m.retryLLMCall(ctx, agent, prompt, llmMaxRetries)
	if err == nil && response.Content != "" {
		return strings.TrimSpace(response.Content), nil
	}

	var fallback strings.Builder
	fallback.WriteString("对话摘要：")
	for i, msg := range batch {
		if i > 0 {
			fallback.WriteString(" | ")
		}
		content := strings.TrimSpace(msg.Content)
		runes := []rune(content)
		if len(runes) == 0 {
			fallback.WriteString(fmt.Sprintf("%s: ", msg.Role))
			continue
		}

		keepLength := len(runes) * fallbackMaxContentPercent / 100
		if keepLength < fallbackMinContentLength {
			keepLength = fallbackMinContentLength
		}
		if keepLength > len(runes) {
			keepLength = len(runes)
		}

		content = string(runes[:keepLength])
		if keepLength < len(runes) {
			content += "..."
		}
		fallback.WriteString(fmt.Sprintf("%s: %s", msg.Role, content))
	}
	return fallback.String(), nil
}

func (m *legacyContextManager) estimateTokens(messages []providers.Message) int {
	total := 0
	for _, msg := range messages {
		total += EstimateMessageTokens(msg)
	}
	return total
}
