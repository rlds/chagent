package access

import (
	"testing"
	"time"
)

func TestHandoffRecordConsumeInternal(t *testing.T) {
	e := &Engine{now: time.Now, handoffs: newHandoffStore()}
	req := Request{AgentID: "a", SessionKey: "s", TurnID: "t", Tool: "read_file",
		Resource: Resource{Kind: KindFS, Path: "/tmp/x"}, Ops: []Op{OpRead}, ArgsDigest: "sha256:abc"}
	e.recordHandoff(req, Decision{Kind: DecisionAllow}, nil)
	call := ToolCall{Tool: "read_file", AgentID: "a", SessionKey: "s", TurnID: "t", ArgsDigest: "sha256:abc"}
	decision, _, ok := e.ConsumeHandoff(call, Resource{Kind: KindFS, Path: "/tmp/x"}, []Op{OpRead})
	if !ok || !decision.Allowed() {
		t.Fatalf("handoff miss: ok=%v decision=%+v", ok, decision)
	}
}
