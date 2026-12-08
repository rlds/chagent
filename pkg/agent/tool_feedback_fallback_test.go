package agent

import (
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/utils"
)

func TestToolFeedbackExplanationFromMessages_TruncatesLongFallback(t *testing.T) {
	long := strings.Repeat("这是一段很长的用户任务内容，", 300)
	messages := []providers.Message{{Role: "user", Content: long}}

	got := toolFeedbackExplanationFromMessages(messages)

	if got != utils.ToolFeedbackContinuationHint {
		t.Fatalf("explanation = %q, want hint only for long content", got)
	}
	if got != utils.ToolFeedbackContinuationHint {
		t.Fatalf("explanation = %q, want hint only for long content", got)
	}
	if strings.Contains(got, long) {
		t.Fatal("explanation must not contain the full long user content")
	}
}

func TestToolFeedbackExplanationForToolCall_TruncatesLongFallback(t *testing.T) {
	long := strings.Repeat("long user instruction ", 200)
	response := &providers.LLMResponse{
		Content: "",
		ToolCalls: []providers.ToolCall{{
			ID:   "call_1",
			Name: "read_file",
		}},
	}
	messages := []providers.Message{{Role: "user", Content: long}}

	got := toolFeedbackExplanationForToolCall(response, response.ToolCalls[0], messages)

	if got != utils.ToolFeedbackContinuationHint {
		t.Fatalf("explanation = %q, want hint only for long content", got)
	}
	if strings.Contains(got, long) {
		t.Fatal("explanation must not contain the full long user content")
	}
}

func TestToolFeedbackExplanationFromMessages_KeepsShortFallback(t *testing.T) {
	messages := []providers.Message{{Role: "user", Content: "check file"}}

	got := toolFeedbackExplanationFromMessages(messages)
	want := utils.ToolFeedbackContinuationHint + ": check file"
	if got != want {
		t.Fatalf("explanation = %q, want %q", got, want)
	}
}
