package skills

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestParseListSkillsResult 用官方 ext-skills 规范示例校验线格式解析。
func TestParseListSkillsResult(t *testing.T) {
	raw := `{
	  "resultType": "complete",
	  "skills": [
	    {
	      "uri": "skill://git-workflow/SKILL.md",
	      "frontmatter": {"name": "git-workflow", "description": "Git conventions"},
	      "resources": [
	        {"uri": "skill://git-workflow/SKILL.md", "digest": "sha256:b95a384300adeea2d902f7d19cd7c04b378ef58e09759107b9c7db4dcacbaa25", "size": 190}
	      ]
	    },
	    {
	      "uri": "skill://reports/daily/SKILL.md",
	      "frontmatter": {"name": "daily", "description": "Daily report", "license": "Apache-2.0"},
	      "resources": "dynamic"
	    }
	  ],
	  "ttlMs": 300000,
	  "cacheScope": "public"
	}`

	var result ListSkillsResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatalf("解析 skills/list 结果失败: %v", err)
	}
	if result.ResultType != "complete" {
		t.Fatalf("resultType = %q, want complete", result.ResultType)
	}
	if result.TTLMs != 300000 || result.CacheScope != "public" {
		t.Fatalf("ttl/cacheScope 解析错误: %d/%q", result.TTLMs, result.CacheScope)
	}
	if len(result.Skills) != 2 {
		t.Fatalf("skills 数量 = %d, want 2", len(result.Skills))
	}

	first := result.Skills[0]
	if err := first.Validate(); err != nil {
		t.Fatalf("静态技能应通过校验: %v", err)
	}
	if first.SkillName() != "git-workflow" || first.SkillPath() != "git-workflow" {
		t.Fatalf("技能名/路径解析错误: %q / %q", first.SkillName(), first.SkillPath())
	}
	if first.Frontmatter.Fields["description"] != "Git conventions" {
		t.Fatalf("frontmatter 字段未原样保留: %#v", first.Frontmatter.Fields)
	}

	second := result.Skills[1]
	if !second.Resources.Dynamic || !second.Resources.Present() {
		t.Fatalf("resources=dynamic 未正确解析: %#v", second.Resources)
	}
	if second.SkillPath() != "reports/daily" {
		t.Fatalf("嵌套技能路径 = %q, want reports/daily", second.SkillPath())
	}
	if second.Frontmatter.Fields["license"] != "Apache-2.0" {
		t.Fatalf("未知 frontmatter 字段应原样保留: %#v", second.Frontmatter.Fields)
	}
}

// TestParseGetSkillResult 校验 skills/get 的 { "skill": ... } 包装。
func TestParseGetSkillResult(t *testing.T) {
	raw := `{
	  "resultType": "complete",
	  "skill": {
	    "uri": "skill://foo/SKILL.md",
	    "frontmatter": {"name": "foo", "description": "desc"},
	    "resources": [{"uri": "skill://foo/SKILL.md", "digest": "sha256:0000000000000000000000000000000000000000000000000000000000000000", "size": 10}]
	  },
	  "ttlMs": 1000,
	  "cacheScope": "private"
	}`
	var result GetSkillResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatalf("解析 skills/get 结果失败: %v", err)
	}
	if result.Skill == nil || result.Skill.SkillName() != "foo" {
		t.Fatalf("skill 包装解析失败: %#v", result.Skill)
	}
	if result.CacheScope != "private" {
		t.Fatalf("cacheScope = %q", result.CacheScope)
	}
}

// TestResourcesInvalid 校验非法 resources 取值被拒绝（防止误把字符串当清单）。
func TestResourcesInvalid(t *testing.T) {
	cases := []string{
		`{"uri":"skill://a/SKILL.md","frontmatter":{"name":"a"},"resources":"packed"}`,
		`{"uri":"skill://a/SKILL.md","frontmatter":{"name":"a"},"resources":123}`,
	}
	for _, raw := range cases {
		var entry SkillEntry
		if err := json.Unmarshal([]byte(raw), &entry); err == nil {
			t.Fatalf("非法 resources 应报错: %s", raw)
		}
	}
}

// TestSkillEntryValidate 覆盖条目可加载性校验。
func TestSkillEntryValidate(t *testing.T) {
	validResource := SkillResource{
		URI:    "skill://good/SKILL.md",
		Digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
		Size:   10,
	}
	base := func() SkillEntry {
		return SkillEntry{
			URI:         "skill://good/SKILL.md",
			Frontmatter: Frontmatter{Name: "good", Description: "d"},
			Resources:   SkillResources{Entries: []SkillResource{validResource}, present: true},
		}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("合法条目校验失败: %v", err)
	}

	cases := map[string]func(e *SkillEntry){
		"缺少 name":         func(e *SkillEntry) { e.Frontmatter.Name = "" },
		"路径与 name 不一致":    func(e *SkillEntry) { e.Frontmatter.Name = "other" },
		"缺少 resources":    func(e *SkillEntry) { e.Resources = SkillResources{} },
		"digest 非法":       func(e *SkillEntry) { e.Resources.Entries[0].Digest = "md5:abc" },
		"resources 未含自身":  func(e *SkillEntry) { e.Resources.Entries[0].URI = "skill://good/other.md" },
		"uri 不以 SKILL.md": func(e *SkillEntry) { e.URI = "skill://good" },
	}
	for name, mutate := range cases {
		entry := base()
		mutate(&entry)
		if err := entry.Validate(); err == nil {
			t.Fatalf("%s: 期望校验失败", name)
		}
	}
}

// TestVerifyBytes 校验 size/digest 完整性检查。
func TestVerifyBytes(t *testing.T) {
	content := []byte("hello skill")
	resource := SkillResource{URI: "skill://a/SKILL.md", Digest: DigestBytes(content), Size: int64(len(content))}
	if err := VerifyBytes(content, resource); err != nil {
		t.Fatalf("合法内容应通过校验: %v", err)
	}
	if err := VerifyBytes([]byte("hello"), resource); err == nil {
		t.Fatal("长度不一致应报错")
	}
	bad := resource
	bad.Digest = "sha256:" + strings.Repeat("0", 64)
	if err := VerifyBytes(content, bad); err == nil {
		t.Fatal("digest 不一致应报错")
	}
	if got := DigestBytes(nil); got != "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("空内容 digest 计算错误: %s", got)
	}
}

// TestDeclared 校验 server/discover 能力声明解析。
func TestDeclared(t *testing.T) {
	if Declared(nil) {
		t.Fatal("nil InitializeResult 不应声明扩展")
	}
}

// TestFrontmatterMatch 校验 frontmatter 逐字段比较与差异诊断。
func TestFrontmatterMatch(t *testing.T) {
	parsed := map[string]any{
		"name":        "demo",
		"description": "描述",
		"version":     "1.0.0",
		"count":       3,
	}
	if matched, reason := frontmatterMatch(parsed, map[string]any{
		"name":        "demo",
		"description": "描述",
		"version":     "1.0.0",
		"count":       float64(3), // JSON 数字为 float64，应与 YAML int 等价
	}); !matched {
		t.Fatalf("等价 frontmatter 应匹配: %s", reason)
	}

	// 服务端多出 SKILL.md 中不存在的字段（真实 Server 夹具曾出现的缺陷）。
	matched, reason := frontmatterMatch(parsed, map[string]any{
		"name":             "demo",
		"description":      "描述",
		"version":          "1.0.0",
		"count":            float64(3),
		"require_approval": false,
	})
	if matched {
		t.Fatal("多出字段应判定不一致")
	}
	if !strings.Contains(reason, "目录多出字段 require_approval") {
		t.Fatalf("差异诊断缺少多出字段信息: %s", reason)
	}

	matched, reason = frontmatterMatch(parsed, map[string]any{
		"name":        "demo",
		"description": "被篡改",
		"version":     "1.0.0",
		"count":       float64(3),
	})
	if matched || !strings.Contains(reason, "字段 description 取值不同") {
		t.Fatalf("取值差异诊断错误: matched=%v reason=%s", matched, reason)
	}
}
