package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/commands"
	"github.com/rlds/chagent/pkg/constants"
	runtimeevents "github.com/rlds/chagent/pkg/events"
	"github.com/rlds/chagent/pkg/logger"
	integrationtools "github.com/rlds/chagent/pkg/tools/integration"
)

// T-INTERACT-01 交互提问的运行时事件。沿用 runtimeevents，不新增协议帧。
const (
	questionEventAsked    runtimeevents.Kind = "agent.question.asked"
	questionEventAnswered runtimeevents.Kind = "agent.question.answered"
	questionEventTimeout  runtimeevents.Kind = "agent.question.timeout"
	questionEventCanceled runtimeevents.Kind = "agent.question.canceled"
	questionEventFailed   runtimeevents.Kind = "agent.question.error"
)

// questionPublishTimeout 限制问题消息的发布等待：出站总线满时不能让
// 工具在“尚未开始等待回答”之前无限阻塞。
const questionPublishTimeout = 5 * time.Second

// questionEventPayload 是 agent.question.* 事件的观测载荷。
type questionEventPayload struct {
	Channel       string `json:"channel,omitempty"`
	ChatID        string `json:"chat_id,omitempty"`
	Question      string `json:"question,omitempty"`
	OptionCount   int    `json:"option_count,omitempty"`
	AllowFreeText bool   `json:"allow_free_text,omitempty"`
	TimeoutSecs   int    `json:"timeout_seconds,omitempty"`
	Status        string `json:"status"`
	Answer        string `json:"answer,omitempty"`
	OptionIndex   int    `json:"option_index,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// questionBrokerRef 返回（必要时懒创建）问题 broker。
func (al *AgentLoop) questionBrokerRef() *questionBroker {
	if al == nil {
		return nil
	}
	al.questionMu.Lock()
	defer al.questionMu.Unlock()
	if al.questions == nil {
		al.questions = newQuestionBroker()
	}
	return al.questions
}

// currentQuestionBroker 返回已存在的 broker，不创建新的。
func (al *AgentLoop) currentQuestionBroker() *questionBroker {
	if al == nil {
		return nil
	}
	al.questionMu.Lock()
	defer al.questionMu.Unlock()
	return al.questions
}

// handlePendingQuestionInbound 在 AgentLoop.Run 的会话占位/路由之前拦截入站消息：
// 若该消息的 channel+chatID 命中未回答的提问，则把内容作为答案交付给等待方，
// 不新起回合、不重复写历史。返回 true 表示消息已被消费。
//
// /stop 必须优先走既有 HardAbort 路径：这里先取消等待中的提问（令工具返回
// canceled），再把消息交回主循环的命令处理逻辑。
func (al *AgentLoop) handlePendingQuestionInbound(msg bus.InboundMessage) bool {
	broker := al.currentQuestionBroker()
	if broker == nil {
		return false
	}
	key := questionKey(msg.Channel, msg.ChatID)
	if key == "" || !broker.hasPending(key) {
		return false
	}

	if cmdName, ok := commands.CommandName(msg.Content); ok && cmdName == "stop" {
		broker.cancel(key)
		logger.InfoCF("agent", "Pending question canceled by /stop",
			map[string]any{"channel": msg.Channel, "chat_id": msg.ChatID})
		return false
	}

	if broker.deliver(key, msg.Content) {
		logger.InfoCF("agent", "Pending question answered",
			map[string]any{
				"channel":     msg.Channel,
				"chat_id":     msg.ChatID,
				"answer_len":  len(msg.Content),
				"session_key": msg.SessionKey,
			})
		return true
	}
	return false
}

// askUserQuestion 是注入给 ask_user_question 工具的阻塞提问回调。
//
// 它只阻塞当前工具调用（即本回合 worker），不占 agent 主循环：
// 问题经既有 bus.PublishOutbound 以普通 assistant 消息发送；用户回复由
// handlePendingQuestionInbound 在入站链路上按 channel+chatID 交付。
// 不做 TurnSource 限制：任意带有效 channel+chatID 的回合都可提问。
func (al *AgentLoop) askUserQuestion(
	ctx context.Context,
	req integrationtools.AskRequest,
) integrationtools.AskResult {
	channel := strings.TrimSpace(req.Channel)
	chatID := strings.TrimSpace(req.ChatID)
	if channel == "" || chatID == "" || constants.IsInternalChannel(channel) {
		return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
			Status:  integrationtools.AskStatusError,
			Message: "当前回合没有有效的交互目标（缺少可用的 channel/chatID），无法向用户提问。",
		})
	}
	if al == nil {
		return integrationtools.AskResult{
			Status:  integrationtools.AskStatusError,
			Message: "交互提问未接入 agent 运行时。",
		}
	}

	// 补齐上下文派生的 agent/session/workspace，供事件观测与取消作用域使用。
	if ts := turnStateFromContext(ctx); ts != nil {
		if strings.TrimSpace(req.AgentID) == "" {
			req.AgentID = ts.agentID
		}
		if strings.TrimSpace(req.SessionKey) == "" {
			req.SessionKey = ts.sessionKey
		}
		if strings.TrimSpace(req.Workspace) == "" {
			req.Workspace = ts.workspace
		}
	}

	broker := al.questionBrokerRef()
	key := questionKey(channel, chatID)
	pending, err := broker.register(key, channel, chatID, req.SessionKey, req.AgentID, req.Question, req.Options)
	if err != nil {
		return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
			Status:  integrationtools.AskStatusError,
			Message: "无法开始提问：" + err.Error() + "；请直接继续执行，不要重复提问。",
		})
	}
	// 任何提前返回（含 panic 展开）都不能遗留 pending。
	defer broker.cancel(key)

	content := integrationtools.FormatAskUserQuestionContent(req.Question, req.Options, req.AllowFreeText)
	if err := al.publishQuestionMessage(ctx, req, content); err != nil {
		return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
			Status:  integrationtools.AskStatusError,
			Message: "发送提问消息失败：" + err.Error(),
		})
	}

	al.emitQuestionKind(ctx, req, questionEventAsked, questionEventPayload{
		Channel:       channel,
		ChatID:        chatID,
		Question:      req.Question,
		OptionCount:   len(req.Options),
		AllowFreeText: req.AllowFreeText,
		TimeoutSecs:   int(req.Timeout / time.Second),
		Status:        "asked",
	})

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = time.Duration(integrationtools.AskUserQuestionDefaultTimeoutSeconds) * time.Second
	}
	if maxTimeout := time.Duration(integrationtools.AskUserQuestionMaxTimeoutSeconds) * time.Second; timeout > maxTimeout {
		timeout = maxTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case answer, ok := <-pending.replyCh:
		if !ok {
			return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
				Status: integrationtools.AskStatusCanceled,
			})
		}
		optionIndex, matched := integrationtools.MatchAskOption(answer, req.Options)
		if !matched && !req.AllowFreeText {
			return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
				Status:  integrationtools.AskStatusError,
				Message: "用户回答不是给定选项之一（allow_free_text=false），无法继续。",
			})
		}
		return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
			Status:      integrationtools.AskStatusAnswered,
			Answer:      answer,
			OptionIndex: optionIndex,
		})
	case <-ctx.Done():
		// 回合被 /stop 硬中止、进程关闭或父上下文取消。
		broker.cancel(key)
		return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
			Status: integrationtools.AskStatusCanceled,
		})
	case <-timer.C:
		if !broker.cancel(key) {
			// 超时与交付同时发生时优先保留已到达的回答。
			if answer, ok := <-pending.replyCh; ok {
				optionIndex, _ := integrationtools.MatchAskOption(answer, req.Options)
				return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
					Status:      integrationtools.AskStatusAnswered,
					Answer:      answer,
					OptionIndex: optionIndex,
				})
			}
		}
		return al.finishQuestionEvent(ctx, req, integrationtools.AskResult{
			Status: integrationtools.AskStatusTimeout,
		})
	}
}

// publishQuestionMessage 把问题作为普通 assistant 出站消息发送到当前对话。
// 不新增 payload 键：复用既有 outbound 结构与 turn 元数据。
func (al *AgentLoop) publishQuestionMessage(
	ctx context.Context,
	req integrationtools.AskRequest,
	content string,
) error {
	if al == nil || al.bus == nil {
		return errors.New("消息总线未配置")
	}

	msg := bus.OutboundMessage{
		Context:    bus.NewOutboundContext(req.Channel, req.ChatID, ""),
		AgentID:    req.AgentID,
		SessionKey: req.SessionKey,
		Content:    content,
	}
	if ts := turnStateFromContext(ctx); ts != nil {
		msg = outboundMessageForTurn(ts, content)
	}

	pubCtx, cancel := context.WithTimeout(ctx, questionPublishTimeout)
	defer cancel()
	if err := al.bus.PublishOutbound(pubCtx, msg); err != nil {
		return err
	}
	logger.InfoCF("agent", "Published outbound question",
		map[string]any{
			"channel":      req.Channel,
			"chat_id":      req.ChatID,
			"session_key":  req.SessionKey,
			"question_len": len(req.Question),
			"option_count": len(req.Options),
		})
	return nil
}

// finishQuestionEvent 记录提问终态事件并原样返回结果。
func (al *AgentLoop) finishQuestionEvent(
	ctx context.Context,
	req integrationtools.AskRequest,
	result integrationtools.AskResult,
) integrationtools.AskResult {
	payload := questionEventPayload{
		Channel:       strings.TrimSpace(req.Channel),
		ChatID:        strings.TrimSpace(req.ChatID),
		Question:      req.Question,
		OptionCount:   len(req.Options),
		AllowFreeText: req.AllowFreeText,
		TimeoutSecs:   int(req.Timeout / time.Second),
		Status:        string(result.Status),
		Answer:        result.Answer,
		OptionIndex:   result.OptionIndex,
		Reason:        result.Message,
	}
	al.emitQuestionEvent(ctx, req, payload)
	if result.Status == integrationtools.AskStatusError {
		logger.WarnCF("agent", "ask_user_question failed",
			map[string]any{
				"channel": req.Channel,
				"chat_id": req.ChatID,
				"reason":  result.Message,
			})
	}
	return result
}

// emitQuestionEvent 发布提问终态事件（answered/timeout/canceled/error）。
func (al *AgentLoop) emitQuestionEvent(
	ctx context.Context,
	req integrationtools.AskRequest,
	payload questionEventPayload,
) {
	al.emitQuestionKind(ctx, req, questionEventOfStatus(payload.Status), payload)
}

// emitQuestionKind 发布 agent.question.* 运行时事件（不阻塞主循环）。
func (al *AgentLoop) emitQuestionKind(
	ctx context.Context,
	req integrationtools.AskRequest,
	kind runtimeevents.Kind,
	payload questionEventPayload,
) {
	if al == nil {
		return
	}
	meta := HookMeta{
		AgentID:    strings.TrimSpace(req.AgentID),
		SessionKey: strings.TrimSpace(req.SessionKey),
		Source:     "askUserQuestion",
		TracePath:  "turn.question." + payload.Status,
	}
	if ts := turnStateFromContext(ctx); ts != nil {
		meta = ts.eventMeta("askUserQuestion", "turn.question."+payload.Status)
	}
	al.emitEvent(kind, meta, payload)
}

func questionEventOfStatus(status string) runtimeevents.Kind {
	switch integrationtools.AskStatus(status) {
	case integrationtools.AskStatusAnswered:
		return questionEventAnswered
	case integrationtools.AskStatusTimeout:
		return questionEventTimeout
	case integrationtools.AskStatusCanceled:
		return questionEventCanceled
	default:
		return questionEventFailed
	}
}

// cancelQuestionsForSession 在回合结束时清理该会话遗留的 pending。
func (al *AgentLoop) cancelQuestionsForSession(sessionKey string) int {
	broker := al.currentQuestionBroker()
	if broker == nil {
		return 0
	}
	return broker.cancelSession(sessionKey)
}

// cancelAllPendingQuestions 在 Stop/Close 时取消全部等待中的提问。
func (al *AgentLoop) cancelAllPendingQuestions() int {
	broker := al.currentQuestionBroker()
	if broker == nil {
		return 0
	}
	return broker.cancelAll()
}
