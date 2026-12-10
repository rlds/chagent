// Chagent - 超轻量级个人 AI agent
//
// T-CONC-03：工具注册表/热重载与在途回合的并发正确性测试。
//
// 这些用例使用进程内真实 AgentLoop + 测试替身 provider/bus（无需真实模型或
// 上游服务），验证：
//   - reload 与并行回合并发时无 panic / 无 data race；
//   - reload 前后新回合的工具集合一致；
//   - 旧 registry 延迟回收：在途回合仍持有旧 agent 时不关闭，回合结束才关闭。

package agent

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
)

// reloadToolNames 返回默认 agent 当前可见的工具名（排序稳定）。
func reloadToolNames(t *testing.T, registry *AgentRegistry) []string {
	t.Helper()
	if registry == nil {
		t.Fatal("registry is nil")
	}
	agent := registry.GetDefaultAgent()
	if agent == nil {
		t.Fatal("default agent is nil")
	}
	return agent.Tools.List()
}

func reloadEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// waitForCondition 在超时内轮询条件，返回是否满足。
func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// TestReloadConcurrentWithTurns 让多个并行回合与连续 reload 重叠执行。
//
// 这是 T-CONC-03 的核心竞态回归：reload 在 al.mu 写锁下替换 cfg/registry/
// fallback，而回合在 pipeline 中会读取这些运行时依赖。修复前（直接读未加锁
// 的 al.cfg/al.registry 字段）在 -race 下会报 data race；修复后必须通过。
func TestReloadConcurrentWithTurns(t *testing.T) {
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	defer al.Close()

	initialTools := reloadToolNames(t, al.GetRegistry())
	initialRegistry := al.GetRegistry()

	const (
		turnWorkers    = 4
		turnsPerWorker = 8
		reloads        = 12
	)

	start := make(chan struct{})
	turnErrs := make(chan error, turnWorkers)
	var turnWG sync.WaitGroup
	for w := 0; w < turnWorkers; w++ {
		turnWG.Add(1)
		go func(worker int) {
			defer turnWG.Done()
			<-start
			for i := 0; i < turnsPerWorker; i++ {
				response, _, _, err := al.processMessage(context.Background(), bus.InboundMessage{
					Channel:    "telegram",
					ChatID:     fmt.Sprintf("chat-%d", worker),
					SessionKey: fmt.Sprintf("reload-session-%d", worker),
					SenderID:   "user",
					Content:    fmt.Sprintf("hello-%d", i),
				})
				if err != nil {
					turnErrs <- fmt.Errorf("turn worker %d iteration %d: %w", worker, i, err)
					return
				}
				if response == "" {
					turnErrs <- fmt.Errorf("turn worker %d iteration %d returned empty response", worker, i)
					return
				}
			}
		}(w)
	}

	reloadErrs := make(chan error, 1)
	go func() {
		<-start
		for i := 0; i < reloads; i++ {
			next := *cfg
			next.Agents.Defaults.Workspace = cfg.Agents.Defaults.Workspace
			if err := al.ReloadProviderAndConfig(context.Background(), &mockProvider{}, &next); err != nil {
				reloadErrs <- fmt.Errorf("reload %d: %w", i, err)
				return
			}
		}
		reloadErrs <- nil
	}()

	close(start)
	turnWG.Wait()
	if err := <-reloadErrs; err != nil {
		t.Fatal(err)
	}
	close(turnErrs)
	for err := range turnErrs {
		t.Fatal(err)
	}

	// reload 之后新回合的工具集合必须与 reload 前完全一致。
	currentRegistry := al.GetRegistry()
	if currentRegistry == initialRegistry {
		t.Fatal("reload did not replace the registry")
	}
	if tools := reloadToolNames(t, currentRegistry); !reloadEqualStrings(tools, initialTools) {
		t.Fatalf("tool set changed across reloads:\nbefore=%v\nafter=%v", initialTools, tools)
	}

	// 旧 registry 在最后一个在途回合释放租约后必须被回收（不泄漏）。
	if !waitForCondition(t, 3*time.Second, initialRegistry.isClosed) {
		leases, retired, closed := initialRegistry.lifecycleSnapshot()
		t.Fatalf("old registry was not closed after turns drained (leases=%d retired=%v closed=%v)",
			leases, retired, closed)
	}
}

// TestReloadToolSetConsistent 覆盖共享工具（web_search 等）在 reload 后仍被
// 重新注册，且新旧 registry 的可见工具集合一致（T-CONC-03 “reload 前后集合一致”）。
func TestReloadToolSetConsistent(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Agents.Defaults.Workspace = t.TempDir()
	cfg.Tools.WebSearch.Enabled = true
	cfg.Tools.WebSearch.APIBase = "https://search.example.com/api"

	al := NewAgentLoop(cfg, bus.NewMessageBus(), &mockProvider{})
	defer al.Close()

	before := reloadToolNames(t, al.GetRegistry())
	if !containsString(before, "web_search") {
		t.Fatalf("precondition: web_search should be registered, tools=%v", before)
	}

	reloaded := *cfg
	if err := al.ReloadProviderAndConfig(context.Background(), &mockProvider{}, &reloaded); err != nil {
		t.Fatalf("ReloadProviderAndConfig: %v", err)
	}

	after := reloadToolNames(t, al.GetRegistry())
	if !reloadEqualStrings(before, after) {
		t.Fatalf("tool set changed across reload:\nbefore=%v\nafter=%v", before, after)
	}
	if !containsString(after, "web_search") {
		t.Fatalf("shared tool web_search missing after reload: %v", after)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
