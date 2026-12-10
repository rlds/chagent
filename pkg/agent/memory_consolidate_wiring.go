package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/rlds/chagent/pkg/providers"
)

// newConsolidationExecutor 为运行期维护构造 consolidate 执行器：
//   - Snapshot 只读 MemoryStore；
//   - Generate 每次触发至多一次有界 LLM 调用（输入/输出/超时由 MemoryConsolidator 约束）；
//   - Apply 使用 revision CAS + 备份 + 原子写，冲突不覆盖。
//
// 当 LLM 关闭或 provider 不可用时，调用方应改用确定性索引重建。
func newConsolidationExecutor(
	agent *AgentInstance,
	workspace string,
	opts ConsolidationOptions,
) MaintenanceExecutor {
	consolidator := NewMemoryConsolidator(workspace, opts)
	store := agent.MemoryStore
	consolidator.Snapshot = func(ctx context.Context, _ string) (ConsolidationSnapshot, error) {
		return SnapshotFromMemoryStore(ctx, store)
	}
	consolidator.Generate = func(ctx context.Context, snapshot ConsolidationSnapshot) (ConsolidationPlan, error) {
		return generateConsolidatedMemoryIndex(ctx, agent, snapshot)
	}
	consolidator.Apply = func(ctx context.Context, _ ConsolidationSnapshot, plan ConsolidationPlan) error {
		return ApplyConsolidationIndexCAS(workspace, plan)
	}
	return consolidator.Executor()
}

// generateConsolidatedMemoryIndex 调用一次有界 LLM，把当前事实整理为 MEMORY.md 索引。
// 它不修改磁盘：结果由 ApplyConsolidationIndexCAS 以 CAS + 原子写应用。
func generateConsolidatedMemoryIndex(
	ctx context.Context,
	agent *AgentInstance,
	snapshot ConsolidationSnapshot,
) (ConsolidationPlan, error) {
	if agent == nil || agent.Provider == nil {
		return ConsolidationPlan{NoOp: true}, nil
	}
	if len(snapshot.Facts) == 0 {
		return ConsolidationPlan{NoOp: true}, nil
	}

	var facts strings.Builder
	for _, fact := range snapshot.Facts {
		title := strings.TrimSpace(fact.Title)
		if title == "" {
			continue
		}
		fmt.Fprintf(&facts, "- [%s] %s", strings.TrimSpace(fact.Type), title)
		if path := strings.TrimSpace(fact.Path); path != "" {
			fmt.Fprintf(&facts, " | %s", path)
		}
		if content := strings.TrimSpace(fact.Content); content != "" {
			fmt.Fprintf(&facts, " | %s", truncateUTF8ToBytes(content, 240))
		}
		facts.WriteByte('\n')
	}
	if facts.Len() == 0 {
		return ConsolidationPlan{NoOp: true}, nil
	}

	system := "你是长期记忆索引整理器。只根据用户提供的事实清单生成 MEMORY.md 索引，不得编造、推断或引入清单外的内容。" +
		"输出要求：纯 Markdown；按事实类型分节（## user/feedback/project/reference）；每个事实一行 `- [标题](相对路径) — 一句话要点`；" +
		"保留 Why/How 的关键约束；不写任务日志、日期时间线、密钥；不要输出代码块围栏或解释。"
	user := "当前索引（可能需要重写）：\n" + truncateUTF8ToBytes(snapshot.Index, 2000) +
		"\n\n事实清单：\n" + facts.String() + "\n请输出完整的新 MEMORY.md 索引。"

	options := map[string]any{
		"max_tokens":  1024,
		"temperature": 0.2,
	}
	resp, err := agent.Provider.Chat(ctx, []providers.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: user},
	}, nil, agent.Model, options)
	if err != nil {
		return ConsolidationPlan{}, fmt.Errorf("consolidate LLM 调用失败: %w", err)
	}
	if resp == nil {
		return ConsolidationPlan{NoOp: true}, nil
	}
	index := stripMarkdownFence(resp.Content)
	if strings.TrimSpace(index) == "" {
		return ConsolidationPlan{NoOp: true}, nil
	}
	return ConsolidationPlan{
		Index:            index,
		ExpectedRevision: snapshot.IndexRevision,
	}, nil
}

// stripMarkdownFence 去掉模型偶尔包裹的 ```markdown 代码块围栏。
func stripMarkdownFence(content string) string {
	content = strings.TrimSpace(content)
	if !strings.HasPrefix(content, "```") {
		return content
	}
	lines := strings.Split(content, "\n")
	if len(lines) < 2 {
		return content
	}
	lines = lines[1:]
	if last := strings.TrimSpace(lines[len(lines)-1]); last == "```" {
		lines = lines[:len(lines)-1]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
