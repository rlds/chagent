package openai_compat

import (
	"sync/atomic"
	"time"

	"github.com/rlds/chagent/pkg/logger"
)

type llmRequestPhase int32

const (
	llmPhaseRequestBuild llmRequestPhase = iota
	llmPhaseRequestSent
	llmPhaseResponseHeaders
	llmPhaseResponseBody
	llmPhaseDone
)

func (p llmRequestPhase) String() string {
	switch p {
	case llmPhaseRequestBuild:
		return "request_build"
	case llmPhaseRequestSent:
		return "request_sent"
	case llmPhaseResponseHeaders:
		return "response_headers"
	case llmPhaseResponseBody:
		return "response_body"
	case llmPhaseDone:
		return "done"
	default:
		return "unknown"
	}
}

func phaseString(value int32) string {
	return llmRequestPhase(value).String()
}

// watchLLMRequest 在请求长时间未完成时周期性输出告警。
// 它只做观测，不取消请求，不改变调用方行为。
func watchLLMRequest(model string, start time.Time, phase *atomic.Int32, done <-chan struct{}) {
	if phase == nil || done == nil {
		return
	}
	ticker := time.NewTicker(llmRequestWatchdogEvery)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			logger.WarnCF("provider.openai_compat", "LLM request still in flight", map[string]any{
				"model":   model,
				"phase":   phaseString(phase.Load()),
				"elapsed": time.Since(start).String(),
			})
		}
	}
}

func logSlowLLMRequest(model, phase string, elapsed time.Duration, err error) {
	fields := map[string]any{
		"model":   model,
		"phase":   phase,
		"elapsed": elapsed.String(),
	}
	if err != nil {
		fields["error"] = err.Error()
	}
	logger.WarnCF("provider.openai_compat", "Slow LLM request", fields)
}
