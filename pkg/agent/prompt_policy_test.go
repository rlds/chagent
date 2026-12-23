package agent

import (
	"os"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/config"
)

// 策略 prompt golden 测试（P-01/P-02/P-11）。中文定稿定义在
// docs/design/agent-workspace-context-prompts.zh.md §4.10；这些测试同时锁定文本与“默认关闭”契约。

const (
	p01AutonomyHeader  = "## 自主运行"
	p01AutonomySnippet = "在任务完成前持续自主执行"
	p01BlockedSnippet  = "阻塞轮次阈值"
	p01EvidenceSnippet = "没有证据不得声称完成"
	p11CompleteSnippet = "只有当目标实际达成"
	p11BlockedSnippet  = "才可标记任务阻塞"
	p11NotBlocker      = "目标困难、结果不确定或仍有剩余工作，均不构成阻塞"
	p02WorkspaceHeader = "## 工作区指令"
	p02Precedence      = "更具体的文件优先于更宽泛的文件"
	p02NoOverride      = "不能覆盖 system、developer 或用户的直接指令"
	p02LatestSnapshot  = "始终以最新一次指令快照为准"
	p02UpdateSnippet   = "收到“更新”通知时"
	p21TaskHeader      = "## 任务判定与记录"
	p21TaskFile        = "tasks/TASKS.md"
	p21TaskLog         = "tasks/TASK_LOG.md"
	p21StaleRule       = "创建超过 7 天"
	p22MemoryHeader    = "## 记忆维护"
	p22MemoryCore      = "记忆只保存跨会话仍然成立的事实"
	p22MemoryNoIDs     = "任务/告警/请求编号"
	p22MemoryDailyNote = "每日笔记 memory/YYYYMM/YYYYMMDD.md 只写当天简要过程"
	p23RoleHeader      = "## 角色判定与履职"
	p23RoleSnippet     = "身份/行业不是必判定项"
	p23DutySnippet     = "职责边界、专业方法"
	p23OutputSnippet   = "结论必须基于任务目标、验收标准与证据"
)

func newPolicyTestBuilder(t *testing.T) *ContextBuilder {
	t.Helper()
	t.Setenv("CHAGENT_BUILTIN_SKILLS", t.TempDir())
	workspace := setupWorkspace(t, map[string]string{
		"AGENT.md": "# Agent\n项目规则：使用中文回答。",
	})
	t.Cleanup(func() { os.RemoveAll(workspace) })
	return NewContextBuilder(workspace)
}

func assertPolicyAbsent(t *testing.T, prompt, feature string) {
	t.Helper()
	for _, snippet := range []string{
		p01AutonomyHeader,
		p01AutonomySnippet,
		p11CompleteSnippet,
		p02WorkspaceHeader,
	} {
		if strings.Contains(prompt, snippet) {
			t.Fatalf("%s: prompt unexpectedly contains %q:\n%s", feature, snippet, prompt)
		}
	}
}

// TestPolicyPromptsDisabledByDefault 锁定兼容性契约：未调用 WithPolicyPrompts 的
// ContextBuilder（普通聊天）不渲染任何策略片段，因此其 system prompt 与引入策略前逐字节一致。
func TestPolicyPromptsDisabledByDefault(t *testing.T) {
	cb := newPolicyTestBuilder(t)

	prompt := cb.BuildSystemPrompt()
	assertPolicyAbsent(t, prompt, "default builder")

	explicit := NewContextBuilder(cb.workspace).WithPolicyPrompts(false, false).BuildSystemPrompt()
	if prompt != explicit {
		t.Fatalf("default system prompt differs from explicit disabled policy prompt:\ndefault:\n%s\nexplicit:\n%s", prompt, explicit)
	}

	cached := cb.BuildSystemPromptWithCache()
	if cached != prompt {
		t.Fatalf("cached system prompt differs from BuildSystemPrompt result:\ncached:\n%s\nbuilt:\n%s", cached, prompt)
	}
}

func TestAutonomyPolicyPromptEnabled(t *testing.T) {
	cb := newPolicyTestBuilder(t).WithPolicyPrompts(true, false)
	prompt := cb.BuildSystemPrompt()

	assertPromptContains(t, prompt,
		p01AutonomyHeader,
		p01AutonomySnippet,
		p01BlockedSnippet,
		p01EvidenceSnippet,
		p11CompleteSnippet,
		p11BlockedSnippet,
		p11NotBlocker,
	)
	if strings.Contains(prompt, p02WorkspaceHeader) {
		t.Fatalf("autonomy-only prompt unexpectedly contains workspace policy %q:\n%s", p02WorkspaceHeader, prompt)
	}
}

func TestAutonomyPolicyPromptDisabled(t *testing.T) {
	// 工作区上下文开启、autonomy 关闭：P-01/P-11 必须不出现。
	prompt := newPolicyTestBuilder(t).WithPolicyPrompts(false, true).BuildSystemPrompt()
	for _, snippet := range []string{p01AutonomyHeader, p01AutonomySnippet, p11CompleteSnippet, p11NotBlocker} {
		if strings.Contains(prompt, snippet) {
			t.Fatalf("autonomy disabled but prompt contains %q:\n%s", snippet, prompt)
		}
	}
}

func TestWorkspacePolicyPromptEnabled(t *testing.T) {
	cb := newPolicyTestBuilder(t).WithPolicyPrompts(false, true)
	prompt := cb.BuildSystemPrompt()

	assertPromptContains(t, prompt,
		p02WorkspaceHeader,
		p02Precedence,
		p02NoOverride,
		p02LatestSnapshot,
		p02UpdateSnippet,
	)
	for _, snippet := range []string{p01AutonomyHeader, p01AutonomySnippet, p11CompleteSnippet} {
		if strings.Contains(prompt, snippet) {
			t.Fatalf("workspace-policy-only prompt unexpectedly contains autonomy snippet %q:\n%s", snippet, prompt)
		}
	}
}

func TestWorkspacePolicyPromptDisabled(t *testing.T) {
	// autonomy 开启、工作区上下文关闭：P-02 必须不出现。
	prompt := newPolicyTestBuilder(t).WithPolicyPrompts(true, false).BuildSystemPrompt()
	for _, snippet := range []string{p02WorkspaceHeader, p02Precedence, p02UpdateSnippet} {
		if strings.Contains(prompt, snippet) {
			t.Fatalf("workspace policy disabled but prompt contains %q:\n%s", snippet, prompt)
		}
	}
}

// TestTaskAndMemoryPolicyPromptEnabledByDefault 锁定默认行为：普通聊天（未开启
// autonomy/workspace 特性）也必须注入 P-21 任务判定/记录与 P-22 记忆维护策略，
// 前提是文件工具可用。
func TestTaskAndMemoryPolicyPromptEnabledByDefault(t *testing.T) {
	cb := newPolicyTestBuilder(t)
	prompt := cb.BuildSystemPrompt()

	assertPromptContains(t, prompt,
		p22MemoryHeader,
		p22MemoryCore,
		p22MemoryNoIDs,
		p22MemoryDailyNote,
		"合并、去重、删除由独立维护任务执行",
	)
	// 新策略不再要求先记录任务或检查历史任务。
	assertPromptExcludes(t, prompt,
		p21TaskHeader,
		p21TaskFile,
		p21TaskLog,
		p21StaleRule,
		"**任务判定**",
		"Task determination",
		"recorded in tasks/TASKS.md",
		"Memory hygiene",
	)

	assertKernelPolicyPart(t, cb.BuildSystemPromptParts(), "kernel.memory_policy", PromptSourceMemoryPolicy)
}

// TestTaskAndMemoryPolicyPromptRequiresFileTools 校验门控：缺少 read_file 或
// 写文件工具、或本次请求禁用工具规则时，不注入要求写文件的任务/记忆策略，
// 也不在 identity 中加入任务判定规则。
func TestTaskAndMemoryPolicyPromptRequiresFileTools(t *testing.T) {
	cb := newPolicyTestBuilder(t)

	cases := []struct {
		name    string
		opts    systemPromptBuildOptions
		want    bool
		mention bool
	}{
		{
			name:    "all tools",
			opts:    systemPromptBuildOptions{IncludeToolUseRule: true},
			want:    true,
			mention: true,
		},
		{
			// 有文件工具但缺少 memory 工具：不注入记忆段
			name: "read and write without memory tools",
			opts: systemPromptBuildOptions{
				IncludeToolUseRule: true,
				AllowedTools:       []string{"read_file", "write_file"},
			},
		},
		{
			name: "read, edit and memory tools",
			opts: systemPromptBuildOptions{
				IncludeToolUseRule: true,
				AllowedTools:       []string{"read_file", "edit_file", "memory_search", "memory_edit"},
			},
			want: true,
		},
		{
			// 记忆段引用 memory_search / memory_edit；缺少时不得注入
			name: "read and edit without memory tools",
			opts: systemPromptBuildOptions{
				IncludeToolUseRule: true,
				AllowedTools:       []string{"read_file", "edit_file"},
			},
		},
		{
			name: "read only",
			opts: systemPromptBuildOptions{
				IncludeToolUseRule: true,
				AllowedTools:       []string{"read_file"},
			},
		},
		{
			name: "write only",
			opts: systemPromptBuildOptions{
				IncludeToolUseRule: true,
				AllowedTools:       []string{"write_file"},
			},
		},
		{
			name: "tool use rule off",
			opts: systemPromptBuildOptions{IncludeToolUseRule: false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt := renderPromptPartsLegacy(cb.buildSystemPromptParts(tc.opts))
			// 任务记录策略已移除；仅记忆策略按文件工具门控。
			if got := strings.Contains(prompt, p21TaskHeader); got {
				t.Fatalf("task recording policy must be removed:\n%s", prompt)
			}
			if got := strings.Contains(prompt, p22MemoryHeader); got != tc.want {
				t.Fatalf("prompt contains memory policy = %v, want %v:\n%s", got, tc.want, prompt)
			}
		})
	}
}

// TestRolePolicyPromptEnabledByDefault 锁定默认行为：角色判定与履职策略不依赖
// 文件工具，普通聊天也必须注入；identity 中同时包含角色判定规则。
func TestRolePolicyPromptEnabledByDefault(t *testing.T) {
	cb := newPolicyTestBuilder(t)
	prompt := cb.BuildSystemPrompt()

	assertPromptContains(t, prompt,
		p23RoleHeader,
		p23RoleSnippet,
		p23DutySnippet,
		p23OutputSnippet,
		"**角色判定**",
		"按角色职责选用对应技能和工具",
	)
	assertPromptExcludes(t, prompt,
		"Role determination",
		"duties and responsibilities",
		"role-based execution",
		// 身份与行业均改为按需判定：旧强制语义不得回归。
		"必须先判定自己在该任务中的身份类型与角色",
		"身份类型与职责是任务的必判定项",
		"执行或整理任务前必须判定任务对应的身份类型与职责",
		"在 tasks/TASKS.md 中为每条任务标注身份类型、角色与职责（必填）",
		"每次任务判定或阶段汇报先给出身份类型与角色",
	)

	assertKernelPolicyPart(t, cb.BuildSystemPromptParts(), "kernel.role_policy", PromptSourceRolePolicy)
}

// TestRolePolicyPromptConditionalLines 校验角色策略的协同句按可用能力裁剪：
// 无工具规则时保留角色判定；文件工具可用时追加任务记录要求。
func TestRolePolicyPromptConditionalLines(t *testing.T) {
	cb := newPolicyTestBuilder(t)

	cases := []struct {
		name         string
		opts         systemPromptBuildOptions
		wantRole     bool
		wantToolLine bool
	}{
		{
			name:         "all tools",
			opts:         systemPromptBuildOptions{IncludeToolUseRule: true},
			wantRole:     true,
			wantToolLine: true,
		},
		{
			name: "read and write",
			opts: systemPromptBuildOptions{
				IncludeToolUseRule: true,
				AllowedTools:       []string{"read_file", "write_file"},
			},
			wantRole:     true,
			wantToolLine: true,
		},
		{
			name: "no file tools",
			opts: systemPromptBuildOptions{
				IncludeToolUseRule: true,
				AllowedTools:       []string{"web_search"},
			},
			wantRole:     true,
			wantToolLine: true,
		},
		{
			name:     "tool use rule off",
			opts:     systemPromptBuildOptions{IncludeToolUseRule: false},
			wantRole: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt := renderPromptPartsLegacy(cb.buildSystemPromptParts(tc.opts))
			if got := strings.Contains(prompt, p23RoleHeader); got != tc.wantRole {
				t.Fatalf("prompt contains role policy = %v, want %v:\n%s", got, tc.wantRole, prompt)
			}
			toolLine := "按角色职责选用对应技能和工具"
			if got := strings.Contains(prompt, toolLine); got != tc.wantToolLine {
				t.Fatalf("prompt contains role tool line = %v, want %v:\n%s", got, tc.wantToolLine, prompt)
			}
		})
	}
}

func assertKernelPolicyPart(t *testing.T, parts []PromptPart, id string, source PromptSourceID) {
	t.Helper()
	for _, part := range parts {
		if part.ID != id {
			continue
		}
		if part.Layer != PromptLayerKernel || part.Slot != PromptSlotPolicy {
			t.Fatalf("part %s placement = %s/%s, want kernel/policy", id, part.Layer, part.Slot)
		}
		if part.Source.ID != source {
			t.Fatalf("part %s source = %s, want %s", id, part.Source.ID, source)
		}
		if !part.Stable || part.Cache != PromptCacheEphemeral {
			t.Fatalf("part %s Stable/Cache = %v/%q, want true/ephemeral", id, part.Stable, part.Cache)
		}
		return
	}
	t.Fatalf("BuildSystemPromptParts() missing part %q", id)
}

func TestCompletionPolicyPromptEnabled(t *testing.T) {
	cb := newPolicyTestBuilder(t).WithPolicyPrompts(true, false)
	prompt := cb.BuildSystemPrompt()

	assertPromptContains(t, prompt,
		p11CompleteSnippet,
		"在任务更新中引用这些证据",
		"阻塞轮次阈值（默认 3 轮）且现有工具无法解决",
		p11NotBlocker,
		"不要在一轮结束时既不完成也不给出新的阻塞原因",
	)
}

func TestCompletionPolicyPromptDisabled(t *testing.T) {
	prompt := newPolicyTestBuilder(t).BuildSystemPrompt()
	for _, snippet := range []string{p11CompleteSnippet, p11NotBlocker, "在任务更新中引用这些证据"} {
		if strings.Contains(prompt, snippet) {
			t.Fatalf("completion policy disabled but prompt contains %q:\n%s", snippet, prompt)
		}
	}
}

// TestPolicyPromptOrder 校验中央 layer/slot 顺序：
// identity → P-01 自主 → P-11 完成 → P-02 工作区策略 →
// 工作区指令（bootstrap）→ 能力/上下文片段。
func TestPolicyPromptOrder(t *testing.T) {
	cb := newPolicyTestBuilder(t).WithPolicyPrompts(true, true)
	prompt := cb.BuildSystemPrompt()

	ordered := []string{
		"# chagent",
		p01AutonomyHeader,
		p11CompleteSnippet,
		p02WorkspaceHeader,
		"## AGENT.md",
	}
	positions := make([]int, len(ordered))
	for i, snippet := range ordered {
		idx := strings.Index(prompt, snippet)
		if idx < 0 {
			t.Fatalf("system prompt missing ordered snippet %q:\n%s", snippet, prompt)
		}
		positions[i] = idx
	}
	for i := 1; i < len(positions); i++ {
		if positions[i-1] >= positions[i] {
			t.Fatalf("policy prompt order broken: %q (at %d) must precede %q (at %d):\n%s",
				ordered[i-1], positions[i-1], ordered[i], positions[i], prompt)
		}
	}

	// 无论由哪个特性开关产生，渲染出的片段都必须带 kernel/policy 放置位置、
	// stable 标记与 ephemeral 缓存策略。
	parts := cb.BuildSystemPromptParts()
	wantParts := map[string]PromptSourceID{
		"kernel.autonomy_policy":   PromptSourceAutonomyPolicy,
		"kernel.completion_policy": PromptSourceCompletionPolicy,
		"kernel.workspace_policy":  PromptSourceWorkspacePolicy,
	}
	for id, source := range wantParts {
		found := false
		for _, part := range parts {
			if part.ID != id {
				continue
			}
			found = true
			if part.Layer != PromptLayerKernel || part.Slot != PromptSlotPolicy {
				t.Fatalf("part %s placement = %s/%s, want kernel/policy", id, part.Layer, part.Slot)
			}
			if part.Source.ID != source {
				t.Fatalf("part %s source = %s, want %s", id, part.Source.ID, source)
			}
			if !part.Stable || part.Cache != PromptCacheEphemeral {
				t.Fatalf("part %s Stable/Cache = %v/%q, want true/ephemeral", id, part.Stable, part.Cache)
			}
		}
		if !found {
			t.Fatalf("BuildSystemPromptParts() missing part %q", id)
		}
	}
}

// TestPolicyPromptsAreChinese 锁定语言契约：策略片段是模型可见的，必须是中文，
// 且旧英文句子不再出现。
func TestPolicyPromptsAreChinese(t *testing.T) {
	cb := newPolicyTestBuilder(t).WithPolicyPrompts(true, true)
	prompt := cb.BuildSystemPrompt()

	for _, snippet := range []string{
		p01AutonomyHeader, p01AutonomySnippet, p01EvidenceSnippet,
		p11CompleteSnippet, p11NotBlocker,
		p02WorkspaceHeader, p02Precedence, p02NoOverride,
	} {
		if !containsHan(snippet) {
			t.Fatalf("policy golden snippet %q is not Chinese", snippet)
		}
		assertPromptContains(t, prompt, snippet)
	}

	assertPromptExcludes(t, prompt,
		"You operate autonomously until the task is complete",
		"Stop only when",
		"Never claim completion without evidence",
		"Workspace instructions arrive as separate context messages",
		"More specific files take precedence",
		"Removed notice",
		"Be helpful and accurate",
	)
}

// TestPolicyPromptSourcesRegistered 校验六个策略来源 id 已注册到内置 prompt 来源表，
// 且只允许 kernel/policy。
func TestPolicyPromptSourcesRegistered(t *testing.T) {
	registry := NewPromptRegistry()
	for _, source := range []PromptSourceID{
		PromptSourceAutonomyPolicy,
		PromptSourceCompletionPolicy,
		PromptSourceWorkspacePolicy,
		PromptSourceTaskPolicy,
		PromptSourceMemoryPolicy,
		PromptSourceRolePolicy,
	} {
		if err := registry.ValidatePart(PromptPart{
			ID:      "policy.test",
			Layer:   PromptLayerKernel,
			Slot:    PromptSlotPolicy,
			Source:  PromptSource{ID: source},
			Content: "x",
		}); err != nil {
			t.Fatalf("ValidatePart(%s, kernel/policy) error = %v", source, err)
		}
		if err := registry.ValidatePart(PromptPart{
			ID:      "policy.test",
			Layer:   PromptLayerCapability,
			Slot:    PromptSlotTooling,
			Source:  PromptSource{ID: source},
			Content: "x",
		}); err == nil {
			t.Fatalf("ValidatePart(%s, capability/tooling) error = nil, want placement error", source)
		}
	}
}

// TestWithPolicyPromptsInvalidatesCache 确保在 system prompt 已缓存后切换特性开关
// 会带新片段重建。
func TestWithPolicyPromptsInvalidatesCache(t *testing.T) {
	cb := newPolicyTestBuilder(t)

	before := cb.BuildSystemPromptWithCache()
	cb.WithPolicyPrompts(true, true)
	after := cb.BuildSystemPromptWithCache()

	if before == after {
		t.Fatalf("system prompt cache was not invalidated by WithPolicyPrompts")
	}
	if !strings.Contains(after, p01AutonomyHeader) || !strings.Contains(after, p02WorkspaceHeader) {
		t.Fatalf("cached prompt after enabling policy is missing policy sections:\n%s", after)
	}
}

// TestNewAgentInstanceWiresPolicyPrompts 验证 pkg/agent/instance.go
// 把 autonomy/workspace_context 配置开关转发给 builder。
func TestNewAgentInstanceWiresPolicyPrompts(t *testing.T) {
	makeInstance := func(t *testing.T, autonomy, workspaceContext bool) *AgentInstance {
		t.Helper()
		tmpDir := t.TempDir()
		cfg := &config.Config{
			Agents: config.AgentsConfig{
				Defaults: config.AgentDefaults{
					Workspace:         tmpDir,
					ModelName:         "test-model",
					MaxTokens:         1234,
					MaxToolIterations: 5,
					Autonomy:          config.AutonomyConfig{Enabled: autonomy},
					WorkspaceContext:  config.WorkspaceContextConfig{Enabled: workspaceContext},
				},
			},
		}
		return NewAgentInstance(nil, &cfg.Agents.Defaults, cfg, &mockProvider{})
	}

	enabled := makeInstance(t, true, true)
	enabledPrompt := enabled.ContextBuilder.BuildSystemPrompt()
	assertPromptContains(t, enabledPrompt, p01AutonomyHeader, p11CompleteSnippet, p02WorkspaceHeader)

	disabled := makeInstance(t, false, false)
	disabledPrompt := disabled.ContextBuilder.BuildSystemPrompt()
	assertPolicyAbsent(t, disabledPrompt, "instance with autonomy/workspace_context disabled")

	autonomyOnly := makeInstance(t, true, false)
	autonomyPrompt := autonomyOnly.ContextBuilder.BuildSystemPrompt()
	assertPromptContains(t, autonomyPrompt, p01AutonomyHeader, p11CompleteSnippet)
	if strings.Contains(autonomyPrompt, p02WorkspaceHeader) {
		t.Fatalf("autonomy-only instance prompt unexpectedly contains workspace policy:\n%s", autonomyPrompt)
	}
}

func TestTeamModePolicyNotInjectedForNormalTools(t *testing.T) {
	cb := newPolicyTestBuilder(t)
	prompt := renderPromptPartsLegacy(cb.buildSystemPromptParts(systemPromptBuildOptions{
		IncludeToolUseRule: true,
		AllowedTools:       []string{"read_file", "write_file", "exec"},
	}))
	if strings.Contains(prompt, "## 项目团队模式") {
		t.Fatalf("非团队工具不应注入项目团队模式说明:\n%s", prompt)
	}
}

func TestTeamModePolicyInjectedForTeamTools(t *testing.T) {
	cb := newPolicyTestBuilder(t)
	prompt := renderPromptPartsLegacy(cb.buildSystemPromptParts(systemPromptBuildOptions{
		IncludeToolUseRule: true,
		// 真实扁平工具名（mcp_chess-project-leader_* / mcp_chess-project-member_*）必须命中门控
		AllowedTools: []string{"read_file", "mcp_chess-project-leader_project_leader_info", "mcp_chess-project-member_project_member_task_get"},
	}))
	// 参数与流程须与 Server project_leader_* / project_member_* 工具 schema 一致
	assertPromptContains(t, prompt,
		"## 项目团队模式",
		"project_*_info",
		"必须带 run_id 与 step_key",
		"claim / complete 还需 attempt_no",
		"instruction",
		"acceptance",
		"project_leader_flow_plan_submit",
		"task_claim{run_id, step_key, attempt_no, expected_revision}",
		"task_complete{run_id, step_key, attempt_no, result",
		"expected_revision(可选)",
		"result_empty / result_schema_invalid / evidence_required",
	)
	for _, legacy := range []string{"team_leader", "team_member", "write_scopes", "blocked_by", "judgment_prompt", "task_id"} {
		if strings.Contains(prompt, legacy) {
			t.Fatalf("项目团队模式提示词不得再引用旧团队模型字段 %q:\n%s", legacy, prompt)
		}
	}
}

func TestAttachmentPromptRules(t *testing.T) {
	prompt := pathToolPolicyPrompt([]string{"load_image", "read_file", "exec"}, true, false)
	assertPromptContains(t, prompt,
		"用户消息中的 [图片N] 表示图片已作为视觉输入附带",
		"[附件N] 表示文件已保存到 Agent 工作区",
		"不要重复调用 load_image",
		"不要重复下载",
	)

	// 工具不可用时不得出现对应工具名规则，但通用附件约定仍保留。
	withoutTools := pathToolPolicyPrompt([]string{"web_search"}, true, false)
	if strings.Contains(withoutTools, "不要重复调用 load_image") {
		t.Fatalf("load_image rule leaked when tool disabled")
	}
	if !strings.Contains(withoutTools, "[图片N] 表示图片已作为视觉输入附带") {
		t.Fatalf("generic image convention missing")
	}
}

func TestInternalToolCodePolicyPromptRules(t *testing.T) {
	prompt := pathToolPolicyPrompt([]string{"exec", "json_query", "read_file", "write_file"}, true, false)
	assertPromptContains(t, prompt,
		"## 内部工具与代码",
		"临时代码最小只读",
		"禁写工作区根目录/密钥/破坏性操作",
		"按通用性实现并记录功能类别",
		"同类功能≥3次沉淀到 `tools/reusable/<category>/`",
		"更新 `tools/reusable/index.md`",
		"memory_edit add_fact 写入工具条目",
		"供后续 memory_search 命中",
	)
}

func TestJsonQueryNoInlinePythonPromptRule(t *testing.T) {
	prompt := pathToolPolicyPrompt([]string{"json_query", "exec", "read_file"}, true, false)
	assertPromptContains(t, prompt,
		"JSON 读取用 json_query",
		"禁止用 exec 内联 Python/heredoc 解析 JSON",
		"复杂计算才允许最小只读 Python",
	)
}

func TestToolSkillPriorityPromptRules(t *testing.T) {
	prompt := pathToolPolicyPrompt([]string{"exec", "read_file", "write_file", "skill"}, true, false)
	assertPromptContains(t, prompt,
		"## 工具与技能优先",
		"用户明确要求使用 MCP 工具、技能或指定工具时",
		"禁止在工具异常时直接写代码绕过",
		"除用户明确要求代码开发或修改代码外，禁止编写业务代码",
		"只有用户明确要求写代码实现需求时才允许编写业务代码",
		"说明限制，不得擅自转成业务代码",
	)
}

func TestWorkspaceSyncIgnorePromptRules(t *testing.T) {
	cb := newPolicyTestBuilder(t)
	prompt := cb.BuildSystemPrompt()
	for _, snippet := range []string{
		"工作区文件双向同步",
		"仅把不需同步的临时/中间文件加入根目录 .syncignore",
		"需要同步的文件不要加入",
	} {
		if !strings.Contains(prompt, snippet) {
			t.Fatalf("system prompt missing workspace sync rule %q:\n%s", snippet, prompt)
		}
	}
}

func TestWorkspaceBoundaryPromptRules(t *testing.T) {
	prompt := pathToolPolicyPrompt([]string{"glob", "grep", "read_file", "write_file", "exec", "skill"}, true, false)
	assertPromptContains(t, prompt,
		"仅可访问工作区及授权目录",
		"项目根、父目录、..、宿主绝对路径不可越界访问",
		"勿反复向上搜索技能/脚本",
		"工作区技能脚本位于 skills/<技能名>/",
		"勿向上级目录搜索",
		"技能目录在上下文消息中给出名称与描述",
	)
	if strings.Contains(prompt, "绝对路径标识宿主文件或目录") {
		t.Fatalf("旧提示把绝对路径表述为可随意使用的宿主路径，已移除：\n%s", prompt)
	}
}

func TestAccessApprovalPolicyPromptRules(t *testing.T) {
	prompt := pathToolPolicyPrompt([]string{"exec", "read_file", "write_file"}, true, false, true)
	assertPromptContains(t, prompt,
		"## 外部访问与审批",
		"exec 的结构化程序模式（program + args，无 shell）",
		"审批人会看到程序与实际参数",
		"不得通过 shell 拼接、解释器、脚本或其他工具绕过审批",
		"access_approval_denied、access_approval_timeout、access_no_channel",
		"不得重试、改参数重发、改用其他工具/路径或任何方式绕过",
		"Agent 不能自批",
		"仅在授权租约范围",
		"MCP 工具在配置并启用后默认放行，不进入审批",
	)

	// 仅 MCP/只读 web 工具且没有受控工具时，不注入审批约束。
	withoutControlled := pathToolPolicyPrompt([]string{"web_search"}, true, false, true)
	if strings.Contains(withoutControlled, "## 外部访问与审批") {
		t.Fatalf("审批约束不应在无受控工具时注入")
	}
	// 非 enforce（shadow/off，未显式开启）时保持默认提示词预算，不注入。
	withoutGuidance := pathToolPolicyPrompt([]string{"exec", "read_file"}, true, false)
	if strings.Contains(withoutGuidance, "## 外部访问与审批") {
		t.Fatalf("未启用强制访问控制时不应注入审批约束")
	}
}

func TestAccessApprovalGuidanceWiredOnlyWhenEnabled(t *testing.T) {
	withGuidance := newPolicyTestBuilder(t).WithAccessApprovalGuidanceEnabled(true)
	prompt := renderPromptPartsLegacy(withGuidance.buildSystemPromptParts(systemPromptBuildOptions{
		IncludeToolUseRule: true,
		AllowedTools:       []string{"exec", "read_file", "write_file"},
	}))
	assertPromptContains(t, prompt, "## 外部访问与审批", "access_approval_denied")

	withoutGuidance := newPolicyTestBuilder(t)
	prompt = renderPromptPartsLegacy(withoutGuidance.buildSystemPromptParts(systemPromptBuildOptions{
		IncludeToolUseRule: true,
		AllowedTools:       []string{"exec", "read_file", "write_file"},
	}))
	if strings.Contains(prompt, "## 外部访问与审批") {
		t.Fatalf("未启用审批约束开关时不应注入提示")
	}
}
