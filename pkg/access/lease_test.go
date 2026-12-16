package access_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/access"
)

// newTestLeaseStore 用可变时钟创建租约存储。
func newTestLeaseStore(now *time.Time) *access.LeaseStore {
	return access.NewLeaseStore(testLeaseKey, func() time.Time { return *now })
}

func TestLeaseSignAndVerify(t *testing.T) {
	lease := signedLease(t, nil)
	if err := access.VerifyLease(&lease, testLeaseKey); err != nil {
		t.Fatalf("VerifyLease() error = %v", err)
	}
	if err := access.VerifyLease(&lease, []byte("wrong-key-wrong-key-wrong-key-32")); err == nil {
		t.Fatal("错误密钥必须校验失败")
	}
	tampered := lease
	tampered.Resource.Path = "/opt/other"
	if err := access.VerifyLease(&tampered, testLeaseKey); err == nil {
		t.Fatal("篡改资源后签名必须失效")
	}
	tampered = lease
	tampered.ExpiresAt = tampered.ExpiresAt.Add(time.Hour)
	if err := access.VerifyLease(&tampered, testLeaseKey); err == nil {
		t.Fatal("篡改过期时间后签名必须失效")
	}
}

func TestLeaseInstallRejectsExpiredAndUnverifiable(t *testing.T) {
	now := time.Now()
	store := newTestLeaseStore(&now)

	expired := signedLease(t, func(l *access.Lease) {
		l.ExpiresAt = now.Add(-time.Minute)
	})
	if err := store.Install(expired); err == nil {
		t.Fatal("过期租约必须安装失败")
	}

	unsigned := signedLease(t, nil)
	unsigned.Signature = ""
	if err := store.Install(unsigned); err == nil {
		t.Fatal("缺少签名的租约必须安装失败")
	}

	valid := signedLease(t, nil)
	if err := store.Install(valid); err != nil {
		t.Fatalf("合法租约安装失败：%v", err)
	}
	if store.Count() != 1 {
		t.Fatalf("Count() = %d, want 1", store.Count())
	}
}

func TestLeaseCheckAndUseOnceScope(t *testing.T) {
	now := time.Now()
	store := newTestLeaseStore(&now)
	lease := signedLease(t, nil)
	if err := store.Install(lease); err != nil {
		t.Fatalf("Install() error = %v", err)
	}

	request := fsRequest("/tmp", "/opt/data/report.csv", access.OpRead)
	used, err := store.CheckAndUse(request)
	if err != nil {
		t.Fatalf("CheckAndUse() error = %v", err)
	}
	if used.ID != lease.ID || used.Used != 1 {
		t.Fatalf("used = %+v, want id=%s used=1", used, lease.ID)
	}
	if store.Count() != 0 {
		t.Fatalf("一次性租约使用后应被删除，Count() = %d", store.Count())
	}
	if _, err := store.CheckAndUse(request); err == nil {
		t.Fatal("一次性租约不可复用")
	}
}

func TestLeaseMaxUsesAndTTL(t *testing.T) {
	now := time.Now()
	store := newTestLeaseStore(&now)
	lease := signedLease(t, func(l *access.Lease) {
		l.Scope = access.LeaseScopeTTL
		l.MaxUses = 2
		l.ExpiresAt = now.Add(10 * time.Second)
	})
	if err := store.Install(lease); err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	request := fsRequest("/tmp", "/opt/data/a.txt", access.OpRead)
	for i := 0; i < 2; i++ {
		if _, err := store.CheckAndUse(request); err != nil {
			t.Fatalf("第 %d 次使用失败：%v", i+1, err)
		}
	}
	if _, err := store.CheckAndUse(request); err == nil {
		t.Fatal("超过 max_uses 后不可使用")
	}

	// TTL 过期后失效。
	now = now.Add(11 * time.Second)
	lease2 := signedLease(t, func(l *access.Lease) {
		l.ID = "lease-ttl-2"
		l.Scope = access.LeaseScopeTTL
		l.ExpiresAt = now.Add(time.Second)
	})
	if err := store.Install(lease2); err != nil {
		t.Fatalf("Install(lease2) error = %v", err)
	}
	if _, err := store.CheckAndUse(fsRequest("/tmp", "/opt/data/a.txt", access.OpRead)); err != nil {
		t.Fatalf("有效期内使用失败：%v", err)
	}
	now = now.Add(2 * time.Second)
	if _, err := store.CheckAndUse(fsRequest("/tmp", "/opt/data/a.txt", access.OpRead)); err == nil {
		t.Fatal("TTL 过期后必须失效")
	}
}

func TestLeaseRevokeAndRevision(t *testing.T) {
	now := time.Now()
	store := newTestLeaseStore(&now)
	lease := signedLease(t, nil)
	if err := store.Install(lease); err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	if !store.Revoke(lease.ID) {
		t.Fatal("Revoke() 应命中")
	}
	if store.Count() != 0 {
		t.Fatal("撤销后租约应被删除")
	}
	if store.Revoke(lease.ID) {
		t.Fatal("重复撤销应返回 false")
	}

	lease2 := signedLease(t, func(l *access.Lease) { l.ID = "lease-2" })
	if err := store.Install(lease2); err != nil {
		t.Fatalf("Install(lease2) error = %v", err)
	}
	store.SetRevision(9)
	if store.Count() != 0 {
		t.Fatal("策略版本变化必须失效全部租约")
	}
	if got := store.RevokeAll(); got != 0 {
		t.Fatalf("RevokeAll() = %d, want 0", got)
	}
}

func TestLeaseBindingMismatch(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		mutate func(*access.Lease)
		req    func(access.Request) access.Request
	}{
		{
			name:   "agent",
			mutate: func(l *access.Lease) { l.AgentID = "agent-b" },
			req:    func(r access.Request) access.Request { return r },
		},
		{
			name:   "session",
			mutate: func(l *access.Lease) { l.SessionKey = "session-2" },
			req:    func(r access.Request) access.Request { return r },
		},
		{
			name:   "ops",
			mutate: func(l *access.Lease) { l.Ops = []access.Op{access.OpList} },
			req:    func(r access.Request) access.Request { return r },
		},
		{
			name:   "args_digest",
			mutate: func(l *access.Lease) { l.ArgsDigest = "sha256:deadbeef" },
			req:    func(r access.Request) access.Request { return r },
		},
		{
			name:   "resource",
			mutate: func(l *access.Lease) { l.Resource.Path = "/opt/other" },
			req:    func(r access.Request) access.Request { return r },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestLeaseStore(&now)
			lease := signedLease(t, tc.mutate)
			if err := store.Install(lease); err != nil {
				t.Fatalf("Install() error = %v", err)
			}
			request := tc.req(fsRequest("/tmp", "/opt/data/report.csv", access.OpRead))
			if _, err := store.CheckAndUse(request); err == nil {
				t.Fatal("绑定不匹配的租约不可使用")
			}
		})
	}
}

func TestLeaseTurnScopeMismatch(t *testing.T) {
	now := time.Now()
	store := newTestLeaseStore(&now)
	lease := signedLease(t, func(l *access.Lease) {
		l.Scope = access.LeaseScopeTurn
		l.TurnID = "turn-2"
	})
	if err := store.Install(lease); err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	if _, err := store.CheckAndUse(fsRequest("/tmp", "/opt/data/a.txt", access.OpRead)); err == nil {
		t.Fatal("turn 作用域租约不应跨回合使用")
	}
}

func TestLeaseMaxTTLRejectsTooLongLease(t *testing.T) {
	now := time.Now()
	store := newTestLeaseStore(&now)
	store.SetMaxTTL(10 * time.Second)
	lease := signedLease(t, func(l *access.Lease) {
		l.ExpiresAt = now.Add(time.Hour)
	})
	if err := store.Install(lease); err == nil {
		t.Fatal("超过 max_lease_ttl 的租约必须拒绝")
	}
}

func TestBrokerApproveWithSignedLease(t *testing.T) {
	now := time.Now()
	store := newTestLeaseStore(&now)
	router := &recordingRouter{}
	broker := access.NewBroker(access.BrokerOptions{Timeout: time.Second, Router: router, Leases: store})
	defer broker.Close()

	request := fsRequest("/tmp", "/opt/data/report.csv", access.OpRead)
	request.ID = "req-approve"
	router.onSend = func(frame access.Frame) {
		var payload access.AccessRequestPayload
		if err := frame.DecodePayload(&payload); err != nil {
			t.Errorf("DecodePayload() error = %v", err)
			return
		}
		if payload.RequestID != request.ID {
			t.Errorf("request_id = %q, want %q", payload.RequestID, request.ID)
		}
		lease := signedLease(t, func(l *access.Lease) {
			l.Resource = access.Resource{Kind: access.KindFS, Path: "/opt/data"}
			l.RequestID = payload.RequestID
		})
		decisionFrame, err := access.NewAccessDecisionFrame(access.AccessDecisionPayload{
			RequestID: payload.RequestID,
			Decision:  "approve",
			Scope:     access.LeaseScopeOnce,
			Lease:     &lease,
		})
		if err != nil {
			t.Errorf("NewAccessDecisionFrame() error = %v", err)
			return
		}
		go broker.HandleFrame(context.Background(), decisionFrame)
	}

	decision, lease, err := broker.Ask(context.Background(), request)
	if err != nil {
		t.Fatalf("Ask() error = %v", err)
	}
	if !decision.Allowed() || lease == nil {
		t.Fatalf("审批通过应返回 allow + 租约：decision=%+v lease=%+v", decision, lease)
	}
	if store.Count() != 0 {
		t.Fatalf("一次性租约应在审批时被消耗，Count() = %d", store.Count())
	}
	if broker.Pending() != 0 {
		t.Fatalf("Pending() = %d, want 0", broker.Pending())
	}
}

func TestBrokerTimeoutFailsClosed(t *testing.T) {
	store := newTestLeaseStore(newTimePtr(time.Now()))
	broker := access.NewBroker(access.BrokerOptions{
		Timeout: 30 * time.Millisecond,
		Router:  &recordingRouter{},
		Leases:  store,
	})
	defer broker.Close()
	_, _, err := broker.Ask(context.Background(), fsRequest("/tmp", "/opt/data/a.txt", access.OpRead))
	if !errors.Is(err, access.ErrApprovalTimeout) {
		t.Fatalf("err = %v, want ErrApprovalTimeout", err)
	}
}

func TestBrokerNoRouterFailsClosed(t *testing.T) {
	broker := access.NewBroker(access.BrokerOptions{Leases: newTestLeaseStore(newTimePtr(time.Now()))})
	defer broker.Close()
	_, _, err := broker.Ask(context.Background(), fsRequest("/tmp", "/opt/data/a.txt", access.OpRead))
	if !errors.Is(err, access.ErrNoApprovalChannel) {
		t.Fatalf("err = %v, want ErrNoApprovalChannel", err)
	}
}

func TestBrokerCancelFrameFailsClosed(t *testing.T) {
	store := newTestLeaseStore(newTimePtr(time.Now()))
	router := &recordingRouter{}
	broker := access.NewBroker(access.BrokerOptions{Timeout: 2 * time.Second, Router: router, Leases: store})
	defer broker.Close()

	resultCh := make(chan error, 1)
	go func() {
		request := fsRequest("/tmp", "/opt/data/a.txt", access.OpRead)
		request.ID = "req-cancel"
		_, _, err := broker.Ask(context.Background(), request)
		resultCh <- err
	}()
	waitPending(t, broker, 1)
	cancelFrame, err := access.NewAccessCancelFrame(access.AccessCancelPayload{RequestID: "req-cancel", Reason: "用户取消"})
	if err != nil {
		t.Fatalf("NewAccessCancelFrame() error = %v", err)
	}
	broker.HandleFrame(context.Background(), cancelFrame)
	select {
	case err := <-resultCh:
		if !errors.Is(err, access.ErrApprovalCanceled) {
			t.Fatalf("err = %v, want ErrApprovalCanceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel 后 Ask 未返回")
	}
}

func TestBrokerCancelFrameRevokesLease(t *testing.T) {
	store := newTestLeaseStore(newTimePtr(time.Now()))
	lease := signedLease(t, nil)
	if err := store.Install(lease); err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	broker := access.NewBroker(access.BrokerOptions{Leases: store})
	defer broker.Close()
	cancelFrame, err := access.NewAccessCancelFrame(access.AccessCancelPayload{LeaseID: lease.ID, Reason: "撤销"})
	if err != nil {
		t.Fatalf("NewAccessCancelFrame() error = %v", err)
	}
	broker.HandleFrame(context.Background(), cancelFrame)
	if store.Count() != 0 {
		t.Fatalf("access.cancel 应撤销租约，Count() = %d", store.Count())
	}
}

func TestBrokerDuplicateDecisionIgnored(t *testing.T) {
	store := newTestLeaseStore(newTimePtr(time.Now()))
	router := &recordingRouter{}
	broker := access.NewBroker(access.BrokerOptions{Timeout: time.Second, Router: router, Leases: store})
	defer broker.Close()
	request := fsRequest("/tmp", "/opt/data/a.txt", access.OpRead)
	request.ID = "req-dup"
	router.onSend = func(frame access.Frame) {
		lease := signedLease(t, func(l *access.Lease) {
			l.RequestID = request.ID
			l.Resource = access.Resource{Kind: access.KindFS, Path: "/opt/data"}
		})
		decisionFrame, _ := access.NewAccessDecisionFrame(access.AccessDecisionPayload{
			RequestID: request.ID, Decision: "approve", Lease: &lease,
		})
		go func() {
			broker.HandleFrame(context.Background(), decisionFrame)
			// 重复决策：必须被幂等丢弃，不产生第二次授权。
			broker.HandleFrame(context.Background(), decisionFrame)
		}()
	}
	decision, _, err := broker.Ask(context.Background(), request)
	if err != nil || !decision.Allowed() {
		t.Fatalf("Ask() = %+v, err=%v", decision, err)
	}
	time.Sleep(50 * time.Millisecond)
	if broker.Pending() != 0 {
		t.Fatalf("Pending() = %d, want 0", broker.Pending())
	}
}

func TestBrokerConcurrentApprovals(t *testing.T) {
	store := newTestLeaseStore(newTimePtr(time.Now()))
	router := &recordingRouter{}
	broker := access.NewBroker(access.BrokerOptions{Timeout: 2 * time.Second, Router: router, Leases: store})
	defer broker.Close()
	router.onSend = func(frame access.Frame) {
		var payload access.AccessRequestPayload
		if err := frame.DecodePayload(&payload); err != nil {
			t.Errorf("DecodePayload() error = %v", err)
			return
		}
		lease := signedLease(t, func(l *access.Lease) {
			l.ID = "lease-" + payload.RequestID
			l.RequestID = payload.RequestID
			l.Resource = access.Resource{Kind: access.KindFS, Path: "/opt/data"}
		})
		decisionFrame, _ := access.NewAccessDecisionFrame(access.AccessDecisionPayload{
			RequestID: payload.RequestID, Decision: "approve", Lease: &lease,
		})
		go broker.HandleFrame(context.Background(), decisionFrame)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := broker.Ask(context.Background(), fsRequest("/tmp", "/opt/data/a.txt", access.OpRead))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发审批失败：%v", err)
		}
	}
	if broker.Pending() != 0 {
		t.Fatalf("Pending() = %d, want 0", broker.Pending())
	}
}

func TestBrokerChatApprover(t *testing.T) {
	broker := access.NewBroker(access.BrokerOptions{
		Timeout:  time.Second,
		Leases:   newTestLeaseStore(newTimePtr(time.Now())),
		Approver: chatApproverFunc(func(_ context.Context, _ access.Request, _ string) (bool, string, error) { return true, "", nil }),
	})
	defer broker.Close()
	decision, lease, err := broker.AskChat(context.Background(), fsRequest("/tmp", "/opt/data/a.txt", access.OpRead))
	if err != nil || !decision.Allowed() {
		t.Fatalf("AskChat() = %+v, err=%v", decision, err)
	}
	if lease != nil {
		t.Fatal("聊天降级审批不产生可复用租约")
	}
}

func TestBrokerChatApproverDenied(t *testing.T) {
	broker := access.NewBroker(access.BrokerOptions{
		Timeout: time.Second,
		Leases:  newTestLeaseStore(newTimePtr(time.Now())),
		Approver: chatApproverFunc(func(_ context.Context, _ access.Request, _ string) (bool, string, error) {
			return false, "不需要", nil
		}),
	})
	defer broker.Close()
	_, _, err := broker.AskChat(context.Background(), fsRequest("/tmp", "/opt/data/a.txt", access.OpRead))
	if !errors.Is(err, access.ErrApprovalDenied) {
		t.Fatalf("err = %v, want ErrApprovalDenied", err)
	}
}

type chatApproverFunc func(context.Context, access.Request, string) (bool, string, error)

func (f chatApproverFunc) ApproveAccess(ctx context.Context, req access.Request, code string) (bool, string, error) {
	return f(ctx, req, code)
}

// recordingRouter 记录请求帧并回调 onSend（测试用）。
type recordingRouter struct {
	mu     sync.Mutex
	frames []access.Frame
	onSend func(access.Frame)
}

func (r *recordingRouter) SendAccessFrame(
	ctx context.Context,
	channelName string,
	chatID string,
	frame access.Frame,
) error {
	r.mu.Lock()
	r.frames = append(r.frames, frame)
	onSend := r.onSend
	r.mu.Unlock()
	if onSend != nil {
		onSend(frame)
	}
	return nil
}

func newTimePtr(t time.Time) *time.Time { return &t }

func waitPending(t *testing.T, broker *access.Broker, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if broker.Pending() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待 pending=%d 超时（当前 %d）", want, broker.Pending())
}

// TestLeaseMatchesRequestAgentAlias 验证多 Server 运行名（serverkey_nickname）
// 与纯昵称租约的绑定等价，且不接受不含下划线后缀的其它 Agent。
func TestLeaseMatchesRequestAgentAlias(t *testing.T) {
	lease := Lease{AgentID: "chagent-test01", Resource: Resource{Kind: KindFS, Path: "/tmp/a"}, Ops: []Op{OpRead}}
	req := Request{AgentID: "online_chagent-test01", Resource: Resource{Kind: KindFS, Path: "/tmp/a"}, Ops: []Op{OpRead}}
	if !leaseMatchesRequest(&lease, req) {
		t.Fatal("server-key 前缀运行名应匹配纯昵称租约")
	}
	req.AgentID = "other_chagent-test01x"
	if leaseMatchesRequest(&lease, req) {
		t.Fatal("非下划线后缀的其它 Agent 不得匹配")
	}
}
