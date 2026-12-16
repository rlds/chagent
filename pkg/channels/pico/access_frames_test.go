package pico

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
)

// recordingAccessHandler 记录收到的访问控制帧与通道关闭事件。
type recordingAccessHandler struct {
	mu     sync.Mutex
	frames []access.Frame
	closed []string
}

func (h *recordingAccessHandler) HandleAccessFrame(_ context.Context, frame access.Frame) {
	h.mu.Lock()
	h.frames = append(h.frames, frame)
	h.mu.Unlock()
}

func (h *recordingAccessHandler) HandleAccessChannelClosed(sessionID string) {
	h.mu.Lock()
	h.closed = append(h.closed, sessionID)
	h.mu.Unlock()
}

func (h *recordingAccessHandler) frameCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.frames)
}

func (h *recordingAccessHandler) snapshotFrames() []access.Frame {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]access.Frame(nil), h.frames...)
}

func (h *recordingAccessHandler) snapshotClosed() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.closed...)
}

// TestPicoChannelSendAccessRequestFrame 验证 gateway 模式下行 access.request 帧。
func TestPicoChannelSendAccessRequestFrame(t *testing.T) {
	ch := newTestPicoChannel(t)
	ch.SetRunning(true)

	wsConn, received, cleanup := newTestPicoWebSocket(t)
	defer cleanup()
	ch.addConnForTest(&picoConn{id: "conn-access", sessionID: "sess-1", conn: wsConn})

	frame, err := access.NewAccessRequestFrame(access.Request{
		ID:         "req-1",
		Tool:       "exec_program",
		Resource:   access.Resource{Kind: access.KindProc, Program: "/usr/bin/osascript"},
		Ops:        []access.Op{access.OpExec},
		ArgsDigest: "sha256:abc",
	}, 120)
	if err != nil {
		t.Fatalf("NewAccessRequestFrame() error = %v", err)
	}
	if err := ch.SendAccessFrame(context.Background(), "pico:sess-1", frame); err != nil {
		t.Fatalf("SendAccessFrame() error = %v", err)
	}
	select {
	case msg := <-received:
		if msg.Type != TypeAccessRequest {
			t.Fatalf("type = %q, want %q", msg.Type, TypeAccessRequest)
		}
		if msg.SessionID != "sess-1" {
			t.Fatalf("session_id = %q, want sess-1", msg.SessionID)
		}
		if got := msg.Payload["request_id"]; got != "req-1" {
			t.Fatalf("request_id = %v", got)
		}
		if got := msg.Payload["tool"]; got != "exec_program" {
			t.Fatalf("tool = %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未收到 access.request 帧")
	}

	// 无连接会话：必须立即失败，由审批 broker 失败关闭（不降级到 monitor）。
	if err := ch.SendAccessFrame(context.Background(), "pico:missing-session", frame); err == nil {
		t.Fatal("无连接时应返回错误")
	}
}

// TestPicoChannelDispatchInboundAccessFrames 验证下行 decision/cancel 分发与断连通知。
func TestPicoChannelDispatchInboundAccessFrames(t *testing.T) {
	ch := newTestPicoChannel(t)
	ch.SetRunning(true)
	handler := &recordingAccessHandler{}
	ch.SetAccessFrameHandler(handler)

	conn := &picoConn{id: "conn-in", sessionID: "sess-9"}
	ch.handleMessage(conn, PicoMessage{
		Type:      TypeAccessDecision,
		ID:        "req-9",
		SessionID: "sess-9",
		Payload: map[string]any{
			"request_id": "req-9",
			"decision":   "approve",
		},
	})
	ch.handleMessage(conn, PicoMessage{
		Type:      TypeAccessCancel,
		ID:        "req-9",
		SessionID: "sess-9",
		Payload:   map[string]any{"request_id": "req-9", "reason": "timeout"},
	})
	waitForAccess(t, func() bool { return handler.frameCount() == 2 })
	frames := handler.snapshotFrames()
	if frames[0].Type != TypeAccessDecision || frames[0].SessionID != "sess-9" {
		t.Fatalf("decision frame = %+v", frames[0])
	}
	if frames[1].Type != TypeAccessCancel {
		t.Fatalf("cancel frame = %+v", frames[1])
	}

	ch.dispatchAccessChannelClosed("sess-9")
	closed := handler.snapshotClosed()
	if len(closed) != 1 || closed[0] != "sess-9" {
		t.Fatalf("closed = %v", closed)
	}

	// 未注册处理器时不得 panic、不得回写 unknown_type。
	ch.SetAccessFrameHandler(nil)
	ch.handleMessage(conn, PicoMessage{Type: TypeAccessDecision, SessionID: "sess-9"})
	ch.dispatchAccessChannelClosed("sess-9")
}

// TestPicoClientChannelAccessFrames 验证 client 模式上行 access.request 与下行分发。
func TestPicoClientChannelAccessFrames(t *testing.T) {
	received := make(chan PicoMessage, 4)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("Upgrade() error = %v", err)
			return
		}
		defer conn.Close()
		for {
			var msg PicoMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			received <- msg
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	bc := &config.Channel{Type: config.ChannelPicoClient, Enabled: true}
	ch, err := NewPicoClientChannel(bc, &config.PicoClientSettings{URL: wsURL}, bus.NewMessageBus())
	if err != nil {
		t.Fatalf("NewPicoClientChannel() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	defer ch.Stop(context.Background())

	frame, err := access.NewAccessRequestFrame(access.Request{
		ID:       "req-client",
		Tool:     "read_file",
		Resource: access.Resource{Kind: access.KindFS, Path: "/opt/data/x"},
		Ops:      []access.Op{access.OpRead},
	}, 60)
	if err != nil {
		t.Fatalf("NewAccessRequestFrame() error = %v", err)
	}
	if err := ch.SendAccessFrame(context.Background(), "pico_client:sess-c", frame); err != nil {
		t.Fatalf("SendAccessFrame() error = %v", err)
	}
	select {
	case msg := <-received:
		if msg.Type != TypeAccessRequest || msg.SessionID != "sess-c" {
			t.Fatalf("msg = %+v", msg)
		}
		if got := msg.Payload["request_id"]; got != "req-client" {
			t.Fatalf("request_id = %v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("远端未收到 access.request 帧")
	}

	// 下行 decision 分发到处理器。
	handler := &recordingAccessHandler{}
	ch.SetAccessFrameHandler(handler)
	ch.handleInbound(&picoConn{id: "client-conn", sessionID: "sess-c"}, PicoMessage{
		Type:      TypeAccessDecision,
		ID:        "req-client",
		SessionID: "sess-c",
		Payload:   map[string]any{"request_id": "req-client", "decision": "deny"},
	})
	waitForAccess(t, func() bool { return handler.frameCount() == 1 })
	if got := handler.snapshotFrames()[0]; got.Type != TypeAccessDecision {
		t.Fatalf("decision frame = %+v", got)
	}
	ch.dispatchAccessChannelClosed("sess-c")
	if closed := handler.snapshotClosed(); len(closed) != 1 || closed[0] != "sess-c" {
		t.Fatalf("closed = %v", closed)
	}
}

func waitForAccess(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// TestDecodePicoMessagePreservesLargeInt64 验证 UseNumber：租约 revision 为
// int64（约 1.67e18）时，pico 解码不得转成 float64 丢精度，否则 HMAC 验签失败。
func TestDecodePicoMessagePreservesLargeInt64(t *testing.T) {
	raw := []byte(`{"type":"access.decision","payload":{"lease":{"revision":1679540864065304486}}}`)
	var msg PicoMessage
	if err := decodePicoMessage(raw, &msg); err != nil {
		t.Fatalf("decodePicoMessage() error = %v", err)
	}
	lease, ok := msg.Payload["lease"].(map[string]any)
	if !ok {
		t.Fatalf("lease payload type = %T", msg.Payload["lease"])
	}
	num, ok := lease["revision"].(json.Number)
	if !ok {
		t.Fatalf("revision type = %T, want json.Number", lease["revision"])
	}
	if num.String() != "1679540864065304486" {
		t.Fatalf("revision = %s, want exact int64", num.String())
	}
}
