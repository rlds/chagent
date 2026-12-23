package config

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rlds/chagent/pkg/fileutil"
	"github.com/rlds/chagent/pkg/logger"
	providercommon "github.com/rlds/chagent/pkg/providers/common"
)

// rrCounter 是用于在多个模型之间进行轮询负载均衡的全局计数器。
var rrCounter atomic.Uint64

// CurrentVersion 是最新的配置模式版本。
const CurrentVersion = 2

func init() {
	initChannel()
}

// Config 是当前支持版本控制的配置结构体。
type Config struct {
	// 用于迁移的配置模式版本。
	Version   int             `json:"version"             yaml:"-"`
	Isolation IsolationConfig `json:"isolation,omitempty" yaml:"-"`
	Agents    AgentsConfig    `json:"agents"              yaml:"-"`
	Session   SessionConfig   `json:"session,omitempty"   yaml:"-"`
	Channels  ChannelsConfig  `json:"channels"              yaml:"channels"`
	ModelList SecureModelList `json:"model_list"          yaml:"model_list"` // 新的以模型为中心的提供商配置
	Gateway   GatewayConfig   `json:"gateway"             yaml:"-"`
	Events    EventsConfig    `json:"events,omitempty"    yaml:"-"`
	Hooks     HooksConfig     `json:"hooks,omitempty"     yaml:"-"`
	// ExecutionReport 控制工具执行完成后是否向 pico 通道上报 execution.report。
	// 默认开启：字段缺省（nil）或未明确写成 false 都视为开启。
	ExecutionReport ExecutionReportConfig `json:"execution_report,omitempty" yaml:"-"`
	Tools           ToolsConfig           `json:"tools"               yaml:",inline"`
	Memory          MemoryConfig          `json:"memory,omitempty"    yaml:"-"`
	Heartbeat       HeartbeatConfig       `json:"heartbeat"           yaml:"-"`
	// Security 是外部访问控制（WS5 / T31-081）的可选配置段。
	// 缺失时行为与现状一致：默认 shadow（只审计不拦截）。
	Security SecurityConfig `json:"security,omitzero" yaml:"-"`
	// BuildInfo 包含构建时的版本信息。
	BuildInfo BuildInfo       `json:"build_info,omitempty" yaml:"-"`
	AgentInfo AgentInfoConfig `json:"agentinfo,omitempty" yaml:"-"`
	// 敏感值与已编译正则表达式的缓存（只计算一次）
	sensitiveCache *SensitiveDataCache
}

type AgentInfoConfig struct {
	MOLEOwner       string `json:"MOLE_OWNER,omitempty"`
	MOLESourceAgent string `json:"MOLE_SOURCE_AGENT,omitempty"`
	MOLEUserID      string `json:"MOLE_USER_ID,omitempty"`
}

// IsolationConfig 控制 Chagent 启动的命令的子进程隔离。
// 它由 isolation 包负责应用，而不是通过沙箱化主进程来实现。
type IsolationConfig struct {
	Enabled     bool         `json:"enabled,omitempty"`
	ExposePaths []ExposePath `json:"expose_paths,omitempty"`
}

// ExposePath 描述在隔离的子进程环境中仍需保持可见的主机路径。
// 目前仅在 Linux 上实现。
type ExposePath struct {
	Source string `json:"source"`
	Target string `json:"target,omitempty"`
	Mode   string `json:"mode"`
}

// FilterSensitiveData 在发送给 LLM 之前过滤内容中的敏感值，
// 从而避免 LLM 看到自身的凭据。
// 使用 strings.Replacer 以获得 O(n+m) 的性能（每个 SecurityConfig 只计算一次）。
// 出于性能考虑，较短的内容（低于 FilterMinLength）将原样返回。
func (c *Config) FilterSensitiveData(content string) string {
	if c == nil {
		return content
	}
	// 检查是否启用了过滤（默认：启用）
	if !c.Tools.IsFilterSensitiveDataEnabled() {
		return content
	}
	// 快速路径：对较短内容跳过过滤
	if len(content) < c.Tools.GetFilterMinLength() {
		return content
	}
	return c.SensitiveDataReplacer().Replace(content)
}

type HooksConfig struct {
	Enabled   bool                         `json:"enabled"`
	Defaults  HookDefaultsConfig           `json:"defaults,omitempty"`
	Builtins  map[string]BuiltinHookConfig `json:"builtins,omitempty"`
	Processes map[string]ProcessHookConfig `json:"processes,omitempty"`
}

// ExecutionReportConfig 控制工具执行完成后的 pico `execution.report` 上报。
//
// 语义刻意设计成"默认开启"：
//   - 字段完全缺失（nil）→ 开启；
//   - `{"execution_report": {}}` → 开启；
//   - `{"execution_report": {"enabled": true}}` → 开启；
//   - `{"execution_report": {"enabled": false}}` → 唯一关闭方式。
//
// 使用指针而不是 bool，是为了让"未出现"与"显式 false"可区分：bool 零值
// 会让任何按结构体字面量构造的配置（包括测试）静默关闭上报。
type ExecutionReportConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// IsEnabled 报告是否应生成并发送 execution.report。
// 空配置、nil 接收者以及未显式设置都视为开启。
func (c ExecutionReportConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// SetEnabled 设置显式开关，主要供测试与程序化构造配置使用。
func (c *ExecutionReportConfig) SetEnabled(enabled bool) {
	if c == nil {
		return
	}
	c.Enabled = &enabled
}

// GetExecutionReport 返回 execution_report 配置（nil Config 安全）。
func (c *Config) GetExecutionReport() ExecutionReportConfig {
	if c == nil {
		return ExecutionReportConfig{}
	}
	return c.ExecutionReport
}

type HookDefaultsConfig struct {
	ObserverTimeoutMS    int `json:"observer_timeout_ms,omitempty"`
	InterceptorTimeoutMS int `json:"interceptor_timeout_ms,omitempty"`
	ApprovalTimeoutMS    int `json:"approval_timeout_ms,omitempty"`
}

type BuiltinHookConfig struct {
	Enabled  bool            `json:"enabled"`
	Priority int             `json:"priority,omitempty"`
	Config   json.RawMessage `json:"config,omitempty"`
}

type ProcessHookConfig struct {
	Enabled   bool              `json:"enabled"`
	Priority  int               `json:"priority,omitempty"`
	Transport string            `json:"transport,omitempty"`
	Command   []string          `json:"command,omitempty"`
	Dir       string            `json:"dir,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Observe   []string          `json:"observe,omitempty"`
	Intercept []string          `json:"intercept,omitempty"`
}

// BuildInfo 包含构建时的版本信息。
type BuildInfo struct {
	Version   string `json:"version"`
	GitCommit string `json:"git_commit"`
	BuildTime string `json:"build_time"`
	GoVersion string `json:"go_version"`
}

// MarshalJSON 为 Config 实现自定义 JSON 序列化，
// 以在 providers 段和 session 段为空时省略它们。
func (c *Config) MarshalJSON() ([]byte, error) {
	type Alias Config
	aux := &struct {
		Session *SessionConfig `json:"session,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(c),
	}

	if len(c.Session.Dimensions) > 0 || len(c.Session.IdentityLinks) > 0 || c.Session.DmScope != "" {
		sessionCfg := c.Session
		aux.Session = &sessionCfg
	}

	return json.Marshal(aux)
}

type AgentsConfig struct {
	Defaults AgentDefaults   `json:"defaults"`
	List     []AgentConfig   `json:"list,omitempty"`
	Dispatch *DispatchConfig `json:"dispatch,omitempty"`
}

// AgentModelConfig 同时支持字符串形式和结构化模型配置。
// 字符串形式："gpt-4"（仅主模型，无回退）。
// 对象形式：{"primary": "gpt-4", "fallbacks": ["claude-haiku"]}
type AgentModelConfig struct {
	Primary   string   `json:"primary,omitempty"`
	Fallbacks []string `json:"fallbacks,omitempty"`
}

func (m *AgentModelConfig) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		m.Primary = s
		m.Fallbacks = nil
		return nil
	}
	type raw struct {
		Primary   string   `json:"primary"`
		Fallbacks []string `json:"fallbacks"`
	}
	var r raw
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	m.Primary = r.Primary
	m.Fallbacks = r.Fallbacks
	return nil
}

func (m AgentModelConfig) MarshalJSON() ([]byte, error) {
	if len(m.Fallbacks) == 0 && m.Primary != "" {
		return json.Marshal(m.Primary)
	}
	type raw struct {
		Primary   string   `json:"primary,omitempty"`
		Fallbacks []string `json:"fallbacks,omitempty"`
	}
	return json.Marshal(raw{Primary: m.Primary, Fallbacks: m.Fallbacks})
}

type AgentConfig struct {
	ID        string            `json:"id"`
	Default   bool              `json:"default,omitempty"`
	Name      string            `json:"name,omitempty"`
	Workspace string            `json:"workspace,omitempty"`
	Model     *AgentModelConfig `json:"model,omitempty"`
	Skills    []string          `json:"skills,omitempty"`
	Subagents *SubagentsConfig  `json:"subagents,omitempty"`
}

type SubagentsConfig struct {
	AllowAgents []string          `json:"allow_agents,omitempty"`
	Model       *AgentModelConfig `json:"model,omitempty"`
}

type DispatchConfig struct {
	Rules []DispatchRule `json:"rules,omitempty"`
}

type DispatchRule struct {
	Name              string           `json:"name,omitempty"`
	Agent             string           `json:"agent"`
	When              DispatchSelector `json:"when"`
	SessionDimensions []string         `json:"session_dimensions,omitempty"`
}

type DispatchSelector struct {
	Channel   string `json:"channel,omitempty"`
	Account   string `json:"account,omitempty"`
	Space     string `json:"space,omitempty"`
	Chat      string `json:"chat,omitempty"`
	Topic     string `json:"topic,omitempty"`
	Sender    string `json:"sender,omitempty"`
	Mentioned *bool  `json:"mentioned,omitempty"`
}

type SessionConfig struct {
	Dimensions    []string            `json:"dimensions,omitempty"`
	IdentityLinks map[string][]string `json:"identity_links,omitempty"`
	DmScope       string              `json:"dm_scope,omitempty"`
}

// ApplyDmScope 把面向用户的 dm_scope 值转换为路由层所使用的内部
// dimensions 数组。当 DmScope 为空或 Dimensions 已设置时不执行任何操作
// （显式设置的 Dimensions 优先于派生值）。
func (s *SessionConfig) ApplyDmScope() {
	if s.DmScope == "" || len(s.Dimensions) > 0 {
		return
	}
	switch s.DmScope {
	case "per-channel-peer":
		s.Dimensions = []string{"chat", "sender"}
	case "per-channel":
		s.Dimensions = []string{"chat"}
	case "per-peer":
		s.Dimensions = []string{"sender"}
	case "global":
		s.Dimensions = nil
	}
}

// validDmScopes 是 session.dm_scope 的合法取值集合。
// 与 ApplyDmScope 的 switch 分支严格保持一致；新增取值必须同时更新两处。
var validDmScopes = map[string]struct{}{
	"per-channel-peer": {},
	"per-channel":      {},
	"per-peer":         {},
	"global":           {},
}

// ValidateDmScope 校验 session.dm_scope：空值合法（由 Dimensions 或默认行为决定），
// 非空值必须是已知取值，否则返回错误。
//
// 背景（审计 CHA-105）：过去非法值会被 ApplyDmScope 静默忽略，Dimensions 保持为空，
// 会话隔离退化为 agent 级，导致不同用户/渠道的上下文串扰且无任何报错。
// 现在改为加载/保存时 fail-fast，错误信息列出合法取值。
func (s *SessionConfig) ValidateDmScope() error {
	if s == nil {
		return nil
	}
	value := strings.TrimSpace(s.DmScope)
	if value == "" {
		return nil
	}
	if _, ok := validDmScopes[value]; ok {
		return nil
	}
	valid := make([]string, 0, len(validDmScopes))
	for k := range validDmScopes {
		valid = append(valid, k)
	}
	sort.Strings(valid)
	return fmt.Errorf(
		"session.dm_scope=%q 非法，可选值：%s",
		s.DmScope, strings.Join(valid, "、"),
	)
}

// DeriveDmScope 在 DmScope 为空时根据 Dimensions 设置 DmScope。
// 这用于处理只显式设置了 Dimensions、却没有对应 DmScope 值的
// 遗留或新建配置，确保 API 响应始终包含与实际运行时维度一致的 dm_scope。
func (s *SessionConfig) DeriveDmScope() {
	if s.DmScope != "" || len(s.Dimensions) == 0 {
		return
	}
	switch {
	case slices.Equal(s.Dimensions, []string{"chat", "sender"}):
		s.DmScope = "per-channel-peer"
	case slices.Equal(s.Dimensions, []string{"chat"}):
		s.DmScope = "per-channel"
	case slices.Equal(s.Dimensions, []string{"sender"}):
		s.DmScope = "per-peer"
	}
	// Dimensions 不匹配任何已知的作用域映射（自定义数组）也没有问题——
	// DmScope 保持为空，由 UI 自行处理。
}

// RoutingConfig 控制智能模型路由功能。
// 启用后，每条传入消息都会依据结构化特征（消息长度、代码块、工具调用历史、
// 对话深度、附件）进行评分。评分低于 Threshold 的消息会发送给 LightModel，
// 其余消息使用 agent 的主模型。这样可以在不需要任何关键词匹配的情况下
// 降低简单任务的成本与延迟——全部评分过程与语言无关。
type RoutingConfig struct {
	Enabled    bool    `json:"enabled"`
	LightModel string  `json:"light_model"` // 用于简单任务的 model_list 中的 model_name
	Threshold  float64 `json:"threshold"`   // 复杂度评分，范围 [0,1]；评分 >= threshold 时使用主模型
}

// SubTurnConfig 配置 SubTurn 执行系统。
type SubTurnConfig struct {
	MaxDepth              int `json:"max_depth"`
	MaxConcurrent         int `json:"max_concurrent"`
	DefaultTimeoutMinutes int `json:"default_timeout_minutes"`
	DefaultTokenBudget    int `json:"default_token_budget"`
	ConcurrencyTimeoutSec int `json:"concurrency_timeout_sec"`
}

type ToolFeedbackConfig struct {
	Enabled          bool `json:"enabled"`
	SeparateMessages bool `json:"separate_messages"`
}

type AgentDefaults struct {
	Workspace                 string         `json:"workspace"`
	RestrictToWorkspace       bool           `json:"restrict_to_workspace"`
	AllowReadOutsideWorkspace bool           `json:"allow_read_outside_workspace"`
	Provider                  string         `json:"provider"`
	ModelName                 string         `json:"model_name"`
	ModelFallbacks            []string       `json:"model_fallbacks,omitempty"`
	ImageModel                string         `json:"image_model,omitempty"`
	ImageModelFallbacks       []string       `json:"image_model_fallbacks,omitempty"`
	MaxTokens                 int            `json:"max_tokens"`
	ContextWindow             int            `json:"context_window,omitempty"`
	Temperature               *float64       `json:"temperature,omitempty"`
	MaxToolIterations         int            `json:"max_tool_iterations"`
	SummarizeMessageThreshold int            `json:"summarize_message_threshold"`
	SummarizeTokenPercent     int            `json:"summarize_token_percent"`
	MaxMediaSize              int            `json:"max_media_size,omitempty"`
	Routing                   *RoutingConfig `json:"routing,omitempty"`
	SteeringMode              string         `json:"steering_mode,omitempty"` // "one-at-a-time"（默认）或 "all"
	// MaxParallelTurns 是并发回合上限：1..800 显式生效，>800 收敛到 800，
	// 0/未配置使用默认值 100，负值回落默认值并告警。
	MaxParallelTurns int `json:"max_parallel_turns,omitempty"`
	// TurnTimeoutSecs 是单个用户回合的 wall-clock 上限（秒）。
	// 0（默认）表示不限制；>0 时超时按中止处理并回滚未完成的会话写入。
	TurnTimeoutSecs      int                `json:"turn_timeout_secs,omitempty"`
	SubTurn              SubTurnConfig      `json:"subturn"`
	ToolFeedback         ToolFeedbackConfig `json:"tool_feedback,omitempty"`
	SplitOnMarker        bool               `json:"split_on_marker"` // 按 <|[SPLIT]|> 标记拆分消息
	ContextManager       string             `json:"context_manager,omitempty"`
	ContextManagerConfig json.RawMessage    `json:"context_manager_config,omitempty"`
	TurnProfile          TurnProfileConfig  `json:"turn_profile,omitempty"`
	MaxLLMRetries        int                `json:"max_llm_retries,omitempty"`
	LLMRetryBackoffSecs  int                `json:"llm_retry_backoff_secs,omitempty"`

	// 工作区上下文 / 运行时上下文 / 自主性均为可选；缺少这些键时，
	// 会在加载后应用 chess 配置档的默认值。
	WorkspaceContext WorkspaceContextConfig `json:"workspace_context,omitempty"`
	RuntimeContext   RuntimeContextConfig   `json:"runtime_context,omitempty"`
	Autonomy         AutonomyConfig         `json:"autonomy,omitempty"`
}

const DefaultMaxMediaSize = 20 * 1024 * 1024 // 20 MB

func (d *AgentDefaults) GetMaxMediaSize() int {
	if d.MaxMediaSize > 0 {
		return d.MaxMediaSize
	}
	return DefaultMaxMediaSize
}

// IsToolFeedbackEnabled 返回是否应当向聊天发送工具反馈消息。
func (d *AgentDefaults) IsToolFeedbackEnabled() bool {
	return d.ToolFeedback.Enabled
}

// IsToolFeedbackSeparateMessagesEnabled 返回是否应把每条工具反馈更新
// 作为独立的聊天消息发送，而不是原地编辑同一条进度消息。
func (d *AgentDefaults) IsToolFeedbackSeparateMessagesEnabled() bool {
	return d.ToolFeedback.SeparateMessages
}

// GetModelName 返回 agent 默认配置中实际生效的模型名称。
// 它优先使用新的 "model_name" 字段，为向后兼容则回退到 "model"。
func (d *AgentDefaults) GetModelName() string {
	return d.ModelName
}

// GroupTriggerConfig 控制机器人在群聊中何时作出响应。
type GroupTriggerConfig struct {
	MentionOnly bool     `json:"mention_only,omitempty"`
	Prefixes    []string `json:"prefixes,omitempty"`
}

// TypingConfig 控制“正在输入”提示的行为（Phase 10）。
type TypingConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

// PlaceholderConfig 控制占位消息的行为（Phase 10）。
type PlaceholderConfig struct {
	Enabled bool                `json:"enabled"`
	Text    FlexibleStringSlice `json:"text,omitempty"`
}

// GetRandomText 返回随机的占位文本；未设置任何文本时返回默认值。
func (p *PlaceholderConfig) GetRandomText() string {
	if len(p.Text) == 0 {
		return "Thinking..."
	}
	if len(p.Text) == 1 {
		return p.Text[0]
	}
	idx := rand.Intn(len(p.Text))
	return p.Text[idx]
}

type StreamingConfig struct {
	Enabled         bool `json:"enabled,omitempty"`
	ThrottleSeconds int  `json:"throttle_seconds,omitempty"`
	MinGrowthChars  int  `json:"min_growth_chars,omitempty"`
}

func (c StreamingConfig) IsZero() bool {
	return !c.Enabled && c.ThrottleSeconds == 0 && c.MinGrowthChars == 0
}

func (c StreamingConfig) WithDefaults(throttleSeconds, minGrowthChars int) StreamingConfig {
	if c.Enabled {
		if c.ThrottleSeconds == 0 {
			c.ThrottleSeconds = throttleSeconds
		}
		if c.MinGrowthChars == 0 {
			c.MinGrowthChars = minGrowthChars
		}
	}
	return c
}

// PicoMediaDownloadConfig 控制 pico 入站 URL 媒体下载（图片/文件）。
//
// URL 是服务端下发的通用直链（可自带 expires/token），chagent 使用
// utils.DownloadFile 下载，并启用与 web_fetch 相同的私网阻断基线：
// 回环/私网/链路本地/云元数据地址默认拒绝（含 DNS 解析与重定向目标）。
// allowed_hosts 为显式放行的 IP/CIDR，与 tools.web.private_host_whitelist 叠加。
// max_image_bytes / max_file_bytes 为 0 时使用 16MB / 50MB 默认值。
type PicoMediaDownloadConfig struct {
	AllowedHosts  []string `json:"allowed_hosts,omitempty"  yaml:"-"`
	MaxImageBytes int64    `json:"max_image_bytes,omitempty" yaml:"-"`
	MaxFileBytes  int64    `json:"max_file_bytes,omitempty"  yaml:"-"`
}

type PicoSettings struct {
	Token           SecureString            `json:"token,omitzero"              yaml:"token,omitempty"`
	AllowTokenQuery bool                    `json:"allow_token_query,omitempty" yaml:"-"`
	AllowOrigins    []string                `json:"allow_origins,omitempty"     yaml:"-"`
	Streaming       StreamingConfig         `json:"streaming,omitzero"          yaml:"-"`
	PingInterval    int                     `json:"ping_interval,omitempty"     yaml:"-"`
	ReadTimeout     int                     `json:"read_timeout,omitempty"      yaml:"-"`
	WriteTimeout    int                     `json:"write_timeout,omitempty"     yaml:"-"`
	MaxConnections  int                     `json:"max_connections,omitempty"   yaml:"-"`
	MediaDownload   PicoMediaDownloadConfig `json:"media_download,omitzero"     yaml:"-"`
}

// SetToken 设置 Pico token，并将其标记为待保存以持久化安全信息
func (c *PicoSettings) SetToken(token string) {
	c.Token = *NewSecureString(token)
}

type PicoClientSettings struct {
	URL          string       `json:"url"                     yaml:"-"`
	Token        SecureString `json:"token,omitzero"          yaml:"token,omitempty"`
	SessionID    string       `json:"session_id,omitempty"    yaml:"-"`
	PingInterval int          `json:"ping_interval,omitempty" yaml:"-"`
	ReadTimeout  int          `json:"read_timeout,omitempty"  yaml:"-"`
}

// TeamsWebhookTarget 表示单个 Teams webhook 目标。

// SlackWebhookTarget 表示单个 Slack Incoming Webhook 目标。

type HeartbeatConfig struct {
	Enabled  bool `json:"enabled"`
	Interval int  `json:"interval"` // 分钟，最小 5
}

type ModelStreamingConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

func (c ModelStreamingConfig) IsZero() bool {
	return !c.Enabled
}

// ModelConfig 表示以模型为中心的提供商配置。
// 它允许仅通过配置就新增提供商（尤其是 OpenAI 兼容的提供商）。
// Model 字段可以是纯模型标识符，也可以是带提供商前缀的标识符，
// 例如 "openai/gpt-5.4" 或 "nvidia/z-ai/glm-5.1"。
// 仅支持两种通用协议族：OpenAI Chat Completions 兼容协议
// （openai 以及 groq、deepseek、modelscope、novita 等命名的 OpenAI 兼容预设）
// 和 Anthropic Messages 兼容协议（anthropic、anthropic-messages、anthropic-bearer）。
type ModelConfig struct {
	// 必填字段
	ModelName string `json:"model_name"` // 面向用户的模型别名
	Provider  string `json:"provider"`   // 用于路由和选择的提供商名称。为空时，提供商解析会从 Model 中推断。
	Model     string `json:"model"`      // 模型标识符，可带提供商前缀。

	// 基于 HTTP 的提供商
	APIBase   string   `json:"api_base,omitempty"`  // API 端点 URL
	Proxy     string   `json:"proxy,omitempty"`     // HTTP 代理 URL
	Fallbacks []string `json:"fallbacks,omitempty"` // 用于故障转移的回退模型名称

	// Workspace 保留用于向后兼容的配置加载；通用协议
	// 提供商不会使用它。
	Workspace string `json:"workspace,omitempty"` // 工作区路径（遗留 CLI 提供商）

	// 可选的优化项
	RPM                 int                  `json:"rpm,omitempty"`              // 每分钟请求数上限
	ContextWindow       int                  `json:"context_window,omitempty"`   // 模型真实上下文窗口；0=使用全局/启发式
	MaxTokens           int                  `json:"max_tokens,omitempty"`       // 模型输出预留；0=使用全局默认
	MaxTokensField      string               `json:"max_tokens_field,omitempty"` // 最大 token 对应的字段名（例如 "max_completion_tokens"）
	RequestTimeout      int                  `json:"request_timeout,omitempty"`
	ThinkingLevel       string               `json:"thinking_level,omitempty"`        // 扩展思考：off|low|medium|high|xhigh|adaptive
	ToolSchemaTransform string               `json:"tool_schema_transform,omitempty"` // 可选的工具 schema 兼容性转换（例如 "simple"）
	Streaming           ModelStreamingConfig `json:"streaming,omitzero"`              // 是否为此模型条目启用提供商流式输出
	ExtraBody           map[string]any       `json:"extra_body,omitempty"`            // 要注入请求体的额外字段
	CustomHeaders       map[string]string    `json:"custom_headers,omitempty"`        // 要注入每个 HTTP 请求的额外请求头

	APIKeys SecureStrings `json:"api_keys,omitzero" yaml:"api_keys,omitempty"` // API 认证密钥（多个密钥用于故障转移）

	// Enabled 表示此模型条目是否启用。在已有配置中省略该字段时，
	// 会在加载过程中推断：带 API 密钥的模型或保留名称 "local-model"
	// 会被自动启用。
	Enabled bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	// UserAgent 是发起 HTTP 请求时使用的 user agent 字符串。
	UserAgent string `json:"user_agent,omitempty" yaml:"-"`

	// isVirtual 标记此模型是由多密钥展开生成的虚拟模型。
	// 虚拟模型不应被持久化到配置文件中。
	isVirtual bool
}

// APIKey 返回 apiKeys 中的第一个 API 密钥
func (c *ModelConfig) APIKey() string {
	if len(c.APIKeys) > 0 {
		return c.APIKeys[0].String()
	}
	return ""
}

// IsVirtual 返回此模型是否由多密钥展开生成。
func (c *ModelConfig) IsVirtual() bool {
	return c.isVirtual
}

// Validate 检查 ModelConfig 是否具备所有必填字段。
func (c *ModelConfig) Validate() error {
	if c.ModelName == "" {
		return fmt.Errorf("model_name is required")
	}
	if c.Model == "" {
		return fmt.Errorf("model is required")
	}
	if _, err := providercommon.NormalizeToolSchemaTransform(c.ToolSchemaTransform); err != nil {
		return err
	}

	// 拒绝模型标识符中的空白字符
	if strings.ContainsAny(c.Model, " \t\n\r") {
		return fmt.Errorf("model identifier contains whitespace")
	}

	// 拒绝开头的斜杠
	if strings.HasPrefix(c.Model, "/") {
		return fmt.Errorf("model identifier must not start with /")
	}

	// 拒绝连续的斜杠
	if strings.Contains(c.Model, "//") {
		return fmt.Errorf("model identifier must not contain //")
	}
	return nil
}

func (c *ModelConfig) SetAPIKey(value string) {
	if len(c.APIKeys) > 0 {
		c.APIKeys[0].Set(value)
	} else {
		c.APIKeys = append(c.APIKeys, NewSecureString(value))
	}
}

type ToolDiscoveryConfig struct {
	Enabled          bool `json:"enabled"`
	TTL              int  `json:"ttl"`
	MaxSearchResults int  `json:"max_search_results"`
	UseBM25          bool `json:"use_bm25"`
	UseRegex         bool `json:"use_regex"`
}

type ToolConfig struct {
	Enabled bool `json:"enabled" yaml:"-"`
}

type BraveConfig struct {
	Enabled    bool          `json:"enabled"           yaml:"-"`
	APIKeys    SecureStrings `json:"api_keys,omitzero" yaml:"api_keys,omitempty"`
	MaxResults int           `json:"max_results"       yaml:"-"`
}

// APIKey 返回 Brave API 密钥
func (c *BraveConfig) APIKey() string {
	if len(c.APIKeys) == 0 {
		return ""
	}
	return c.APIKeys[0].String()
}

// SetAPIKey 设置 Brave API 密钥
func (c *BraveConfig) SetAPIKey(key string) {
	c.APIKeys = SimpleSecureStrings(key)
}

func (c *BraveConfig) SetAPIKeys(keys []string) {
	c.APIKeys = SimpleSecureStrings(keys...)
}

type TavilyConfig struct {
	Enabled    bool          `json:"enabled"           yaml:"-"`
	APIKeys    SecureStrings `json:"api_keys,omitzero" yaml:"api_keys,omitempty"`
	BaseURL    string        `json:"base_url"          yaml:"-"`
	MaxResults int           `json:"max_results"       yaml:"-"`
}

// APIKey 返回 Tavily API 密钥
func (c *TavilyConfig) APIKey() string {
	if len(c.APIKeys) == 0 {
		return ""
	}
	return c.APIKeys[0].String()
}

// SetAPIKey 设置 Tavily API 密钥
func (c *TavilyConfig) SetAPIKey(key string) {
	c.APIKeys = SimpleSecureStrings(key)
}

// SetAPIKeys 设置 Tavily API 密钥列表
func (c *TavilyConfig) SetAPIKeys(keys []string) {
	c.APIKeys = make(SecureStrings, len(keys))
	for i, k := range keys {
		c.APIKeys[i] = NewSecureString(k)
	}
}

type KagiConfig struct {
	Enabled    bool          `json:"enabled"           yaml:"-"`
	APIKeys    SecureStrings `json:"api_keys,omitzero" yaml:"api_keys,omitempty"`
	BaseURL    string        `json:"base_url"          yaml:"-"`
	MaxResults int           `json:"max_results"       yaml:"-"`
}

// APIKey 返回 Kagi API 密钥
func (c *KagiConfig) APIKey() string {
	if len(c.APIKeys) == 0 {
		return ""
	}
	return c.APIKeys[0].String()
}

// SetAPIKey 设置 Kagi API 密钥
func (c *KagiConfig) SetAPIKey(key string) {
	c.APIKeys = SimpleSecureStrings(key)
}

// SetAPIKeys 设置 Kagi API 密钥列表
func (c *KagiConfig) SetAPIKeys(keys []string) {
	c.APIKeys = SimpleSecureStrings(keys...)
}

type DuckDuckGoConfig struct {
	Enabled    bool `json:"enabled"`
	MaxResults int  `json:"max_results"`
}

type SogouConfig struct {
	Enabled    bool `json:"enabled"`
	MaxResults int  `json:"max_results"`
}

type GeminiSearchConfig struct {
	Enabled    bool         `json:"enabled"          yaml:"-"`
	APIKey     SecureString `json:"api_key,omitzero" yaml:"api_key,omitempty"`
	Model      string       `json:"model"            yaml:"-"`
	MaxResults int          `json:"max_results"      yaml:"-"`
}

type PerplexityConfig struct {
	Enabled    bool          `json:"enabled"           yaml:"-"`
	APIKeys    SecureStrings `json:"api_keys,omitzero" yaml:"api_keys,omitempty"`
	MaxResults int           `json:"max_results"       yaml:"-"`
}

// APIKey 返回 Perplexity API 密钥
func (c *PerplexityConfig) APIKey() string {
	if len(c.APIKeys) == 0 {
		return ""
	}
	return c.APIKeys[0].String()
}

// SetAPIKey 设置 Perplexity API 密钥
func (c *PerplexityConfig) SetAPIKey(key string) {
	c.APIKeys = SimpleSecureStrings(key)
}

type SearXNGConfig struct {
	Enabled    bool   `json:"enabled"`
	BaseURL    string `json:"base_url"`
	MaxResults int    `json:"max_results"`
}

type GLMSearchConfig struct {
	Enabled bool         `json:"enabled"          yaml:"-"`
	APIKey  SecureString `json:"api_key,omitzero" yaml:"api_key,omitempty"`
	BaseURL string       `json:"base_url"         yaml:"-"`
	// SearchEngine 指定搜索后端："search_std"（默认）、
	// "search_pro"、"search_pro_sogou" 或 "search_pro_quark"。
	SearchEngine string `json:"search_engine" yaml:"-"`
	MaxResults   int    `json:"max_results"   yaml:"-"`
}

type BaiduSearchConfig struct {
	Enabled    bool         `json:"enabled"          yaml:"-"`
	APIKey     SecureString `json:"api_key,omitzero" yaml:"api_key,omitempty"`
	BaseURL    string       `json:"base_url"         yaml:"-"`
	MaxResults int          `json:"max_results"      yaml:"-"`
}

type WebToolsConfig struct {
	ToolConfig  `                   yaml:"-"`
	Brave       BraveConfig        `yaml:"brave,omitempty"                                        json:"brave"`
	Tavily      TavilyConfig       `yaml:"tavily,omitempty"                                       json:"tavily"`
	Kagi        KagiConfig         `yaml:"kagi,omitempty"                                         json:"kagi"`
	Sogou       SogouConfig        `yaml:"-"                                                      json:"sogou"`
	DuckDuckGo  DuckDuckGoConfig   `yaml:"-"                                                      json:"duckduckgo"`
	Gemini      GeminiSearchConfig `yaml:"gemini,omitempty"                                       json:"gemini"`
	Perplexity  PerplexityConfig   `yaml:"perplexity,omitempty"                                   json:"perplexity"`
	SearXNG     SearXNGConfig      `yaml:"-"                                                      json:"searxng"`
	GLMSearch   GLMSearchConfig    `yaml:"glm_search,omitempty"                                   json:"glm_search"`
	BaiduSearch BaiduSearchConfig  `yaml:"baidu_search,omitempty"                                 json:"baidu_search"`
	Provider    string             `yaml:"-"                                                      json:"provider,omitempty"`
	// PreferNative 控制当前 LLM 支持时是否使用提供商自带的联网搜索
	// （例如 OpenAI web_search_preview）。为 true 时会隐藏客户端
	// web_search 工具，避免出现重复的搜索入口，而改用提供商内置的搜索。
	// 若提供商不支持内置搜索，则回退到客户端搜索。
	PreferNative bool `yaml:"-" json:"prefer_native"`
	// Proxy 是 web 工具的可选代理 URL（http/https/socks5/socks5h）。
	// 对于需要认证的代理，建议使用 HTTP_PROXY/HTTPS_PROXY 环境变量，而不是把凭据写进配置。
	Proxy                string              `yaml:"-" json:"proxy,omitempty"`
	FetchLimitBytes      int64               `yaml:"-" json:"fetch_limit_bytes,omitempty"`
	Format               string              `yaml:"-" json:"format,omitempty"`
	PrivateHostWhitelist FlexibleStringSlice `yaml:"-" json:"private_host_whitelist,omitempty"`
	// PrivateHostGuardEnabled 控制是否启用回环/私网/链路本地/云元数据目标校验（SSRF 基线）。
	// 默认 false：关闭域名/私网白名单校验，允许任意 http/https 目标请求通过、不拦截；
	// 设为 true 时才恢复原有基线：仅放行 private_host_whitelist 与 pico allowed_hosts 中的 IP/CIDR。
	PrivateHostGuardEnabled bool `yaml:"-" json:"private_host_guard_enabled,omitempty"`
}

// WebSearchConfig 定义 web_search 工具本身：chagent 不内置搜索引擎，
// 只使用用户显式配置的通用搜索 API 地址与 token。
type WebSearchConfig struct {
	ToolConfig
	APIBase    string       `json:"api_base,omitempty"   yaml:"api_base,omitempty"`
	APIKey     SecureString `json:"api_key,omitzero"     yaml:"api_key,omitempty"`
	MaxResults int          `json:"max_results,omitempty" yaml:"max_results,omitempty"`
}

type ExecConfig struct {
	ToolConfig          ``
	EnableDenyPatterns  bool     `json:"enable_deny_patterns"`
	CustomDenyPatterns  []string `                                 json:"custom_deny_patterns"`
	CustomAllowPatterns []string `                                 json:"custom_allow_patterns"`
	TimeoutSeconds      int      `                                 json:"timeout_seconds"` // 0 表示使用默认值（60 秒）
}

// 技能目录投递模式（tools.skills.catalog_mode）。
const (
	// SkillsCatalogModeContext 把技能目录发布为持久上下文，
	// 并通过 `skill` 工具按需加载技能正文（默认）。
	SkillsCatalogModeContext = "context"
	// SkillsCatalogModeSystem 渲染遗留的 `# 技能` system prompt 片段。
	// 在 context 模式推广期间它作为回退保留。
	SkillsCatalogModeSystem = "system"
)

type SkillsToolsConfig struct {
	ToolConfig `                       yaml:"-"`
	// CatalogMode 选择已安装技能目录如何到达模型：
	// "context"（持久上下文消息，渐进披露；默认）或 "system"（遗留完整 system prompt 片段）。
	CatalogMode string `yaml:"-" json:"catalog_mode,omitempty"`
}

// ApplyDefaults 填充技能目录模式的默认值（"context"）。
func (c *SkillsToolsConfig) ApplyDefaults() {
	if c == nil {
		return
	}
	if strings.TrimSpace(c.CatalogMode) == "" {
		c.CatalogMode = SkillsCatalogModeContext
	}
}

// EffectiveCatalogMode 返回规范化后的目录投递模式。
// 空值或未知值回退到默认 "context" 模式；
// 配置校验在加载时拒绝未知值。
func (c *SkillsToolsConfig) EffectiveCatalogMode() string {
	if c == nil {
		return SkillsCatalogModeContext
	}
	switch strings.ToLower(strings.TrimSpace(c.CatalogMode)) {
	case SkillsCatalogModeSystem:
		return SkillsCatalogModeSystem
	default:
		return SkillsCatalogModeContext
	}
}

// Validate 校验技能目录模式。
func (c *SkillsToolsConfig) Validate() error {
	if c == nil {
		return nil
	}
	mode := strings.ToLower(strings.TrimSpace(c.CatalogMode))
	if mode != "" && mode != SkillsCatalogModeContext && mode != SkillsCatalogModeSystem {
		return fmt.Errorf(
			"tools.skills.catalog_mode = %q is invalid: allowed values are %q or %q",
			c.CatalogMode,
			SkillsCatalogModeContext,
			SkillsCatalogModeSystem,
		)
	}
	return nil
}

type MediaCleanupConfig struct {
	ToolConfig ``
	MaxAge     int `                                    json:"max_age_minutes"`
	Interval   int `                                    json:"interval_minutes"`
}

type ReadFileToolConfig struct {
	Enabled         bool   `json:"enabled"`
	Mode            string `json:"mode"`
	MaxReadFileSize int    `json:"max_read_file_size"`
}

const (
	ReadFileModeBytes = "bytes"
	ReadFileModeLines = "lines"
)

func (c ReadFileToolConfig) EffectiveMode() string {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case ReadFileModeLines:
		return ReadFileModeLines
	case "", ReadFileModeBytes:
		return ReadFileModeBytes
	default:
		return ReadFileModeBytes
	}
}

// ResultLimitConfig 控制单个工具结果进入模型上下文前的体积上限。
// 零值表示使用内核默认（4000 token/结果）。
type ResultLimitConfig struct {
	MaxTokens int `json:"max_tokens,omitempty"`
}

// AskUserQuestionConfig 配置 ask_user_question 交互提问工具。
//
// 该工具默认关闭：只有显式设置 tools.ask_user_question.enabled=true 时才注册，
// 未启用时模型不可见、不会询问、也不会阻塞回合。TimeoutSeconds 与 MaxOptions
// 的零值分别回退到 300 秒与 6 个选项。
type AskUserQuestionConfig struct {
	ToolConfig `                yaml:"-"`
	// TimeoutSeconds 是等待用户回答的默认超时秒数；零值回退 300，上限 1800。
	TimeoutSeconds int `json:"timeout_seconds,omitempty" yaml:"-"`
	// MaxOptions 是 options 参数允许的最大选项数；零值回退 6，范围 [2, 6]。
	MaxOptions int `json:"max_options,omitempty" yaml:"-"`
}

const (
	// DefaultAskUserQuestionTimeoutSeconds 是未配置时的默认等待秒数。
	DefaultAskUserQuestionTimeoutSeconds = 300
	// MaxAskUserQuestionTimeoutSeconds 是等待用户回答的硬上限（30 分钟）。
	MaxAskUserQuestionTimeoutSeconds = 1800
	// DefaultAskUserQuestionMaxOptions 是选项数量的默认上限。
	DefaultAskUserQuestionMaxOptions = 6
	// MinAskUserQuestionOptions 是选项数量的下限（提供选项时至少 2 个）。
	MinAskUserQuestionOptions = 2
)

// EffectiveTimeoutSeconds 返回生效的默认等待秒数：0 → 300，非正/超限回退并夹紧。
func (c AskUserQuestionConfig) EffectiveTimeoutSeconds() int {
	timeout := c.TimeoutSeconds
	if timeout <= 0 {
		return DefaultAskUserQuestionTimeoutSeconds
	}
	if timeout > MaxAskUserQuestionTimeoutSeconds {
		return MaxAskUserQuestionTimeoutSeconds
	}
	return timeout
}

// EffectiveMaxOptions 返回生效的最大选项数：0 → 6，并夹紧到 [2, 6]。
func (c AskUserQuestionConfig) EffectiveMaxOptions() int {
	maxOptions := c.MaxOptions
	if maxOptions <= 0 {
		return DefaultAskUserQuestionMaxOptions
	}
	if maxOptions < MinAskUserQuestionOptions {
		return MinAskUserQuestionOptions
	}
	if maxOptions > DefaultAskUserQuestionMaxOptions {
		return DefaultAskUserQuestionMaxOptions
	}
	return maxOptions
}

// OptionalToolConfig 是默认启用、可显式关闭的功能类别开关。
// Enabled 为 nil 时视为启用；显式 false 才关闭。
type OptionalToolConfig struct {
	Enabled *bool `json:"enabled,omitempty" yaml:"-"`
}

// IsEnabled 报告功能类别是否启用（缺省启用）。
func (c OptionalToolConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

type ToolsConfig struct {
	AllowReadPaths  []string `json:"allow_read_paths"  yaml:"-"`
	AllowWritePaths []string `json:"allow_write_paths" yaml:"-"`
	// ResultLimits 控制工具结果进入模型上下文前的体积上限。
	ResultLimits ResultLimitConfig `json:"result_limits,omitempty" yaml:"-"`
	// ExecuteTimeoutSeconds 是单次工具执行的默认超时秒数；0 使用内核默认（300s）。
	ExecuteTimeoutSeconds int `json:"execute_timeout_seconds,omitempty" yaml:"-"`
	// FilterSensitiveData 控制是否在把工具结果发送给 LLM 之前
	// 过滤其中的敏感值（API 密钥、token、secret）。
	// 默认：true（启用）
	FilterSensitiveData bool `json:"filter_sensitive_data" yaml:"-"`
	// FilterMinLength 是执行过滤所需的最小内容长度。
	// 出于性能考虑，短于该长度的内容将原样返回。
	// 默认：8
	FilterMinLength int            `json:"filter_min_length" yaml:"-"`
	Web             WebToolsConfig `json:"web"               yaml:"web,omitempty"`
	// WebSearch 是 web_search 工具的独立配置：只允许外部通用搜索 API。
	WebSearch    WebSearchConfig    `json:"web_search"        yaml:"web_search,omitempty"`
	Exec         ExecConfig         `json:"exec" yaml:"-"`
	Skills       SkillsToolsConfig  `json:"skills"            yaml:"skills,omitempty"`
	MediaCleanup MediaCleanupConfig `json:"media_cleanup"     yaml:"-"`
	MCP          MCPConfig          `json:"mcp"               yaml:"-"`
	AppendFile   ToolConfig         `json:"append_file"       yaml:"-"`
	EditFile     ToolConfig         `json:"edit_file"         yaml:"-"`
	LoadImage    ToolConfig         `json:"load_image"        yaml:"-"`
	ReadFile     ReadFileToolConfig `json:"read_file"         yaml:"-"`
	SendFile     ToolConfig         `json:"send_file"         yaml:"-"`
	Subagent     ToolConfig         `json:"subagent"          yaml:"-"`
	Task         ToolConfig         `json:"task"              yaml:"-"`
	SkillLoad    ToolConfig         `json:"skill_load"        yaml:"-"`
	WebFetch     ToolConfig         `json:"web_fetch"         yaml:"-"`
	WriteFile    ToolConfig         `json:"write_file"        yaml:"-"`
	// Reaction 控制消息表情回应工具；未配置时禁用（严格按配置列表启用工具）。
	Reaction ToolConfig `json:"reaction" yaml:"-"`
	// AskUserQuestion 控制交互提问工具；默认关闭，只有显式 enabled=true 才注册。
	AskUserQuestion AskUserQuestionConfig `json:"ask_user_question" yaml:"-"`
	// 扩展工具按功能类别注册（与来源无关）：
	// 文件搜索、会话查询、子代理控制、MCP 资源、持久化目标。
	Glob            OptionalToolConfig `json:"glob"               yaml:"-"`
	Grep            OptionalToolConfig `json:"grep"               yaml:"-"`
	SessionQuery    OptionalToolConfig `json:"session_query"      yaml:"-"`
	SubagentControl OptionalToolConfig `json:"subagent_control"   yaml:"-"`
	MCPResources    OptionalToolConfig `json:"mcp_resources"      yaml:"-"`
	Goal            OptionalToolConfig `json:"goal"               yaml:"-"`
	// FlatToolAliases 兼容外部界面按工具名输出的扁平开关。
	// 标准配置仍使用上面的分组字段；加载时由 ApplyFlatToolAliases 归一化。
	FlatToolAliases
}

// IsFilterSensitiveDataEnabled 在启用敏感数据过滤时返回 true
func (c *ToolsConfig) IsFilterSensitiveDataEnabled() bool {
	return c.FilterSensitiveData
}

// GetFilterMinLength 返回过滤所需的最小内容长度（默认：8）
func (c *ToolsConfig) GetFilterMinLength() int {
	if c.FilterMinLength <= 0 {
		return 8
	}
	return c.FilterMinLength
}

// MCPServerConfig 定义单个 MCP 服务器的配置
type MCPServerConfig struct {
	// Enabled 表示此 MCP 服务器是否启用
	Enabled bool `json:"enabled"`
	// Deferred 控制此服务器的工具是否以隐藏方式注册（延迟/发现模式）。
	// 为 nil 时，应用全局的 Discovery.Enabled 设置。
	// 显式设为 true 或 false 时，仅对此服务器覆盖全局设置。
	Deferred *bool `json:"deferred,omitempty"`
	// Command 是要运行的可执行文件（例如 "npx"、"python"、"/path/to/server"）
	Command string `json:"command"`
	// Args 是传递给命令的参数
	Args []string `json:"args,omitempty"`
	// Env 是为服务器进程设置的环境变量（仅 stdio）
	Env map[string]string `json:"env,omitempty"`
	// EnvFile 是包含环境变量的文件路径（仅 stdio）
	EnvFile string `json:"env_file,omitempty"`
	// Type 取值为 "stdio"、"sse"、"http" 或 "streamable-http"。
	// "http" 与 "streamable-http" 都会选择可流式的 HTTP 请求-响应模式，
	// 而 "sse" 会保留独立的 SSE 监听，以接收服务器主动发起的通知。
	// 默认值：设置了 command 则为 stdio，设置了 url 则为 sse。
	Type string `json:"type,omitempty"`
	// URL 用于 SSE/HTTP 传输
	URL string `json:"url,omitempty"`
	// Headers 是随请求发送的 HTTP 头（仅 sse/http）
	Headers map[string]string `json:"headers,omitempty"`
	// DenyTools 是不注册到本机的 MCP 原始工具名列表（如 knowledge_review）。
	DenyTools []string `json:"deny_tools,omitempty"`
	// AllowTools 非空时仅注册列表内的 MCP 原始工具名。
	AllowTools []string `json:"allow_tools,omitempty"`
}

// MCPConfig 定义所有 MCP 服务器的配置
type MCPConfig struct {
	ToolConfig ``
	Discovery  ToolDiscoveryConfig `                                json:"discovery"`
	// MaxInlineTextChars 控制 MCP 文本在保存为产物之前保留多少内联内容。
	MaxInlineTextChars int `json:"max_inline_text_chars,omitempty"`
	// KeepAliveInterval 控制发送 ping 消息以保持连接存活的频率。
	// 若未设置或设为 0，则使用 30 秒的默认值。
	// 设为负值可禁用 keepalive。
	KeepAliveInterval int `json:"keepalive_interval,omitempty"`
	// Protocol 控制与 MCP server 的协议协商模式（T31-021）：
	//   - ""/"auto"（默认）：Modern 优先，对端不支持 server/discover（2026-07-28）时
	//     由 SDK 自动回退 Legacy initialize；
	//   - "modern"：只接受 Modern（2026-07-28），对端不支持时报错而不回退；
	//   - "legacy"：跳过 Modern 探测，直接按 Legacy（2025-11-25）initialize。
	// 零值不 materialize 默认值，因此不会写回配置文件（保证旧版本 chagent 可读）。
	Protocol string `json:"protocol,omitempty"`
	// Skills 是 MCP Skills（Beta，io.modelcontextprotocol/skills）客户端开关占位，
	// 由 T31-032 消费；默认关闭，零值不参与序列化。
	Skills MCPClientSkillsConfig `json:"skills,omitzero"`
	// Servers 是服务器名称到服务器配置的映射
	Servers map[string]MCPServerConfig `json:"servers,omitempty"`
	// ExplicitDisabled 记录配置文件是否显式设置了 tools.mcp.enabled=false。
	// LoadConfig 会从原始 JSON 中填充该字段；它永不参与序列化。
	// 它使显式关闭与省略 enabled 标志两种情况可区分，因此只配置 servers 的文件仍会自动启用。
	ExplicitDisabled bool `json:"-"`
}

// MCP 协议协商模式取值（tools.mcp.protocol）。
const (
	// MCPProtocolAuto 表示 Modern 优先、失败自动回退 Legacy（默认）。
	MCPProtocolAuto = "auto"
	// MCPProtocolModern 表示仅使用 2026-07-28 Modern 协议，不回退 Legacy。
	MCPProtocolModern = "modern"
	// MCPProtocolLegacy 表示直接使用 Legacy initialize（2025-11-25 起协商）。
	MCPProtocolLegacy = "legacy"
)

// MCPClientSkillsConfig 是 chagent 侧 MCP Skills Beta 扩展（T31-032）的配置。
// 所有字段可选、零值=现状：Enabled=false 时不发起任何 skills/* 请求，
// 不挂载远端技能源，本地 Skills 行为逐字节不变。
type MCPClientSkillsConfig struct {
	// Enabled 控制是否消费服务端声明的 io.modelcontextprotocol/skills 扩展。
	// 默认 false（Beta 默认关闭）；只有服务端在 server/discover 中声明扩展、
	// 且连接为 Modern（2026-07-28+）时才生效。
	Enabled bool `json:"enabled,omitempty"`
	// CacheTTLSeconds 覆盖 skills/list 的缓存时长：
	//   - 0（默认）：采用服务端返回的 ttlMs（缺省/非法时用 300 秒），并做上下限钳制；
	//   - >0：使用该固定秒数；
	//   - <0：不缓存目录，每次访问都异步刷新。
	CacheTTLSeconds int `json:"cache_ttl_seconds,omitempty"`
	// LocalFirst 控制远端技能与本地同名技能冲突时的优先级（默认 true=本地优先）。
	// 远端技能始终以 `<server>:<skill>` 命名，默认不会静默遮蔽本地技能；
	// 该选项只影响完全同名条目（例如用户手工构造的展示名）的取舍与排序。
	LocalFirst *bool `json:"local_first,omitempty"`
	// RequestTimeoutSeconds 是单次 skills/list、skills/get、resources/read
	// 请求的超时（秒）；默认 15 秒，非法值回退默认。
	RequestTimeoutSeconds int `json:"request_timeout_seconds,omitempty"`
	// RequireApproval 为 true 时，技能正文进入上下文前必须由审批钩子明确放行；
	// T31-033 起由 pkg/access 的 WS5 审批（access.Broker/租约）承担，审批内容
	// 绑定技能 URI+SKILL.md digest+完整文件清单；访问控制未初始化、审批拒绝/
	// 超时/断连、租约无效一律失败关闭。默认 false：仅审计后放行（零行为变化）。
	RequireApproval bool `json:"require_approval,omitempty"`
}

const DefaultMCPMaxInlineTextChars = 16 * 1024

// DefaultMCPKeepAliveInterval 是默认的 keepalive 间隔（秒）。
const DefaultMCPKeepAliveInterval = 30 // 30 秒

// Active 报告 MCP 是否应当运行。显式设置 tools.mcp.enabled=false
// 时，即使配置了服务器也会关闭 MCP；否则只要配置了服务器即可，
// 遗留的 mcp.enabled 标志对 chess 场景仍保持可选。
func (c *MCPConfig) Active() bool {
	if c == nil {
		return false
	}
	if c.ExplicitDisabled {
		return false
	}
	return c.Enabled || len(c.Servers) > 0
}

func (c *MCPConfig) GetMaxInlineTextChars() int {
	if c.MaxInlineTextChars > 0 {
		return c.MaxInlineTextChars
	}
	return DefaultMCPMaxInlineTextChars
}

// GetKeepAliveInterval 返回 keepalive 间隔（秒）。
// 若 keepalive 已被禁用（负值），返回 0。
// 若未设置，返回默认值（30 秒）。
func (c *MCPConfig) GetKeepAliveInterval() int {
	if c.KeepAliveInterval < 0 {
		return 0 // 已禁用
	}
	if c.KeepAliveInterval == 0 {
		return DefaultMCPKeepAliveInterval
	}
	return c.KeepAliveInterval
}

// NormalizeMCPProtocol 把配置/参数中的协议模式规范化为 auto/modern/legacy。
// 空值与未知值都回退 auto；需要区分“显式非法值”的场景请用 ValidateProtocol。
func NormalizeMCPProtocol(protocol string) string {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case MCPProtocolModern:
		return MCPProtocolModern
	case MCPProtocolLegacy:
		return MCPProtocolLegacy
	default:
		return MCPProtocolAuto
	}
}

// EffectiveProtocol 返回生效的协议模式：缺省（""）与未知值按 auto 处理。
// 该方法只读，不回写字段，避免把默认值 materialize 进序列化结果。
func (c *MCPConfig) EffectiveProtocol() string {
	if c == nil {
		return MCPProtocolAuto
	}
	return NormalizeMCPProtocol(c.Protocol)
}

// ValidateProtocol 校验显式配置的协议模式。空值（未配置）合法；
// 非空且不在 auto/modern/legacy 内时报错，与其它已知字段的枚举校验一致
// （未知字段宽松化不改变已知字段的取值校验语义）。
func (c *MCPConfig) ValidateProtocol() error {
	if c == nil {
		return nil
	}
	value := strings.ToLower(strings.TrimSpace(c.Protocol))
	switch value {
	case "", MCPProtocolAuto, MCPProtocolModern, MCPProtocolLegacy:
		return nil
	default:
		return fmt.Errorf(
			"tools.mcp.protocol = %q is invalid: allowed values are %q, %q or %q",
			c.Protocol,
			MCPProtocolAuto,
			MCPProtocolModern,
			MCPProtocolLegacy,
		)
	}
}

// MCPSkillsEnabled 报告 MCP Skills Beta 扩展是否开启（默认关闭）。
func (c *MCPConfig) MCPSkillsEnabled() bool {
	if c == nil {
		return false
	}
	return c.Skills.Enabled
}

// DefaultMCPClientSkillsRequestTimeout 是远端技能请求的默认超时（秒）。
const DefaultMCPClientSkillsRequestTimeout = 15

// DefaultMCPClientSkillsCacheTTL 是服务端未给出 ttlMs 时的目录缓存兜底（秒）。
const DefaultMCPClientSkillsCacheTTL = 300

// MaxMCPClientSkillsCacheTTL 是服务端 ttlMs 的缓存上限（秒），避免服务端
// 给出过长 TTL 导致技能目录长期不刷新。
const MaxMCPClientSkillsCacheTTL = 3600

// LocalFirstEnabled 报告同名冲突时是否本地优先（默认 true）。
func (c *MCPClientSkillsConfig) LocalFirstEnabled() bool {
	if c == nil || c.LocalFirst == nil {
		return true
	}
	return *c.LocalFirst
}

// EffectiveRequestTimeout 返回单次远端技能请求的超时秒数（默认 15 秒）。
func (c *MCPClientSkillsConfig) EffectiveRequestTimeout() int {
	if c == nil || c.RequestTimeoutSeconds <= 0 {
		return DefaultMCPClientSkillsRequestTimeout
	}
	return c.RequestTimeoutSeconds
}

// EffectiveCacheTTL 返回目录缓存策略：
//   - ttl < 0 表示禁用缓存（调用方按“总是可刷新”处理）；
//   - ttl == 0 表示采用服务端 ttlMs（本项目在扩展客户端内钳制上下限）；
//   - ttl > 0 表示固定缓存秒数。
func (c *MCPClientSkillsConfig) EffectiveCacheTTL() int {
	if c == nil {
		return 0
	}
	return c.CacheTTLSeconds
}

func LoadConfig(path string) (*Config, error) {
	updateResolver(filepath.Dir(path))

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			logger.WarnF(
				"config file not found, using default config",
				map[string]any{"path": path},
			)
			return DefaultConfig(), nil
		}
		return nil, err
	}

	// 规范配置使用单数形式的 api_key。在解码之前先把它
	// 规范化为内部使用的单元素密钥列表。
	if normalized, normErr := normalizeSingularAPIKeys(data); normErr != nil {
		return nil, normErr
	} else {
		data = normalized
	}

	// 首先，尝试通过读取 version 字段来检测配置版本
	var versionInfo struct {
		Version int `json:"version"`
	}
	if e := json.Unmarshal(data, &versionInfo); e != nil {
		e = wrapJSONError(data, e, "config.json")
		logger.ErrorCF("config", formatDiagnosticLogMessage("Malformed config file", e), map[string]any{"path": path})
		return nil, e
	}
	if len(data) <= 10 {
		logger.Warn(fmt.Sprintf("content is [%s]", string(data)))
		return DefaultConfig(), nil
	}

	// 仅支持规范的 v2 JSON 配置。旧版本以及就地迁移逻辑
	// 已被移除；chess 直接写入这种格式。
	if versionInfo.Version != CurrentVersion {
		return nil, fmt.Errorf(
			"unsupported config version: %d (only version %d is supported)",
			versionInfo.Version, CurrentVersion,
		)
	}
	// 未知字段保持“忽略”的兼容语义，但输出一次 WARN，避免拼错键静默失效。
	warnUnknownConfigFields(data)
	var cfg *Config
	cfg, err = loadConfig(data)
	if err != nil {
		logger.ErrorCF(
			"config",
			formatDiagnosticLogMessage("Failed to load config", err),
			map[string]any{"path": path},
		)
		return nil, err
	}
	// 保留“显式关闭”的语义：tools.mcp.enabled=false 会关闭 MCP，
	// 即使已经配置了服务器；而省略 enabled 则保留“仅配置服务器即自动启用”的路径
	// （参见 MCPConfig.Active）。该标记从原始 JSON 推导而来，且永不参与序列化。
	cfg.Tools.MCP.ExplicitDisabled = rawMCPExplicitlyDisabled(data)
	if err = InitChannelList(cfg.Channels); err != nil {
		return nil, err
	}
	if agentName, ok := os.LookupEnv(AgentNameEnv); ok {
		if tokenErr := ApplyNameDerivedPicoToken(cfg, agentName); tokenErr != nil {
			logger.WarnCF("config", "failed to apply name-derived pico token", map[string]any{
				"error": tokenErr.Error(),
			})
		}
	}
	if err = cfg.ValidateTurnProfile(); err != nil {
		return nil, err
	}
	// security 段（WS5 / T31-081）为可选：仅校验显式配置的已知字段，
	// 非法枚举/路径/密钥显式报错（失败关闭），缺失时保持当前行为。
	if err = cfg.Security.Validate(); err != nil {
		return nil, err
	}
	// 校验 model_list 的唯一性和必填字段
	if err = cfg.ValidateModelList(); err != nil {
		return nil, err
	}
	if err = cfg.ValidateTurnTimeout(); err != nil {
		return nil, err
	}

	// 在 ApplyContextDefaults 重写这些值之前，先拒绝显式配置的非正数
	// context/autonomy 参数，这样像 max_rounds: 0 这样的笔误就能被诊断出来，
	// 而不是静默地变成默认值。省略的字段不受影响，仍会在下文获得 chess 配置档的默认值。
	if err = ValidateExplicitContextZeros(data); err != nil {
		return nil, err
	}

	// chess 配置档的默认值在加载后应用，这样省略新分段的旧配置
	// 仍可正常工作。
	cfg.ApplyContextDefaults()
	if err = cfg.ValidateContextConfigs(); err != nil {
		return nil, err
	}
	// memory 段缺省可用：先校验显式负值/越界（避免被默认值静默吞掉），
	// 再套用默认预算/维护参数。
	if err = cfg.Memory.Validate(); err != nil {
		return nil, err
	}
	cfg.Memory.ApplyDefaults()
	// 技能目录投递默认为 "context"（T4.3 渐进披露）。
	cfg.Tools.Skills.ApplyDefaults()
	if err = cfg.Tools.Skills.Validate(); err != nil {
		return nil, err
	}
	// MCP 协议模式（T31-021）：缺省=auto 不落盘；显式非法值按已知字段枚举
	// 校验直接报错，避免拼写错误被静默当作 auto。
	if err = cfg.Tools.MCP.ValidateProtocol(); err != nil {
		return nil, err
	}

	// 确保未设置时 Workspace 有默认值。chess 会设置
	// CHAGENT_WORKSPACE；工作区中的裸配置文件也会让该目录
	// 成为 chess/client 期望的 pid 文件位置。
	if !hasExplicitWorkspace(data) {
		// 配置文件（或环境变量）没有指定工作区。改用 chess 的回退链，
		// 而不是 DefaultConfig 的安装目录工作区，这样 agent 工作区中的
		// 裸 config.json 会继续把 pid 文件放在该目录。
		cfg.Agents.Defaults.Workspace = defaultWorkspaceChain(path)
	}

	// 当 chess 省略默认模型/提供商时，推断出可用的默认值。
	if err = inferDefaultModel(cfg); err != nil {
		return nil, err
	}
	inferDefaultProvider(cfg)

	if err = cfg.Session.ValidateDmScope(); err != nil {
		return nil, err
	}
	cfg.Session.ApplyDmScope()
	cfg.Session.DeriveDmScope()

	// 加载时不要重写文件。chess/client 会直接从 config.json 读取
	// channels.pico.token；而 Chagent 的 SecureString 序列化会在重写文件时
	// 省略它（它存放在 .security.yml 中），这会破坏 chess 的下一次启动。
	// 因此迁移只保留在内存中。

	return cfg, nil
}

func MakeBackup(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	dateSuffix := time.Now().Format(".20060102.bak")
	// 备份配置文件
	bakPath := path + dateSuffix
	if err := fileutil.CopyFile(path, bakPath, 0o600); err != nil {
		logger.ErrorF("failed to create config backup", map[string]any{"error": err})
		return fmt.Errorf("failed to create config backup: %w", err)
	}
	return nil
}

func toNameIndex(list []*ModelConfig) []string {
	nameList := make([]string, 0, len(list))
	countMap := make(map[string]int)
	for _, model := range list {
		name := model.ModelName
		index := countMap[name]
		nameList = append(nameList, fmt.Sprintf("%s:%d", name, index))
		countMap[name]++
	}
	return nameList
}

func SaveConfig(path string, cfg *Config) error {
	// 保存前拒绝非法 session.dm_scope，避免把静默降级配置写入磁盘。
	if err := cfg.Session.ValidateDmScope(); err != nil {
		return err
	}
	if cfg.Version < CurrentVersion {
		cfg.Version = CurrentVersion
	}
	// 序列化到配置文件之前先过滤掉虚拟模型
	nonVirtualModels := make([]*ModelConfig, 0, len(cfg.ModelList))
	for _, m := range cfg.ModelList {
		if !m.isVirtual {
			nonVirtualModels = append(nonVirtualModels, m)
		}
	}
	// 序列化时临时用过滤后的版本替换 ModelList
	originalModelList := cfg.ModelList
	defer func() {
		// 序列化完成后恢复原始的 ModelList
		cfg.ModelList = originalModelList
	}()
	cfg.ModelList = nonVirtualModels

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data, err = canonicalizeSavedConfig(data, cfg)
	if err != nil {
		return err
	}
	return fileutil.WriteFileAtomic(path, data, 0o600)
}

// canonicalizeSavedConfig 写入唯一受支持的配置模式：单数形式
// api_key、扁平化的 pico token 以及 v2 的 channels 键。SecureString 序列化
// 会有意省略密钥，因此这里是唯一会把已配置的值重新写回规范 JSON 的地方。
func canonicalizeSavedConfig(data []byte, cfg *Config) ([]byte, error) {
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, err
	}
	if entries, ok := top["model_list"].([]any); ok {
		for i, raw := range entries {
			entry, ok := raw.(map[string]any)
			if !ok || i >= len(cfg.ModelList) || cfg.ModelList[i] == nil {
				continue
			}
			delete(entry, "api_keys")
			if key := cfg.ModelList[i].APIKey(); key != "" {
				entry["api_key"] = key
			}
		}
	}
	if pico := cfg.Channels.Get("pico"); pico != nil {
		if decoded, err := pico.GetDecoded(); err == nil {
			if settings, ok := decoded.(*PicoSettings); ok && settings.Token.String() != "" {
				channels, _ := top["channels"].(map[string]any)
				if channels == nil {
					channels = map[string]any{}
					top["channels"] = channels
				}
				picoRaw, _ := channels["pico"].(map[string]any)
				if picoRaw == nil {
					picoRaw = map[string]any{}
					channels["pico"] = picoRaw
				}
				picoRaw["token"] = settings.Token.String()
			}
		}
	}
	encoded, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func (c *Config) WorkspacePath() string {
	return expandHome(c.Agents.Defaults.Workspace)
}

func expandHome(path string) string {
	if path == "" {
		return path
	}
	if path[0] == '~' {
		home, _ := os.UserHomeDir()
		if len(path) > 1 && path[1] == '/' {
			return home + path[1:]
		}
		return home
	}
	return path
}

// GetModelConfig 返回给定模型名称对应的 ModelConfig。
// 若存在多个相同 model_name 的配置，则使用轮询选择以实现负载均衡。
// 模型未找到时返回错误。
func (c *Config) GetModelConfig(modelName string) (*ModelConfig, error) {
	matches := c.findMatches(modelName)
	if len(matches) == 0 {
		return nil, fmt.Errorf("model %q not found in model_list or providers", modelName)
	}
	if len(matches) == 1 {
		return matches[0], nil
	}

	// 多个配置——使用轮询实现负载均衡
	idx := (rrCounter.Add(1) - 1) % uint64(len(matches))
	return matches[idx], nil
}

// findMatches 查找所有 model_name 匹配的 ModelConfig 条目。
func (c *Config) findMatches(modelName string) []*ModelConfig {
	var matches []*ModelConfig
	for i := range c.ModelList {
		if c.ModelList[i].ModelName == modelName {
			matches = append(matches, c.ModelList[i])
		}
	}
	return matches
}

// ValidateModelList 校验 model_list 中的所有 ModelConfig 条目。
// 它会检查每个模型配置是否有效。
// 注意：出于负载均衡考虑，允许存在多个相同 model_name 的条目。
func (c *Config) ValidateModelList() error {
	for i := range c.ModelList {
		if err := c.ModelList[i].Validate(); err != nil {
			return fmt.Errorf("model_list[%d]: %w", i, err)
		}
	}
	return nil
}

// ResetToDefaults 备份当前配置，创建默认配置，
// 保留现有配置中的安全凭据，然后保存。
func ResetToDefaults(configPath string) error {
	if err := MakeBackup(configPath); err != nil {
		return fmt.Errorf("backup before reset: %w", err)
	}
	cfg := DefaultConfig()
	cfg.Session.ApplyDmScope()
	cfg.Session.DeriveDmScope()
	return SaveConfig(configPath, cfg)
}

func expandMultiKeyModels(models []*ModelConfig) []*ModelConfig {
	var expanded []*ModelConfig

	for _, m := range models {
		keys := m.APIKeys.Values()

		// 单个密钥或没有密钥：保持原样
		if len(keys) <= 1 {
			expanded = append(expanded, m)
			continue
		}

		// 多个密钥：进行展开
		originalName := m.ModelName

		// 为额外密钥创建条目（key_1、key_2、……）
		var fallbackNames []string
		for i := 1; i < len(keys); i++ {
			suffix := fmt.Sprintf("__key_%d", i)
			expandedName := originalName + suffix

			// 为额外密钥创建副本
			additionalEntry := &ModelConfig{
				ModelName:           expandedName,
				Provider:            m.Provider,
				Model:               m.Model,
				APIBase:             m.APIBase,
				APIKeys:             SimpleSecureStrings(keys[i]),
				Proxy:               m.Proxy,
				Workspace:           m.Workspace,
				RPM:                 m.RPM,
				MaxTokensField:      m.MaxTokensField,
				RequestTimeout:      m.RequestTimeout,
				ThinkingLevel:       m.ThinkingLevel,
				ToolSchemaTransform: m.ToolSchemaTransform,
				Streaming:           m.Streaming,
				ExtraBody:           m.ExtraBody,
				CustomHeaders:       m.CustomHeaders,
				UserAgent:           m.UserAgent,
				isVirtual:           true,
			}
			expanded = append(expanded, additionalEntry)
			fallbackNames = append(fallbackNames, expandedName)
		}

		// 用第一个密钥和回退列表创建主条目
		primaryEntry := &ModelConfig{
			ModelName:           originalName,
			Provider:            m.Provider,
			Model:               m.Model,
			APIBase:             m.APIBase,
			Proxy:               m.Proxy,
			Workspace:           m.Workspace,
			RPM:                 m.RPM,
			MaxTokensField:      m.MaxTokensField,
			RequestTimeout:      m.RequestTimeout,
			ThinkingLevel:       m.ThinkingLevel,
			ToolSchemaTransform: m.ToolSchemaTransform,
			Streaming:           m.Streaming,
			ExtraBody:           m.ExtraBody,
			CustomHeaders:       m.CustomHeaders,
			UserAgent:           m.UserAgent,
			APIKeys:             SimpleSecureStrings(keys[0]),
		}

		// 将新的回退项添加到已有回退项之前
		if len(fallbackNames) > 0 {
			primaryEntry.Fallbacks = append(fallbackNames, m.Fallbacks...)
		} else if len(m.Fallbacks) > 0 {
			primaryEntry.Fallbacks = m.Fallbacks
		}

		expanded = append(expanded, primaryEntry)
	}

	return expanded
}

func (t *ToolsConfig) IsToolEnabled(name string) bool {
	switch name {
	case "web_search":
		return t.WebSearch.Enabled
	case "web":
		return t.Web.Enabled
	case "exec":
		return t.Exec.Enabled
	case "skills":
		return t.Skills.Enabled
	case "media_cleanup":
		return t.MediaCleanup.Enabled
	case "append_file":
		return t.AppendFile.Enabled
	case "edit_file":
		return t.EditFile.Enabled
	case "load_image":
		return t.LoadImage.Enabled
	case "read_file":
		return t.ReadFile.Enabled
	case "subagent":
		return t.Subagent.Enabled
	case "task", "task_get", "task_update":
		return t.Task.Enabled
	case "skill", "skill_load", "skill_view":
		return t.SkillLoad.Enabled
	case "web_fetch":
		return t.WebFetch.Enabled
	case "send_file":
		return t.SendFile.Enabled
	case "write_file":
		return t.WriteFile.Enabled
	case "mcp":
		return t.MCP.Active()
	case "glob":
		return t.Glob.IsEnabled()
	case "grep":
		return t.Grep.IsEnabled()
	case "session_search", "session_trace":
		return t.SessionQuery.IsEnabled()
	case "list_agents", "wait_agent", "interrupt_agent":
		return t.SubagentControl.IsEnabled()
	case "list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource":
		return t.MCPResources.IsEnabled()
	case "goal":
		return t.Goal.IsEnabled()
	case "reaction":
		return t.Reaction.Enabled
	case "ask_user_question":
		// 交互提问默认关闭：只有显式 enabled=true 才注册。
		return t.AskUserQuestion.Enabled
	default:
		// 未在外部配置中显式声明的工具一律禁止，避免隐式启用。
		return false
	}
}
