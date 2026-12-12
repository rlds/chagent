package agent

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestQuestionKeyUsesChannelAndChatID(t *testing.T) {
	if got := questionKey("pico", "chat-1"); got != "pico\x00chat-1" {
		t.Fatalf("questionKey() = %q, want pico\\x00chat-1", got)
	}
	for _, tc := range [][2]string{{"", "chat-1"}, {"pico", ""}, {" ", " "}} {
		if got := questionKey(tc[0], tc[1]); got != "" {
			t.Fatalf("questionKey(%q,%q) = %q, want empty", tc[0], tc[1], got)
		}
	}
}

func TestQuestionBrokerRegisterDeliver(t *testing.T) {
	broker := newQuestionBroker()
	key := questionKey("pico", "chat-1")
	pending, err := broker.register(key, "pico", "chat-1", "session-1", "main", "继续吗？", []string{"是", "否"})
	if err != nil {
		t.Fatalf("register() error = %v", err)
	}
	if !broker.hasPending(key) {
		t.Fatal("hasPending() = false, want true")
	}
	if got := broker.pendingCount(); got != 1 {
		t.Fatalf("pendingCount() = %d, want 1", got)
	}

	if !broker.deliver(key, "是") {
		t.Fatal("deliver() = false, want true")
	}
	if broker.hasPending(key) {
		t.Fatal("pending must be removed after deliver")
	}
	select {
	case answer, ok := <-pending.replyCh:
		if !ok || answer != "是" {
			t.Fatalf("received (%q,%v), want (是,true)", answer, ok)
		}
	case <-time.After(time.Second):
		t.Fatal("deliver did not wake waiter")
	}
	if broker.deliver(key, "again") {
		t.Fatal("deliver() on consumed key = true, want false")
	}
}

func TestQuestionBrokerDuplicateRegisterRejected(t *testing.T) {
	broker := newQuestionBroker()
	key := questionKey("pico", "chat-1")
	if _, err := broker.register(key, "pico", "chat-1", "s", "main", "q1", nil); err != nil {
		t.Fatalf("first register() error = %v", err)
	}
	_, err := broker.register(key, "pico", "chat-1", "s", "main", "q2", nil)
	if !errors.Is(err, errQuestionAlreadyPending) {
		t.Fatalf("duplicate register() error = %v, want errQuestionAlreadyPending", err)
	}
	// 不同交互目标互不影响。
	if _, err := broker.register(questionKey("pico", "chat-2"), "pico", "chat-2", "s2", "main", "q", nil); err != nil {
		t.Fatalf("register() for second target error = %v", err)
	}
	if got := broker.pendingCount(); got != 2 {
		t.Fatalf("pendingCount() = %d, want 2", got)
	}
}

func TestQuestionBrokerCancelUnblocksWaiter(t *testing.T) {
	broker := newQuestionBroker()
	key := questionKey("pico", "chat-1")
	pending, err := broker.register(key, "pico", "chat-1", "s", "main", "q", nil)
	if err != nil {
		t.Fatalf("register() error = %v", err)
	}
	if !broker.cancel(key) {
		t.Fatal("cancel() = false, want true")
	}
	select {
	case _, ok := <-pending.replyCh:
		if ok {
			t.Fatal("canceled waiter must observe a closed channel without answer")
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not wake waiter")
	}
	if broker.cancel(key) {
		t.Fatal("second cancel() = true, want false")
	}
}

func TestQuestionBrokerCancelSessionAndAll(t *testing.T) {
	broker := newQuestionBroker()
	first, _ := broker.register(questionKey("pico", "chat-1"), "pico", "chat-1", "s1", "main", "q", nil)
	second, _ := broker.register(questionKey("pico", "chat-2"), "pico", "chat-2", "s2", "main", "q", nil)
	third, _ := broker.register(questionKey("pico", "chat-3"), "pico", "chat-3", "s1", "main", "q", nil)

	if got := broker.cancelSession("s1"); got != 2 {
		t.Fatalf("cancelSession(s1) = %d, want 2", got)
	}
	if broker.hasPending(questionKey("pico", "chat-1")) || broker.hasPending(questionKey("pico", "chat-3")) {
		t.Fatal("cancelSession must remove all pendings of the session")
	}
	if !broker.hasPending(questionKey("pico", "chat-2")) {
		t.Fatal("cancelSession must keep other sessions' pendings")
	}
	for _, pending := range []*pendingQuestion{first, third} {
		select {
		case _, ok := <-pending.replyCh:
			if ok {
				t.Fatal("cancelSession waiter must see closed channel")
			}
		default:
			t.Fatal("cancelSession waiter must be unblocked")
		}
	}

	if got := broker.cancelAll(); got != 1 {
		t.Fatalf("cancelAll() = %d, want 1", got)
	}
	select {
	case _, ok := <-second.replyCh:
		if ok {
			t.Fatal("cancelAll waiter must see closed channel")
		}
	default:
		t.Fatal("cancelAll waiter must be unblocked")
	}
	if got := broker.pendingCount(); got != 0 {
		t.Fatalf("pendingCount() = %d, want 0", got)
	}
}

func TestQuestionBrokerCloseRejectsNewRegistrations(t *testing.T) {
	broker := newQuestionBroker()
	key := questionKey("pico", "chat-1")
	pending, err := broker.register(key, "pico", "chat-1", "s", "main", "q", nil)
	if err != nil {
		t.Fatalf("register() error = %v", err)
	}
	if got := broker.close(); got != 1 {
		t.Fatalf("close() = %d, want 1 canceled pending", got)
	}
	select {
	case _, ok := <-pending.replyCh:
		if ok {
			t.Fatal("close waiter must see closed channel")
		}
	default:
		t.Fatal("close must unblock waiter")
	}
	if _, err := broker.register(questionKey("pico", "chat-2"), "pico", "chat-2", "s", "main", "q", nil); !errors.Is(err, errQuestionBrokerClosed) {
		t.Fatalf("register() after close error = %v, want errQuestionBrokerClosed", err)
	}
	if got := broker.close(); got != 0 {
		t.Fatalf("second close() = %d, want 0", got)
	}
}

func TestQuestionBrokerConcurrentSameTargetOnlyOneWins(t *testing.T) {
	broker := newQuestionBroker()
	key := questionKey("pico", "chat-1")

	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := broker.register(key, "pico", "chat-1", "s", "main", "q", nil); err == nil {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := accepted.Load(); got != 1 {
		t.Fatalf("accepted registrations = %d, want exactly 1", got)
	}
	if got := broker.pendingCount(); got != 1 {
		t.Fatalf("pendingCount() = %d, want 1", got)
	}
}

func TestQuestionBrokerConcurrentDeliverAndCancel(t *testing.T) {
	broker := newQuestionBroker()
	key := questionKey("pico", "chat-1")
	pending, err := broker.register(key, "pico", "chat-1", "s", "main", "q", nil)
	if err != nil {
		t.Fatalf("register() error = %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		broker.deliver(key, "answer")
	}()
	go func() {
		defer wg.Done()
		broker.cancel(key)
	}()
	wg.Wait()

	// 恰好一个操作获胜；等待方必须被唤醒（回答或关闭），不得悬挂。
	select {
	case answer, ok := <-pending.replyCh:
		if ok && answer != "answer" {
			t.Fatalf("received %q, want answer or closed", answer)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter was not woken by deliver/cancel race")
	}
	if got := broker.pendingCount(); got != 0 {
		t.Fatalf("pendingCount() = %d, want 0", got)
	}
}

func TestQuestionBrokerNilSafety(t *testing.T) {
	var broker *questionBroker
	if broker.hasPending("k") || broker.cancel("k") || broker.deliver("k", "a") || broker.pendingCount() != 0 {
		t.Fatal("nil broker methods must be no-ops")
	}
	if _, err := broker.register("k", "pico", "chat-1", "s", "main", "q", nil); !errors.Is(err, errQuestionBrokerClosed) {
		t.Fatalf("nil broker register error = %v, want errQuestionBrokerClosed", err)
	}
}
