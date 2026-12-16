package pico

import (
	"context"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/channels"
	"github.com/rlds/chagent/pkg/logger"
)

// 访问控制控制帧类型（与 pkg/access 及契约字段一致）。
const (
	// TypeAccessRequest 由 chagent 上行：请求审批一次外部访问。
	TypeAccessRequest = access.FrameAccessRequest
	// TypeAccessDecision 由对端下行：审批结果（含签名租约）。
	TypeAccessDecision = access.FrameAccessDecision
	// TypeAccessCancel 由对端下行：取消请求或撤销租约。
	TypeAccessCancel = access.FrameAccessCancel
)

// -- PicoChannel（gateway 模式：Client 连入 chagent） -------------------------

// SetAccessFrameHandler 注册下行访问控制帧处理器（access.decision/cancel）。
// 由 agent 层在通道管理器就绪后调用；传 nil 表示取消注册。
func (c *PicoChannel) SetAccessFrameHandler(handler access.FrameHandler) {
	if c == nil {
		return
	}
	c.accessFrameMu.Lock()
	c.accessFrameHandler = handler
	c.accessFrameMu.Unlock()
}

// SendAccessFrame 把一条访问控制帧发给 chatID 对应会话的连接。
// 只发给该会话自身的连接（不降级到 monitor），无连接时立即返回错误，
// 由审批 broker 失败关闭。
func (c *PicoChannel) SendAccessFrame(ctx context.Context, chatID string, frame access.Frame) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if c == nil || !c.IsRunning() {
		return channels.ErrNotRunning
	}
	if err := frame.Validate(); err != nil {
		return err
	}
	sessionID := accessSessionIDFromChatID(chatID)
	if sessionID == "" {
		return channels.ErrSendFailed
	}
	out := PicoMessage{
		Type:      frame.Type,
		ID:        frame.ID,
		SessionID: sessionID,
		Timestamp: time.Now().UnixMilli(),
		Payload:   frame.Payload,
	}
	targets := c.sessionConnectionsSnapshot(sessionID)
	if len(targets) == 0 && sessionID != MonitorSessionID {
		// 多路复用模式：Client 只保持 __pico_monitor__ 连接，由帧内 SessionID
		// 路由到具体会话；审批帧必须经该可信连接转发，否则审批通道不可用。
		targets = c.sessionConnectionsSnapshot(MonitorSessionID)
	}
	if len(targets) == 0 {
		return channels.ErrSendFailed
	}
	sent := false
	for _, pc := range targets {
		if err := pc.enqueue(out, nil); err != nil {
			logger.DebugCF("pico", "发送访问控制帧失败", map[string]any{
				"conn_id":    pc.id,
				"session_id": sessionID,
				"type":       frame.Type,
				"error":      err.Error(),
			})
			continue
		}
		sent = true
	}
	if !sent {
		return channels.ErrSendFailed
	}
	return nil
}

// handleAccessFrame 把入站 access.* 帧转发给已注册处理器。
func (c *PicoChannel) handleAccessFrame(pc *picoConn, msg PicoMessage) {
	sessionID := strings.TrimSpace(msg.SessionID)
	if sessionID == "" && pc != nil {
		sessionID = pc.sessionID
	}
	c.dispatchAccessFrame(access.Frame{
		Type:      msg.Type,
		ID:        msg.ID,
		SessionID: sessionID,
		Payload:   msg.Payload,
	})
}

// dispatchAccessFrame 调用处理器（无处理器时仅 debug 日志，不报错）。
func (c *PicoChannel) dispatchAccessFrame(frame access.Frame) {
	if c == nil {
		return
	}
	handler := c.currentAccessFrameHandler()
	if handler == nil {
		logger.DebugCF("pico", "忽略访问控制帧：未注册处理器", map[string]any{
			"type":       frame.Type,
			"session_id": frame.SessionID,
		})
		return
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	handler.HandleAccessFrame(ctx, frame)
}

// dispatchAccessChannelClosed 在连接断开时通知处理器取消该会话 pending 审批。
func (c *PicoChannel) dispatchAccessChannelClosed(sessionID string) {
	if c == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	handler := c.currentAccessFrameHandler()
	if handler == nil {
		return
	}
	handler.HandleAccessChannelClosed(sessionID)
}

// currentAccessFrameHandler 线程安全读取处理器。
func (c *PicoChannel) currentAccessFrameHandler() access.FrameHandler {
	c.accessFrameMu.RLock()
	defer c.accessFrameMu.RUnlock()
	return c.accessFrameHandler
}

// -- PicoClientChannel（客户端模式：chagent 主动连接远端） --------------------

// SetAccessFrameHandler 注册下行访问控制帧处理器。
func (c *PicoClientChannel) SetAccessFrameHandler(handler access.FrameHandler) {
	if c == nil {
		return
	}
	c.accessFrameMu.Lock()
	c.accessFrameHandler = handler
	c.accessFrameMu.Unlock()
}

// SendAccessFrame 把一条访问控制帧上行发送给远端。
func (c *PicoClientChannel) SendAccessFrame(ctx context.Context, chatID string, frame access.Frame) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if c == nil || !c.IsRunning() {
		return channels.ErrNotRunning
	}
	if err := frame.Validate(); err != nil {
		return err
	}
	c.mu.Lock()
	pc := c.conn
	c.mu.Unlock()
	if pc == nil || pc.closed.Load() {
		return channels.ErrSendFailed
	}
	out := PicoMessage{
		Type:      frame.Type,
		ID:        frame.ID,
		SessionID: accessSessionIDFromChatID(chatID),
		Timestamp: time.Now().UnixMilli(),
		Payload:   frame.Payload,
	}
	return pc.writeJSON(out)
}

// handleAccessFrame 把入站 access.* 帧转发给已注册处理器。
func (c *PicoClientChannel) handleAccessFrame(pc *picoConn, msg PicoMessage) {
	sessionID := strings.TrimSpace(msg.SessionID)
	if sessionID == "" && pc != nil {
		sessionID = pc.sessionID
	}
	c.dispatchAccessFrame(access.Frame{
		Type:      msg.Type,
		ID:        msg.ID,
		SessionID: sessionID,
		Payload:   msg.Payload,
	})
}

// dispatchAccessFrame 调用处理器。
func (c *PicoClientChannel) dispatchAccessFrame(frame access.Frame) {
	if c == nil {
		return
	}
	c.accessFrameMu.RLock()
	handler := c.accessFrameHandler
	c.accessFrameMu.RUnlock()
	if handler == nil {
		logger.DebugCF("pico_client", "忽略访问控制帧：未注册处理器", map[string]any{
			"type": frame.Type,
		})
		return
	}
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	handler.HandleAccessFrame(ctx, frame)
}

// dispatchAccessChannelClosed 在连接断开时通知处理器取消该会话 pending 审批。
func (c *PicoClientChannel) dispatchAccessChannelClosed(sessionID string) {
	if c == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	c.accessFrameMu.RLock()
	handler := c.accessFrameHandler
	c.accessFrameMu.RUnlock()
	if handler == nil {
		return
	}
	handler.HandleAccessChannelClosed(sessionID)
}

// accessSessionIDFromChatID 从 pico chatID 中解析会话 ID。
// 兼容 "pico:<sid>"、"pico_client:<sid>" 与裸 sessionID 三种形式。
func accessSessionIDFromChatID(chatID string) string {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return ""
	}
	for _, prefix := range []string{"pico:", "pico_client:"} {
		if after, ok := strings.CutPrefix(chatID, prefix); ok {
			return after
		}
	}
	return chatID
}

// accessFrameHandler 是 PicoChannel 的处理器字段类型别名（保持字段声明简洁）。
type accessFrameHandler = access.FrameHandler
