package config

import "fmt"

// 记忆注入与运行期维护的默认值。字段省略时按以下值生效；显式 0 同样回退，
// 负值在 Validate 中报错（避免笔误被静默吞掉）。
const (
	DefaultMemoryInjectMaxTokens              = 4096
	DefaultMemoryMaintenanceIdleSeconds       = 3
	DefaultMemoryMaintenanceJobTimeoutSeconds = 60
	DefaultMemoryMaintenanceDataThreshold     = 8
	DefaultMemoryMaintenanceCaptureMaxBytes   = 64 * 1024
	DefaultMemoryConsolidateIntervalMinutes   = 30
	DefaultMemoryConsolidateFactThreshold     = 40
	DefaultMemoryConsolidateMaxInputTokens    = 4000
)

// MemoryConfig 控制长期记忆的注入预算与运行期维护。
//
// 它只影响 chagent 内部行为，不改变配置格式：旧配置缺少 memory 段时
// 使用默认值即可。
type MemoryConfig struct {
	// InjectMaxTokens 是记忆注入到上下文消息的 token 上限；0 使用默认 4096。
	// 实际预算 = min(该值, 8%×(ContextWindow-MaxTokens))。
	InjectMaxTokens int `json:"inject_max_tokens,omitempty"`
	// Maintenance 控制异步记忆维护（capture/consolidate/index_rebuild）。
	Maintenance MemoryMaintenanceConfig `json:"maintenance,omitempty"`
}

// MemoryMaintenanceConfig 控制运行期非阻断记忆维护。
type MemoryMaintenanceConfig struct {
	// Enabled 关闭后不创建维护调度器：无 capture/consolidate/index_rebuild
	// 触发，回合结束只做原子置脏（no-op）。缺省（nil）视为开启。
	Enabled *bool `json:"enabled,omitempty"`
	// IdleSeconds 是最后一次置脏后等待的空闲秒数；0 使用默认 3s。
	IdleSeconds int `json:"idle_seconds,omitempty"`
	// JobTimeoutSeconds 是单个维护作业的执行上限；0 使用默认 60s。
	JobTimeoutSeconds int `json:"job_timeout_seconds,omitempty"`
	// DataThreshold 是累计置脏次数阈值：达到后不再等待空闲；0 使用默认 8。
	DataThreshold int `json:"data_threshold,omitempty"`
	// CaptureMaxBytes 是当日笔记文件的滚动上限；0 使用默认 64KiB。
	CaptureMaxBytes int `json:"capture_max_bytes,omitempty"`
	// ConsolidateEnabled 控制 consolidate 作业；缺省（nil）视为开启。
	ConsolidateEnabled *bool `json:"consolidate_enabled,omitempty"`
	// ConsolidateIntervalMinutes 是最小整理间隔；0 使用默认 30 分钟。
	ConsolidateIntervalMinutes int `json:"consolidate_interval_minutes,omitempty"`
	// ConsolidateFactThreshold 是触发整理的事实条数阈值；0 使用默认 40。
	ConsolidateFactThreshold int `json:"consolidate_fact_threshold,omitempty"`
	// ConsolidateMaxInputTokens 是单次整理送入 LLM 的输入 token 上限；0 使用默认 4000。
	ConsolidateMaxInputTokens int `json:"consolidate_max_input_tokens,omitempty"`
	// ConsolidateLLM 控制 consolidate 是否调用一次有界 LLM；缺省（nil）为关闭，
	// 仅显式 true 时启用。关闭时退化为确定性索引重建（无 LLM 成本）。
	ConsolidateLLM *bool `json:"consolidate_llm,omitempty"`
}

// DefaultMemoryConfig 返回记忆段的默认配置（consolidate LLM 默认关闭，显式开启才调用）。
func DefaultMemoryConfig() MemoryConfig {
	return MemoryConfig{
		InjectMaxTokens: DefaultMemoryInjectMaxTokens,
		Maintenance: MemoryMaintenanceConfig{
			IdleSeconds:                DefaultMemoryMaintenanceIdleSeconds,
			JobTimeoutSeconds:          DefaultMemoryMaintenanceJobTimeoutSeconds,
			DataThreshold:              DefaultMemoryMaintenanceDataThreshold,
			CaptureMaxBytes:            DefaultMemoryMaintenanceCaptureMaxBytes,
			ConsolidateIntervalMinutes: DefaultMemoryConsolidateIntervalMinutes,
			ConsolidateFactThreshold:   DefaultMemoryConsolidateFactThreshold,
			ConsolidateMaxInputTokens:  DefaultMemoryConsolidateMaxInputTokens,
		},
	}
}

// ApplyDefaults 填充省略/零值的数值字段；布尔指针保持 nil（表示默认开启）。
func (m *MemoryConfig) ApplyDefaults() {
	if m == nil {
		return
	}
	if m.InjectMaxTokens <= 0 {
		m.InjectMaxTokens = DefaultMemoryInjectMaxTokens
	}
	m.Maintenance.ApplyDefaults()
}

// ApplyDefaults 填充维护段的数值默认值。
func (m *MemoryMaintenanceConfig) ApplyDefaults() {
	if m == nil {
		return
	}
	if m.IdleSeconds <= 0 {
		m.IdleSeconds = DefaultMemoryMaintenanceIdleSeconds
	}
	if m.JobTimeoutSeconds <= 0 {
		m.JobTimeoutSeconds = DefaultMemoryMaintenanceJobTimeoutSeconds
	}
	if m.DataThreshold <= 0 {
		m.DataThreshold = DefaultMemoryMaintenanceDataThreshold
	}
	if m.CaptureMaxBytes <= 0 {
		m.CaptureMaxBytes = DefaultMemoryMaintenanceCaptureMaxBytes
	}
	if m.ConsolidateIntervalMinutes <= 0 {
		m.ConsolidateIntervalMinutes = DefaultMemoryConsolidateIntervalMinutes
	}
	if m.ConsolidateFactThreshold <= 0 {
		m.ConsolidateFactThreshold = DefaultMemoryConsolidateFactThreshold
	}
	if m.ConsolidateMaxInputTokens <= 0 {
		m.ConsolidateMaxInputTokens = DefaultMemoryConsolidateMaxInputTokens
	}
}

// Validate 校验记忆段配置；返回错误时配置加载失败（CFG-09 类型/范围错误）。
func (m MemoryConfig) Validate() error {
	if m.InjectMaxTokens < 0 {
		return fmt.Errorf("memory.inject_max_tokens must be >= 0")
	}
	return m.Maintenance.Validate()
}

// Validate 校验维护段配置范围。
func (m MemoryMaintenanceConfig) Validate() error {
	if m.IdleSeconds < 0 {
		return fmt.Errorf("memory.maintenance.idle_seconds must be >= 0")
	}
	if m.JobTimeoutSeconds < 0 || m.JobTimeoutSeconds > 600 {
		return fmt.Errorf("memory.maintenance.job_timeout_seconds must be between 0 and 600")
	}
	if m.DataThreshold < 0 {
		return fmt.Errorf("memory.maintenance.data_threshold must be >= 0")
	}
	if m.CaptureMaxBytes < 0 || m.CaptureMaxBytes > 4*1024*1024 {
		return fmt.Errorf("memory.maintenance.capture_max_bytes must be between 0 and 4194304")
	}
	if m.ConsolidateIntervalMinutes < 0 {
		return fmt.Errorf("memory.maintenance.consolidate_interval_minutes must be >= 0")
	}
	if m.ConsolidateFactThreshold < 0 {
		return fmt.Errorf("memory.maintenance.consolidate_fact_threshold must be >= 0")
	}
	if m.ConsolidateMaxInputTokens < 0 || m.ConsolidateMaxInputTokens > 128000 {
		return fmt.Errorf("memory.maintenance.consolidate_max_input_tokens must be between 0 and 128000")
	}
	return nil
}

// MaintenanceEnabled 报告是否启用运行期维护；缺省（nil）视为开启。
func (m MemoryMaintenanceConfig) MaintenanceEnabled() bool {
	return m.Enabled == nil || *m.Enabled
}

// IsConsolidateEnabled 报告是否启用 consolidate 作业；缺省（nil）视为开启。
func (m MemoryMaintenanceConfig) IsConsolidateEnabled() bool {
	return m.ConsolidateEnabled == nil || *m.ConsolidateEnabled
}

// ConsolidateLLMEnabled 报告 consolidate 是否允许一次有界 LLM 调用。
// 缺省（nil）为关闭：默认走确定性索引重建，避免后台静默产生 LLM 成本。
func (m MemoryMaintenanceConfig) ConsolidateLLMEnabled() bool {
	return m.ConsolidateLLM != nil && *m.ConsolidateLLM
}
