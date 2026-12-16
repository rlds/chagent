// Package skills 实现 MCP Skills 扩展（io.modelcontextprotocol/skills，Beta，
// SEP-2640）的 chagent 客户端（T31-032）。
//
// 扩展只定义“通过 MCP Resources 传输 Agent Skills”的绑定：skills/list、
// skills/get、resources/read（可选 resources/directory/read）。技能格式沿用
// Agent Skills（SKILL.md + YAML frontmatter + 附件），本包只做发现、读取、
// 完整性校验、审计/审批与本地技能合并，不写工作区、不新建技能库。
//
// go-sdk v1.9.1 尚未内置该扩展，但提供了公开的自定义方法通道
// （mcp.AddSendingCustomMethod / mcp.CallCustomMethod），本包据此实现，
// 未使用 mock 或私有 API。
package skills

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ExtensionName 是 Skills 扩展标识（契约 §1）。
const ExtensionName = "io.modelcontextprotocol/skills"

// 扩展方法名（契约 §3）。
const (
	MethodSkillsList             = "skills/list"
	MethodSkillsGet              = "skills/get"
	MethodResourcesDirectoryRead = "resources/directory/read"
)

// 扩展规范固定的每技能上限。
const (
	// MaxSkillResources 是单个技能允许的最大文件数（SKILL.md 计入）。
	MaxSkillResources = 512
	// MaxSkillTotalBytes 是单个技能允许的最大总字节数（16 MiB）。
	MaxSkillTotalBytes int64 = 16 * 1024 * 1024
)

// SkillResource 描述技能目录中的一个文件及其内容摘要。
type SkillResource struct {
	// URI 是文件资源 URI（skill://<skill-path>/<file-path>）。
	URI string `json:"uri"`
	// Digest 是文件原始字节的 SHA-256，格式 "sha256:<64 位小写 hex>"。
	Digest string `json:"digest"`
	// Size 是文件原始字节数。
	Size int64 `json:"size"`
}

// SkillResources 表示技能的完整文件清单：Resource 数组，或字符串 "dynamic"
// （内容动态生成、无法发布稳定摘要）。
type SkillResources struct {
	// Dynamic 为真表示服务端把 resources 声明为 "dynamic"。
	Dynamic bool
	// Entries 是静态清单（Dynamic=false 时有效）。
	Entries []SkillResource
	// present 区分 "未提供" 与 "提供为空数组"；缺失清单的技能不可加载。
	present bool
}

// Present 报告服务端是否提供了 resources 字段（数组或 "dynamic"）。
func (r SkillResources) Present() bool { return r.present }

// UnmarshalJSON 解析 resources 字段，容忍 null（视为未提供）并校验取值形态。
func (r *SkillResources) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*r = SkillResources{}
		return nil
	}
	if trimmed[0] == '[' {
		var entries []SkillResource
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return fmt.Errorf("resources 数组解析失败: %w", err)
		}
		*r = SkillResources{Dynamic: false, Entries: entries, present: true}
		return nil
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err == nil {
		if value != "dynamic" {
			return fmt.Errorf("resources 字符串取值必须是 %q，实际为 %q", "dynamic", value)
		}
		*r = SkillResources{Dynamic: true, present: true}
		return nil
	}
	return errors.New(`resources 必须是文件数组或字符串 "dynamic"`)
}

// MarshalJSON 按扩展规范输出 resources。
func (r SkillResources) MarshalJSON() ([]byte, error) {
	if r.Dynamic {
		return []byte(`"dynamic"`), nil
	}
	if r.Entries == nil {
		return []byte("null"), nil
	}
	return json.Marshal(r.Entries)
}

// Frontmatter 是 SKILL.md 的 YAML frontmatter，按 JSON 对象原样保留全部字段。
// name/description 被提取为便捷字段，其余字段保留在 Fields 中。
type Frontmatter struct {
	Name        string
	Description string
	Fields      map[string]any
}

// UnmarshalJSON 解析 frontmatter 并保留所有字段。
func (f *Frontmatter) UnmarshalJSON(data []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("frontmatter 必须是 JSON 对象: %w", err)
	}
	if raw == nil {
		raw = map[string]any{}
	}
	f.Fields = raw
	f.Name, _ = raw["name"].(string)
	f.Description, _ = raw["description"].(string)
	return nil
}

// MarshalJSON 原样输出 frontmatter 字段。
func (f Frontmatter) MarshalJSON() ([]byte, error) {
	if f.Fields != nil {
		return json.Marshal(f.Fields)
	}
	fields := make(map[string]any, 2)
	if f.Name != "" {
		fields["name"] = f.Name
	}
	if f.Description != "" {
		fields["description"] = f.Description
	}
	return json.Marshal(fields)
}

// SkillEntry 是 skills/list 与 skills/get 返回的单技能条目（契约 §3）。
type SkillEntry struct {
	// URI 是 SKILL.md 的资源 URI，可经 resources/read 读取。
	URI string `json:"uri"`
	// Frontmatter 是 SKILL.md 的 YAML frontmatter，原样渲染为 JSON 对象。
	Frontmatter Frontmatter `json:"frontmatter"`
	// Resources 是该技能的完整文件清单（数组或 "dynamic"）。
	Resources SkillResources `json:"resources"`
	// Meta 是扩展保留的 _meta（可选）。
	Meta map[string]any `json:"_meta,omitempty"`
}

// ListSkillsParams 是 skills/list 的请求参数（分页）。
type ListSkillsParams struct {
	sdkmcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

// ListSkillsResult 是 skills/list 的结果。
type ListSkillsResult struct {
	sdkmcp.ResultBase
	// ResultType 按 2026-07-28 要求为 "complete"。
	ResultType string       `json:"resultType,omitempty"`
	Skills     []SkillEntry `json:"skills"`
	NextCursor string       `json:"nextCursor,omitempty"`
	// TTLMs/cacheScope 是目录的缓存提示（CacheableResult）。
	TTLMs      int    `json:"ttlMs,omitempty"`
	CacheScope string `json:"cacheScope,omitempty"`
}

// GetSkillParams 是 skills/get 的请求参数。
type GetSkillParams struct {
	sdkmcp.ParamsBase
	URI string `json:"uri"`
}

// GetSkillResult 是 skills/get 的结果：单技能条目包装在 skill 字段中。
type GetSkillResult struct {
	sdkmcp.ResultBase
	ResultType string      `json:"resultType,omitempty"`
	Skill      *SkillEntry `json:"skill,omitempty"`
	TTLMs      int         `json:"ttlMs,omitempty"`
	CacheScope string      `json:"cacheScope,omitempty"`
}

// ReadDirectoryParams 是可选方法 resources/directory/read 的请求参数。
type ReadDirectoryParams struct {
	sdkmcp.ParamsBase
	URI    string `json:"uri"`
	Cursor string `json:"cursor,omitempty"`
}

// ReadDirectoryResult 是 resources/directory/read 的结果。
type ReadDirectoryResult struct {
	sdkmcp.ResultBase
	ResultType string             `json:"resultType,omitempty"`
	Resources  []*sdkmcp.Resource `json:"resources"`
	NextCursor string             `json:"nextCursor,omitempty"`
	TTLMs      int                `json:"ttlMs,omitempty"`
	CacheScope string             `json:"cacheScope,omitempty"`
}

var sha256DigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// SkillPath 从 SKILL.md 的 URI 中去掉 scheme 与 "/SKILL.md" 后缀，返回技能路径。
func (e SkillEntry) SkillPath() string {
	path := strings.TrimSpace(e.URI)
	if idx := strings.Index(path, "://"); idx >= 0 {
		path = path[idx+3:]
	}
	path = strings.TrimSuffix(path, "/SKILL.md")
	return strings.TrimSuffix(path, "/")
}

// SkillName 返回技能名：优先 frontmatter.name，缺失时取技能路径末段。
func (e SkillEntry) SkillName() string {
	if name := strings.TrimSpace(e.Frontmatter.Name); name != "" {
		return name
	}
	path := e.SkillPath()
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		return path[idx+1:]
	}
	return path
}

// Validate 校验条目是否符合扩展的最小契约（可加载性）。
// 不符合的条目会被跳过并记入审计，而不是让整次 list 失败。
func (e SkillEntry) Validate() error {
	uri := strings.TrimSpace(e.URI)
	if uri == "" {
		return errors.New("技能缺少 uri")
	}
	if !strings.HasSuffix(uri, "/SKILL.md") {
		return fmt.Errorf("技能 uri %q 必须以 /SKILL.md 结尾", uri)
	}
	name := strings.TrimSpace(e.Frontmatter.Name)
	if name == "" {
		return fmt.Errorf("技能 %q 的 frontmatter 缺少 name", uri)
	}
	path := e.SkillPath()
	finalSegment := path
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		finalSegment = path[idx+1:]
	}
	if finalSegment != name {
		return fmt.Errorf("技能 %q 的路径末段 %q 与 frontmatter.name %q 不一致", uri, finalSegment, name)
	}
	if !e.Resources.Present() {
		return fmt.Errorf("技能 %q 缺少 resources 清单", uri)
	}
	if e.Resources.Dynamic {
		// 动态技能无法做内容绑定；允许列出，加载时按策略拒绝。
		return nil
	}
	if len(e.Resources.Entries) == 0 {
		return fmt.Errorf("技能 %q 的 resources 为空", uri)
	}
	if len(e.Resources.Entries) > MaxSkillResources {
		return fmt.Errorf("技能 %q 的文件数 %d 超过上限 %d", uri, len(e.Resources.Entries), MaxSkillResources)
	}
	var total int64
	hasSkillMD := false
	for _, resource := range e.Resources.Entries {
		if !sha256DigestPattern.MatchString(resource.Digest) {
			return fmt.Errorf("技能 %q 的文件 %q digest 非法: %q", uri, resource.URI, resource.Digest)
		}
		if resource.Size < 0 {
			return fmt.Errorf("技能 %q 的文件 %q size 非法: %d", uri, resource.URI, resource.Size)
		}
		total += resource.Size
		if resource.URI == uri {
			hasSkillMD = true
		}
	}
	if total > MaxSkillTotalBytes {
		return fmt.Errorf("技能 %q 总大小 %d 超过上限 %d", uri, total, MaxSkillTotalBytes)
	}
	if !hasSkillMD {
		return fmt.Errorf("技能 %q 的 resources 未包含 SKILL.md 自身", uri)
	}
	return nil
}

// Resource 按 URI 在清单中查找文件；未找到或清单为动态时返回 false。
func (e SkillEntry) Resource(uri string) (SkillResource, bool) {
	if e.Resources.Dynamic {
		return SkillResource{}, false
	}
	for _, resource := range e.Resources.Entries {
		if resource.URI == uri {
			return resource, true
		}
	}
	return SkillResource{}, false
}

// VerifyBytes 校验 data 的长度与 SHA-256 是否与清单条目一致。
func VerifyBytes(data []byte, resource SkillResource) error {
	if int64(len(data)) != resource.Size {
		return fmt.Errorf("文件 %q 大小不一致：清单 %d 字节，实际 %d 字节", resource.URI, resource.Size, len(data))
	}
	sum := sha256.Sum256(data)
	actual := "sha256:" + hex.EncodeToString(sum[:])
	if !strings.EqualFold(actual, resource.Digest) {
		return fmt.Errorf("文件 %q digest 不一致：清单 %s，实际 %s", resource.URI, resource.Digest, actual)
	}
	return nil
}

// DigestBytes 返回字节内容的扩展规范 digest（sha256:<hex>）。
func DigestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Declared 报告 server/discover 的能力声明中是否包含 Skills 扩展。
func Declared(initResult *sdkmcp.InitializeResult) bool {
	if initResult == nil || initResult.Capabilities == nil {
		return false
	}
	_, ok := initResult.Capabilities.Extensions[ExtensionName]
	return ok
}

// DirectoryReadDeclared 报告扩展是否声明了 directoryRead=true。
func DirectoryReadDeclared(initResult *sdkmcp.InitializeResult) bool {
	if initResult == nil || initResult.Capabilities == nil {
		return false
	}
	settings, ok := initResult.Capabilities.Extensions[ExtensionName].(map[string]any)
	if !ok {
		return false
	}
	enabled, _ := settings["directoryRead"].(bool)
	return enabled
}

// ResourcesCapabilityDeclared 报告是否声明了扩展依赖的 resources 能力。
func ResourcesCapabilityDeclared(initResult *sdkmcp.InitializeResult) bool {
	return initResult != nil && initResult.Capabilities != nil && initResult.Capabilities.Resources != nil
}
