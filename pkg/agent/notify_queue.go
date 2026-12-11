package agent

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/session"
)

// T-FLOW-01：system/异步通知不阻塞主循环。
//
// 修复前：pkg/agent/agent.go 的 Run 中，不可路由的 system 消息直接调用
// processMessageSync，在主 goroutine 里同步跑完整回合；异步工具回调
// （pipeline_execute.go 的 asyncCallback/batchAsyncCallback）通过
// PublishInbound 发布 system 消息，于是整轮执行期间用户入站只能排队。
//
// 修复后：system 消息进入有界通知队列（容量 1024），由独立的 notification
// worker 消费；主循环只做入队，绝不等待回合执行。每会话串行沿用
// activeTurnStates 占位：会话忙时不阻塞，按有限退避重试，超时丢弃并打点。

const (
	// defaultNotificationQueueCapacity 是有界通知队列的默认容量。
	// 放大只提高突发吸收上限，满时仍按既有合并/丢弃语义处理。
	defaultNotificationQueueCapacity = 1024

	// notificationRetryInitialDelay / notificationRetryMaxDelay 控制会话忙时的
	// 有限退避：首次 100ms，指数翻倍，上限 30s。
	notificationRetryInitialDelay = 100 * time.Millisecond
	notificationRetryMaxDelay     = 30 * time.Second

	// notificationRetryMaxAttempts 是单条通知最多重试次数（超过后丢弃）。
	notificationRetryMaxAttempts = 20

	// notificationRetryBudget 是单条通知从入队到放弃的最长存活时间。
	notificationRetryBudget = 10 * time.Minute

	// notificationWorkerShutdownWait 是关闭时等待后台 worker 退出的上限。
	notificationWorkerShutdownWait = 5 * time.Second
)

// notificationItem 是通知队列中的一条待处理 system 消息。
type notificationItem struct {
	msg        bus.InboundMessage
	sessionKey string
	// mergeKey 标识“同一会话/来源”，队列满时同键通知只保留最新一条。
	mergeKey string
	seq      uint64

	attempts   int
	readyAt    time.Time
	enqueuedAt time.Time
	deadline   time.Time
}

// notificationQueueStats 是通知队列的可观测快照（日志/测试使用）。
type notificationQueueStats struct {
	Ready      int
	Delayed    int
	Capacity   int
	Enqueued   uint64
	Merged     uint64
	Retried    uint64
	Processed  uint64
	Dropped    uint64
	QueueDepth int
}

// notificationQueue 是 T-FLOW-01 的有界通知队列。
//
// 队列本身不绑定 goroutine：Run 启动一个后台 worker 调用 take 循环消费，
// 主循环只调用 enqueue。所有方法并发安全。
type notificationQueue struct {
	mu       sync.Mutex
	capacity int
	ready    []*notificationItem // 立即可处理的 FIFO
	delayed  []*notificationItem // 待重试项，按 readyAt 升序
	closed   bool
	wake     chan struct{}

	started bool
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}

	nextSeq atomic.Uint64

	enqueued  atomic.Uint64
	merged    atomic.Uint64
	retried   atomic.Uint64
	processed atomic.Uint64
	dropped   atomic.Uint64
}

func newNotificationQueue(capacity int) *notificationQueue {
	if capacity <= 0 {
		capacity = defaultNotificationQueueCapacity
	}
	return &notificationQueue{
		capacity: capacity,
		wake:     make(chan struct{}, 1),
	}
}

// start 为队列创建可取消的 worker 上下文；返回 true 表示调用方应启动 worker。
func (q *notificationQueue) start(parent context.Context) bool {
	if parent == nil {
		parent = context.Background()
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.started {
		return false
	}
	q.ctx, q.cancel = context.WithCancel(parent)
	q.done = make(chan struct{})
	q.started = true
	return true
}

// workContext 返回队列绑定的 worker 上下文。
func (q *notificationQueue) workContext() context.Context {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx != nil {
		return q.ctx
	}
	return context.Background()
}

// workerExited 由 worker goroutine 在退出时调用，用于关闭等待。
func (q *notificationQueue) workerExited() {
	q.mu.Lock()
	done := q.done
	q.mu.Unlock()
	if done != nil {
		close(done)
	}
}

// wait 等待 worker 退出，超时返回 false（不阻塞关闭流程过久）。
func (q *notificationQueue) wait(timeout time.Duration) bool {
	q.mu.Lock()
	done := q.done
	q.mu.Unlock()
	if done == nil {
		return true
	}
	if timeout <= 0 {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// stop 停止消费并清空队列（不等待 worker 退出）。幂等。
// 返回被清理的通知数量。
func (q *notificationQueue) stop() int {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return 0
	}
	q.closed = true
	cleared := len(q.ready) + len(q.delayed)
	q.ready = nil
	q.delayed = nil
	if q.cancel != nil {
		q.cancel()
	}
	close(q.wake)
	q.mu.Unlock()

	if cleared > 0 {
		q.dropped.Add(uint64(cleared))
		logger.InfoCF("agent", "Cleared system notification queue on shutdown", map[string]any{
			"cleared":        cleared,
			"queue_capacity": q.capacity,
		})
	}
	return cleared
}

// enqueue 把一条 system 通知放入有界队列。非阻塞：绝不等待回合执行。
//
// 队列满时：同 mergeKey（会话/来源）的旧通知被最新一条替换并合并；否则
// 丢弃最旧的一条（含重试项）以保持有界，全部打点。
func (q *notificationQueue) enqueue(msg bus.InboundMessage, sessionKey, mergeKey string) bool {
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		sessionKey = strings.TrimSpace(msg.SessionKey)
	}
	if sessionKey == "" {
		sessionKey = "system:notification"
	}
	mergeKey = strings.TrimSpace(mergeKey)
	if mergeKey == "" {
		mergeKey = sessionKey
	}

	now := time.Now()
	item := &notificationItem{
		msg:        msg,
		sessionKey: sessionKey,
		mergeKey:   mergeKey,
		seq:        q.nextSeq.Add(1),
		readyAt:    now,
		enqueuedAt: now,
		deadline:   now.Add(notificationRetryBudget),
	}

	mergedExisting := false
	droppedVictim := (*notificationItem)(nil)

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		q.dropped.Add(1)
		logger.WarnCF("agent", "Dropped system notification: notification queue closed", map[string]any{
			"channel": msg.Channel,
			"chat_id": msg.ChatID,
		})
		return false
	}

	if len(q.ready)+len(q.delayed) >= q.capacity {
		if existing := q.findMergeableLocked(mergeKey); existing != nil {
			q.removeLocked(existing)
			mergedExisting = true
			q.merged.Add(1)
		} else if victim := q.oldestLocked(); victim != nil {
			q.removeLocked(victim)
			droppedVictim = victim
			q.dropped.Add(1)
		}
	}

	q.ready = append(q.ready, item)
	q.enqueued.Add(1)
	depth := len(q.ready) + len(q.delayed)
	q.signalLocked()
	q.mu.Unlock()

	if mergedExisting {
		logger.InfoCF("agent", "Merged system notification into latest for same session/source", map[string]any{
			"session_key":    sessionKey,
			"merge_key":      mergeKey,
			"queue_depth":    depth,
			"queue_capacity": q.capacity,
		})
	}
	if droppedVictim != nil {
		logger.WarnCF("agent", "Dropped oldest system notification: queue full", map[string]any{
			"dropped_session_key": droppedVictim.sessionKey,
			"dropped_sender_id":   droppedVictim.msg.SenderID,
			"dropped_attempts":    droppedVictim.attempts,
			"queue_depth":         depth,
			"queue_capacity":      q.capacity,
		})
	}
	logger.DebugCF("agent", "Queued system notification", map[string]any{
		"session_key":    sessionKey,
		"merge_key":      mergeKey,
		"queue_depth":    depth,
		"queue_capacity": q.capacity,
	})
	return true
}

// take 取出一条可处理的通知；队列为空/只有未到期重试项时阻塞等待。
// 返回 false 表示队列已关闭或 ctx 已取消。
func (q *notificationQueue) take(ctx context.Context) (*notificationItem, bool) {
	if ctx == nil {
		ctx = context.Background()
	}

	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return nil, false
		}

		now := time.Now()
		// 先处理已到期的重试项，尽量保持通知到达顺序。
		if len(q.delayed) > 0 && !q.delayed[0].readyAt.After(now) {
			item := q.delayed[0]
			q.delayed = q.delayed[1:]
			q.mu.Unlock()
			return item, true
		}
		if len(q.ready) > 0 {
			item := q.ready[0]
			q.ready = q.ready[1:]
			q.mu.Unlock()
			return item, true
		}

		delayedPending := len(q.delayed) > 0
		var wait time.Duration
		if delayedPending {
			wait = time.Until(q.delayed[0].readyAt)
		}
		q.mu.Unlock()

		if delayedPending {
			// 重试项可能恰好到期（wait <= 0），重新加锁检查而不是空等。
			if wait <= 0 {
				continue
			}
			timer := time.NewTimer(wait)
			select {
			case <-q.wake:
				timer.Stop()
			case <-ctx.Done():
				timer.Stop()
				return nil, false
			case <-timer.C:
			}
			continue
		}

		select {
		case <-q.wake:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// retry 在会话忙时按有限退避重新入队；返回 false 表示已丢弃（重试耗尽）。
// 该调用不会阻塞主循环，也不会让后台 worker 忙等。
func (q *notificationQueue) retry(item *notificationItem) bool {
	if item == nil {
		return false
	}

	item.attempts++
	now := time.Now()
	delay := notificationRetryDelay(item.attempts)
	next := now.Add(delay)

	if item.attempts > notificationRetryMaxAttempts || next.After(item.deadline) {
		q.dropped.Add(1)
		logger.WarnCF("agent", "Dropped system notification: retry budget exhausted", map[string]any{
			"session_key":      item.sessionKey,
			"chat_id":          item.msg.ChatID,
			"sender_id":        item.msg.SenderID,
			"attempts":         item.attempts,
			"max_attempts":     notificationRetryMaxAttempts,
			"queued_for_ms":    now.Sub(item.enqueuedAt).Milliseconds(),
			"retry_budget_ms":  notificationRetryBudget.Milliseconds(),
			"next_retry_after": delay.String(),
			"queue_capacity":   q.capacity,
		})
		return false
	}

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		q.dropped.Add(1)
		return false
	}
	item.readyAt = next
	q.insertDelayedLocked(item)
	q.retried.Add(1)
	q.signalLocked()
	depth := len(q.ready) + len(q.delayed)
	q.mu.Unlock()

	logger.DebugCF("agent", "Session busy; scheduled system notification retry", map[string]any{
		"session_key":    item.sessionKey,
		"attempts":       item.attempts,
		"retry_after":    delay.String(),
		"queue_depth":    depth,
		"queue_capacity": q.capacity,
	})
	return true
}

// markProcessed 记录一条通知已被完整处理。
func (q *notificationQueue) markProcessed() {
	q.processed.Add(1)
}

// stats 返回队列可观测快照。
func (q *notificationQueue) stats() notificationQueueStats {
	q.mu.Lock()
	ready := len(q.ready)
	delayed := len(q.delayed)
	q.mu.Unlock()
	return notificationQueueStats{
		Ready:      ready,
		Delayed:    delayed,
		Capacity:   q.capacity,
		Enqueued:   q.enqueued.Load(),
		Merged:     q.merged.Load(),
		Retried:    q.retried.Load(),
		Processed:  q.processed.Load(),
		Dropped:    q.dropped.Load(),
		QueueDepth: ready + delayed,
	}
}

// notificationRetryDelay 计算第 attempt 次重试的退避时长：100ms 起指数翻倍，
// 上限 30s。
func notificationRetryDelay(attempt int) time.Duration {
	delay := notificationRetryInitialDelay
	for i := 1; i < attempt && delay < notificationRetryMaxDelay; i++ {
		delay *= 2
	}
	if delay > notificationRetryMaxDelay {
		delay = notificationRetryMaxDelay
	}
	if delay <= 0 {
		delay = notificationRetryInitialDelay
	}
	return delay
}

// signalLocked 唤醒阻塞在 take 上的 worker（最多排队一个信号）。
func (q *notificationQueue) signalLocked() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// insertDelayedLocked 按 readyAt 升序插入重试项。
func (q *notificationQueue) insertDelayedLocked(item *notificationItem) {
	q.delayed = append(q.delayed, item)
	for i := len(q.delayed) - 1; i > 0; i-- {
		if q.delayed[i-1].readyAt.After(q.delayed[i].readyAt) {
			q.delayed[i-1], q.delayed[i] = q.delayed[i], q.delayed[i-1]
			continue
		}
		break
	}
}

// findMergeableLocked 返回同会话/来源的已有通知（优先最新一条）。
func (q *notificationQueue) findMergeableLocked(mergeKey string) *notificationItem {
	var found *notificationItem
	for _, item := range q.ready {
		if item.mergeKey != mergeKey {
			continue
		}
		if found == nil || item.seq > found.seq {
			found = item
		}
	}
	for _, item := range q.delayed {
		if item.mergeKey != mergeKey {
			continue
		}
		if found == nil || item.seq > found.seq {
			found = item
		}
	}
	return found
}

// oldestLocked 返回队列中最早入队的通知（含重试项），用于满载时丢弃。
func (q *notificationQueue) oldestLocked() *notificationItem {
	var oldest *notificationItem
	for _, item := range q.ready {
		if oldest == nil || item.seq < oldest.seq {
			oldest = item
		}
	}
	for _, item := range q.delayed {
		if oldest == nil || item.seq < oldest.seq {
			oldest = item
		}
	}
	return oldest
}

// removeLocked 从 ready/delayed 中移除指定通知。
func (q *notificationQueue) removeLocked(target *notificationItem) {
	for i, item := range q.ready {
		if item == target {
			q.ready = append(q.ready[:i], q.ready[i+1:]...)
			return
		}
	}
	for i, item := range q.delayed {
		if item == target {
			q.delayed = append(q.delayed[:i], q.delayed[i+1:]...)
			return
		}
	}
}

// ---------------------------------------------------------------------------
// AgentLoop 接线
// ---------------------------------------------------------------------------

// startNotificationWorker 为本次 Run 创建通知队列并启动唯一后台 worker。
func (al *AgentLoop) startNotificationWorker(ctx context.Context) {
	q := newNotificationQueue(defaultNotificationQueueCapacity)

	al.notifyMu.Lock()
	previous := al.notifyQueue
	al.notifyQueue = q
	al.notifyMu.Unlock()

	if previous != nil {
		// 理论上前一次 Run 已停止队列；兜底避免遗留 worker。
		previous.stop()
	}

	if !q.start(ctx) {
		return
	}
	go al.runNotificationWorker(q)
}

// runNotificationWorker 是通知队列的唯一消费者；它绝不运行在主循环 goroutine 中。
func (al *AgentLoop) runNotificationWorker(q *notificationQueue) {
	defer q.workerExited()

	ctx := q.workContext()
	for {
		item, ok := q.take(ctx)
		if !ok {
			return
		}
		al.dispatchNotification(ctx, q, item)
	}
}

// dispatchNotification 处理一条 system 通知：沿用 activeTurnStates 占位保证每会话
// 串行；会话忙时按有限退避重排队，绝不阻塞主循环。
func (al *AgentLoop) dispatchNotification(ctx context.Context, q *notificationQueue, item *notificationItem) {
	sessionKey := item.sessionKey

	placeholder := &turnState{
		turnID: makePendingTurnID(sessionKey, al.turnSeq.Add(1)),
		phase:  TurnPhaseSetup,
	}
	if _, loaded := al.activeTurnStates.LoadOrStore(sessionKey, placeholder); loaded {
		// 会话仍有活动/预留轮次（例如用户回合）：不阻塞后台 worker，
		// 按有限退避重新入队。
		q.retry(item)
		return
	}

	// 兜底清理：正常完成后 runTurn 的 clearActiveTurn 会删除真实 turnState，
	// 此处仅移除仍指向本占位符的条目。
	defer func() {
		if actual, ok := al.activeTurnStates.Load(sessionKey); ok {
			if ts, ok := actual.(*turnState); ok && ts == placeholder {
				al.releaseSessionTurnState(sessionKey, ts)
			}
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			logger.RecoverPanicNoExit(r)
			logger.ErrorCF("agent", "Notification worker turn panicked", map[string]any{
				"session_key": sessionKey,
				"channel":     item.msg.Channel,
				"chat_id":     item.msg.ChatID,
				"panic":       r,
			})
		}
	}()

	// 注意：system 回合刻意不占用 workerSem。修复前它在主 goroutine 中执行、
	// 不属于并发轮次池；后台化后保持相同并发语义，用户回合始终优先。
	al.processMessageSync(ctx, item.msg)
	q.markProcessed()

	logger.InfoCF("agent", "Processed system notification", map[string]any{
		"session_key": sessionKey,
		"channel":     item.msg.Channel,
		"chat_id":     item.msg.ChatID,
		"sender_id":   item.msg.SenderID,
		"attempts":    item.attempts,
		"content_len": len(item.msg.Content),
	})
}

// currentNotificationQueue 返回当前 Run 的通知队列（可能为 nil）。
func (al *AgentLoop) currentNotificationQueue() *notificationQueue {
	al.notifyMu.Lock()
	defer al.notifyMu.Unlock()
	return al.notifyQueue
}

// enqueueSystemNotification 把一条 system 消息放入有界通知队列。
// 主循环只调用本方法，绝不等待回合执行。
func (al *AgentLoop) enqueueSystemNotification(msg bus.InboundMessage) {
	q := al.currentNotificationQueue()
	if q == nil {
		// 不应发生：Run 启动时已创建队列。兜底丢弃并打点，绝不在主循环里同步跑回合。
		logger.WarnCF("agent", "Dropped system notification: notification queue not initialized", map[string]any{
			"channel": msg.Channel,
			"chat_id": msg.ChatID,
		})
		return
	}

	sessionKey := al.systemNotificationSessionKey(msg)
	mergeKey := strings.Join([]string{
		sessionKey,
		strings.TrimSpace(msg.Channel),
		strings.TrimSpace(msg.ChatID),
		strings.TrimSpace(msg.SenderID),
	}, "|")
	q.enqueue(msg, sessionKey, mergeKey)
}

// systemNotificationSessionKey 返回 system 通知所属会话键。
// processSystemMessage 固定使用默认 agent 的主会话，这里保持一致，
// 从而让通知 worker 与可能使用同一键的轮次串行。
func (al *AgentLoop) systemNotificationSessionKey(msg bus.InboundMessage) string {
	if msg.Channel == "system" {
		if registry := al.GetRegistry(); registry != nil {
			if agent := registry.GetDefaultAgent(); agent != nil {
				return session.BuildMainSessionKey(agent.ID)
			}
		}
	}
	if sessionKey := strings.TrimSpace(msg.SessionKey); sessionKey != "" {
		return sessionKey
	}
	if chatID := strings.TrimSpace(msg.ChatID); chatID != "" {
		return "system:" + strings.TrimSpace(msg.Channel) + ":" + chatID
	}
	return "system:notification"
}

// stopNotificationWorker 取消后台 worker 并清空队列（不等待退出）。
// 用于 Stop：关闭流程不应被慢回合阻塞。
func (al *AgentLoop) stopNotificationWorker() {
	q := al.currentNotificationQueue()
	if q == nil {
		return
	}
	q.stop()
}

// shutdownNotificationWorker 取消 worker、清空队列并等待其退出（有上限）。
func (al *AgentLoop) shutdownNotificationWorker() {
	q := al.currentNotificationQueue()
	if q == nil {
		return
	}
	q.stop()
	if !q.wait(notificationWorkerShutdownWait) {
		logger.WarnCF("agent", "Notification worker did not stop within shutdown window", map[string]any{
			"wait": notificationWorkerShutdownWait.String(),
		})
	}
}
