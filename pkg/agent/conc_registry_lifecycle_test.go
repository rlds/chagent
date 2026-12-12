// Chagent - 超轻量级个人 AI agent
//
// T-CONC-03：旧 registry 生命周期（retire + 在途回合租约）与 reload 期间的
// hook 初始化并发安全。

package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
)

// TestAgentRegistryRetireDefersCloseUntilLeasesReleased 验证旧 registry 只有在
// 最后一个在途回合释放租约后才会 Close，避免回合进行中关闭会话存储等资源。
func TestAgentRegistryRetireDefersCloseUntilLeasesReleased(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()

	registry := NewAgentRegistry(cfg, &mockProvider{})
	agent, ok := registry.GetAgent("main")
	if !ok || agent == nil {
		t.Fatal("expected implicit main agent")
	}
	if agent.registry != registry {
		t.Fatal("AgentInstance.registry back-pointer must reference its AgentRegistry")
	}

	// 有在途回合时 retire 只标记退役，不关闭。
	registry.acquireTurnLease()
	registry.retire()
	leases, retired, closed := registry.lifecycleSnapshot()
	if leases != 1 || !retired || closed {
		t.Fatalf("after retire with in-flight lease: leases=%d retired=%v closed=%v", leases, retired, closed)
	}
	if registry.isClosed() {
		t.Fatal("registry must stay open while an in-flight turn still holds a lease")
	}

	// 嵌套租约（例如同一回合内的子轮询）也必须完全释放后才关闭。
	registry.acquireTurnLease()
	registry.releaseTurnLease()
	if registry.isClosed() {
		t.Fatal("registry closed while an outer lease is still held")
	}

	registry.releaseTurnLease()
	if !registry.isClosed() {
		leases, _, closed := registry.lifecycleSnapshot()
		t.Fatalf("registry not closed after last lease released: leases=%d closed=%v", leases, closed)
	}

	// Close 必须幂等：重复调用（AgentLoop.Close 与退役路径可能各调一次）不得 panic。
	registry.Close()

	// 没有在途回合时 retire 立即关闭。
	immediate := NewAgentRegistry(cfg, &mockProvider{})
	immediate.retire()
	if !immediate.isClosed() {
		t.Fatal("retire without in-flight leases must close immediately")
	}
}

// TestReloadRetiresPreviousRegistryAfterInFlightTurn 覆盖 reload 与真实在途
// 回合的组合：回合持有旧 registry 租约时 reload 不得销毁旧 registry；回合结束后
// 旧 registry 被回收，新回合改用新 registry。
func TestReloadRetiresPreviousRegistryAfterInFlightTurn(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()

	oldProvider := &reloadBlockingProvider{
		chatStarted: make(chan struct{}),
		releaseChat: make(chan struct{}),
		closeCalled: make(chan struct{}),
	}
	al := NewAgentLoop(cfg, bus.NewMessageBus(), oldProvider)
	defer al.Close()

	oldRegistry := al.GetRegistry()

	turnDone := make(chan error, 1)
	go func() {
		_, _, _, err := al.processMessage(context.Background(), bus.InboundMessage{
			Channel:    "telegram",
			ChatID:     "reload-chat",
			SessionKey: "reload-lifecycle-session",
			SenderID:   "user",
			Content:    "hold the turn open",
		})
		turnDone <- err
	}()

	select {
	case <-oldProvider.chatStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight provider request")
	}

	reloadDone := make(chan error, 1)
	go func() {
		reloaded := *cfg
		reloadDone <- al.ReloadProviderAndConfig(context.Background(), &mockProvider{}, &reloaded)
	}()

	// 在途回合未结束时，旧 registry 不得被回收。
	time.Sleep(100 * time.Millisecond)
	if oldRegistry.isClosed() {
		t.Fatal("old registry closed while a turn was still in flight")
	}

	close(oldProvider.releaseChat)

	select {
	case err := <-turnDone:
		if err != nil {
			t.Fatalf("in-flight turn failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight turn")
	}

	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatalf("ReloadProviderAndConfig: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reload")
	}

	if al.GetRegistry() == oldRegistry {
		t.Fatal("registry was not replaced by reload")
	}
	if !waitForCondition(t, 3*time.Second, oldRegistry.isClosed) {
		leases, retired, closed := oldRegistry.lifecycleSnapshot()
		t.Fatalf("old registry not retired/closed after turn finished (leases=%d retired=%v closed=%v)",
			leases, retired, closed)
	}
	if al.GetRegistry().isClosed() {
		t.Fatal("current registry must stay open")
	}
}

// TestReloadConcurrentWithHookInitialization 回归 hookRuntime 的 sync.Once
// 赋值竞态：reload 的 reset 会重置一次性初始化状态，而 Run/Continue 可能正在
// 执行 ensureHooksInitialized。修复前（reset 直接赋值 sync.Once）在 -race 下
// 会报 data race，且可能重复挂载 hook。
func TestReloadConcurrentWithHookInitialization(t *testing.T) {
	const hookName = "conc-registry-blocking-hook"

	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	err := RegisterBuiltinHook(hookName, func(
		ctx context.Context,
		spec config.BuiltinHookConfig,
	) (any, error) {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &concRegistryNoopHook{}, nil
	})
	if err != nil {
		t.Fatalf("RegisterBuiltinHook: %v", err)
	}
	t.Cleanup(func() { unregisterBuiltinHook(hookName) })

	newCfg := func() *config.Config {
		cfg := config.DefaultConfig()
		cfg.Agents.Defaults.Workspace = t.TempDir()
		cfg.Hooks.Enabled = true
		cfg.Hooks.Builtins = map[string]config.BuiltinHookConfig{
			hookName: {Enabled: true},
		}
		return cfg
	}

	al := NewAgentLoop(newCfg(), bus.NewMessageBus(), &mockProvider{})
	defer al.Close()

	initDone := make(chan error, 1)
	go func() {
		initDone <- al.ensureHooksInitialized(context.Background())
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for hook factory to start")
	}

	reloadDone := make(chan error, 1)
	go func() {
		reloaded := newCfg()
		reloadDone <- al.ReloadProviderAndConfig(context.Background(), &mockProvider{}, reloaded)
	}()

	// 让 reload 走到 hookRuntime.reset（修复前会与正在执行的 Do 竞争）。
	time.Sleep(50 * time.Millisecond)
	close(release)

	select {
	case err := <-initDone:
		if err != nil {
			t.Fatalf("ensureHooksInitialized: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for hook initialization")
	}

	select {
	case err := <-reloadDone:
		if err != nil {
			t.Fatalf("ReloadProviderAndConfig: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reload")
	}

	// reload 之后 hook 仍需处于已初始化状态，且再次 ensure 不应重复执行工厂。
	before := calls.Load()
	if err := al.ensureHooksInitialized(context.Background()); err != nil {
		t.Fatalf("ensureHooksInitialized after reload: %v", err)
	}
	if after := calls.Load(); after != before {
		t.Fatalf("hook factory re-ran after reload without reset (%d -> %d)", before, after)
	}
}

// concRegistryNoopHook 是只用于注册/卸载生命周期的最小 hook。
type concRegistryNoopHook struct{}

// TestAgentRegistryRetireCleanupWaitsForLastLease 旧 MCP manager 等资源必须
// 延迟到最后一次租约释放后关闭，避免在途回合的 MCP 工具报 manager is closed。
func TestAgentRegistryRetireCleanupWaitsForLastLease(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	registry := NewAgentRegistry(cfg, &mockProvider{})

	var cleanupCalls atomic.Int32
	registry.addRetireCleanup(func() { cleanupCalls.Add(1) })

	registry.acquireTurnLease()
	registry.retire()
	if got := cleanupCalls.Load(); got != 0 {
		t.Fatalf("在途回合未结束时 cleanup 已执行 %d 次", got)
	}

	registry.releaseTurnLease()
	if got := cleanupCalls.Load(); got != 1 {
		t.Fatalf("最后一个租约释放后 cleanup 次数 = %d, want 1", got)
	}
	if !registry.isClosed() {
		t.Fatal("registry 应在最后一个租约释放后关闭")
	}

	// 已关闭 registry 上追加的清理函数立即执行，避免泄漏。
	registry.addRetireCleanup(func() { cleanupCalls.Add(1) })
	if got := cleanupCalls.Load(); got != 2 {
		t.Fatalf("已关闭 registry 的新增 cleanup 应立即执行，次数 = %d, want 2", got)
	}
}
