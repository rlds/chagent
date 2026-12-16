package access_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/access"
)

// TestAuditLocalJSONL 验证本地审计：JSONL 追加、0600 权限、按月文件名。
func TestAuditLocalJSONL(t *testing.T) {
	workspace := t.TempDir()
	audit := access.NewAudit(access.AuditOptions{Workspace: workspace, LocalEnabled: true})
	defer audit.Close()

	resource := access.Resource{Kind: access.KindFS, Path: "/opt/data/x"}
	audit.Record(access.Event{
		EventType: access.EventDeny,
		Tool:      "read_file",
		Resource:  &resource,
		Ops:       []access.Op{access.OpRead},
		Decision:  "deny",
		Reason:    "测试拒绝",
	})
	audit.Record(access.Event{
		EventType: access.EventUse,
		Tool:      "read_file",
		Resource:  &resource,
		Decision:  "allow",
	})
	if err := audit.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}

	dir := filepath.Join(workspace, "state", "access")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("审计文件数量 = %d, err=%v", len(entries), err)
	}
	name := entries[0].Name()
	if !strings.HasPrefix(name, "audit-") || !strings.HasSuffix(name, ".jsonl") {
		t.Fatalf("审计文件名 = %q", name)
	}
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("审计文件权限 = %o, want 600", perm)
	}
	lines := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(dir, name))), "\n")
	if len(lines) != 2 {
		t.Fatalf("审计行数 = %d, want 2", len(lines))
	}
	var first access.Event
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("解析审计行失败：%v", err)
	}
	if first.EventType != access.EventDeny || first.Decision != "deny" {
		t.Fatalf("审计事件 = %+v", first)
	}
	if first.Time.IsZero() {
		t.Fatal("审计事件缺少时间戳")
	}
}

// TestAuditServerUploadFailureFallsBackLocal 验证 Server 不可达时本地兜底。
func TestAuditServerUploadFailureFallsBackLocal(t *testing.T) {
	workspace := t.TempDir()
	uploader := &failingUploader{}
	audit := access.NewAudit(access.AuditOptions{
		Workspace:     workspace,
		LocalEnabled:  true,
		ServerEnabled: true,
		Uploader:      uploader,
		FlushInterval: 10 * time.Millisecond,
		BatchSize:     2,
	})
	defer audit.Close()

	for i := 0; i < 3; i++ {
		audit.Record(access.Event{EventType: access.EventUse, Tool: "read_file", Decision: "allow"})
		uploader.waitCalls(t)
	}
	deadline := time.Now().Add(2 * time.Second)
	var uploadErrors int64
	for time.Now().Before(deadline) {
		_, uploadErrors, _ = audit.Stats()
		if uploadErrors > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if uploadErrors == 0 {
		t.Fatal("Server 上报失败应被计数")
	}
	if uploader.callCount() == 0 {
		t.Fatal("应尝试过 Server 上报")
	}
	// 本地 JSONL 仍然完整（兜底）。
	entries, err := os.ReadDir(filepath.Join(workspace, "state", "access"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("本地审计文件缺失：err=%v", err)
	}
	data := readFile(t, filepath.Join(workspace, "state", "access", entries[0].Name()))
	if got := strings.Count(strings.TrimSpace(data), "\n") + 1; got != 3 {
		t.Fatalf("本地审计记录 = %d, want 3", got)
	}
}

func TestAccessFrameRoundTrip(t *testing.T) {
	request := access.Request{
		ID:         "req-1",
		AgentID:    "agent-a",
		SessionKey: "s1",
		TurnID:     "t1",
		Tool:       "exec_program",
		ToolCallID: "call-1",
		Resource:   access.Resource{Kind: access.KindProc, Program: "/usr/bin/osascript"},
		Ops:        []access.Op{access.OpExec},
		ArgsDigest: "sha256:abc",
		Risk:       access.RiskHigh,
		Reason:     "模型理由（不可信）",
	}
	frame, err := access.NewAccessRequestFrame(request, 120)
	if err != nil {
		t.Fatalf("NewAccessRequestFrame() error = %v", err)
	}
	if frame.Type != access.FrameAccessRequest || frame.ID != "req-1" {
		t.Fatalf("frame = %+v", frame)
	}
	var decoded access.AccessRequestPayload
	if err := frame.DecodePayload(&decoded); err != nil {
		t.Fatalf("DecodePayload() error = %v", err)
	}
	if decoded.RequestID != request.ID || decoded.Resource.Program != "/usr/bin/osascript" {
		t.Fatalf("decoded = %+v", decoded)
	}
	if decoded.TTLHintSeconds != 120 {
		t.Fatalf("TTLHintSeconds = %d, want 120", decoded.TTLHintSeconds)
	}

	lease := signedLease(t, nil)
	decisionFrame, err := access.NewAccessDecisionFrame(access.AccessDecisionPayload{
		RequestID: "req-1",
		Decision:  "approve",
		Scope:     access.LeaseScopeOnce,
		Lease:     &lease,
	})
	if err != nil {
		t.Fatalf("NewAccessDecisionFrame() error = %v", err)
	}
	var decision access.AccessDecisionPayload
	if err := decisionFrame.DecodePayload(&decision); err != nil {
		t.Fatalf("DecodePayload(decision) error = %v", err)
	}
	if !decision.IsApprove() || decision.Lease == nil || decision.Lease.ID != lease.ID {
		t.Fatalf("decision = %+v", decision)
	}

	cancelFrame, err := access.NewAccessCancelFrame(access.AccessCancelPayload{RequestID: "req-1", Reason: "timeout"})
	if err != nil {
		t.Fatalf("NewAccessCancelFrame() error = %v", err)
	}
	if cancelFrame.ID != "req-1" {
		t.Fatalf("cancel frame id = %q", cancelFrame.ID)
	}

	if err := (access.Frame{Type: "unknown"}).Validate(); err == nil {
		t.Fatal("未知帧类型必须校验失败")
	}
	if err := frame.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestArgsDigestStable(t *testing.T) {
	left := access.ArgsDigest(map[string]any{"b": 2, "a": map[string]any{"y": 1, "x": "z"}})
	right := access.ArgsDigest(map[string]any{"a": map[string]any{"x": "z", "y": 1}, "b": 2})
	if left == "" || left != right {
		t.Fatalf("参数摘要应稳定：left=%s right=%s", left, right)
	}
	if empty := access.ArgsDigest(nil); empty != "" {
		t.Fatalf("空参数摘要 = %q, want 空", empty)
	}
}

type failingUploader struct {
	mu    sync.Mutex
	calls int
}

func (u *failingUploader) UploadAccessEvents(ctx context.Context, events []access.Event) error {
	u.mu.Lock()
	u.calls++
	u.mu.Unlock()
	return errors.New("server unreachable")
}

func (u *failingUploader) callCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func (u *failingUploader) waitCalls(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if u.callCount() > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	return string(data)
}
