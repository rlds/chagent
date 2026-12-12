// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

// T-MEM-06：冷通道 consolidate 执行器（可含 LLM，但有界、单飞、CAS）。
//
// 本文件是 memory_consolidate.go（确定性整理）的**运行期执行器**补充：
//   - 阈值触发：事实数 / 日记体积 / 最小间隔（三选一满足即可）；
//   - 单飞：runMu TryLock，并发触发时后来者直接 skip；调度器层面还保证
//     与 index_rebuild 在同一个 workspace 串行；
//   - 有界：输入 token 估算（MaxInputTokens）、事实条数上限（MaxFacts）、
//     每次触发最多 1 次 LLM 调用（MaxLLMCalls）、LLM 超时；由调度器再叠加
//     60s 作业 deadline；
//   - 锁外计算：快照 → 释放内存锁 → 生成 → CAS/原子应用；绝不持锁跨 LLM；
//   - 注入式接线：Snapshot/Generate/Apply 由 Lead 用 MemoryStore + provider
//     实现；测试可注入 fake LLM 与 fake apply。CAS 冲突只告警并回退
//     （不覆盖他人写入），下个触发周期重试。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/memorywrite"
)

const (
	// DefaultConsolidateMinInterval 是两次 consolidate 的最小间隔。
	DefaultConsolidateMinInterval = 30 * time.Minute
	// DefaultConsolidateFactThreshold 是事实条数触发阈值。
	DefaultConsolidateFactThreshold = 40
	// DefaultConsolidateDailyBytesThreshold 是当日笔记字节触发阈值。
	DefaultConsolidateDailyBytesThreshold = 48 * 1024
	// DefaultConsolidateMaxFacts 是送入 LLM 的事实条数上限。
	DefaultConsolidateMaxFacts = 200
	// DefaultConsolidateMaxInputTokens 是送入 LLM 的输入 token 估算上限。
	DefaultConsolidateMaxInputTokens = 4000
	// DefaultConsolidateMaxLLMCalls 是每次触发的 LLM 调用上限（结构性限制为 1）。
	DefaultConsolidateMaxLLMCalls = 1
	// DefaultConsolidateLLMTimeout 是单次 LLM 调用的超时。
	DefaultConsolidateLLMTimeout = 20 * time.Second
	// consolidationBytesPerToken 是保守的 token 估算字节/词比（中文按 ~3 字节/token）。
	consolidationBytesPerToken = 3
)

// ConsolidationOptions 配置一次冷通道 consolidate 执行器的预算与阈值。
// 零值字段使用默认值；负值不做特殊含义（统一按默认值处理，保持确定性）。
type ConsolidationOptions struct {
	// MinInterval 是最小执行间隔；<=0 使用默认 30m。
	MinInterval time.Duration
	// FactThreshold 是事实条数阈值；<=0 使用默认 40。
	FactThreshold int
	// DailyBytesThreshold 是日记字节阈值；<=0 使用默认 48 KiB。
	DailyBytesThreshold int
	// MaxFacts 是送入 LLM 的事实条数上限；<=0 使用默认 200。
	MaxFacts int
	// MaxInputTokens 是送入 LLM 的输入 token 估算上限；<=0 使用默认 4000。
	MaxInputTokens int
	// MaxLLMCalls 是每次触发的 LLM 调用上限；<=0 使用默认 1，且实际不会超过 1。
	MaxLLMCalls int
	// LLMTimeout 是单次 LLM 调用超时；<=0 使用默认 20s。
	LLMTimeout time.Duration
}

func (o ConsolidationOptions) normalized() ConsolidationOptions {
	if o.MinInterval <= 0 {
		o.MinInterval = DefaultConsolidateMinInterval
	}
	if o.FactThreshold <= 0 {
		o.FactThreshold = DefaultConsolidateFactThreshold
	}
	if o.DailyBytesThreshold <= 0 {
		o.DailyBytesThreshold = DefaultConsolidateDailyBytesThreshold
	}
	if o.MaxFacts <= 0 {
		o.MaxFacts = DefaultConsolidateMaxFacts
	}
	if o.MaxInputTokens <= 0 {
		o.MaxInputTokens = DefaultConsolidateMaxInputTokens
	}
	if o.MaxLLMCalls <= 0 {
		o.MaxLLMCalls = DefaultConsolidateMaxLLMCalls
	}
	if o.LLMTimeout <= 0 {
		o.LLMTimeout = DefaultConsolidateLLMTimeout
	}
	return o
}

// ConsolidationSnapshot 是一次 consolidate 的只读快照；由 Lead 在
// Snapshot 回调里从 MemoryStore 生成（见 SnapshotFromMemoryStore）。
type ConsolidationSnapshot struct {
	Workspace     string       `json:"workspace"`
	Index         string       `json:"index,omitempty"`
	IndexRevision string       `json:"index_revision,omitempty"`
	Facts         []MemoryFact `json:"facts,omitempty"`
	FactCount     int          `json:"fact_count"`
	DailyBytes    int          `json:"daily_bytes"`
	LastRunAt     time.Time    `json:"last_run_at,omitempty"`
	InputTokens   int          `json:"input_tokens,omitempty"`
}

// ConsolidationPlan 是 LLM/生成阶段返回的整理结果。NoOp 为 true 或 Index 为空
// 表示无需写盘；ExpectedRevision 非空时由 ApplyConsolidationIndexCAS 做 CAS。
type ConsolidationPlan struct {
	NoOp             bool   `json:"no_op,omitempty"`
	Index            string `json:"index,omitempty"`
	ExpectedRevision string `json:"expected_revision,omitempty"`
}

// ConsolidationLLM 是可注入的生成函数（Lead 用 provider 实现；测试用 fake）。
// 实现必须尊重 ctx 超时；输入快照已按 MaxFacts/MaxInputTokens 裁剪。
type ConsolidationLLM func(ctx context.Context, snapshot ConsolidationSnapshot) (ConsolidationPlan, error)

// ConsolidationStats 是可观测快照。
type ConsolidationStats struct {
	Runs         int64         `json:"runs"`
	LLMCalls     int64         `json:"llm_calls"`
	Skipped      int64         `json:"skipped"`
	Conflicts    int64         `json:"conflicts"`
	Failed       int64         `json:"failed"`
	Running      bool          `json:"running"`
	LastRunAt    time.Time     `json:"last_run_at,omitempty"`
	LastDuration time.Duration `json:"last_duration,omitempty"`
	LastError    string        `json:"last_error,omitempty"`
}

// MemoryConsolidator 是 cold path consolidate 执行器。
//
// Snapshot/Generate/Apply 必须由 Lead 接线：
//   - Snapshot: 见 SnapshotFromMemoryStore（只读）；
//   - Generate: 构造有界 prompt 并调用一次 LLM（返回 ConsolidationPlan）；
//   - Apply: 见 ApplyConsolidationIndexCAS（revision CAS + backup + 原子写）。
type MemoryConsolidator struct {
	workspace string
	opts      ConsolidationOptions

	// Snapshot 读取只读快照（不得修改 memory）。
	Snapshot func(ctx context.Context, workspace string) (ConsolidationSnapshot, error)
	// Generate 生成整理计划；每次触发最多被调用一次。
	Generate ConsolidationLLM
	// Apply 应用计划；必须做 revision CAS + 原子写（见 ApplyConsolidationIndexCAS）。
	Apply func(ctx context.Context, snapshot ConsolidationSnapshot, plan ConsolidationPlan) error
	// Now 是时间源（测试注入）；nil 时使用 time.Now。
	Now func() time.Time

	runMu  sync.Mutex
	lastMu sync.Mutex

	lastRun      time.Time
	lastDuration time.Duration
	lastError    string

	runs      atomic.Int64
	llmCalls  atomic.Int64
	skipped   atomic.Int64
	conflicts atomic.Int64
	failed    atomic.Int64
}

// NewMemoryConsolidator 创建 consolidate 执行器；回调在 Execute 前由 Lead 注入。
func NewMemoryConsolidator(workspace string, opts ConsolidationOptions) *MemoryConsolidator {
	return &MemoryConsolidator{
		workspace: strings.TrimSpace(workspace),
		opts:      opts.normalized(),
	}
}

// Options 返回规范化后的配置（日志/诊断用）。
func (c *MemoryConsolidator) Options() ConsolidationOptions {
	if c == nil {
		return ConsolidationOptions{}
	}
	return c.opts
}

func (c *MemoryConsolidator) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// ShouldRun 判断当前快照是否满足触发条件（阈值三选一 + 最小间隔）。
func (c *MemoryConsolidator) ShouldRun(snapshot ConsolidationSnapshot) bool {
	if c == nil {
		return false
	}
	return c.shouldRunAt(snapshot, c.now())
}

func (c *MemoryConsolidator) shouldRunAt(snapshot ConsolidationSnapshot, now time.Time) bool {
	if snapshot.FactCount >= c.opts.FactThreshold {
		return true
	}
	if snapshot.DailyBytes >= c.opts.DailyBytesThreshold {
		return true
	}
	if snapshot.FactCount == 0 && snapshot.DailyBytes == 0 {
		// 没有新增内容时不空转。
		return false
	}
	last := c.lastRunAt()
	if snapshot.LastRunAt.After(last) {
		last = snapshot.LastRunAt
	}
	if last.IsZero() {
		return true
	}
	return now.Sub(last) >= c.opts.MinInterval
}

func (c *MemoryConsolidator) lastRunAt() time.Time {
	if c == nil {
		return time.Time{}
	}
	c.lastMu.Lock()
	defer c.lastMu.Unlock()
	return c.lastRun
}

func (c *MemoryConsolidator) markRun(startedAt time.Time, duration time.Duration, err error) {
	c.lastMu.Lock()
	defer c.lastMu.Unlock()
	c.lastRun = startedAt
	c.lastDuration = duration
	if err != nil {
		c.lastError = err.Error()
	} else {
		c.lastError = ""
	}
}

// Executor 返回供维护调度器使用的 consolidate 作业执行器。
func (c *MemoryConsolidator) Executor() MaintenanceExecutor {
	return func(ctx context.Context, job MaintenanceJob) error {
		if job != MaintenanceJobConsolidate {
			return fmt.Errorf("consolidate executor 收到非 consolidate 作业: %s", job)
		}
		return c.Execute(ctx, job)
	}
}

// Execute 执行一次冷通道 consolidate。
//
// 单飞（并发调用后来者 skip）；阈值不满足 skip；生成阶段最多一次 LLM 调用；
// 应用阶段要求传入的 Apply 做 CAS，冲突返回 nil 并记录 Conflicts（下周期重试）。
func (c *MemoryConsolidator) Execute(ctx context.Context, job MaintenanceJob) error {
	if c == nil || c.workspace == "" {
		return nil
	}
	if job != "" && job != MaintenanceJobConsolidate {
		return fmt.Errorf("consolidate 执行器收到非 consolidate 作业: %s", job)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil
	}

	// 单飞：正在运行时，并发触发直接跳过（不排队，避免堆积）。
	if !c.runMu.TryLock() {
		c.skipped.Add(1)
		logger.InfoCF("agent", "Skipped memory consolidation: already running", map[string]any{
			"workspace": c.workspace,
		})
		return nil
	}
	defer c.runMu.Unlock()

	if c.Snapshot == nil || c.Generate == nil || c.Apply == nil {
		c.failed.Add(1)
		return errors.New("consolidate 执行器未完成接线：Snapshot/Generate/Apply 均为必需")
	}

	snapshot, err := c.Snapshot(ctx, c.workspace)
	if err != nil {
		c.failed.Add(1)
		return fmt.Errorf("consolidate 读取快照失败: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil
	}

	now := c.now()
	snapshot = c.boundSnapshot(snapshot)
	if !c.shouldRunAt(snapshot, now) {
		c.skipped.Add(1)
		logger.DebugCF("agent", "Skipped memory consolidation: thresholds not met", map[string]any{
			"workspace":   c.workspace,
			"fact_count":  snapshot.FactCount,
			"daily_bytes": snapshot.DailyBytes,
		})
		return nil
	}
	if snapshot.InputTokens > c.opts.MaxInputTokens {
		c.skipped.Add(1)
		logger.WarnCF("agent", "Skipped memory consolidation: input exceeds token budget", map[string]any{
			"workspace":    c.workspace,
			"input_tokens": snapshot.InputTokens,
			"max_tokens":   c.opts.MaxInputTokens,
		})
		return nil
	}

	// LLM 调用有界：每次触发最多一次（结构性限制），并带独立超时。
	llmCtx, cancel := context.WithTimeout(ctx, c.opts.LLMTimeout)
	startedAt := c.now()
	plan, llmErr := c.Generate(llmCtx, snapshot)
	cancel()
	c.llmCalls.Add(1)
	if llmErr != nil {
		c.failed.Add(1)
		c.markRun(startedAt, c.now().Sub(startedAt), llmErr)
		return fmt.Errorf("consolidate 生成失败: %w", llmErr)
	}
	if plan.NoOp || strings.TrimSpace(plan.Index) == "" {
		duration := c.now().Sub(startedAt)
		c.runs.Add(1)
		c.markRun(startedAt, duration, nil)
		logger.InfoCF("agent", "Memory consolidation no-op", map[string]any{
			"workspace":  c.workspace,
			"duration":   duration.String(),
			"fact_count": snapshot.FactCount,
		})
		return nil
	}
	if strings.TrimSpace(plan.ExpectedRevision) == "" {
		plan.ExpectedRevision = snapshot.IndexRevision
	}

	if err := c.Apply(ctx, snapshot, plan); err != nil {
		if errors.Is(err, memorywrite.ErrRevisionConflict) {
			// CAS 冲突：说明有更新的索引写入，放弃本次结果（不覆盖）。
			c.conflicts.Add(1)
			c.markRun(startedAt, c.now().Sub(startedAt), nil)
			logger.WarnCF("agent", "Memory consolidation CAS conflict; discarded plan", map[string]any{
				"workspace":         c.workspace,
				"expected_revision": plan.ExpectedRevision,
			})
			return nil
		}
		c.failed.Add(1)
		c.markRun(startedAt, c.now().Sub(startedAt), err)
		return fmt.Errorf("consolidate 应用失败: %w", err)
	}

	duration := c.now().Sub(startedAt)
	c.runs.Add(1)
	c.markRun(startedAt, duration, nil)
	logger.InfoCF("agent", "Memory consolidation applied", map[string]any{
		"workspace":  c.workspace,
		"duration":   duration.String(),
		"fact_count": snapshot.FactCount,
		"llm_calls":  c.llmCalls.Load(),
	})
	return nil
}

// boundSnapshot 复制事实列表并按 MaxFacts + MaxInputTokens 裁剪（优先保留最新
// 的事实），保证送入 LLM 的输入有界；不修改调用方持有的原快照。
func (c *MemoryConsolidator) boundSnapshot(snapshot ConsolidationSnapshot) ConsolidationSnapshot {
	facts := append([]MemoryFact(nil), snapshot.Facts...)
	sort.SliceStable(facts, func(i, j int) bool {
		if facts[i].UpdatedAt != facts[j].UpdatedAt {
			return facts[i].UpdatedAt > facts[j].UpdatedAt
		}
		return facts[i].ID < facts[j].ID
	})
	if len(facts) > c.opts.MaxFacts {
		facts = facts[:c.opts.MaxFacts]
	}
	for len(facts) > 0 {
		if estimateConsolidationInputTokens(snapshot.Index, facts) <= c.opts.MaxInputTokens {
			break
		}
		facts = facts[:len(facts)-1]
	}
	snapshot.Facts = facts
	snapshot.InputTokens = estimateConsolidationInputTokens(snapshot.Index, facts)
	return snapshot
}

// estimateConsolidationInputTokens 保守估算送入 LLM 的输入 token：
// 索引 + 事实（标题/正文/标签/frontmatter 开销），按 ~3 字节/token 计算。
func estimateConsolidationInputTokens(index string, facts []MemoryFact) int {
	bytes := len(index)
	for _, fact := range facts {
		bytes += len(fact.ID) + len(fact.Title) + len(fact.Content) + len(fact.Source) + 96
		for _, tag := range fact.Tags {
			bytes += len(tag) + 1
		}
	}
	return bytes/consolidationBytesPerToken + 1
}

// Stats 返回 consolidate 的可观测快照（不阻塞正在执行的 LLM）。
func (c *MemoryConsolidator) Stats() ConsolidationStats {
	if c == nil {
		return ConsolidationStats{}
	}
	running := true
	if c.runMu.TryLock() {
		running = false
		c.runMu.Unlock()
	}
	c.lastMu.Lock()
	lastRun := c.lastRun
	lastDuration := c.lastDuration
	lastError := c.lastError
	c.lastMu.Unlock()
	return ConsolidationStats{
		Runs:         c.runs.Load(),
		LLMCalls:     c.llmCalls.Load(),
		Skipped:      c.skipped.Load(),
		Conflicts:    c.conflicts.Load(),
		Failed:       c.failed.Load(),
		Running:      running,
		LastRunAt:    lastRun,
		LastDuration: lastDuration,
		LastError:    lastError,
	}
}

// SnapshotFromMemoryStore 从 MemoryStore 读取 consolidate 只读快照（不改盘）。
// Lead 可直接把它作为 ConsolidationSnapshot 接线。
func SnapshotFromMemoryStore(_ context.Context, store *MemoryStore) (ConsolidationSnapshot, error) {
	if store == nil {
		return ConsolidationSnapshot{}, errors.New("snapshot: memory store 为空")
	}
	index := store.ReadLongTerm()
	facts, err := store.ListFacts()
	if err != nil {
		return ConsolidationSnapshot{}, err
	}
	today := store.ReadToday()
	return ConsolidationSnapshot{
		Workspace:     store.workspace,
		Index:         index,
		IndexRevision: memorywrite.Revision([]byte(index)),
		Facts:         facts,
		FactCount:     len(facts),
		DailyBytes:    len(today),
	}, nil
}

// ApplyConsolidationIndexCAS 以 revision CAS + backup + 原子写应用 consolidate
// 生成的新索引。ExpectedRevision 必须非空；冲突返回 memorywrite.ErrRevisionConflict，
// 调用方应放弃本次结果（绝不覆盖更新的写入）。
func ApplyConsolidationIndexCAS(workspace string, plan ConsolidationPlan) error {
	if plan.NoOp || strings.TrimSpace(plan.Index) == "" {
		return nil
	}
	if strings.TrimSpace(plan.ExpectedRevision) == "" {
		return errors.New("consolidate 索引应用要求 expected_revision（CAS）")
	}
	return memorywrite.Write(
		workspace,
		memorywrite.DirName+"/"+memorywrite.IndexFile,
		plan.Index,
		memorywrite.Options{
			Backup:          true,
			RequireRevision: plan.ExpectedRevision,
		},
	)
}
