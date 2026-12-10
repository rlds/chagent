package goal

import (
	"context"
	"fmt"
	"strings"

	"github.com/rlds/chagent/pkg/tools"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

// toolNameGoal 是合并后的目标工具名。
const toolNameGoal = "goal"

// goal 工具支持的 action 取值。
const (
	goalActionCreate = "create"
	goalActionGet    = "get"
	goalActionUpdate = "update"
	goalActionList   = "list"
)

// GoalTool 实现合并后的 `goal` 工具：一个入口覆盖
// create/get/update/list 四个动作。
//
// 存储（<workspace>/state/goals/*.json）、状态机、错误码与原子写
// 与旧的 create_goal/get_goal/update_goal 完全一致；旧的三工具类型
// 仍保留并委托到本实现，以保证行为不漂移。
type GoalTool struct {
	manager *Manager
}

// NewGoalTool 基于 m 返回合并后的 goal 工具。
func NewGoalTool(m *Manager) *GoalTool { return &GoalTool{manager: m} }

// Name 实现 toolshared.Tool。
func (t *GoalTool) Name() string { return toolNameGoal }

// Description 实现 toolshared.Tool。
func (t *GoalTool) Description() string {
	return "管理跨回合持久目标（长期目标；单回合小任务不用）。create 需 objective 并返回 id；get（id 可选）读取单个或列出摘要；update 需 id，可改状态/备注/证据；list 列出摘要。complete/blocked 需 note 或 evidence；blocked 仅限具体条件持续存在。"
}

// Parameters 实现 toolshared.Tool。
func (t *GoalTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"description": "create 新建；get 读取单个（省略 id 返回列表）；update 更新；list 列出摘要。",
				"enum":        []string{goalActionCreate, goalActionGet, goalActionUpdate, goalActionList},
			},
			"id": map[string]any{
				"type":        "string",
				"description": "目标 id（get/update 用）。",
			},
			"objective": map[string]any{
				"type":        "string",
				"description": "目标完成条件；create 必填。",
			},
			"note": map[string]any{
				"type":        "string",
				"description": "备注/计划摘要；update 时替换。",
			},
			"status": map[string]any{
				"type":        "string",
				"description": "update 状态：active/complete/blocked（complete 终态）。",
				"enum":        []string{StatusActive, StatusComplete, StatusBlocked},
			},
			"evidence": map[string]any{
				"type":        "array",
				"description": "追加证据（路径/命令/测试/用户确认）。",
				"items": map[string]any{
					"type": "string",
				},
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": fmt.Sprintf("列表模式返回上限（默认 %d，最大 %d）。", defaultListLimit, ListLimit),
			},
		},
		"required": []string{"action"},
	}
}

// PromptMetadata 实现 toolshared.PromptMetadataProvider。
func (t *GoalTool) PromptMetadata() toolshared.PromptMetadata { return dshPromptMetadata() }

// Execute 实现 toolshared.Tool。
func (t *GoalTool) Execute(_ context.Context, args map[string]any) *toolshared.ToolResult {
	if t == nil || t.manager == nil || t.manager.Dir() == "" {
		return managerError(toolNameGoal)
	}
	action, _, err := getStringArg(args, "action")
	if err != nil {
		return toolError(toolNameGoal, err)
	}
	switch strings.TrimSpace(action) {
	case goalActionCreate:
		return t.executeCreate(args)
	case goalActionGet:
		return t.executeGet(args)
	case goalActionUpdate:
		return t.executeUpdate(args)
	case goalActionList:
		return t.executeList(args, "goal list 失败")
	case "":
		return toolshared.ErrorResult("错误：goal 需要 action：create、get、update 或 list")
	default:
		return toolshared.ErrorResult(fmt.Sprintf(
			"错误：无效 action：%q；必须是 create、get、update 或 list", action,
		))
	}
}

// executeCreate 实现 action=create。
func (t *GoalTool) executeCreate(args map[string]any) *toolshared.ToolResult {
	objective, _, err := getStringArg(args, "objective")
	if err != nil {
		return toolError("goal create 失败", err)
	}
	note, _, err := getStringArg(args, "note")
	if err != nil {
		return toolError("goal create 失败", err)
	}
	goal, err := t.manager.Create(objective, note)
	if err != nil {
		return toolError("goal create 失败", err)
	}
	return marshalResult(goalEnvelope{Goal: toGoalView(goal)})
}

// executeGet 实现 action=get：带 id 返回单个目标，省略 id 返回列表。
func (t *GoalTool) executeGet(args map[string]any) *toolshared.ToolResult {
	id, hasID, err := getStringArg(args, "id")
	if err != nil {
		return toolError("goal get 失败", err)
	}
	if hasID && strings.TrimSpace(id) != "" {
		goal, getErr := t.manager.Get(id)
		if getErr != nil {
			return toolError("goal get 失败", getErr)
		}
		return marshalResult(goalEnvelope{Goal: toGoalView(goal)})
	}
	return t.executeList(args, "goal get 失败")
}

// executeList 实现 action=list（以及 get 省略 id 时的列表模式）。
// label 用于挂接动作相关的错误前缀。
func (t *GoalTool) executeList(args map[string]any, label string) *toolshared.ToolResult {
	limit, hasLimit, err := getIntArg(args, "limit")
	if err != nil {
		return toolError(label, err)
	}
	if !hasLimit || limit <= 0 {
		limit = defaultListLimit
	}
	if limit > ListLimit {
		limit = ListLimit
	}
	goals, skipped := t.manager.LoadAll()
	total := len(goals)
	if total > limit {
		goals = goals[:limit]
	}
	return marshalResult(goalListEnvelope{
		Goals:     Summaries(goals),
		Count:     total,
		Limit:     limit,
		Truncated: total > limit,
		Skipped:   skipped,
	})
}

// executeUpdate 实现 action=update。
func (t *GoalTool) executeUpdate(args map[string]any) *toolshared.ToolResult {
	id, _, err := getStringArg(args, "id")
	if err != nil {
		return toolError("goal update 失败", err)
	}
	if strings.TrimSpace(id) == "" {
		return toolshared.ErrorResult("错误：goal update 需要非空 id")
	}
	status, hasStatus, err := getStringArg(args, "status")
	if err != nil {
		return toolError("goal update 失败", err)
	}
	note, hasNote, err := getStringArg(args, "note")
	if err != nil {
		return toolError("goal update 失败", err)
	}
	evidence, hasEvidence, err := getStringSliceArg(args, "evidence")
	if err != nil {
		return toolError("goal update 失败", err)
	}
	if err := ValidateUpdateInput(status, note, evidence, hasStatus, hasNote, hasEvidence); err != nil {
		return toolError("goal update 参数无效", err)
	}
	goal, updateErr := t.manager.Update(id, status, note, evidence, hasStatus, hasNote, hasEvidence)
	if updateErr != nil {
		return toolError("goal update 失败", updateErr)
	}
	return marshalResult(goalEnvelope{Goal: toGoalView(goal)})
}

// RegisterMerged 注册合并后的 `goal` 工具。它替代 Register 注册的
// create_goal/get_goal/update_goal 三个旧工具；传入 nil 注册表或
// nil manager 时不做任何操作（该工具组是可选的）。
func RegisterMerged(r *tools.ToolRegistry, m *Manager) {
	if r == nil || m == nil {
		return
	}
	r.Register(NewGoalTool(m))
}
