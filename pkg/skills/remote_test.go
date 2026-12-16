package skills

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeRemoteSource 是合并/分发逻辑的单元测试替身（不替代真实链路验收：
// 协议层由 pkg/mcp/extensions/skills 的真实 SDK 测试覆盖）。
type fakeRemoteSource struct {
	source string
	skills []SkillInfo
	bodies map[string]string

	mu        sync.Mutex
	loadCalls []string
	caller    string
	revision  uint64
}

func (f *fakeRemoteSource) Source() string { return f.source }

func (f *fakeRemoteSource) Skills() []SkillInfo { return f.skills }

func (f *fakeRemoteSource) LoadSkill(ctx context.Context, name string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loadCalls = append(f.loadCalls, name)
	f.caller = RemoteCallerFromContext(ctx)
	body, ok := f.bodies[name]
	return body, ok
}

// CatalogRevision 实现可选远端目录版本接口。
func (f *fakeRemoteSource) CatalogRevision() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revision
}

func writeSkillDir(t *testing.T, root, name, description string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建技能目录失败: %v", err)
	}
	content := "---\nname: " + name + "\ndescription: " + description + "\n---\n\n# " + name + "\n\n正文\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("写入技能失败: %v", err)
	}
}

// TestLoaderWithoutRemoteSourcesUnchanged 验证未挂载远端源时列表/摘要与引入前一致。
func TestLoaderWithoutRemoteSourcesUnchanged(t *testing.T) {
	workspace := t.TempDir()
	writeSkillDir(t, filepath.Join(workspace, "skills"), "local-a", "本地 A")
	loader := NewSkillsLoader(workspace, "", "")

	before := loader.ListSkills()
	beforeSummary := loader.BuildSkillsSummary()

	loader.SetRemoteSources(nil, true)
	if got := loader.RemoteSourceCount(); got != 0 {
		t.Fatalf("RemoteSourceCount = %d, want 0", got)
	}
	after := loader.ListSkills()
	if len(before) != len(after) {
		t.Fatalf("无远端源时技能数变化: %d -> %d", len(before), len(after))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("无远端源时技能条目变化: %#v -> %#v", before[i], after[i])
		}
	}
	if loader.BuildSkillsSummary() != beforeSummary {
		t.Fatal("无远端源时技能摘要应逐字节一致")
	}
}

// TestLoaderMergeLocalFirst 验证本地+远端合并与排序。
func TestLoaderMergeLocalFirst(t *testing.T) {
	workspace := t.TempDir()
	writeSkillDir(t, filepath.Join(workspace, "skills"), "review", "本地代码评审")
	loader := NewSkillsLoader(workspace, "", "")

	remote := &fakeRemoteSource{
		source: "mcp:chess-team",
		skills: []SkillInfo{{
			Name:        "chess-team:review",
			Path:        "skill://review/SKILL.md",
			Source:      "mcp:chess-team",
			Description: "远端代码评审",
		}},
	}
	loader.SetRemoteSources([]RemoteSource{remote}, true)

	all := loader.ListSkills()
	if len(all) != 2 {
		t.Fatalf("合并后技能数 = %d, want 2", len(all))
	}
	if all[0].Name != "review" || all[1].Name != "chess-team:review" {
		t.Fatalf("默认应本地优先：%#v", all)
	}

	summary := loader.BuildSkillsSummary()
	if !strings.Contains(summary, `name="chess-team:review"`) ||
		!strings.Contains(summary, `source="mcp:chess-team"`) {
		t.Fatalf("技能摘要应包含远端技能及来源: %s", summary)
	}

	loader.SetRemoteSources([]RemoteSource{remote}, false)
	all = loader.ListSkills()
	if all[0].Name != "chess-team:review" || all[1].Name != "review" {
		t.Fatalf("local_first=false 时远端应排前：%#v", all)
	}
}

// TestLoaderConflictKeepsPreferred 验证完全同名条目按优先级保留，不静默替换。
func TestLoaderConflictKeepsPreferred(t *testing.T) {
	workspace := t.TempDir()
	writeSkillDir(t, filepath.Join(workspace, "skills"), "shared", "本地")
	loader := NewSkillsLoader(workspace, "", "")

	remote := &fakeRemoteSource{
		source: "mcp:chess-team",
		skills: []SkillInfo{{
			Name:        "shared",
			Path:        "skill://shared/SKILL.md",
			Source:      "mcp:chess-team",
			Description: "远端",
		}},
	}
	loader.SetRemoteSources([]RemoteSource{remote}, true)
	all := loader.ListSkills()
	if len(all) != 1 {
		t.Fatalf("同名冲突应只保留一个条目，实际 %d", len(all))
	}
	if all[0].Source != "workspace" {
		t.Fatalf("冲突时应保留本地条目，实际来源 %q", all[0].Source)
	}
}

// TestLoaderLoadSkillDispatch 验证本地/远端加载分发与调用方传递。
func TestLoaderLoadSkillDispatch(t *testing.T) {
	workspace := t.TempDir()
	writeSkillDir(t, filepath.Join(workspace, "skills"), "local-a", "本地 A")
	loader := NewSkillsLoader(workspace, "", "")

	remote := &fakeRemoteSource{
		source: "mcp:chess-team",
		skills: []SkillInfo{{Name: "chess-team:remote-a", Path: "skill://remote-a/SKILL.md", Source: "mcp:chess-team"}},
		bodies: map[string]string{"chess-team:remote-a": "远端正文"},
	}
	loader.SetRemoteSources([]RemoteSource{remote}, true)
	loader.SetRemoteCaller("agent-workspace")

	if _, ok := loader.LoadSkill("local-a"); !ok {
		t.Fatal("本地技能应可加载")
	}
	body, ok := loader.LoadSkill("chess-team:remote-a")
	if !ok || body != "远端正文" {
		t.Fatalf("远端技能加载失败: %q %v", body, ok)
	}
	remote.mu.Lock()
	caller := remote.caller
	remote.mu.Unlock()
	if caller != "agent-workspace" {
		t.Fatalf("远端加载应携带调用方标识，实际 %q", caller)
	}

	if _, ok := loader.LoadSkill("chess-team:missing"); ok {
		t.Fatal("未知远端技能应返回 false")
	}
	if _, ok := loader.LoadSkill("unknown-local"); ok {
		t.Fatal("未知本地技能应返回 false")
	}
}

// TestLoaderRemoteLoadFailureFallsBackLocal 验证远端失败不影响本地加载。
func TestLoaderRemoteLoadFailureFallsBackLocal(t *testing.T) {
	workspace := t.TempDir()
	writeSkillDir(t, filepath.Join(workspace, "skills"), "local-b", "本地 B")
	loader := NewSkillsLoader(workspace, "", "")
	remote := &fakeRemoteSource{source: "mcp:chess-team", bodies: map[string]string{}}
	loader.SetRemoteSources([]RemoteSource{remote}, true)

	body, ok := loader.LoadSkill("local-b")
	if !ok || !strings.Contains(body, "# local-b") {
		t.Fatalf("远端失败时本地加载应成功: %q %v", body, ok)
	}
	if _, ok := loader.LoadSkill("chess-team:anything"); ok {
		t.Fatal("远端未命中时应返回 false")
	}
}

// TestRemoteRevision 验证来源集合变化与远端目录版本共同驱动 prompt 缓存失效。
func TestRemoteRevision(t *testing.T) {
	loader := NewSkillsLoader(t.TempDir(), "", "")
	remote := &fakeRemoteSource{source: "mcp:chess-team"}

	if got := loader.RemoteRevision(); got != 0 {
		t.Fatalf("初始 RemoteRevision = %d, want 0", got)
	}
	if !loader.SetRemoteSources([]RemoteSource{remote}, true) {
		t.Fatal("首次挂载来源应报告变化")
	}
	revisionAfterAttach := loader.RemoteRevision()
	if revisionAfterAttach == 0 {
		t.Fatal("挂载来源后 RemoteRevision 应递增")
	}
	if loader.SetRemoteSources([]RemoteSource{remote}, true) {
		t.Fatal("重复挂载同一来源不应报告变化")
	}
	if got := loader.RemoteRevision(); got != revisionAfterAttach {
		t.Fatalf("同一来源未变化时 revision 不应变化：%d -> %d", revisionAfterAttach, got)
	}

	remote.mu.Lock()
	remote.revision++
	remote.mu.Unlock()
	if got := loader.RemoteRevision(); got == revisionAfterAttach {
		t.Fatal("远端目录版本变化应反映在 RemoteRevision")
	}

	if !loader.SetRemoteSources(nil, true) {
		t.Fatal("清除来源应报告变化")
	}
}
