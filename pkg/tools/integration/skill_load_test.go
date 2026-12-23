package integrationtools

import (
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/skills"
)

type skillLoadFake struct {
	infos []skills.SkillInfo
	body  string
}

func (f *skillLoadFake) ListSkills() []skills.SkillInfo { return f.infos }
func (f *skillLoadFake) LoadSkill(name string) (string, bool) {
	for _, info := range f.infos {
		if info.Name == name {
			return f.body, true
		}
	}
	return "", false
}

func TestSkillLoadToolDisclosesWorkspaceRelativeLocation(t *testing.T) {
	loader := &skillLoadFake{
		infos: []skills.SkillInfo{{
			Name:   "elb-http-error-diagnose",
			Path:   "/work/agent/skills/elb-http-error-diagnose/SKILL.md",
			Source: "workspace",
		}},
		body: "运行 scripts/diagnose_http_errors.py。",
	}
	tool := NewSkillLoadTool(loader)
	result := tool.Execute(t.Context(), map[string]any{"name": "elb-http-error-diagnose"})
	if result == nil || result.IsError {
		t.Fatalf("技能加载失败：%+v", result)
	}
	for _, want := range []string{
		"<skill_content>",
		"技能位置：skills/elb-http-error-diagnose/（工作区相对路径",
		"运行 scripts/diagnose_http_errors.py。",
	} {
		if !strings.Contains(result.ForLLM, want) {
			t.Fatalf("技能结果缺少 %q：%q", want, result.ForLLM)
		}
	}
	if strings.Contains(result.ForLLM, "/work/agent") {
		t.Fatalf("不应把宿主绝对路径写入技能结果：%q", result.ForLLM)
	}
}

func TestSkillLoadToolDoesNotClaimGlobalSkillIsInWorkspace(t *testing.T) {
	loader := &skillLoadFake{
		infos: []skills.SkillInfo{{
			Name:   "global-demo",
			Path:   "/home/user/.chagent/skills/global-demo/SKILL.md",
			Source: "global",
		}},
		body: "全局技能正文",
	}
	tool := NewSkillLoadTool(loader)
	result := tool.Execute(t.Context(), map[string]any{"name": "global-demo"})
	if result == nil || result.IsError {
		t.Fatalf("技能加载失败：%+v", result)
	}
	if strings.Contains(result.ForLLM, "技能位置：") {
		t.Fatalf("全局技能不应标记为工作区相对位置：%q", result.ForLLM)
	}
}
