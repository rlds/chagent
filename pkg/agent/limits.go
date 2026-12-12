package agent

import "github.com/rlds/chagent/pkg/logger"

// Agent 运行时的并行与队列参数。
//
// 并发回合上限来自 agents.defaults.max_parallel_turns（默认 100），按以下规则生效：
//   - 1..MaxParallelTurnsHardCap：严格尊重显式配置值；
//   - 大于硬上限：收敛到硬上限并输出一次 WARN（避免无界的 LLM/工具并发）；
//   - 0/负数（未配置或非法）：回落到与 config 默认值一致的 DefaultParallelTurns，
//     非法负值同时输出 WARN。
const (
	// DefaultParallelTurns 是未配置或非法配置时使用的并发回合默认上限，
	// 与 config.DefaultConfig 的 max_parallel_turns 默认值保持一致。
	DefaultParallelTurns = 100
	// MaxParallelTurnsHardCap 是并发回合的内部硬上限；显式更大的配置会被收敛。
	MaxParallelTurnsHardCap = 800
	// OptimalParallelTurns 是历史别名，等价于内部硬上限，保留给既有调用方。
	//
	// Deprecated: 新代码应使用 MaxParallelTurnsHardCap。
	OptimalParallelTurns = MaxParallelTurnsHardCap
	// OptimalActiveTurns 是真正同时执行 LLM 的回合数上限（活跃预算），
	// 与 turnSlots 取 min 生效，避免并行度被内部常量无限放大。
	OptimalActiveTurns = MaxParallelTurnsHardCap
	// SteeringMaxQueue 是同一会话排队 steering 消息的上限，超限丢弃最旧并计数。
	SteeringMaxQueue = 500
)

// effectiveParallelTurns 计算实际生效的并发回合上限：
// 显式配置 1..硬上限原样生效，超过硬上限收敛并告警，0/负数回落默认值。
func effectiveParallelTurns(cfg int) int {
	switch {
	case cfg > MaxParallelTurnsHardCap:
		logger.WarnCF("agent", "max_parallel_turns exceeds hard cap; clamping",
			map[string]any{
				"configured": cfg,
				"effective":  MaxParallelTurnsHardCap,
			})
		return MaxParallelTurnsHardCap
	case cfg > 0:
		// 显式配置（含 1：保留串行调试/低资源语义）。
		return cfg
	case cfg < 0:
		logger.WarnCF("agent", "max_parallel_turns is negative; falling back to default",
			map[string]any{
				"configured": cfg,
				"effective":  DefaultParallelTurns,
			})
		return DefaultParallelTurns
	default:
		// 0/未配置：使用与配置默认值一致的值。
		return DefaultParallelTurns
	}
}
