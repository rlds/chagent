package agent

// Agent 运行时的并行与队列参数。
//
// 这些是**内部固化的常量**：不新增 config 字段、不要求外部配置，启动即按
// 最优值运行（见《client-10倍提升-一次性执行方案》§5.3）。
//
// 兼容规则（只放宽、不收紧）：
//   - agents.defaults.max_parallel_turns == 1：保留显式串行调试语义；
//   - 显式配置大于 OptimalParallelTurns：尊重更大的外部值；
//   - 其他情况（0/未配置/旧默认 100）：自动使用 OptimalParallelTurns。
const (
	// OptimalParallelTurns 是会话并行轮次上限（入口并行度）。
	OptimalParallelTurns = 800
	// OptimalActiveTurns 是真正同时执行 LLM 的回合数上限（活跃预算），
	// 与 turnSlots 取 min 生效，避免并行度被内部常量无限放大。
	OptimalActiveTurns = 800
	// SteeringMaxQueue 是同一会话排队 steering 消息的上限，超限丢弃最旧并计数。
	SteeringMaxQueue = 500
)

// effectiveParallelTurns 按"只放宽、不收紧（显式 1 除外）"规则计算并行上限。
func effectiveParallelTurns(cfg int) int {
	switch {
	case cfg == 1:
		// 显式串行：保留用于调试/低资源环境。
		return 1
	case cfg > OptimalParallelTurns:
		// 外部显式设置更大值：尊重外部配置。
		return cfg
	default:
		// 0/未配置/旧默认 100：自动使用内部最优值，无需改外部 config。
		return OptimalParallelTurns
	}
}
