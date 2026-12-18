package pico

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/channels"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/identity"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/providers/protocoltypes"
	"github.com/rlds/chagent/pkg/utils"
)

// 每连接写队列相关错误。
var (
	errPicoConnClosed     = errors.New("pico connection closed")
	errPicoWriteQueueFull = errors.New("pico write queue full")
)

// picoSendItem 是发送队列中的一帧。
//
// message.update 帧在排队期间可被同一 message_id 的新帧原地覆盖（合并），
// 因此需要互斥保护 msg；onSent 在写泵成功写出后调用（用于登记去重表）。
type picoSendItem struct {
	mu     sync.Mutex
	msg    PicoMessage
	onSent func()
}

func (it *picoSendItem) set(msg PicoMessage) {
	if it == nil {
		return
	}
	it.mu.Lock()
	it.msg = msg
	it.mu.Unlock()
}

// take 取出待写帧（先把合并登记清掉，避免写完后仍被当作"队列中的 update"）。
func (it *picoSendItem) take() (PicoMessage, func()) {
	it.mu.Lock()
	msg := it.msg
	onSent := it.onSent
	it.mu.Unlock()
	return msg, onSent
}

// picoConn 表示单个 WebSocket 连接。
type picoConn struct {
	id           string
	conn         *websocket.Conn
	sessionID    string
	writeMu      sync.Mutex
	writeTimeout time.Duration
	closed       atomic.Bool
	cancel       context.CancelFunc // 取消每个连接相关的 goroutine（例如 pingLoop）

	// queueOnce 保护发送队列的懒初始化（测试会直接构造 picoConn）。
	queueOnce sync.Once
	// sendq 是有界发送队列，容量 PicoWriteQueue，由单写泵 goroutine 消费。
	// broadcast 只做非阻塞入队，慢消费者不再阻塞广播协程。
	sendq chan *picoSendItem
	// pendingUpdates 记录仍在队列中的 message.update（message_id → 队列项），
	// 同一 message_id 的新 update 直接覆盖已有项，不新增帧。
	pendingMu      sync.Mutex
	pendingUpdates map[string]*picoSendItem
	// closedCh 在连接关闭时关闭，用于唤醒写泵退出。
	closedCh chan struct{}
	// writerDone 在写泵 goroutine 退出时关闭。
	writerDone chan struct{}
	// droppedUpdates 统计队列满时被丢弃的 update 帧（有界丢弃，不关闭连接）。
	droppedUpdates atomic.Uint64
}

// initQueue 懒初始化发送队列相关字段（幂等）。
func (pc *picoConn) initQueue() {
	if pc == nil {
		return
	}
	pc.queueOnce.Do(func() {
		pc.sendq = make(chan *picoSendItem, PicoWriteQueue)
		pc.pendingUpdates = make(map[string]*picoSendItem)
		pc.closedCh = make(chan struct{})
		pc.writerDone = make(chan struct{})
	})
}

// enqueue 非阻塞地把一帧放入发送队列。
//
// 队列满时的语义：
//   - message.update 且队列中已有同 message_id 的 update → 原地覆盖（合并）；
//   - message.update 且无同 id 项 → 丢弃该帧（返回 errPicoWriteQueueFull）；
//   - 其他帧（含 message.create）→ 返回 errPicoWriteQueueFull，由调用方按
//     "慢消费者隔离"策略关闭连接并计数。
//
// onSent 仅在成功写出后由写泵回调；被合并覆盖的帧不会再单独写出。
func (pc *picoConn) enqueue(msg PicoMessage, onSent func()) error {
	if pc == nil || pc.conn == nil {
		return errPicoConnClosed
	}
	pc.initQueue()
	if pc.closed.Load() {
		return errPicoConnClosed
	}

	if msg.Type == TypeMessageUpdate {
		if messageID := picoPayloadMessageID(msg); messageID != "" {
			pc.pendingMu.Lock()
			if item, ok := pc.pendingUpdates[messageID]; ok {
				// 覆盖队列中已有 update：保留原排队位置，减少帧数并保序。
				item.set(msg)
				pc.pendingMu.Unlock()
				return nil
			}
			item := &picoSendItem{msg: msg}
			select {
			case pc.sendq <- item:
				pc.pendingUpdates[messageID] = item
				pc.pendingMu.Unlock()
				return nil
			default:
				pc.pendingMu.Unlock()
				pc.droppedUpdates.Add(1)
				return errPicoWriteQueueFull
			}
		}
	}

	item := &picoSendItem{msg: msg, onSent: onSent}
	select {
	case pc.sendq <- item:
		return nil
	default:
		return errPicoWriteQueueFull
	}
}

// takeQueuedItem 从队列取出帧，并清除该帧的合并登记。
func (pc *picoConn) takeQueuedItem(item *picoSendItem) (PicoMessage, func()) {
	// 必须在同一把 pendingMu 下完成“取帧 + 清登记”：
	// 若先取帧再清登记，新 update 可能在两步之间命中 pendingUpdates[messageID]
	// 并 set() 到已取走的队列项上，导致写泵写出旧内容、最新一帧被静默丢弃。
	pc.pendingMu.Lock()
	defer pc.pendingMu.Unlock()

	msg, onSent := item.take()
	if messageID := picoPayloadMessageID(msg); messageID != "" && msg.Type == TypeMessageUpdate {
		if pc.pendingUpdates[messageID] == item {
			delete(pc.pendingUpdates, messageID)
		}
	}
	return msg, onSent
}

var allowedInlineImageMIMETypes = map[string]struct{}{
	"image/jpeg": {},
	"image/png":  {},
	"image/gif":  {},
	"image/webp": {},
	"image/bmp":  {},
}

func outboundMessageIsThought(msg bus.OutboundMessage) bool {
	if len(msg.Context.Raw) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(msg.Context.Raw["message_kind"]), MessageKindThought)
}

func outboundMessageIsToolFeedback(msg bus.OutboundMessage) bool {
	if len(msg.Context.Raw) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(msg.Context.Raw["message_kind"]), "tool_feedback")
}

func outboundMessageIsToolCalls(msg bus.OutboundMessage) bool {
	if len(msg.Context.Raw) == 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(msg.Context.Raw["message_kind"]), MessageKindToolCalls)
}

func outboundMessageFinalizesTrackedToolFeedback(msg bus.OutboundMessage) bool {
	return !outboundMessageIsToolFeedback(msg) &&
		!outboundMessageIsThought(msg) &&
		!outboundMessageIsToolCalls(msg)
}

// writeJSON 在写锁保护下向连接发送 JSON 消息。
//
// 必须设置写超时：客户端监控连接死锁/暂停读取时，TCP 发送缓冲区写满后
// WriteJSON 会永久阻塞，而广播是同步的，会连带卡住整个 pico worker 和
// 共享 outbound dispatcher，导致所有 Agent 的输出都停止。
func (pc *picoConn) writeJSON(v any) error {
	if pc.closed.Load() {
		return fmt.Errorf("connection closed")
	}
	pc.writeMu.Lock()
	defer pc.writeMu.Unlock()
	if pc.conn == nil {
		return fmt.Errorf("connection closed")
	}
	timeout := pc.writeTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	_ = pc.conn.SetWriteDeadline(time.Now().Add(timeout))
	err := pc.conn.WriteJSON(v)
	_ = pc.conn.SetWriteDeadline(time.Time{})
	return err
}

// close 关闭连接。
func (pc *picoConn) close() {
	if pc == nil {
		return
	}
	if pc.closed.CompareAndSwap(false, true) {
		pc.initQueue()
		if pc.cancel != nil {
			pc.cancel()
		}
		if pc.closedCh != nil {
			close(pc.closedCh)
		}
		if pc.conn != nil {
			pc.conn.Close()
		}
	}
}

// picoPayloadMessageID 取出帧载荷中的 message_id。
func picoPayloadMessageID(msg PicoMessage) string {
	if len(msg.Payload) == 0 {
		return ""
	}
	messageID, _ := msg.Payload["message_id"].(string)
	return strings.TrimSpace(messageID)
}

// PicoChannel 实现原生 Pico Protocol WebSocket 渠道。
// 它作为所有可选能力接口的参考实现。
type PicoChannel struct {
	*channels.BaseChannel
	bc                 *config.Channel
	config             *config.PicoSettings
	upgrader           websocket.Upgrader
	connections        map[string]*picoConn            // connID -> *picoConn
	sessionConnections map[string]map[string]*picoConn // sessionID -> connID -> *picoConn
	connsMu            sync.RWMutex
	// sentMessageIDs 防止同一 message.create 被重复广播（chagent 命令/收尾路径
	// 可能重复发布同一个 OutboundMessage）。分片有界 TTL 表，O(1) 摊销淘汰。
	sentMessageIDs *dedupTable
	// inboundSeen 是入站 message_id 幂等表：Client 在连接异常（1006/EOF）后
	// 会用同一 message_id 重投，重复消息只回 ack，不再触发第二轮 Agent 执行。
	inboundSeen *dedupTable
	// dedupOnce 保证测试直接构造 PicoChannel 时幂等表也会被初始化。
	dedupOnce       sync.Once
	ctx             context.Context
	cancel          context.CancelFunc
	progress        *channels.ToolFeedbackAnimator
	deleteMessageFn func(context.Context, string, string) error
	// workspace 是文件附件落盘根目录；为空时 URL 文件附件会返回明确错误。
	workspace string
	// privateHostWhitelist 是入站 URL 下载的私网白名单（IP/CIDR），
	// 与 web_fetch 的 tools.web.private_host_whitelist 共用同一基线。
	privateHostWhitelist []string
	// privateHostGuardEnabled 控制入站 URL 下载是否启用私网/域名白名单校验。
	// 默认 false：不拦截，允许任意 http/https 目标；true 时恢复原有 SSRF 基线。
	privateHostGuardEnabled bool

	// 写泵与慢消费者统计（观测用，原子计数）。
	writeQueueDrops    atomic.Uint64
	slowConsumerCloses atomic.Uint64
	writeErrors        atomic.Uint64

	// accessFrameMu/accessFrameHandler 持有下行访问控制帧（access.decision/
	// access.cancel）的处理器；由 agent 层在通道管理器就绪后注入。
	accessFrameMu      sync.RWMutex
	accessFrameHandler accessFrameHandler
}

// PicoChannelOption 是 NewPicoChannel 的可选注入项，保持原有调用签名兼容。
type PicoChannelOption func(*PicoChannel)

// WithWorkspace 注入文件附件落盘的 workspace 根目录。
func WithWorkspace(path string) PicoChannelOption {
	return func(c *PicoChannel) { c.workspace = strings.TrimSpace(path) }
}

// WithPrivateHostWhitelist 注入入站 URL 下载允许的私网地址（IP/CIDR）。
// 仅在 WithPrivateHostGuardEnabled(true) 启用校验时生效。
func WithPrivateHostWhitelist(entries []string) PicoChannelOption {
	return func(c *PicoChannel) {
		c.privateHostWhitelist = append([]string(nil), entries...)
	}
}

// WithPrivateHostGuardEnabled 控制入站 URL 下载是否启用私网/域名白名单校验。
// 默认关闭（false）：任意 http/https 目标均放行、不拦截；true 才恢复原有 SSRF 基线。
func WithPrivateHostGuardEnabled(enabled bool) PicoChannelOption {
	return func(c *PicoChannel) {
		c.privateHostGuardEnabled = enabled
	}
}

// NewPicoChannel 创建一个新的 Pico Protocol 渠道。
func NewPicoChannel(
	bc *config.Channel,
	cfg *config.PicoSettings,
	messageBus *bus.MessageBus,
	opts ...PicoChannelOption,
) (*PicoChannel, error) {
	if cfg.Token.String() == "" {
		return nil, fmt.Errorf("pico token is required")
	}

	base := channels.NewBaseChannel("pico", cfg, messageBus, bc.AllowFrom)

	allowOrigins := cfg.AllowOrigins
	checkOrigin := func(r *http.Request) bool {
		if len(allowOrigins) == 0 {
			return true // 未配置时允许所有来源
		}
		origin := r.Header.Get("Origin")
		for _, allowed := range allowOrigins {
			if allowed == "*" || allowed == origin {
				return true
			}
		}
		return false
	}

	ch := &PicoChannel{
		BaseChannel: base,
		bc:          bc,
		config:      cfg,
		upgrader: websocket.Upgrader{
			CheckOrigin:     checkOrigin,
			ReadBufferSize:  PicoRecvBuffer,
			WriteBufferSize: 1024,
		},
		connections:        make(map[string]*picoConn),
		sessionConnections: make(map[string]map[string]*picoConn),
		sentMessageIDs:     newDedupTable(picoMaxSentMessageIDs, picoSentDedupTTL, picoDedupSweepThreshold),
		inboundSeen:        newDedupTable(picoMaxInboundSeen, picoInboundDedupTTL, picoDedupSweepThreshold),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(ch)
		}
	}
	ch.progress = channels.NewToolFeedbackAnimator(ch.EditMessage)
	ch.deleteMessageFn = ch.DeleteMessage
	return ch, nil
}

// createAndAddConnection 以原子方式检查 MaxConnections 并注册连接。
func (c *PicoChannel) createAndAddConnection(conn *websocket.Conn, sessionID string, maxConns int) (*picoConn, error) {
	c.connsMu.Lock()
	defer c.connsMu.Unlock()
	if len(c.connections) >= maxConns {
		return nil, channels.ErrTemporary
	}

	var connID string
	for {
		connID = uuid.New().String()
		if _, exists := c.connections[connID]; !exists {
			break
		}
	}

	writeTimeout := 10 * time.Second
	if c.config != nil && c.config.WriteTimeout > 0 {
		writeTimeout = time.Duration(c.config.WriteTimeout) * time.Second
	}
	pc := &picoConn{
		id:           connID,
		conn:         conn,
		sessionID:    sessionID,
		writeTimeout: writeTimeout,
	}
	// 限制单帧大小，避免持有 token 的客户端用超大帧放大内存。
	// 测试会传入 nil conn 验证连接数上限，这里保持空值安全。
	if conn != nil {
		conn.SetReadLimit(PicoMaxInboundFrameBytes)
	}

	c.connections[pc.id] = pc
	bySession, ok := c.sessionConnections[pc.sessionID]
	if !ok {
		bySession = make(map[string]*picoConn)
		c.sessionConnections[pc.sessionID] = bySession
	}
	bySession[pc.id] = pc

	// 启动该连接的单写泵：之后所有出站帧只经 sendq 由它写出。
	c.startConnWriter(pc)
	return pc, nil
}

// startConnWriter 启动连接的写泵 goroutine（幂等由连接的 queueOnce 与
// 单次调用约定共同保证；测试辅助函数会直接调用它）。
func (c *PicoChannel) startConnWriter(pc *picoConn) {
	if pc == nil {
		return
	}
	if pc.closed.Load() || pc.conn == nil {
		return
	}
	pc.initQueue()
	go c.writeLoop(pc)
}

// writeLoop 从 sendq 取帧并写出。写超时/写失败都会关闭连接，实现慢消费者隔离：
// 单个不读 socket 的客户端只影响自己的连接，不会阻塞广播或 turn/LLM 协程。
func (c *PicoChannel) writeLoop(pc *picoConn) {
	defer close(pc.writerDone)
	for {
		select {
		case <-pc.closedCh:
			return
		case item, ok := <-pc.sendq:
			if !ok {
				return
			}
			msg, onSent := pc.takeQueuedItem(item)
			if err := pc.writeJSON(msg); err != nil {
				c.writeErrors.Add(1)
				logger.DebugCF("pico", "Write pump failed; closing connection", map[string]any{
					"conn_id": pc.id,
					"error":   err.Error(),
				})
				pc.close()
				return
			}
			if onSent != nil {
				onSent()
			}
		}
	}
}

// removeConnection 从索引中删除连接，并在找到时将其返回。
func (c *PicoChannel) removeConnection(connID string) *picoConn {
	c.connsMu.Lock()
	defer c.connsMu.Unlock()

	pc, ok := c.connections[connID]
	if !ok {
		return nil
	}

	delete(c.connections, connID)
	if bySession, ok := c.sessionConnections[pc.sessionID]; ok {
		delete(bySession, connID)
		if len(bySession) == 0 {
			delete(c.sessionConnections, pc.sessionID)
		}
	}

	return pc
}

// takeAllConnections 快照并清空所有连接索引。
func (c *PicoChannel) takeAllConnections() []*picoConn {
	c.connsMu.Lock()
	defer c.connsMu.Unlock()

	all := make([]*picoConn, 0, len(c.connections))
	for _, pc := range c.connections {
		all = append(all, pc)
	}
	clear(c.connections)
	clear(c.sessionConnections)

	return all
}

// sessionConnectionsSnapshot 返回某个会话的所有活动连接。
func (c *PicoChannel) sessionConnectionsSnapshot(sessionID string) []*picoConn {
	c.connsMu.RLock()
	defer c.connsMu.RUnlock()

	bySession, ok := c.sessionConnections[sessionID]
	if !ok || len(bySession) == 0 {
		return nil
	}

	conns := make([]*picoConn, 0, len(bySession))
	for _, pc := range bySession {
		conns = append(conns, pc)
	}
	return conns
}

// currentConnCount 返回受锁保护的活动连接数快照。
func (c *PicoChannel) currentConnCount() int {
	c.connsMu.RLock()
	defer c.connsMu.RUnlock()
	return len(c.connections)
}

// Start 实现 Channel。
func (c *PicoChannel) Start(ctx context.Context) error {
	logger.InfoC("pico", "Starting Pico Protocol channel")
	c.ctx, c.cancel = context.WithCancel(ctx)
	c.SetRunning(true)
	logger.InfoC("pico", "Pico Protocol channel started")
	return nil
}

// Stop 实现 Channel。
func (c *PicoChannel) Stop(ctx context.Context) error {
	logger.InfoC("pico", "Stopping Pico Protocol channel")
	c.SetRunning(false)

	// 关闭所有连接
	for _, pc := range c.takeAllConnections() {
		pc.close()
	}

	if c.cancel != nil {
		c.cancel()
	}
	if c.progress != nil {
		c.progress.StopAll()
	}

	logger.InfoC("pico", "Pico Protocol channel stopped")
	return nil
}

// WebhookPath 实现 channels.WebhookHandler。
func (c *PicoChannel) WebhookPath() string { return "/pico/" }

// ServeHTTP 为共享的 HTTP 服务器实现 http.Handler。
func (c *PicoChannel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/pico")

	switch path {
	case "/ws", "/ws/":
		c.handleWebSocket(w, r)
	default:
		if strings.HasPrefix(path, "/media/") {
			c.handleMediaDownload(w, r)
			return
		}
		http.NotFound(w, r)
	}
}

// Send 实现 Channel——向对应的 WebSocket 连接发送消息。
func (c *PicoChannel) Send(ctx context.Context, msg bus.OutboundMessage) ([]string, error) {
	if !c.IsRunning() {
		return nil, channels.ErrNotRunning
	}
	isThought := outboundMessageIsThought(msg)
	isToolFeedback := outboundMessageIsToolFeedback(msg)
	isToolCalls := outboundMessageIsToolCalls(msg)
	if isToolFeedback {
		if msgID, handled, err := c.progress.Update(ctx, msg.ChatID, msg.Content); handled {
			if err != nil {
				return nil, err
			}
			return []string{msgID}, nil
		}
	}
	trackedMsgID, hasTrackedMsg := c.currentToolFeedbackMessage(msg.ChatID)
	if outboundMessageFinalizesTrackedToolFeedback(msg) {
		if msgIDs, handled := c.FinalizeToolFeedbackMessage(ctx, msg); handled {
			return msgIDs, nil
		}
	}

	content := msg.Content
	if isToolFeedback {
		content = channels.InitialAnimatedToolFeedbackContent(msg.Content)
	}
	msgID := uuid.New().String()

	payload := map[string]any{
		PayloadKeyContent: content,
		"message_id":      msgID,
	}
	if modelName := strings.TrimSpace(msg.Context.Raw[PayloadKeyModelName]); modelName != "" {
		payload[PayloadKeyModelName] = modelName
	}
	switch {
	case isThought:
		payload[PayloadKeyKind] = MessageKindThought

		// 该字段仅为兼容尚不支持较新 "kind" 字段的旧版 pico 客户端而保留。
		// 除旧客户端兼容外，请勿将其用于任何其他用途。
		payload[PayloadKeyThought] = true

	case isToolCalls:
		payload[PayloadKeyKind] = MessageKindToolCalls
		if toolCalls, ok := picoToolCallsPayload(msg); ok {
			payload[PayloadKeyToolCalls] = toolCalls
		}
	}
	setContextUsagePayload(payload, msg.ContextUsage)
	setUsagePayload(payload, msg.Usage)
	outMsg := newMessage(TypeMessageCreate, payload)

	if err := c.broadcastToSession(msg.ChatID, outMsg); err != nil {
		return nil, err
	}
	if isToolFeedback {
		c.RecordToolFeedbackMessage(msg.ChatID, msgID, msg.Content)
	} else if hasTrackedMsg && outboundMessageFinalizesTrackedToolFeedback(msg) {
		c.dismissTrackedToolFeedbackMessage(ctx, msg.ChatID, trackedMsgID)
	}
	return []string{msgID}, nil
}

// SendExecutionReport 实现 channels.ExecutionReportSender。
//
// 它把一条 `execution.report` 帧广播到 chatID 对应会话的连接上：
//   - 帧的 SessionID 由 broadcastToSession 从 "pico:<sessionID>" 中解析；
//   - 帧的 ID 与载荷 message_id 复用载荷里的稳定 event_id，使对端可以按
//     event_id 幂等去重；
//   - 没有任何活动连接时立即返回 ErrSendFailed（不重试、不排队）。
func (c *PicoChannel) SendExecutionReport(
	ctx context.Context,
	chatID string,
	payload map[string]any,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.IsRunning() {
		return channels.ErrNotRunning
	}
	if strings.TrimSpace(chatID) == "" {
		return channels.ErrSendFailed
	}

	reportPayload := make(map[string]any, len(payload)+1)
	for key, value := range payload {
		reportPayload[key] = value
	}
	if _, ok := reportPayload[PayloadKeyKind]; !ok {
		reportPayload[PayloadKeyKind] = MessageKindExecutionReport
	}
	eventID, _ := reportPayload["event_id"].(string)
	if strings.TrimSpace(eventID) != "" {
		reportPayload["message_id"] = eventID
	}

	report := newMessage(TypeExecutionReport, reportPayload)
	report.ID = strings.TrimSpace(eventID)

	if err := c.broadcastToSession(chatID, report); err != nil {
		return err
	}
	return nil
}

// EditMessage 实现 channels.MessageEditor。
func (c *PicoChannel) EditMessage(ctx context.Context, chatID string, messageID string, content string) error {
	return c.editMessage(ctx, chatID, messageID, content, nil)
}

func (c *PicoChannel) EditMessageWithPayload(
	ctx context.Context,
	chatID string,
	messageID string,
	payload map[string]any,
) error {
	return c.editMessagePayload(ctx, chatID, messageID, payload, nil)
}

// DeleteMessage 实现 channels.MessageDeleter。
func (c *PicoChannel) DeleteMessage(ctx context.Context, chatID string, messageID string) error {
	outMsg := newMessage(TypeMessageDelete, map[string]any{
		"message_id": messageID,
	})
	return c.broadcastToSession(chatID, outMsg)
}

func (c *PicoChannel) currentToolFeedbackMessage(chatID string) (string, bool) {
	if c.progress == nil {
		return "", false
	}
	return c.progress.Current(chatID)
}

func (c *PicoChannel) takeToolFeedbackMessage(chatID string) (string, string, bool) {
	if c.progress == nil {
		return "", "", false
	}
	return c.progress.Take(chatID)
}

func (c *PicoChannel) RecordToolFeedbackMessage(chatID, messageID, content string) {
	if c.progress == nil {
		return
	}
	c.progress.Record(chatID, messageID, content)
}

func (c *PicoChannel) ClearToolFeedbackMessage(chatID string) {
	if c.progress == nil {
		return
	}
	c.progress.Clear(chatID)
}

func (c *PicoChannel) DismissToolFeedbackMessage(ctx context.Context, chatID string) {
	msgID, ok := c.currentToolFeedbackMessage(chatID)
	if !ok {
		return
	}
	c.dismissTrackedToolFeedbackMessage(ctx, chatID, msgID)
}

func (c *PicoChannel) dismissTrackedToolFeedbackMessage(ctx context.Context, chatID, messageID string) {
	if strings.TrimSpace(chatID) == "" || strings.TrimSpace(messageID) == "" {
		return
	}
	c.ClearToolFeedbackMessage(chatID)
	deleteFn := c.deleteMessageFn
	if deleteFn == nil {
		deleteFn = c.DeleteMessage
	}
	_ = deleteFn(ctx, chatID, messageID)
}

func (c *PicoChannel) finalizeTrackedToolFeedbackMessage(
	ctx context.Context,
	chatID string,
	content string,
	editFn func(context.Context, string, string, map[string]any, *bus.ContextUsage) error,
	payload map[string]any,
	contextUsage *bus.ContextUsage,
) ([]string, bool) {
	msgID, baseContent, ok := c.takeToolFeedbackMessage(chatID)
	if !ok || editFn == nil {
		return nil, false
	}
	if payload == nil {
		payload = map[string]any{
			PayloadKeyContent: content,
		}
	}
	if _, ok := payload[PayloadKeyContent]; !ok {
		payload[PayloadKeyContent] = content
	}
	if err := editFn(ctx, chatID, msgID, payload, contextUsage); err != nil {
		c.RecordToolFeedbackMessage(chatID, msgID, baseContent)
		return nil, false
	}
	return []string{msgID}, true
}

func (c *PicoChannel) FinalizeToolFeedbackMessage(ctx context.Context, msg bus.OutboundMessage) ([]string, bool) {
	if !outboundMessageFinalizesTrackedToolFeedback(msg) {
		return nil, false
	}
	payload := map[string]any{
		PayloadKeyContent: msg.Content,
	}
	if modelName := strings.TrimSpace(msg.Context.Raw[PayloadKeyModelName]); modelName != "" {
		payload[PayloadKeyModelName] = modelName
	}
	setUsagePayload(payload, msg.Usage)
	return c.finalizeTrackedToolFeedbackMessage(
		ctx,
		msg.ChatID,
		msg.Content,
		c.editMessagePayload,
		payload,
		msg.ContextUsage,
	)
}

// StartTyping 实现 channels.TypingCapable。
func (c *PicoChannel) StartTyping(ctx context.Context, chatID string) (func(), error) {
	startMsg := newMessage(TypeTypingStart, nil)
	if err := c.broadcastToSession(chatID, startMsg); err != nil {
		return func() {}, err
	}
	return func() {
		stopMsg := newMessage(TypeTypingStop, nil)
		c.broadcastToSession(chatID, stopMsg)
	}, nil
}

// SendPlaceholder 实现 channels.PlaceholderCapable。
// 它通过 Pico Protocol 发送一条占位消息，之后会由
// EditMessage（channels.MessageEditor）编辑为实际回复。
func (c *PicoChannel) SendPlaceholder(ctx context.Context, chatID string) (string, error) {
	if !c.bc.Placeholder.Enabled {
		return "", nil
	}

	text := c.bc.Placeholder.GetRandomText()

	msgID := uuid.New().String()
	outMsg := newMessage(TypeMessageCreate, map[string]any{
		PayloadKeyContent:     text,
		PayloadKeyPlaceholder: true,
		"message_id":          msgID,
	})

	if err := c.broadcastToSession(chatID, outMsg); err != nil {
		return "", err
	}

	return msgID, nil
}

// BeginStream 为 Pico WebUI 实现 channels.StreamingCapable。
func (c *PicoChannel) BeginStream(ctx context.Context, chatID string) (channels.Streamer, error) {
	if c == nil || c.config == nil || !c.config.Streaming.Enabled {
		return nil, fmt.Errorf("streaming disabled in config")
	}
	if !c.IsRunning() {
		return nil, channels.ErrNotRunning
	}
	streamCfg := c.config.Streaming.WithDefaults(0, 1)
	return &picoStreamer{
		channel:          c,
		chatID:           chatID,
		throttleInterval: time.Duration(streamCfg.ThrottleSeconds) * time.Second,
		minGrowth:        streamCfg.MinGrowthChars,
	}, nil
}

type picoStreamer struct {
	channel          *PicoChannel
	chatID           string
	modelName        string
	messageID        string
	reasoningID      string
	throttleInterval time.Duration
	minGrowth        int
	lastLen          int
	lastAt           time.Time
	lastContent      string
	reasoningLastLen int
	reasoningLastAt  time.Time
	reasoningContent string
	usage            *protocoltypes.UsageInfo // 用于最终投递的 LLM API 用量信息
	mu               sync.Mutex
}

func (s *picoStreamer) SetModelName(modelName string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modelName = strings.TrimSpace(modelName)
}

// SetUsage 实现 bus.LLMUsageStreamer。它保存 LLM API 用量信息，
// 以便将其包含在最终流式消息的 payload 中。
func (s *picoStreamer) SetUsage(usage *protocoltypes.UsageInfo) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usage = usage
}

func (s *picoStreamer) Update(ctx context.Context, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateLocked(ctx, content, false, nil)
}

func (s *picoStreamer) Finalize(ctx context.Context, content string) error {
	return s.FinalizeWithContext(ctx, content, nil)
}

func (s *picoStreamer) FinalizeWithContext(ctx context.Context, content string, contextUsage *bus.ContextUsage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateLocked(ctx, content, true, contextUsage)
}

func (s *picoStreamer) UpdateReasoning(ctx context.Context, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateReasoningLocked(ctx, content, false)
}

func (s *picoStreamer) FinalizeReasoning(ctx context.Context, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateReasoningLocked(ctx, content, true)
}

func (s *picoStreamer) Cancel(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.channel == nil || s.messageID == "" {
		if s.channel != nil && s.reasoningID != "" {
			_ = s.channel.DeleteMessage(ctx, s.chatID, s.reasoningID)
			s.reasoningID = ""
		}
		return
	}
	_ = s.channel.DeleteMessage(ctx, s.chatID, s.messageID)
	s.messageID = ""
	if s.reasoningID != "" {
		_ = s.channel.DeleteMessage(ctx, s.chatID, s.reasoningID)
		s.reasoningID = ""
	}
}

func (s *picoStreamer) updateLocked(
	ctx context.Context,
	content string,
	force bool,
	contextUsage *bus.ContextUsage,
) error {
	if s == nil || s.channel == nil {
		return fmt.Errorf("streamer is not initialized")
	}
	if strings.TrimSpace(content) == "" && s.messageID == "" {
		return nil
	}

	now := time.Now()
	contentLen := len([]rune(content))
	if s.messageID != "" && !force {
		growth := contentLen - s.lastLen
		if now.Sub(s.lastAt) < s.throttleInterval || growth < s.minGrowth {
			return nil
		}
	}

	return s.sendLocked(ctx, content, contextUsage)
}

func (s *picoStreamer) updateReasoningLocked(ctx context.Context, content string, force bool) error {
	if s == nil || s.channel == nil {
		return fmt.Errorf("streamer is not initialized")
	}
	if strings.TrimSpace(content) == "" && s.reasoningID == "" {
		return nil
	}

	now := time.Now()
	contentLen := len([]rune(content))
	if s.reasoningID != "" && !force {
		growth := contentLen - s.reasoningLastLen
		if now.Sub(s.reasoningLastAt) < s.throttleInterval || growth < s.minGrowth {
			return nil
		}
	}

	return s.sendReasoningLocked(ctx, content)
}

func (s *picoStreamer) sendLocked(ctx context.Context, content string, contextUsage *bus.ContextUsage) error {
	now := time.Now()
	contentLen := len([]rune(content))

	if s.messageID == "" {
		s.messageID = uuid.New().String()
		payload := map[string]any{
			PayloadKeyContent: content,
			"message_id":      s.messageID,
		}
		if s.modelName != "" {
			payload[PayloadKeyModelName] = s.modelName
		}
		setContextUsagePayload(payload, contextUsage)
		setUsagePayload(payload, s.usage)
		outMsg := newMessage(TypeMessageCreate, payload)
		if err := s.channel.broadcastToSession(s.chatID, outMsg); err != nil {
			return err
		}
	} else if content != s.lastContent || contextUsage != nil || s.usage != nil {
		payload := map[string]any{
			PayloadKeyContent: content,
			"message_id":      s.messageID,
		}
		if s.modelName != "" {
			payload[PayloadKeyModelName] = s.modelName
		}
		setUsagePayload(payload, s.usage)
		if err := s.channel.editMessagePayload(ctx, s.chatID, s.messageID, payload, contextUsage); err != nil {
			return err
		}
	}

	s.lastContent = content
	s.lastLen = contentLen
	s.lastAt = now
	return nil
}

func (s *picoStreamer) sendReasoningLocked(ctx context.Context, content string) error {
	now := time.Now()
	contentLen := len([]rune(content))

	if s.reasoningID == "" {
		s.reasoningID = uuid.New().String()
		payload := map[string]any{
			PayloadKeyContent: content,
			"message_id":      s.reasoningID,
			PayloadKeyKind:    MessageKindThought,
			PayloadKeyThought: true,
		}
		if s.modelName != "" {
			payload[PayloadKeyModelName] = s.modelName
		}
		setUsagePayload(payload, s.usage)
		outMsg := newMessage(TypeMessageCreate, payload)
		if err := s.channel.broadcastToSession(s.chatID, outMsg); err != nil {
			return err
		}
	} else if content != s.reasoningContent {
		payload := map[string]any{
			PayloadKeyContent: content,
			"message_id":      s.reasoningID,
			PayloadKeyKind:    MessageKindThought,
			PayloadKeyThought: true,
		}
		if s.modelName != "" {
			payload[PayloadKeyModelName] = s.modelName
		}
		setUsagePayload(payload, s.usage)
		outMsg := newMessage(TypeMessageUpdate, payload)
		if err := s.channel.broadcastToSession(s.chatID, outMsg); err != nil {
			return err
		}
	}

	s.reasoningContent = content
	s.reasoningLastLen = contentLen
	s.reasoningLastAt = now
	return nil
}

// SendMedia 为 Pico 网页端实现 channels.MediaSender。
// 媒体作为普通助手消息投递，消息携带结构化附件
// 以及一个经过鉴权的同源下载 URL。
func (c *PicoChannel) SendMedia(ctx context.Context, msg bus.OutboundMediaMessage) ([]string, error) {
	if !c.IsRunning() {
		return nil, channels.ErrNotRunning
	}
	trackedMsgID, hasTrackedMsg := c.currentToolFeedbackMessage(msg.ChatID)

	store := c.GetMediaStore()
	if store == nil {
		return nil, fmt.Errorf("no media store available: %w", channels.ErrSendFailed)
	}

	attachments := make([]map[string]any, 0, len(msg.Parts))
	caption := ""

	for _, part := range msg.Parts {
		localPath, meta, err := store.ResolveWithMeta(part.Ref)
		if err != nil {
			logger.ErrorCF("pico", "Failed to resolve media ref", map[string]any{
				"ref":   part.Ref,
				"error": err.Error(),
			})
			continue
		}

		filename := strings.TrimSpace(part.Filename)
		if filename == "" {
			filename = strings.TrimSpace(meta.Filename)
		}
		if filename == "" {
			filename = filepath.Base(localPath)
		}

		contentType := strings.TrimSpace(part.ContentType)
		if contentType == "" {
			contentType = strings.TrimSpace(meta.ContentType)
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}

		attachmentType := strings.TrimSpace(part.Type)
		if attachmentType == "" {
			attachmentType = picoInferAttachmentType(filename, contentType)
		}

		attachmentURL, err := picoDownloadURLForRef(part.Ref)
		if err != nil {
			logger.ErrorCF("pico", "Failed to build media download URL", map[string]any{
				"ref":   part.Ref,
				"error": err.Error(),
			})
			continue
		}

		attachments = append(attachments, map[string]any{
			"type":         attachmentType,
			"url":          attachmentURL,
			"filename":     filename,
			"content_type": contentType,
		})

		if caption == "" && strings.TrimSpace(part.Caption) != "" {
			caption = strings.TrimSpace(part.Caption)
		}
	}

	if len(attachments) == 0 {
		return nil, fmt.Errorf("no deliverable media parts: %w", channels.ErrSendFailed)
	}

	msgID := uuid.New().String()
	outMsg := newMessage(TypeMessageCreate, map[string]any{
		PayloadKeyContent: caption,
		"attachments":     attachments,
		"message_id":      msgID,
	})
	if modelName := strings.TrimSpace(msg.Context.Raw[PayloadKeyModelName]); modelName != "" {
		outMsg.Payload[PayloadKeyModelName] = modelName
	}

	if err := c.broadcastToSession(msg.ChatID, outMsg); err != nil {
		return nil, err
	}
	if hasTrackedMsg {
		c.dismissTrackedToolFeedbackMessage(ctx, msg.ChatID, trackedMsgID)
	}

	return []string{msgID}, nil
}

func picoDownloadURLForRef(ref string) (string, error) {
	refID, err := picoMediaRefID(ref)
	if err != nil {
		return "", err
	}
	return "/pico/media/" + url.PathEscape(refID), nil
}

func picoMediaRefID(ref string) (string, error) {
	refID := strings.TrimSpace(strings.TrimPrefix(ref, "media://"))
	if refID == "" || strings.Contains(refID, "/") {
		return "", fmt.Errorf("invalid media ref %q", ref)
	}
	return refID, nil
}

func picoInferAttachmentType(filename, contentType string) string {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	filename = strings.ToLower(strings.TrimSpace(filename))

	switch {
	case strings.HasPrefix(contentType, "image/"):
		return "image"
	case strings.HasPrefix(contentType, "audio/"):
		return "audio"
	case strings.HasPrefix(contentType, "video/"):
		return "video"
	}

	switch ext := filepath.Ext(filename); ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".svg":
		return "image"
	case ".mp3", ".wav", ".ogg", ".m4a", ".flac", ".aac", ".wma", ".opus":
		return "audio"
	case ".mp4", ".avi", ".mov", ".webm", ".mkv":
		return "video"
	default:
		return "file"
	}
}

func picoAllowsInlineDisplay(filename, contentType string) bool {
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	filename = strings.ToLower(strings.TrimSpace(filename))

	if strings.Contains(contentType, "svg") || filepath.Ext(filename) == ".svg" {
		return false
	}

	return picoInferAttachmentType(filename, contentType) == "image"
}

func (c *PicoChannel) handleMediaDownload(w http.ResponseWriter, r *http.Request) {
	if !c.IsRunning() {
		http.Error(w, "channel not running", http.StatusServiceUnavailable)
		return
	}
	if !c.authenticate(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	refID := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/pico/media/"), "/"))
	if refID == "" {
		http.NotFound(w, r)
		return
	}

	store := c.GetMediaStore()
	if store == nil {
		http.Error(w, "media store unavailable", http.StatusServiceUnavailable)
		return
	}

	localPath, meta, err := store.ResolveWithMeta("media://" + refID)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	file, err := os.Open(localPath)
	if err != nil {
		http.Error(w, "failed to open media", http.StatusInternalServerError)
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		http.Error(w, "failed to stat media", http.StatusInternalServerError)
		return
	}

	filename := strings.TrimSpace(meta.Filename)
	if filename == "" {
		filename = filepath.Base(localPath)
	}
	contentType := strings.TrimSpace(meta.ContentType)
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	dispositionType := "attachment"
	if picoAllowsInlineDisplay(filename, contentType) {
		dispositionType = "inline"
	}

	if cd := mime.FormatMediaType(dispositionType, map[string]string{"filename": filename}); cd != "" {
		w.Header().Set("Content-Disposition", cd)
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, filename, info.ModTime(), file)
}

// MonitorSessionID 是客户端注册的只读监控会话。
// 客户端的固定 monitor 连接使用该 session_id 订阅全部会话输出，
// 用于把 cron/autonomy 等没有用户 pico 连接的后台执行过程上报到消息中心。
const MonitorSessionID = "__pico_monitor__"

// broadcastToSession 向所有会话匹配的连接发送消息。
func (c *PicoChannel) broadcastToSession(chatID string, msg PicoMessage) error {
	// chatID 格式："pico:<sessionID>"
	sessionID := strings.TrimPrefix(chatID, "pico:")
	msg.SessionID = sessionID

	msgID := ""
	if msg.Type == TypeMessageCreate {
		msgID, _ = msg.Payload["message_id"].(string)
	}
	// 同一 message.create 的 message_id 只广播一次。命令回复和流式收尾
	// 都可能走 Send，重复调用会产生两条内容完全相同的 Agent 消息。
	// 去重必须在成功投递之后登记：无消费者时不能把 id 标记为已发送，
	// 否则 monitor 重连后的重试会被当成重复消息静默丢弃。
	c.ensureDedupTables()
	if msgID != "" && c.sentMessageIDs.seen(sessionID+"|"+msgID) {
		return nil
	}

	// 成功写出后才登记去重（onSent 由写泵在 WriteJSON 成功后回调），
	// 保持"无消费者/写失败不登记"的既有语义。
	var onSent func()
	if msg.Type == TypeMessageCreate && msgID != "" {
		onSent = func() { c.markSentMessageID(sessionID, msgID) }
	}

	// enqueueTargets 把帧非阻塞地放入目标连接的发送队列。
	// 队列满时：message.create 关闭该连接（慢消费者隔离）并计数；
	// message.update 只丢弃并计数（客户端可按消息 ID 覆盖，不必断连）。
	enqueueTargets := func(targets []*picoConn, out PicoMessage, sentCallback func()) bool {
		var sent bool
		for _, pc := range targets {
			if err := pc.enqueue(out, sentCallback); err != nil {
				if errors.Is(err, errPicoWriteQueueFull) {
					c.writeQueueDrops.Add(1)
					if out.Type == TypeMessageCreate {
						// create 无法丢弃（客户端不会自行恢复该消息），
						// 关闭该慢消费连接，让客户端重连后重新拉取。
						c.slowConsumerCloses.Add(1)
						pc.close()
						logger.WarnCF("pico", "Slow consumer closed: write queue full", map[string]any{
							"conn_id":    pc.id,
							"session_id": sessionID,
							"queue_size": PicoWriteQueue,
						})
					}
					continue
				}
				logger.DebugCF("pico", "Write to connection failed", map[string]any{
					"conn_id": pc.id,
					"error":   err.Error(),
				})
				// 写失败通常意味着半开/已断开；关闭后由连接清理逻辑移除，
				// 下一次广播才能正确回退到 monitor。
				pc.close()
				continue
			}
			sent = true
		}
		return sent
	}

	targets := c.sessionConnectionsSnapshot(sessionID)
	usedMonitor := false
	if sessionID != MonitorSessionID && len(targets) == 0 {
		// 后台 cron/autonomy 会话通常没有客户端主动建立的 pico 连接。
		// 此时改投固定 monitor 连接，否则执行过程只进模型日志、不进入消息中心。
		// 有正常会话连接时不复制给 monitor，避免同一消息被两个消费者重复上报。
		targets = c.sessionConnectionsSnapshot(MonitorSessionID)
		usedMonitor = true
	}

	sent := enqueueTargets(targets, msg, onSent)
	if !sent && !usedMonitor && sessionID != MonitorSessionID {
		// 会话连接存在但全部写入失败（对端已半开/关闭，服务端尚未回收）时，
		// 仍要兜底到 monitor，避免整段执行过程被静默丢弃。
		monitorTargets := c.sessionConnectionsSnapshot(MonitorSessionID)
		if len(monitorTargets) > 0 {
			logger.DebugCF("pico", "Session write failed, falling back to monitor", map[string]any{
				"session_id": sessionID,
			})
			fallback := msg
			// monitor 没收到过该 message_id 的 create，直接投 update 会得到
			// 一条无人可应用的帧。降级为 create，保证最终内容可见。
			if msg.Type == TypeMessageUpdate {
				payload := make(map[string]any, len(msg.Payload)+1)
				for k, v := range msg.Payload {
					payload[k] = v
				}
				payload["message_id"] = uuid.New().String()
				fallback = PicoMessage{
					Type:      TypeMessageCreate,
					ID:        msg.ID,
					SessionID: msg.SessionID,
					Timestamp: msg.Timestamp,
					Payload:   payload,
				}
			}
			sent = enqueueTargets(monitorTargets, fallback, onSent)
		}
	}

	if !sent {
		return fmt.Errorf("no active connections for session %s: %w", sessionID, channels.ErrSendFailed)
	}
	return nil
}

// handleWebSocket 升级 HTTP 连接并管理 WebSocket 生命周期。
func (c *PicoChannel) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	if !c.IsRunning() {
		http.Error(w, "channel not running", http.StatusServiceUnavailable)
		return
	}

	// 鉴权
	if !c.authenticate(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// 检查连接数上限
	maxConns := c.config.MaxConnections
	if maxConns <= 0 {
		maxConns = 100
	}
	if c.currentConnCount() >= maxConns {
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}

	// 回显匹配的 subprotocol，以便浏览器接受本次升级。
	var responseHeader http.Header
	if proto := c.matchedSubprotocol(r); proto != "" {
		responseHeader = http.Header{"Sec-WebSocket-Protocol": {proto}}
	}

	conn, err := c.upgrader.Upgrade(w, r, responseHeader)
	if err != nil {
		logger.ErrorCF("pico", "WebSocket upgrade failed", map[string]any{
			"error": err.Error(),
		})
		return
	}

	// 从查询参数确定 session ID，否则生成一个
	sessionID := r.URL.Query().Get("session_id")
	if sessionID == "" {
		sessionID = uuid.New().String()
	}

	pc, err := c.createAndAddConnection(conn, sessionID, maxConns)
	if err != nil {
		_ = conn.WriteControl(
			websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "too many connections"),
			time.Now().Add(2*time.Second),
		)
		_ = conn.Close()
		return
	}

	logger.InfoCF("pico", "WebSocket client connected", map[string]any{
		"conn_id":    pc.id,
		"session_id": sessionID,
	})

	go c.readLoop(pc)
}

// authenticate 检查请求是否携带有效 token：
//  1. Authorization: Bearer <token> 请求头
//  2. Sec-WebSocket-Protocol "token.<value>"（适用于无法设置请求头的浏览器）
//  3. 查询参数 "token"（仅当 AllowTokenQuery 开启时）
func (c *PicoChannel) authenticate(r *http.Request) bool {
	token := c.config.Token.String()
	if token == "" {
		return false
	}

	// 检查 Authorization 请求头
	auth := r.Header.Get("Authorization")
	if after, ok := strings.CutPrefix(auth, "Bearer "); ok {
		if after == token {
			return true
		}
	}

	// 检查 Sec-WebSocket-Protocol 子协议（"token.<value>"）
	if c.matchedSubprotocol(r) != "" {
		return true
	}

	// 仅在显式允许时才检查查询参数
	if c.config.AllowTokenQuery {
		if r.URL.Query().Get("token") == token {
			return true
		}
	}

	return false
}

// matchedSubprotocol 返回与配置的 token 匹配的 "token.<value>" 子协议，
// 若无匹配则返回 ""。
func (c *PicoChannel) matchedSubprotocol(r *http.Request) string {
	token := c.config.Token.String()
	for _, proto := range websocket.Subprotocols(r) {
		if after, ok := strings.CutPrefix(proto, "token."); ok && after == token {
			return proto
		}
	}
	return ""
}

// readLoop 从 WebSocket 连接读取消息。
func (c *PicoChannel) readLoop(pc *picoConn) {
	defer func() {
		pc.close()
		// 承载审批的会话连接断开：取消该会话全部 pending 审批（失败关闭）。
		c.dispatchAccessChannelClosed(pc.sessionID)
		if removed := c.removeConnection(pc.id); removed != nil {
			logger.InfoCF("pico", "WebSocket client disconnected", map[string]any{
				"conn_id":    removed.id,
				"session_id": removed.sessionID,
			})
		}
	}()

	readTimeout := time.Duration(c.config.ReadTimeout) * time.Second
	if readTimeout <= 0 {
		readTimeout = 60 * time.Second
	}

	_ = pc.conn.SetReadDeadline(time.Now().Add(readTimeout))
	pc.conn.SetPongHandler(func(appData string) error {
		_ = pc.conn.SetReadDeadline(time.Now().Add(readTimeout))
		return nil
	})

	// 启动 ping 定时器
	pingInterval := time.Duration(c.config.PingInterval) * time.Second
	if pingInterval <= 0 {
		pingInterval = 30 * time.Second
	}
	go c.pingLoop(pc, pingInterval)

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		_, rawMsg, err := pc.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				logger.DebugCF("pico", "WebSocket read error", map[string]any{
					"conn_id": pc.id,
					"error":   err.Error(),
				})
			}
			return
		}

		_ = pc.conn.SetReadDeadline(time.Now().Add(readTimeout))

		var msg PicoMessage
		if err := decodePicoMessage(rawMsg, &msg); err != nil {
			errMsg := newError("invalid_message", "failed to parse message")
			_ = pc.enqueue(errMsg, nil)
			continue
		}

		c.handleMessage(pc, msg)
	}
}

// pingLoop 定期发送 ping 帧以保持连接存活。
func (c *PicoChannel) pingLoop(pc *picoConn, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			if pc.closed.Load() {
				return
			}
			pc.writeMu.Lock()
			err := pc.conn.WriteMessage(websocket.PingMessage, nil)
			pc.writeMu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// handleMessage 处理一条入站的 Pico Protocol 消息。
func (c *PicoChannel) handleMessage(pc *picoConn, msg PicoMessage) {
	switch msg.Type {
	case TypePing:
		pong := newMessage(TypePong, nil)
		pong.ID = msg.ID
		_ = pc.enqueue(pong, nil)

	case TypeMessageSend:
		c.handleMessageSend(pc, msg)

	case TypeMediaSend:
		c.handleMessageSend(pc, msg)

	case TypeAccessDecision, TypeAccessCancel:
		// 访问控制控制帧：只转交处理器（审批 broker），不进入消息流水线。
		c.handleAccessFrame(pc, msg)

	default:
		errMsg := newError("unknown_type", fmt.Sprintf("unknown message type: %s", msg.Type))
		_ = pc.enqueue(errMsg, nil)
	}
}

// handleMessageSend 处理来自客户端的入站 message.send。
func (c *PicoChannel) handleMessageSend(pc *picoConn, msg PicoMessage) {
	content, _ := msg.Payload["content"].(string)
	// 入站媒体：data URL 保持兼容；http(s) URL 图片下载后转 data URL，
	// URL 文件下载到 workspace 并在 content 末尾追加附件说明。
	// 下载失败返回 pico error（media_download_failed），不 publish、不 ack。
	prepareCtx := c.ctx
	if prepareCtx == nil {
		prepareCtx = context.Background()
	}
	media, attachmentSuffix, err := c.prepareInboundMedia(prepareCtx, msg.Payload)
	if err == nil {
		var textMedia []string
		content, textMedia, err = c.prepareInboundTextLinks(prepareCtx, content)
		media = append(media, textMedia...)
	}
	logInboundMedia(msg.SessionID, len(media), attachmentSuffix, err)
	if err != nil {
		errMsg := newErrorWithPayload(inboundMediaErrorCode(err), err.Error(), map[string]any{
			"request_id": msg.ID,
		})
		_ = pc.enqueue(errMsg, nil)
		return
	}
	content += attachmentSuffix

	if strings.TrimSpace(content) == "" && len(media) == 0 {
		errMsg := newErrorWithPayload("empty_content", "message content is empty", map[string]any{
			"request_id": msg.ID,
		})
		_ = pc.enqueue(errMsg, nil)
		return
	}

	sessionID := msg.SessionID
	if sessionID == "" {
		sessionID = pc.sessionID
	}

	chatID := "pico:" + sessionID
	senderID := "pico-user"

	metadata := map[string]string{
		"platform":   "pico",
		"session_id": sessionID,
		"conn_id":    pc.id,
	}

	logger.DebugCF("pico", "Received message", map[string]any{
		"session_id": sessionID,
		"preview":    truncate(content, 50),
		"media":      len(media),
	})

	sender := bus.SenderInfo{
		Platform:    "pico",
		PlatformID:  senderID,
		CanonicalID: identity.BuildCanonicalID("pico", senderID),
	}

	if !c.IsAllowedSender(sender) {
		return
	}
	// 入站 message_id 幂等：新版 Client 在载荷里带 message_id，连接异常（1006/EOF）
	// 后会用同一 message_id 重投；这里只回 ack，不重复进入 Agent 执行队列。
	// 旧版 Client 没有该字段：保持原有行为，不做去重。
	messageID, _ := msg.Payload["message_id"].(string)
	messageID = strings.TrimSpace(messageID)
	ackRequested, _ := msg.Payload["ack"].(bool)
	if messageID != "" && !c.acceptInboundMessage(sessionID, messageID) {
		logger.InfoCF("pico", "Duplicate inbound message ignored", map[string]any{
			"session_id": sessionID,
			"message_id": messageID,
		})
		if ackRequested {
			_ = pc.enqueue(newMessage(TypeMessageAck, map[string]any{"message_id": messageID}), nil)
		}
		return
	}

	inboundMessageID := messageID
	if inboundMessageID == "" {
		inboundMessageID = msg.ID
	}
	inboundCtx := bus.InboundContext{
		Channel:   "pico",
		ChatID:    chatID,
		ChatType:  "direct",
		SenderID:  senderID,
		MessageID: inboundMessageID,
		Raw:       metadata,
	}

	if err := c.HandleInboundContext(c.ctx, chatID, content, media, inboundCtx, sender); err != nil {
		// publish 失败不得 ack：Client 会重投同一 message_id；先撤销去重记录。
		c.forgetInboundMessage(sessionID, messageID)
		logger.WarnCF("pico", "Inbound publish failed; not acknowledging", map[string]any{
			"message_id": messageID, "error": err.Error(),
		})
		return
	}
	// 已进入 Agent 入站总线后再回 ack：Client 收到即确认“已受理”，
	// 后续 thought/tool/final 由只读 monitor 连接统一消费。
	if ackRequested {
		_ = pc.enqueue(newMessage(TypeMessageAck, map[string]any{"message_id": messageID}), nil)
	}
}

func (c *PicoChannel) forgetInboundMessage(sessionID, messageID string) {
	if strings.TrimSpace(messageID) == "" {
		return
	}
	c.ensureDedupTables()
	c.inboundSeen.delete(sessionID + "|" + messageID)
}

// markSentMessageID 登记已广播消息，供重复 message.create 去重。
// 表为分片有界 TTL 表，O(1) 摊销淘汰最旧项；此处在写泵成功写出后回调。
func (c *PicoChannel) markSentMessageID(sessionID, messageID string) {
	if strings.TrimSpace(messageID) == "" {
		return
	}
	c.ensureDedupTables()
	c.sentMessageIDs.mark(sessionID + "|" + messageID)
}

// acceptInboundMessage 登记一条入站消息；首次出现返回 true，重复返回 false。
// 表按 session+message_id 去重并在 30 分钟后过期，且有容量上限，避免无界增长。
func (c *PicoChannel) acceptInboundMessage(sessionID, messageID string) bool {
	c.ensureDedupTables()
	return c.inboundSeen.accept(sessionID + "|" + messageID)
}

// ensureDedupTables 懒初始化幂等表：测试会直接构造 PicoChannel，
// 生产路径由 NewPicoChannel 初始化。
func (c *PicoChannel) ensureDedupTables() {
	if c == nil {
		return
	}
	c.dedupOnce.Do(func() {
		if c.sentMessageIDs == nil {
			c.sentMessageIDs = newDedupTable(picoMaxSentMessageIDs, picoSentDedupTTL, picoDedupSweepThreshold)
		}
		if c.inboundSeen == nil {
			c.inboundSeen = newDedupTable(picoMaxInboundSeen, picoInboundDedupTTL, picoDedupSweepThreshold)
		}
	})
}

// truncate 将字符串截断到 maxLen 个 rune。
func truncate(s string, maxLen int) string {
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

func parseInlineImageMedia(payload map[string]any) ([]string, error) {
	if len(payload) == 0 {
		return nil, nil
	}

	media, err := parseInlineImageValues(payload["media"])
	if err != nil {
		return nil, err
	}

	attachments, err := parseInlineImageAttachments(payload["attachments"])
	if err != nil {
		return nil, err
	}
	media = append(media, attachments...)

	return media, nil
}

func parseInlineImageValues(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	switch values := raw.(type) {
	case []any:
		media := make([]string, 0, len(values))
		for i, item := range values {
			value, err := inlineImageValue(item)
			if err != nil {
				return nil, fmt.Errorf("media[%d]: %w", i, err)
			}
			if err := validateInlineImageDataURL(value); err != nil {
				return nil, fmt.Errorf("media[%d]: %w", i, err)
			}
			media = append(media, value)
		}
		return media, nil
	case []string:
		media := make([]string, 0, len(values))
		for i, value := range values {
			value = strings.TrimSpace(value)
			if err := validateInlineImageDataURL(value); err != nil {
				return nil, fmt.Errorf("media[%d]: %w", i, err)
			}
			media = append(media, value)
		}
		return media, nil
	case string:
		value := strings.TrimSpace(values)
		if err := validateInlineImageDataURL(value); err != nil {
			return nil, err
		}
		return []string{value}, nil
	default:
		return nil, fmt.Errorf("media must be a string or array of strings")
	}
}

func parseInlineImageAttachments(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}

	values, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("attachments must be an array")
	}

	media := make([]string, 0, len(values))
	for i, item := range values {
		attachment, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("attachments[%d]: attachment must be an object", i)
		}

		attachmentType, _ := attachment["type"].(string)
		attachmentType = strings.ToLower(strings.TrimSpace(attachmentType))
		if attachmentType != "" && attachmentType != "image" {
			continue
		}

		value, err := inlineImageValue(attachment)
		if err != nil {
			if attachmentType == "image" {
				return nil, fmt.Errorf("attachments[%d]: %w", i, err)
			}
			continue
		}
		if !strings.HasPrefix(value, "data:") {
			continue
		}
		if err := validateInlineImageDataURL(value); err != nil {
			return nil, fmt.Errorf("attachments[%d]: %w", i, err)
		}
		media = append(media, value)
	}
	return media, nil
}

func inlineImageValue(item any) (string, error) {
	switch value := item.(type) {
	case string:
		value = strings.TrimSpace(value)
		if value == "" {
			return "", fmt.Errorf("image payload is empty")
		}
		return value, nil
	case map[string]any:
		for _, key := range []string{"url", "data_url"} {
			if raw, ok := value[key].(string); ok && strings.TrimSpace(raw) != "" {
				return strings.TrimSpace(raw), nil
			}
		}
		return "", fmt.Errorf("image payload must include url or data_url")
	default:
		return "", fmt.Errorf("image payload must be a string or object")
	}
}

func validateInlineImageDataURL(mediaURL string) error {
	if mediaURL == "" {
		return fmt.Errorf("image payload is empty")
	}
	if !strings.HasPrefix(mediaURL, "data:image/") {
		return fmt.Errorf("only inline image data URLs are supported")
	}

	header, data, found := strings.Cut(mediaURL, ",")
	if !found || strings.TrimSpace(data) == "" {
		return fmt.Errorf("image data URL is malformed")
	}
	if !strings.Contains(header, ";base64") {
		return fmt.Errorf("image data URL must be base64 encoded")
	}
	mimeType, _, _ := strings.Cut(strings.TrimPrefix(header, "data:"), ";")
	if _, ok := allowedInlineImageMIMETypes[mimeType]; !ok {
		return fmt.Errorf("unsupported image format: %s", mimeType)
	}

	data = strings.TrimSpace(data)
	if base64.StdEncoding.DecodedLen(len(data)) > config.DefaultMaxMediaSize {
		return fmt.Errorf("image exceeds %d byte limit", config.DefaultMaxMediaSize)
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return fmt.Errorf("invalid base64 image data")
	}

	return nil
}

// setContextUsagePayload 向 pico payload 添加上下文窗口用量统计。
func setContextUsagePayload(payload map[string]any, u *bus.ContextUsage) {
	if u == nil {
		return
	}
	payload["context_usage"] = map[string]any{
		"used_tokens":         u.UsedTokens,
		"total_tokens":        u.TotalTokens,
		"history_tokens":      u.HistoryTokens,
		"compress_at_tokens":  u.CompressAtTokens,
		"summarize_at_tokens": u.SummarizeAtTokens,
		"used_percent":        u.UsedPercent,
	}
}

// setUsagePayload 向 pico payload 添加 LLM API 用量信息（包括缓存命中 token）。
// 这是模型 API 返回的真实 token 用量，与作为上下文窗口消耗估算值的
// context_usage 不同。
func setUsagePayload(payload map[string]any, u *protocoltypes.UsageInfo) {
	if u == nil {
		return
	}
	usageMap := map[string]any{
		"prompt_tokens":     u.PromptTokens,
		"completion_tokens": u.CompletionTokens,
		"total_tokens":      u.TotalTokens,
	}
	if u.CachedTokens > 0 {
		usageMap["cached_tokens"] = u.CachedTokens
	}
	if u.ReasoningTokens > 0 {
		usageMap["reasoning_tokens"] = u.ReasoningTokens
	}
	if u.CacheReadInputTokens > 0 {
		usageMap["cache_read_input_tokens"] = u.CacheReadInputTokens
	}
	if u.CacheCreationInputTokens > 0 {
		usageMap["cache_creation_input_tokens"] = u.CacheCreationInputTokens
	}
	payload[PayloadKeyUsage] = usageMap
}

func picoToolCallsPayload(msg bus.OutboundMessage) ([]utils.VisibleToolCall, bool) {
	raw := strings.TrimSpace(msg.Context.Raw[PayloadKeyToolCalls])
	if raw == "" {
		return nil, false
	}

	var toolCalls []utils.VisibleToolCall
	if err := json.Unmarshal([]byte(raw), &toolCalls); err != nil || len(toolCalls) == 0 {
		return nil, false
	}
	return toolCalls, true
}

func (c *PicoChannel) editMessage(
	ctx context.Context,
	chatID string,
	messageID string,
	content string,
	contextUsage *bus.ContextUsage,
) error {
	return c.editMessagePayload(ctx, chatID, messageID, map[string]any{
		PayloadKeyContent: content,
	}, contextUsage)
}

func (c *PicoChannel) editMessagePayload(
	ctx context.Context,
	chatID string,
	messageID string,
	payload map[string]any,
	contextUsage *bus.ContextUsage,
) error {
	if payload == nil {
		payload = map[string]any{}
	}
	normalized := make(map[string]any, len(payload)+1)
	for key, value := range payload {
		normalized[key] = value
	}
	if _, ok := normalized[PayloadKeyContent]; !ok {
		normalized[PayloadKeyContent] = ""
	}
	normalized["message_id"] = messageID
	setContextUsagePayload(normalized, contextUsage)
	outMsg := newMessage(TypeMessageUpdate, normalized)
	return c.broadcastToSession(chatID, outMsg)
}

// decodePicoMessage 使用 UseNumber 解码 pico 帧，避免 int64（如租约 revision）
// 被 float64 截断导致 HMAC 签名载荷变化。
func decodePicoMessage(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(v)
}
