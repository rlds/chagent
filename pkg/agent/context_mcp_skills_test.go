package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/skills"
)

// contextFakeRemoteSource 是 ContextBuilder 挂载逻辑的单元测试替身；
// 真实 MCP 协议链路由 pkg/mcp/extensions/skills 的真实 SDK 测试覆盖。
type contextFakeRemoteSource struct {
	source string
	names  []skills.SkillInfo
	bodies map[string]string

	revision atomic.Uint64
}

func (f *contextFakeRemoteSource) Source() string { return f.source }

func (f *contextFakeRemoteSource) Skills() []skills.SkillInfo { return f.names }

func (f *contextFakeRemoteSource) LoadSkill(_ context.Context, name string) (string, bool) {
	body, ok := f.bodies[name]
	return body, ok
}

// CatalogRevision 模拟远端目录版本（用于验证 prompt 缓存失效）。
func (f *contextFakeRemoteSource) CatalogRevision() uint64 { return f.revision.Load() }

// TestContextBuilderAttachMCPSkillSources 验证 MCP 远端技能源的挂载、合并、
// 加载与清除：清除后技能目录必须回到纯本地状态。
func TestContextBuilderAttachMCPSkillSources(t *testing.T) {
	t.Setenv(config.EnvHome, t.TempDir())
	workspace := t.TempDir()
	skillDir := filepath.Join(workspace, "skills", "local-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("创建本地技能目录失败: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: local-skill\ndescription: 本地技能\n---\n\n# local-skill\n"),
		0o644,
	); err != nil {
		t.Fatalf("写入本地技能失败: %v", err)
	}

	cb := NewContextBuilder(workspace)
	localSummary := cb.SkillLoader().BuildSkillsSummary()
	if cb.MCPSkillSourceCount() != 0 {
		t.Fatalf("默认不应挂载远端源，实际 %d", cb.MCPSkillSourceCount())
	}
	if names := cb.ListSkillNames(); len(names) != 1 || names[0] != "local-skill" {
		t.Fatalf("默认技能目录应为纯本地，实际 %#v", names)
	}

	remote := &contextFakeRemoteSource{
		source: "mcp:chess-team",
		names: []skills.SkillInfo{{
			Name:        "chess-team:remote-skill",
			Path:        "skill://remote-skill/SKILL.md",
			Source:      "mcp:chess-team",
			Description: "远端技能",
		}},
		bodies: map[string]string{"chess-team:remote-skill": "远端技能正文"},
	}
	cb.AttachMCPSkillSources([]skills.RemoteSource{remote}, true)

	if cb.MCPSkillSourceCount() != 1 {
		t.Fatalf("挂载后远端源数量 = %d, want 1", cb.MCPSkillSourceCount())
	}
	names := cb.ListSkillNames()
	if len(names) != 2 {
		t.Fatalf("合并后技能数 = %d, want 2：%#v", len(names), names)
	}
	if names[0] != "local-skill" || names[1] != "chess-team:remote-skill" {
		t.Fatalf("默认应本地优先：%#v", names)
	}
	summary := cb.SkillLoader().BuildSkillsSummary()
	if !strings.Contains(summary, `source="mcp:chess-team"`) {
		t.Fatalf("技能摘要应标注远端来源：%s", summary)
	}
	if body, ok := cb.SkillLoader().LoadSkill("chess-team:remote-skill"); !ok || body != "远端技能正文" {
		t.Fatalf("远端技能应可加载：%q %v", body, ok)
	}

	// 开关关闭/回滚：清除远端源后必须与纯本地状态完全一致。
	cb.AttachMCPSkillSources(nil, true)
	if cb.MCPSkillSourceCount() != 0 {
		t.Fatalf("清除后远端源数量 = %d, want 0", cb.MCPSkillSourceCount())
	}
	if got := cb.SkillLoader().BuildSkillsSummary(); got != localSummary {
		t.Fatalf("清除后技能摘要应回到纯本地：\nbefore=%s\nafter=%s", localSummary, got)
	}
	if _, ok := cb.SkillLoader().LoadSkill("chess-team:remote-skill"); ok {
		t.Fatal("清除后不应再能加载远端技能")
	}

	// 远端目录变化时（system 模式的技能摘要）应使 system prompt 缓存失效。
	cb.AttachMCPSkillSources([]skills.RemoteSource{remote}, true)
	cb.WithSkillCatalogMode(config.SkillsCatalogModeSystem)
	firstPrompt := cb.BuildSystemPromptWithCache()
	remote.names = append(remote.names, skills.SkillInfo{
		Name:        "chess-team:second-skill",
		Path:        "skill://second-skill/SKILL.md",
		Source:      "mcp:chess-team",
		Description: "新增远端技能",
	})
	remote.revision.Add(1)
	secondPrompt := cb.BuildSystemPromptWithCache()
	if firstPrompt == secondPrompt {
		t.Fatal("远端技能目录变化后 system prompt 缓存应失效并重建")
	}
	if !strings.Contains(secondPrompt, "second-skill") {
		t.Fatal("重建后的 system prompt 应包含新增远端技能")
	}
}

// TestContextBuilderAttachMCPSkillSourcesNilSafe 验证 nil 接收者/空加载器不 panic。
func TestContextBuilderAttachMCPSkillSourcesNilSafe(t *testing.T) {
	var cb *ContextBuilder
	cb.AttachMCPSkillSources(nil, true)
	if cb.MCPSkillSourceCount() != 0 {
		t.Fatal("nil ContextBuilder 应返回 0")
	}
}
