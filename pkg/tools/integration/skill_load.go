package integrationtools

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/rlds/chagent/pkg/skills"
)

// SkillLoader 是技能工具所需的技能加载器子集。
type SkillLoader interface {
	ListSkills() []skills.SkillInfo
	LoadSkill(name string) (string, bool)
}

// ContextSkillLoader 是可选能力：远端技能审批需要工具调用上下文中的
// channel/chatID/agentID/sessionKey（WS5 access.request 路由与租约绑定）。
type ContextSkillLoader interface {
	LoadSkillContext(ctx context.Context, name string) (string, bool)
}

// SkillLoadTool 按需加载技能的完整指令（渐进式披露）。技能目录本身作为
// 上下文发布；本工具只返回所选中技能的主体内容。
type SkillLoadTool struct {
	loader SkillLoader
}

// NewSkillLoadTool 创建技能加载工具。
func NewSkillLoadTool(loader SkillLoader) *SkillLoadTool {
	return &SkillLoadTool{loader: loader}
}

func (t *SkillLoadTool) Name() string { return "skill" }

func (t *SkillLoadTool) Description() string {
	return "加载技能的完整指令。当任务点名或明显匹配会话技能目录中的技能时，在采取行动前调用。"
}

func (t *SkillLoadTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "技能目录中的准确技能名。",
			},
		},
		"required": []string{"name"},
	}
}

func (t *SkillLoadTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	name, _ := args["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return ErrorResult("错误：技能名不能为空。")
	}
	if t == nil || t.loader == nil {
		return ErrorResult("错误：技能加载器不可用。")
	}
	var (
		body string
		ok   bool
	)
	if contextual, supported := t.loader.(ContextSkillLoader); supported {
		body, ok = contextual.LoadSkillContext(ctx, name)
	} else {
		body, ok = t.loader.LoadSkill(name)
	}
	if !ok {
		return ErrorResult(fmt.Sprintf("错误：未知技能 %q，或该技能已不可用。", name))
	}
	// 工作区技能显式告知其相对位置，避免模型到父目录/项目根 glob 搜索脚本。
	locationLine := ""
	for _, info := range t.loader.ListSkills() {
		if info.Name == name && info.Source == "workspace" {
			dirName := filepath.Base(filepath.Dir(info.Path))
			if dirName != "" && dirName != "." {
				locationLine = fmt.Sprintf("技能位置：skills/%s/（工作区相对路径；脚本与附件均以此为基准）\n", dirName)
			}
			break
		}
	}
	return SilentResult("<skill_content>\n" + locationLine + escapeSkillBody(body) + "\n</skill_content>")
}

func escapeSkillBody(body string) string {
	body = strings.ReplaceAll(body, "</skill_content>", `<\\/skill_content>`)
	return body
}
