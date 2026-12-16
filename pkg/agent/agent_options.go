package agent

import (
	"github.com/rlds/chagent/pkg/access"
	runtimeevents "github.com/rlds/chagent/pkg/events"
)

// AgentLoopOption 在构造时配置 AgentLoop。
type AgentLoopOption func(*AgentLoop)

// WithRuntimeEvents 注入用于新观测 API 的运行时事件总线。
//
// 注入的总线视为由外部所有，AgentLoop.Close 不会将其关闭。
// 传入 nil 时保留默认的自有运行时总线。
func WithRuntimeEvents(bus runtimeevents.Bus) AgentLoopOption {
	return func(al *AgentLoop) {
		if bus == nil {
			return
		}
		al.runtimeEvents = bus
		al.ownsRuntimeEvents = false
	}
}

// WithAccessEngine 注入外部访问控制引擎（测试/嵌入式用法）。
// 注入的引擎所有权仍归调用方：AgentLoop.Close 不会关闭它。
func WithAccessEngine(engine *access.Engine) AgentLoopOption {
	return func(al *AgentLoop) {
		if engine == nil {
			return
		}
		al.accessEngineOpt = engine
	}
}

// WithAccessAuditUploader 注入 Server 审计上报通道（T31-084 经 Client 转发）。
// 未注入时审计仅落本地 JSONL（Server 不可达时的本地兜底）。
func WithAccessAuditUploader(uploader access.AuditUploader) AgentLoopOption {
	return func(al *AgentLoop) {
		al.accessAuditUploader = uploader
	}
}

// WithAccessChatApprover 注入聊天降级审批实现（T31-084；契约 §8.5）。
func WithAccessChatApprover(approver access.ChatApprover) AgentLoopOption {
	return func(al *AgentLoop) {
		al.accessChatApprover = approver
	}
}

// WithToolLayerGatedTools 声明已由工具层（T31-082/083）自行 Gate 的工具。
// agent 层 Gate 会跳过这些工具，避免“先消耗租约、工具层再判定”导致误拒绝。
func WithToolLayerGatedTools(tools ...string) AgentLoopOption {
	return func(al *AgentLoop) {
		al.MarkToolAccessGatedAtToolLayer(tools...)
	}
}
