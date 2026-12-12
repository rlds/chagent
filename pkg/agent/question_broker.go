package agent

import (
	"strings"
	"sync"
)

// questionKeySeparator 是交互目标路由键的分隔符。
// pending 以 "channel\x00chatID" 为键（而不是 sessionKey/turnID），
// 这样 subagent/autonomy/system 回合继承父会话的 channel+chatID 时，
// 用户回复能路由回正确的对话，且每个交互目标最多只有一个 pending。
const questionKeySeparator = "\x00"

// questionKey 返回交互目标的路由键；channel 或 chatID 为空时返回 ""。
func questionKey(channel, chatID string) string {
	channel = strings.TrimSpace(channel)
	chatID = strings.TrimSpace(chatID)
	if channel == "" || chatID == "" {
		return ""
	}
	return channel + questionKeySeparator + chatID
}

// pendingQuestion 是一次等待中的交互提问。
type pendingQuestion struct {
	key        string
	channel    string
	chatID     string
	sessionKey string
	agentID    string
	question   string
	options    []string

	// replyCh 是交付通道：deliver 写入回答后关闭，cancel 直接关闭。
	// 缓冲区为 1，保证 deliver 在释放锁之前完成发送。
	replyCh chan string
}

// questionBroker 管理进程内的未回答提问。
//
// 并发语义：
//   - register/deliver/cancel 都在同一把锁内完成"改 map + 通知等待者"，
//     避免出现 pending 已移除但回答尚未送达的窗口；
//   - 每个 key 最多一个 pending；重复注册返回错误（不排队，避免死锁）；
//   - cancel 关闭 replyCh 且不写入值，等待方据此区分"被取消"与"有回答"。
type questionBroker struct {
	mu      sync.Mutex
	pending map[string]*pendingQuestion
	closed  bool
}

// newQuestionBroker 创建空 broker。
func newQuestionBroker() *questionBroker {
	return &questionBroker{pending: make(map[string]*pendingQuestion)}
}

// register 注册一个 pending。key 已存在或 broker 已关闭时返回错误。
func (b *questionBroker) register(key, channel, chatID, sessionKey, agentID, question string, options []string) (*pendingQuestion, error) {
	if b == nil {
		return nil, errQuestionBrokerClosed
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errQuestionTargetMissing
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errQuestionBrokerClosed
	}
	if _, exists := b.pending[key]; exists {
		return nil, errQuestionAlreadyPending
	}
	pending := &pendingQuestion{
		key:        key,
		channel:    channel,
		chatID:     chatID,
		sessionKey: sessionKey,
		agentID:    agentID,
		question:   question,
		options:    append([]string(nil), options...),
		replyCh:    make(chan string, 1),
	}
	b.pending[key] = pending
	return pending, nil
}

// deliver 把用户回答交付给等待方并移除 pending。
// 命中时在锁内先写入再关闭 replyCh，返回值表示是否交付成功。
func (b *questionBroker) deliver(key, answer string) bool {
	if b == nil {
		return false
	}
	key = strings.TrimSpace(key)

	b.mu.Lock()
	defer b.mu.Unlock()
	pending, exists := b.pending[key]
	if !exists {
		return false
	}
	delete(b.pending, key)
	pending.replyCh <- answer
	close(pending.replyCh)
	return true
}

// cancel 取消一个 pending 并唤醒等待方（等待方看到 channel 关闭）。
// 返回 true 表示本次调用确实移除了一个 pending。
func (b *questionBroker) cancel(key string) bool {
	if b == nil {
		return false
	}
	key = strings.TrimSpace(key)

	b.mu.Lock()
	defer b.mu.Unlock()
	pending, exists := b.pending[key]
	if !exists {
		return false
	}
	delete(b.pending, key)
	close(pending.replyCh)
	return true
}

// cancelSession 取消某个会话（sessionKey）注册的全部 pending，返回取消数量。
func (b *questionBroker) cancelSession(sessionKey string) int {
	if b == nil {
		return 0
	}
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" {
		return 0
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	canceled := 0
	for key, pending := range b.pending {
		if pending.sessionKey != sessionKey {
			continue
		}
		delete(b.pending, key)
		close(pending.replyCh)
		canceled++
	}
	return canceled
}

// cancelAll 取消全部 pending（Stop/Close 时使用），返回取消数量。
func (b *questionBroker) cancelAll() int {
	if b == nil {
		return 0
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	canceled := 0
	for key, pending := range b.pending {
		delete(b.pending, key)
		close(pending.replyCh)
		canceled++
	}
	return canceled
}

// close 标记 broker 已关闭并取消全部 pending；之后的 register 均失败。
func (b *questionBroker) close() int {
	if b == nil {
		return 0
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0
	}
	b.closed = true
	canceled := 0
	for key, pending := range b.pending {
		delete(b.pending, key)
		close(pending.replyCh)
		canceled++
	}
	return canceled
}

// hasPending 报告 key 是否有未回答的提问。
func (b *questionBroker) hasPending(key string) bool {
	if b == nil {
		return false
	}
	key = strings.TrimSpace(key)

	b.mu.Lock()
	defer b.mu.Unlock()
	_, exists := b.pending[key]
	return exists
}

// pendingCount 返回当前 pending 数量（供测试与观测使用）。
func (b *questionBroker) pendingCount() int {
	if b == nil {
		return 0
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending)
}

// pendingKeys 返回当前 pending 键的快照（排序前仅供测试/日志使用）。
func (b *questionBroker) pendingKeys() []string {
	if b == nil {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	keys := make([]string, 0, len(b.pending))
	for key := range b.pending {
		keys = append(keys, key)
	}
	return keys
}

// questionBrokerError 是 pending 注册失败的原因。
type questionBrokerError string

func (e questionBrokerError) Error() string { return string(e) }

const (
	errQuestionBrokerClosed   questionBrokerError = "交互提问 broker 已关闭"
	errQuestionTargetMissing  questionBrokerError = "缺少有效的交互目标（channel/chatID）"
	errQuestionAlreadyPending questionBrokerError = "该对话已有未回答的提问"
)
