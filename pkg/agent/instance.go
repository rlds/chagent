package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/access"
	"github.com/rlds/chagent/pkg/agent/workspacecontext"
	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/isolation"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/media"
	"github.com/rlds/chagent/pkg/memory"
	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/routing"
	"github.com/rlds/chagent/pkg/session"
	"github.com/rlds/chagent/pkg/tools"
	fssearch "github.com/rlds/chagent/pkg/tools/fssearch"
	goal "github.com/rlds/chagent/pkg/tools/goal"
	integrationtools "github.com/rlds/chagent/pkg/tools/integration"
	sessionquery "github.com/rlds/chagent/pkg/tools/sessionquery"
)

// AgentInstance 表示一个完整配置的 agent，拥有自己的工作区、
// 会话管理器、上下文构建器和工具注册表。
type AgentInstance struct {
	ID                        string
	Name                      string
	Model                     string
	Fallbacks                 []string
	Workspace                 string
	MaxIterations             int
	MaxTokens                 int
	Temperature               float64
	ThinkingLevel             ThinkingLevel
	ThinkingLevelConfigured   bool
	ContextWindow             int
	SummarizeMessageThreshold int
	SummarizeTokenPercent     int
	Provider                  providers.LLMProvider
	Sessions                  session.SessionStore
	// SessionInitErr 非 nil 表示会话持久化存储初始化失败（T-11）。
	// 此时 Sessions 只是内存占位，注册表会拒绝注册该 Agent，避免静默丢数据。
	SessionInitErr         error
	ContextBuilder         *ContextBuilder
	Tools                  *tools.ToolRegistry
	WorkspaceContext       *workspacecontext.Projector
	RuntimeContextMode     string
	RuntimeContextInterval time.Duration
	RuntimeContextSender   bool
	Definition             AgentContextDefinition
	Subagents              *config.SubagentsConfig
	SkillsFilter           []string
	MCPServerAllowlist     map[string]struct{}
	Candidates             []providers.FallbackCandidate
	ImageCandidates        []providers.FallbackCandidate

	// Router 在配置了模型路由且轻量模型成功解析时非 nil。
	// 它为每条传入消息打分，并决定是路由到 LightCandidates
	// 还是继续使用 Candidates。
	Router *routing.Router
	// LightCandidates 保存为轻量模型解析出的 provider 候选。
	// 在创建 agent 时预先计算，避免运行时重复查找 model_list。
	LightCandidates []providers.FallbackCandidate
	// LightProvider 是所配置轻量模型对应的具体 provider 实例。
	// 仅在路由为该回合选择轻量层级时使用。
	LightProvider providers.LLMProvider
	// CandidateProviders 将 "provider/model" 键映射到各候选的 LLMProvider
	// 实例。这让每个回退模型都能使用自己在 model_list 中的 api_base 和 api_key，
	// 而不是继承主模型的 provider 配置。
	CandidateProviders map[string]providers.LLMProvider

	// MemoryStore 是该 agent 的长期记忆存储（运行期维护/索引重建使用）。
	MemoryStore *MemoryStore

	// AccessEngine 是外部访问控制引擎（WS5 / T31-081）。
	// 文件工具（T31-082 VFS）与 exec_program（T31-083）可直接用它做工具层判定；
	// 为 nil 表示访问控制未启用（例如配置编译失败或测试直接构造实例）。
	AccessEngine *access.Engine

	// registry 指回创建该实例的 AgentRegistry（见 NewAgentRegistry 设置）。
	// 用于热重载时登记在途回合租约，使旧 registry 延迟到最后一个回合结束后
	// 才关闭（T-CONC-03）。直接 NewAgentInstance 构造的实例该字段为 nil。
	registry *AgentRegistry
}

// NewAgentInstance 根据配置创建 agent 实例。
func NewAgentInstance(
	agentCfg *config.AgentConfig,
	defaults *config.AgentDefaults,
	cfg *config.Config,
	provider providers.LLMProvider,
) *AgentInstance {
	if cfg != nil {
		// 在工具或 provider 开始派生任何子进程之前，
		// 让子进程隔离运行时与最新加载的配置保持一致。
		isolation.Configure(cfg)
	}

	workspace := resolveAgentWorkspace(agentCfg, defaults)
	os.MkdirAll(workspace, 0o755)

	definition := loadAgentDefinition(workspace)

	model := resolveAgentModel(agentCfg, defaults, definition)
	fallbacks := resolveAgentFallbacks(agentCfg, defaults)

	restrict := defaults.RestrictToWorkspace
	readRestrict := restrict && !defaults.AllowReadOutsideWorkspace

	// 从配置编译路径白名单模式。
	allowReadPaths := buildAllowReadPatterns(cfg)
	allowWritePaths := compilePatterns(cfg.Tools.AllowWritePaths)
	agentToolAllowlist := withMemoryCompanionTools(resolveAgentToolAllowlist(definition))
	// T-INTERACT-01：启用 ask_user_question 且存在显式 AGENT.md 工具 allowlist 时，
	// 把 ask_user_question 作为 companion 加入，避免被旧 allowlist 误挡。
	agentToolAllowlist = withAskUserQuestionCompanion(
		agentToolAllowlist,
		cfg.Tools.IsToolEnabled(integrationtools.AskUserQuestionToolName),
	)
	agentToolAllowlist = withExecProgramCompanion(agentToolAllowlist)
	agentMCPServerAllowlist := resolveAgentMCPServerAllowlist(definition)

	toolsRegistry := tools.NewToolRegistry()
	if cfg != nil && cfg.Tools.ResultLimits.MaxTokens > 0 {
		toolsRegistry.SetResultLimits(tools.ResultLimits{MaxTokens: cfg.Tools.ResultLimits.MaxTokens})
	}
	if cfg != nil && cfg.Tools.ExecuteTimeoutSeconds > 0 {
		toolsRegistry.SetExecuteTimeout(time.Duration(cfg.Tools.ExecuteTimeoutSeconds) * time.Second)
	}
	if spill := NewSpillStore(workspace); spill != nil {
		toolsRegistry.SetResultSpillWriter(spill.Save)
	}
	toolsRegistry.SetAllowlist(agentToolAllowlist)
	memoryStore := NewMemoryStore(workspace)

	if cfg.Tools.IsToolEnabled("read_file") {
		maxReadFileSize := cfg.Tools.ReadFile.MaxReadFileSize
		// 单一 read_file 工具：mode 参数分派 lines/bytes，缺省值来自配置。
		toolsRegistry.Register(tools.NewReadFileToolWithMode(
			workspace, readRestrict, maxReadFileSize,
			cfg.Tools.ReadFile.EffectiveMode(), allowReadPaths,
		))
	}
	// JSON/MCP 结果的结构化只读查询；默认开启，不依赖 read_file 开关或外部配置。
	toolsRegistry.Register(tools.NewJSONQueryTool(workspace, readRestrict, allowReadPaths))
	// 记忆工具默认开启，不依赖额外开关或配置。
	toolsRegistry.Register(NewMemorySearchTool(memoryStore))
	toolsRegistry.Register(NewMemoryEditTool(memoryStore))
	if cfg.Tools.IsToolEnabled("write_file") {
		toolsRegistry.Register(tools.NewWriteFileTool(workspace, restrict, allowWritePaths))
	}
	if cfg.Tools.IsToolEnabled("exec") {
		execTool, err := tools.NewExecToolWithConfig(workspace, restrict, cfg, allowReadPaths)
		if err != nil {
			logger.ErrorCF("agent", "Failed to initialize exec tool; continuing without exec",
				map[string]any{"error": err.Error()})
		} else {
			toolsRegistry.Register(execTool)
		}
		// T31-083：结构化外部程序执行工具；与 exec 共用同一执行/审计实现，
		// 无 shell、argv 白名单、受 WS5 Gate 约束。开关沿用 tools.exec。
		execProgramTool, progErr := tools.NewExecProgramTool(workspace, restrict, cfg, allowReadPaths)
		if progErr != nil {
			logger.ErrorCF("agent", "Failed to initialize exec_program tool; continuing without exec_program",
				map[string]any{"error": progErr.Error()})
		} else {
			toolsRegistry.Register(execProgramTool)
		}
	}

	if cfg.Tools.IsToolEnabled("edit_file") {
		toolsRegistry.Register(tools.NewEditFileTool(workspace, restrict, allowWritePaths))
	}
	if cfg.Tools.IsToolEnabled("append_file") {
		toolsRegistry.Register(tools.NewAppendFileTool(workspace, restrict, allowWritePaths))
	}

	// 扩展工具按功能类别注册（文件搜索、会话查询、目标），默认启用，
	// 可通过 tools.glob、tools.grep、tools.session_query、tools.goal 调整。
	if cfg.Tools.Glob.IsEnabled() {
		toolsRegistry.Register(fssearch.NewGlobTool(workspace, readRestrict, allowReadPaths))
	}
	if cfg.Tools.Grep.IsEnabled() {
		toolsRegistry.Register(fssearch.NewGrepTool(workspace, readRestrict, allowReadPaths))
	}
	if cfg.Tools.SessionQuery.IsEnabled() {
		toolsRegistry.Register(sessionquery.NewSearchTool(workspace))
		toolsRegistry.Register(sessionquery.NewTraceTool(workspace))
	}
	if cfg.Tools.Goal.IsEnabled() {
		goalManager := goal.NewManager(workspace)
		goal.RegisterMerged(toolsRegistry, goalManager)
	}

	sessionsDir := filepath.Join(workspace, "sessions")
	sessions, sessionInitErr := initSessionStore(sessionsDir)
	if sessionInitErr != nil {
		// 构造函数不返回 error：记录致命初始化错误，注册表据此拒绝注册该 Agent，
		// 避免在“无持久化存储”的情况下静默运行导致会话/任务状态丢失（T-11）。
		logger.ErrorCF("agent", "Session store init failed; agent will not be registered",
			map[string]any{"workspace": workspace, "error": sessionInitErr.Error()})
		sessions = session.NewMemorySessionStore()
	}

	// Chess 任务/自主控制工具。TaskState 按会话隔离且持久；
	// 此时会话已经存在，因此在这里注册这些工具。
	taskOpts := integrationtools.TaskToolOptions{
		Sessions:                sessions,
		BlockedThreshold:        defaults.Autonomy.NoProgressRounds,
		DefaultMaxRounds:        defaults.Autonomy.MaxRounds,
		AllowParallelInProgress: defaults.Autonomy.AllowParallelInProgress,
		DeferMaxSeconds:         defaults.Autonomy.DeferMaxSeconds,
	}
	if cfg.Tools.IsToolEnabled("task") {
		toolsRegistry.Register(integrationtools.NewTaskGetTool(taskOpts))
		toolsRegistry.Register(integrationtools.NewTaskUpdateTool(taskOpts))
	}

	mcpDiscoveryActive := agentHasDiscoverableMCPServers(cfg, agentMCPServerAllowlist)
	// T4.3：渐进披露技能目录。context 投递要求 `skill` 工具加载正文；
	// 工具被禁用时回退到遗留 system prompt 目录，
	// 让模型仍能看到已安装内容。
	skillCatalogMode := cfg.Tools.Skills.EffectiveCatalogMode()
	if skillCatalogMode == config.SkillsCatalogModeContext && !cfg.Tools.IsToolEnabled("skill_load") {
		skillCatalogMode = config.SkillsCatalogModeSystem
	}
	contextBuilder := NewContextBuilder(workspace).
		WithToolDiscovery(mcpDiscoveryActive).
		WithAskUserQuestionEnabled(cfg != nil && cfg.Tools.AskUserQuestion.Enabled).
		WithSplitOnMarker(cfg.Agents.Defaults.SplitOnMarker).
		WithRuntimeContextMode(defaults.RuntimeContext.Mode).
		WithPolicyPrompts(defaults.Autonomy.Enabled, defaults.WorkspaceContext.Enabled).
		WithSkillCatalogMode(skillCatalogMode)
	contextBuilder.memory = memoryStore

	if cfg.Tools.IsToolEnabled("skill_load") {
		if loader := contextBuilder.SkillLoader(); loader != nil {
			toolsRegistry.Register(integrationtools.NewSkillLoadTool(loader))
		}
	}

	var workspaceContext *workspacecontext.Projector
	if defaults.WorkspaceContext.Enabled {
		wsCfg := workspacecontext.Config{
			Enabled:               true,
			MaxBytes:              defaults.WorkspaceContext.MaxBytes,
			MaxSourceBytes:        defaults.WorkspaceContext.MaxSourceBytes,
			ProjectRootMarkers:    append([]string(nil), defaults.WorkspaceContext.ProjectRootMarkers...),
			InstructionFiles:      append([]string(nil), defaults.WorkspaceContext.InstructionFiles...),
			LocalInstructionFiles: append([]string(nil), defaults.WorkspaceContext.LocalInstructionFiles...),
			UserGlobal:            defaults.WorkspaceContext.UserGlobal,
			FollowSymlinks:        defaults.WorkspaceContext.FollowSymlinks,
			ChagentHome:           config.GetHome(),
		}
		if home, err := os.UserHomeDir(); err == nil {
			wsCfg.AgentsHome = filepath.Join(home, ".agents")
		}
		excludePath := ""
		if definition.Agent != nil {
			excludePath = definition.Agent.Path
		}
		projector, err := workspacecontext.NewProjector(wsCfg, workspace, excludePath)
		if err != nil {
			logger.WarnCF("agent", "workspace context disabled: projector init failed", map[string]any{
				"error": err.Error(),
			})
		} else {
			workspaceContext = projector
		}
	}

	agentID := routing.DefaultAgentID
	agentName := ""
	var subagents *config.SubagentsConfig
	var skillsFilter []string

	if agentCfg != nil {
		agentID = routing.NormalizeAgentID(agentCfg.ID)
		agentName = agentCfg.Name
		if definition.Agent != nil && strings.TrimSpace(definition.Agent.Frontmatter.Name) != "" {
			agentName = strings.TrimSpace(definition.Agent.Frontmatter.Name)
		}
		subagents = agentCfg.Subagents
		skillsFilter = resolveAgentSkillsFilter(agentCfg, definition)
	}
	provider = resolvePrimaryProviderForAgent(cfg, workspace, agentID, model, provider)
	warnOnUnknownAgentMCPServerDeclarations(agentID, workspace, cfg, definition)

	maxIter := defaults.MaxToolIterations
	if maxIter == 0 {
		maxIter = 20
	} else if maxIter < 0 {
		// 负值会让循环条件立即为假，从而不调用模型就直接返回预设响应；
		// 因此钳制为一次迭代，让配置的上限控制该回合。
		logger.WarnCF("agent", "Negative max_tool_iterations clamped", map[string]any{
			"configured": defaults.MaxToolIterations,
		})
		maxIter = 1
	}

	maxTokens := defaults.MaxTokens
	if maxTokens == 0 {
		maxTokens = 8192
	}

	temperature := 0.7
	if defaults.Temperature != nil {
		temperature = *defaults.Temperature
	}

	// 配置优先级：model_list 显式值 > agents.defaults 显式值 > 内置模型能力 > 估算。
	// 这样用户显式设置的小窗口（如测试/降级）不会被内置能力覆盖。
	contextWindow := defaults.ContextWindow
	explicitContextWindow := contextWindow > 0
	explicitMaxTokens := defaults.MaxTokens > 0
	modelCfg, modelCfgErr := cfg.GetModelConfig(model)

	if modelCfg != nil {
		if modelCfg.ContextWindow > 0 {
			contextWindow = modelCfg.ContextWindow
		}
		if modelCfg.MaxTokens > 0 {
			maxTokens = modelCfg.MaxTokens
		}
	}
	if cap, ok := config.LookupModelCapability(model); ok {
		if !explicitContextWindow && (modelCfg == nil || modelCfg.ContextWindow <= 0) {
			contextWindow = cap.ContextWindow
		}
		if !explicitMaxTokens && (modelCfg == nil || modelCfg.MaxTokens <= 0) {
			maxTokens = cap.MaxTokens
		}
	}
	if contextWindow == 0 {
		contextWindow = maxTokens * 4
	}
	if contextWindow <= maxTokens {
		logger.WarnCF("agent", "context_window must be greater than max_tokens; using fallback",
			map[string]any{"context_window": contextWindow, "max_tokens": maxTokens})
		contextWindow = maxTokens * 4
	}

	// T-MEM-04：记忆注入预算自适应 min(配置上限, 8%×有效窗口)；上限来自
	// memory.inject_max_tokens（缺省 4096 token）。
	injectMaxTokens := 0
	if cfg != nil {
		injectMaxTokens = cfg.Memory.InjectMaxTokens
	}
	contextBuilder.WithMemoryContextBudget(contextWindow, maxTokens, injectMaxTokens)

	var thinkingLevelStr string
	if modelCfgErr == nil && modelCfg != nil {
		thinkingLevelStr = modelCfg.ThinkingLevel
	}
	thinkingLevel := parseThinkingLevel(thinkingLevelStr)
	thinkingLevelConfigured := isConfiguredThinkingLevel(thinkingLevelStr)

	summarizeMessageThreshold := defaults.SummarizeMessageThreshold
	if summarizeMessageThreshold == 0 {
		summarizeMessageThreshold = 20
	}

	summarizeTokenPercent := defaults.SummarizeTokenPercent
	if summarizeTokenPercent == 0 {
		summarizeTokenPercent = 75
	}

	// 模型条目上的 fallbacks 也参与候选链（agent 级 fallbacks 优先排前）。
	if modelCfgErr == nil && modelCfg != nil && len(modelCfg.Fallbacks) > 0 {
		fallbacks = append(append([]string(nil), fallbacks...), modelCfg.Fallbacks...)
	}
	// 解析回退候选。
	candidates := resolveModelCandidates(cfg, defaults.Provider, model, fallbacks)
	imageCandidates := resolveModelCandidates(
		cfg,
		defaults.Provider,
		defaults.ImageModel,
		defaults.ImageModelFallbacks,
	)

	candidateProviders := make(map[string]providers.LLMProvider)
	populateCandidateProvidersFromNames(cfg, workspace, fallbacks, candidateProviders)
	if strings.TrimSpace(defaults.ImageModel) != "" {
		imageNames := append([]string{defaults.ImageModel}, defaults.ImageModelFallbacks...)
		populateCandidateProvidersFromNames(cfg, workspace, imageNames, candidateProviders)
	}

	// 模型路由设置：在创建时预先解析轻量模型候选，
	// 避免对每条传入消息重复查找 model_list。
	var router *routing.Router
	var lightCandidates []providers.FallbackCandidate
	var lightProvider providers.LLMProvider
	if rc := defaults.Routing; rc != nil && rc.Enabled && rc.LightModel != "" {
		resolved := resolveModelCandidates(cfg, defaults.Provider, rc.LightModel, nil)
		if len(resolved) > 0 {
			lightModelCfg, err := resolvedModelConfig(cfg, rc.LightModel, workspace)
			if err != nil {
				logger.WarnCF(
					"agent",
					"Routing light model config invalid; routing disabled",
					map[string]any{
						"light_model": rc.LightModel,
						"agent_id":    agentID,
						"error":       err.Error(),
					},
				)
			} else {
				lp, _, err := providers.CreateProviderFromConfig(lightModelCfg)
				if err != nil {
					logger.WarnCF("agent", "Routing light model provider init failed; routing disabled",
						map[string]any{"light_model": rc.LightModel, "agent_id": agentID, "error": err.Error()})
				} else {
					router = routing.New(routing.RouterConfig{
						LightModel: rc.LightModel,
						Threshold:  rc.Threshold,
					})
					lightCandidates = resolved
					lightProvider = lp
					populateCandidateProvidersFromNames(cfg, workspace, []string{rc.LightModel}, candidateProviders)
				}
			}
		} else {
			logger.WarnCF("agent", "Routing light model not found; routing disabled",
				map[string]any{"light_model": rc.LightModel, "agent_id": agentID})
		}
	}

	return &AgentInstance{
		ID:                        agentID,
		Name:                      agentName,
		Model:                     model,
		Fallbacks:                 fallbacks,
		Workspace:                 workspace,
		MaxIterations:             maxIter,
		MaxTokens:                 maxTokens,
		Temperature:               temperature,
		ThinkingLevel:             thinkingLevel,
		ThinkingLevelConfigured:   thinkingLevelConfigured,
		ContextWindow:             contextWindow,
		SummarizeMessageThreshold: summarizeMessageThreshold,
		SummarizeTokenPercent:     summarizeTokenPercent,
		Provider:                  provider,
		Sessions:                  sessions,
		SessionInitErr:            sessionInitErr,
		ContextBuilder:            contextBuilder,
		Tools:                     toolsRegistry,
		WorkspaceContext:          workspaceContext,
		RuntimeContextMode:        defaults.RuntimeContext.Mode,
		RuntimeContextInterval:    time.Duration(defaults.RuntimeContext.RefreshIntervalSeconds) * time.Second,
		RuntimeContextSender:      defaults.RuntimeContext.IncludeSender,
		Definition:                definition,
		Subagents:                 subagents,
		SkillsFilter:              skillsFilter,
		MCPServerAllowlist:        agentMCPServerAllowlist,
		Candidates:                candidates,
		ImageCandidates:           imageCandidates,
		Router:                    router,
		LightCandidates:           lightCandidates,
		LightProvider:             lightProvider,
		CandidateProviders:        candidateProviders,
		MemoryStore:               memoryStore,
	}
}

// populateCandidateProvidersFromNames 通过 resolvedModelConfig 解析每个模型名
// （别名或 "provider/model"），并为其创建专用的 LLMProvider。
// 它复用规范的配置解析路径（GetModelConfig），
// 使别名处理与负载均衡与代码库其余部分保持一致。
func populateCandidateProvidersFromNames(
	cfg *config.Config,
	workspace string,
	names []string,
	out map[string]providers.LLMProvider,
) {
	if cfg == nil || len(names) == 0 {
		return
	}
	for _, name := range names {
		mc, err := resolvedModelConfig(cfg, strings.TrimSpace(name), workspace)
		if err != nil {
			logger.WarnCF("agent",
				"fallback provider: no model_list entry found; will inherit primary provider credentials",
				map[string]any{"name": name, "error": err.Error()})
			continue
		}
		protocol, modelID := providers.ExtractProtocol(mc)
		key := providers.ModelKey(protocol, modelID)
		if _, exists := out[key]; exists {
			continue
		}
		p, _, err := providers.CreateProviderFromConfig(mc)
		if err != nil {
			logger.WarnCF("agent", "fallback provider: failed to create provider",
				map[string]any{"model": mc.Model, "error": err.Error()})
			continue
		}
		out[key] = p
	}
}

// resolvePrimaryProviderForAgent 在活动主模型指向某个 model_list 条目时，
// 为该模型解析专用 provider。这让 agent 的单候选路径与所选模型自身的
// provider/api_base/api_key 保持一致，而不是继承进程默认 provider。
func resolvePrimaryProviderForAgent(
	cfg *config.Config,
	workspace string,
	agentID string,
	model string,
	fallback providers.LLMProvider,
) providers.LLMProvider {
	model = strings.TrimSpace(model)
	if cfg == nil || model == "" {
		return fallback
	}

	modelCfg := lookupModelConfigByRef(cfg, model)
	if modelCfg == nil {
		return fallback
	}
	clone := *modelCfg
	if clone.Workspace == "" {
		clone.Workspace = workspace
	}

	resolvedProvider, _, err := providers.CreateProviderFromConfig(&clone)
	if err != nil {
		logger.WarnCF("agent", "Primary model provider init failed; using injected provider",
			map[string]any{
				"agent_id": agentID,
				"model":    model,
				"error":    err.Error(),
			})
		return fallback
	}
	if resolvedProvider == nil {
		return fallback
	}
	return resolvedProvider
}

// resolveAgentWorkspace 确定 agent 的工作区目录。
func resolveAgentWorkspace(agentCfg *config.AgentConfig, defaults *config.AgentDefaults) string {
	if agentCfg != nil && strings.TrimSpace(agentCfg.Workspace) != "" {
		return expandHome(strings.TrimSpace(agentCfg.Workspace))
	}
	// 使用配置的默认工作区（遵循 CHAGENT_HOME）
	if agentCfg == nil || agentCfg.Default || agentCfg.ID == "" ||
		routing.NormalizeAgentID(agentCfg.ID) == "main" {
		return expandHome(defaults.Workspace)
	}
	// 对于没有显式工作区的命名 agent，使用默认工作区并附加 agent ID 后缀
	id := routing.NormalizeAgentID(agentCfg.ID)
	return filepath.Join(expandHome(defaults.Workspace), "..", "workspace-"+id)
}

// resolveAgentModel 解析 agent 的主模型。
func resolveAgentModel(
	agentCfg *config.AgentConfig,
	defaults *config.AgentDefaults,
	definition AgentContextDefinition,
) string {
	if definition.Agent != nil && strings.TrimSpace(definition.Agent.Frontmatter.Model) != "" {
		return strings.TrimSpace(definition.Agent.Frontmatter.Model)
	}
	if agentCfg != nil && agentCfg.Model != nil && strings.TrimSpace(agentCfg.Model.Primary) != "" {
		return strings.TrimSpace(agentCfg.Model.Primary)
	}
	return defaults.GetModelName()
}

// resolveAgentFallbacks 解析 agent 的回退模型。
func resolveAgentFallbacks(agentCfg *config.AgentConfig, defaults *config.AgentDefaults) []string {
	if agentCfg != nil && agentCfg.Model != nil && agentCfg.Model.Fallbacks != nil {
		return agentCfg.Model.Fallbacks
	}
	return defaults.ModelFallbacks
}

func resolveAgentSkillsFilter(
	agentCfg *config.AgentConfig,
	definition AgentContextDefinition,
) []string {
	if definition.Agent != nil && definition.Agent.Frontmatter.Skills != nil {
		return append([]string(nil), definition.Agent.Frontmatter.Skills...)
	}
	if agentCfg == nil || agentCfg.Skills == nil {
		return nil
	}
	return append([]string(nil), agentCfg.Skills...)
}

func (a *AgentInstance) AllowsMCPServer(serverName string) bool {
	if a == nil || a.MCPServerAllowlist == nil {
		return true
	}
	_, ok := a.MCPServerAllowlist[strings.ToLower(strings.TrimSpace(serverName))]
	return ok
}

func compilePatterns(patterns []string) []*regexp.Regexp {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			logger.WarnCF("agent", "invalid path pattern in compilePatterns", map[string]any{
				"pattern": p,
				"error":   err.Error(),
			})
			continue
		}
		compiled = append(compiled, re)
	}
	return compiled
}

// withAskUserQuestionCompanion 在启用 ask_user_question 且存在显式工具
// allowlist 时把该工具作为 companion 加入 allowlist，避免旧 AGENT.md
// allowlist 把交互提问误挡。与 memory companion 一致：nil（未声明 tools）
// 与显式空 allowlist（[]）都不追加，保持“全部允许/全部禁止”的原语义。
func withAskUserQuestionCompanion(names []string, enabled bool) []string {
	if !enabled || len(names) == 0 {
		return names
	}
	target := integrationtools.AskUserQuestionToolName
	out := append([]string(nil), names...)
	for _, name := range out {
		if strings.EqualFold(strings.TrimSpace(name), target) {
			return out
		}
	}
	return append(out, target)
}

func buildAllowReadPatterns(cfg *config.Config) []*regexp.Regexp {
	var configured []string
	if cfg != nil {
		configured = cfg.Tools.AllowReadPaths
	}

	compiled := compilePatterns(configured)
	mediaDirPattern := regexp.MustCompile(mediaTempDirPattern())
	for _, pattern := range compiled {
		if pattern.String() == mediaDirPattern.String() {
			return compiled
		}
	}

	return append(compiled, mediaDirPattern)
}

func mediaTempDirPattern() string {
	sep := regexp.QuoteMeta(string(os.PathSeparator))
	return "^" + regexp.QuoteMeta(filepath.Clean(media.TempDir())) + "(?:" + sep + "|$)"
}

// Close 释放 agent 持有的资源（会话存储等）。
// 后台 exec 会话由 SessionManager 的进程级看护与 30 分钟清理策略管理，
// 不再有独立的后台任务管理器。
func (a *AgentInstance) Close() error {
	var firstErr error
	if a.Sessions != nil {
		if err := a.Sessions.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// initSessionStore 创建会话持久化后端。
//
// T-11/CHA-101：会话持久化统一为 JSONL（JSONLBackend），**不再回退**到旧版
// “整文件 JSON 重写”的 SessionManager —— 两套持久化格式并行会让重启后的
// 会话/任务状态出现分歧与丢失。JSONL 初始化或旧数据迁移失败时直接返回错误，
// 由调用方 fail-fast 并给出可操作提示，而不是静默换用另一套存储。
func initSessionStore(dir string) (session.SessionStore, error) {
	store, err := memory.NewJSONLStore(dir)
	if err != nil {
		return nil, fmt.Errorf("创建 JSONL 会话存储失败（目录 %s）: %w", dir, err)
	}

	n, merr := memory.MigrateFromJSON(context.Background(), dir, store)
	if merr != nil {
		store.Close()
		return nil, fmt.Errorf("旧版 JSON 会话迁移失败（目录 %s）: %w", dir, merr)
	}
	if n > 0 {
		logger.InfoCF("agent", "Memory migrated to JSONL", map[string]any{"sessions_migrated": n})
	}

	return session.NewJSONLBackend(store), nil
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
