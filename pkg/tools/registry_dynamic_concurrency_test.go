// Chagent - 超轻量级个人 AI agent
//
// T-CONC-03：MCP 动态注册（tools/list_changed → Register/RegisterHidden/
// Unregister/PromoteTools）与 ToProviderDefs/GetDefinitions 的并发读必须
// 无 data race 且读到的始终是一致快照（不出现半注册/重复/空名工具）。

package tools

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// newDynamicMCPTool 构造一个声明 MCP prompt 元数据的动态工具。
func newDynamicMCPTool(name string) Tool {
	return &mockPromptMetadataTool{
		mockRegistryTool: mockRegistryTool{
			name:   name,
			desc:   "dynamic MCP tool " + name,
			params: map[string]any{"type": "object"},
			result: SilentResult("ok"),
		},
		metadata: PromptMetadata{
			Slot:   ToolPromptSlotMCP,
			Source: "mcp:dynamic",
		},
	}
}

func TestToolRegistry_DynamicRegistrationConcurrentWithProviderDefs(t *testing.T) {
	registry := NewToolRegistry()
	registry.Register(newMockTool("stable_tool", "always present"))

	const (
		writers      = 3
		readers      = 4
		iterations   = 120
		hiddenPrefix = "mcp_dynamic_"
	)

	var stop atomic.Bool
	var writerWG, readerWG sync.WaitGroup
	errCh := make(chan error, writers+readers)

	// 写侧：模拟 MCP manager 的动态注册/注销/提升。
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(worker int) {
			defer writerWG.Done()
			for i := 0; i < iterations; i++ {
				name := fmt.Sprintf("%s%d_%d", hiddenPrefix, worker, i)
				hidden := newDynamicMCPTool(name)
				if i%2 == 0 {
					registry.RegisterHidden(hidden)
				} else {
					registry.Register(hidden)
				}
				registry.PromoteTools([]string{name}, 2)
				registry.TickTTL()
				if i%3 == 0 {
					registry.Unregister(fmt.Sprintf("%s%d_%d", hiddenPrefix, worker, i-1))
				}
			}
		}(w)
	}

	// 读侧：模型请求构建 provider defs / 工具列表 / 隐藏工具搜索快照。
	for r := 0; r < readers; r++ {
		readerWG.Add(1)
		go func(reader int) {
			defer readerWG.Done()
			for !stop.Load() {
				defs := registry.ToProviderDefs()
				seen := make(map[string]struct{}, len(defs))
				stable := false
				for _, def := range defs {
					name := def.Function.Name
					if name == "" {
						errCh <- fmt.Errorf("reader %d observed empty tool name", reader)
						return
					}
					if _, dup := seen[name]; dup {
						errCh <- fmt.Errorf("reader %d observed duplicate tool %q", reader, name)
						return
					}
					seen[name] = struct{}{}
					if name == "stable_tool" {
						stable = true
					}
				}
				if !stable {
					errCh <- fmt.Errorf("reader %d: stable_tool missing from provider defs", reader)
					return
				}
				if defs := registry.GetDefinitions(); len(defs) == 0 {
					errCh <- fmt.Errorf("reader %d: GetDefinitions returned empty while stable_tool exists", reader)
					return
				}
				registry.List()
				registry.GetSummaries()
				registry.SnapshotHiddenTools()
				registry.Version()
			}
		}(r)
	}

	// 写侧完成后通知读侧退出，再收集断言错误。
	writerWG.Wait()
	stop.Store(true)
	readerWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
