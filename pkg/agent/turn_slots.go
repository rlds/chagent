package agent

import (
	"context"
	"sync"
)

// turnSlots 是可动态调整容量的轮次并发限制器。
//
// 与缓冲 channel 不同，它维护 active/limit 计数：缩容后新轮次立即按新上限
// 排队（在途轮次继续完成），扩容会唤醒等待者。release 幂等保护防止计数泄漏。
type turnSlots struct {
	mu     sync.Mutex
	limit  int
	active int
	notify chan struct{}
}

func newTurnSlots(limit int) *turnSlots {
	if limit <= 0 {
		limit = 1
	}
	return &turnSlots{limit: limit, notify: make(chan struct{})}
}

// acquire 获取一个槽位；ctx 取消时返回 false（不占用槽位）。
func (s *turnSlots) acquire(ctx context.Context) (release func(), ok bool) {
	if s == nil {
		return func() {}, true
	}
	for {
		s.mu.Lock()
		if s.active < s.limit {
			s.active++
			s.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					s.mu.Lock()
					s.active--
					if s.active < 0 {
						s.active = 0
					}
					close(s.notify)
					s.notify = make(chan struct{})
					s.mu.Unlock()
				})
			}, true
		}
		wait := s.notify
		s.mu.Unlock()

		select {
		case <-wait:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// SetLimit 调整并发容量；<=0 归一为 1。缩容立即影响新轮次，在途轮次不受影响。
func (s *turnSlots) SetLimit(limit int) {
	if s == nil {
		return
	}
	if limit <= 0 {
		limit = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limit == limit {
		return
	}
	old := s.limit
	s.limit = limit
	if limit > old {
		close(s.notify)
		s.notify = make(chan struct{})
	}
}

// Limit 返回当前容量（用于能力快照）。
func (s *turnSlots) Limit() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limit
}

// Active 返回当前占用槽位的数量（用于能力快照/观测）。
func (s *turnSlots) Active() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}
