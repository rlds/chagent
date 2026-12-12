package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/memorywrite"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

const (
	memorySearchToolName = "memory_search"
	memoryEditToolName   = "memory_edit"
	memoryAddFactAction  = "add_fact"
)

// MemorySearchTool 只读检索 memory/topics 与 memory/experiences。
type MemorySearchTool struct {
	store *MemoryStore
}

func NewMemorySearchTool(store *MemoryStore) *MemorySearchTool {
	return &MemorySearchTool{store: store}
}

func (t *MemorySearchTool) Name() string { return memorySearchToolName }

func (t *MemorySearchTool) Description() string {
	return "按关键词、标签和类型检索长期记忆事实；返回标题、类型、路径、摘要。用于替代遍历全部 memory 文件。"
}

func (t *MemorySearchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string", "description": "检索关键词（可空）。"},
			"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "标签过滤。"},
			"type":  map[string]any{"type": "string", "enum": []string{"user", "feedback", "project", "reference"}, "description": "类型过滤。"},
			"limit": map[string]any{"type": "integer", "description": "最多返回条数，默认 5，最大 20。", "default": 5},
		},
	}
}

func (t *MemorySearchTool) Execute(_ context.Context, args map[string]any) *toolshared.ToolResult {
	query, _ := args["query"].(string)
	typ, _ := args["type"].(string)
	var tags []string
	if raw, ok := args["tags"].([]any); ok {
		for _, v := range raw {
			if s, ok := v.(string); ok {
				tags = append(tags, s)
			}
		}
	}
	limit := 5
	if v, ok := args["limit"].(float64); ok {
		limit = int(v)
	}
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}

	facts := t.store.Search(query, tags, typ, limit)
	if len(facts) == 0 {
		return toolshared.SilentResult("memory_search: 没有匹配的长期记忆。")
	}

	var sb strings.Builder
	for _, f := range facts {
		confidence := f.Confidence
		if strings.TrimSpace(confidence) == "" {
			confidence = "medium"
		}
		sb.WriteString(fmt.Sprintf("- [%s] %s (%s, %s)\n  path: %s\n  updated: %s\n  %s\n",
			f.Type, f.Title, f.ID, confidence, f.Path, f.UpdatedAt, firstLine(f.Content)))
		if sb.Len() > 6000 {
			sb.WriteString("[memory_search] 结果已截断；请缩小 query/tags。\n")
			break
		}
	}
	return toolshared.SilentResult(sb.String())
}

// MemoryEditTool 对 memory 目录内的 Markdown 做 section 级编辑。
// 只允许 memory/ 下的文件；写入原子化、带 revision 和密钥检查。
type MemoryEditTool struct {
	store *MemoryStore
}

func NewMemoryEditTool(store *MemoryStore) *MemoryEditTool {
	return &MemoryEditTool{store: store}
}

func (t *MemoryEditTool) Name() string { return memoryEditToolName }

func (t *MemoryEditTool) Description() string {
	return "编辑 memory 目录内的 Markdown：list/read/upsert/append/delete section；add_fact 写入一条结构化事实（自动 frontmatter、topics/experiences、异步索引）。禁止整文件覆盖，禁止 exec/python 编辑 memory。"
}

func (t *MemoryEditTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":            map[string]any{"type": "string", "enum": []string{"list_sections", "read_section", "upsert_section", "append_section", "delete_section", "add_fact"}},
			"path":              map[string]any{"type": "string", "description": "memory 目录内文件；默认 memory/MEMORY.md。"},
			"section":           map[string]any{"type": "string", "description": "标题文本（不含 #）。"},
			"content":           map[string]any{"type": "string", "description": "section 内容。"},
			"expected_revision": map[string]any{"type": "string", "description": "可选：文件 sha256（并发冲突检测）。"},
			"title":             map[string]any{"type": "string", "description": "add_fact 必填：事实标题。"},
			"type":              map[string]any{"type": "string", "enum": []string{"user", "feedback", "project", "reference"}, "description": "add_fact 类型（默认 project；reference→experiences，其余→topics）。"},
			"tags":              map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "add_fact 标签。"},
			"why":               map[string]any{"type": "string", "description": "add_fact：Why。"},
			"evidence":          map[string]any{"type": "string", "description": "add_fact：Evidence（不含密钥）。"},
		},
		"required": []string{"action"},
	}
}

func (t *MemoryEditTool) Execute(_ context.Context, args map[string]any) *toolshared.ToolResult {
	action, _ := args["action"].(string)
	// add_fact 走独立的写入路径：不读取/不依赖 path 指向的现有文件，
	// 只做校验 + 原子写 + 索引置脏（T-AUTO-03）。
	if action == memoryAddFactAction {
		return t.executeAddFact(args)
	}
	path, _ := args["path"].(string)
	if strings.TrimSpace(path) == "" {
		path = "memory/MEMORY.md"
	}
	section, _ := args["section"].(string)
	content, _ := args["content"].(string)

	resolved, err := t.resolveMemoryPath(path)
	if err != nil {
		return toolshared.ErrorResult(err.Error())
	}
	rev, _ := args["expected_revision"].(string)
	rev = strings.TrimSpace(rev)

	// 只读 action 不需要写锁：写入端使用原子 rename，读侧只会看到完整的旧/新版本。
	if action == "list_sections" || action == "read_section" {
		var current []byte
		if memorywrite.IsDailyNotePath(resolved) {
			current = []byte(memorywrite.ReadDailyParts(resolved))
		} else {
			var readErr error
			current, readErr = os.ReadFile(resolved)
			if readErr != nil && !os.IsNotExist(readErr) {
				return toolshared.ErrorResult(fmt.Sprintf("读取 memory 文件失败：%v", readErr))
			}
		}
		if rev != "" {
			if err := memorywrite.CheckRevision(current, rev); err != nil {
				t.store.editConflicts.Add(1)
				return toolshared.ErrorResult(err.Error())
			}
		}
		currentText := string(current)
		if action == "list_sections" {
			return toolshared.SilentResult(formatMemorySections(currentText))
		}
		if strings.TrimSpace(section) == "" {
			return toolshared.SilentResult(truncateMemoryText(currentText, memoryFactMax))
		}
		body, ok := readMarkdownSection(currentText, section)
		if !ok {
			return toolshared.ErrorResult(fmt.Sprintf("section %q 不存在", section))
		}
		return toolshared.SilentResult(truncateMemoryText(body, memoryFactMax))
	}

	if err := memorywrite.ValidateContent(content); err != nil {
		if memorywrite.IsSecretError(err) {
			t.store.secretRejected.Add(1)
		}
		return toolshared.ErrorResult(err.Error())
	}

	// 日报是 append-only 分片文件：支持 append_section（自动跨分片），
	// 不支持跨分片 upsert/delete 历史 section。
	if memorywrite.IsDailyNotePath(resolved) {
		switch action {
		case "append_section":
			combined := memorywrite.ReadDailyParts(resolved)
			if rev != "" {
				if err := memorywrite.CheckRevision([]byte(combined), rev); err != nil {
					t.store.editConflicts.Add(1)
					return toolshared.ErrorResult(err.Error())
				}
			}
			suffix := "\n" + content
			if strings.TrimSpace(section) != "" {
				suffix = fmt.Sprintf("\n## %s\n\n%s\n", section, strings.TrimSpace(content))
			}
			if err := memorywrite.AppendDailyWithLimit(t.store.workspace, resolved, suffix, memorywrite.DailyMaxBytes, memorywrite.Options{Backup: true}); err != nil {
				return toolshared.ErrorResult(err.Error())
			}
			t.store.editCount.Add(1)
			updated := combined + suffix
			return toolshared.SilentResult(fmt.Sprintf("memory_edit ok: action=%s path=%s section=%s old_bytes=%d new_bytes=%d revision=%s",
				action, path, section, len(combined), len(updated), memorywrite.Revision([]byte(updated))))
		case "upsert_section", "delete_section":
			return toolshared.ErrorResult("日报文件只支持 append_section 或 append_file；不支持跨分片修改/删除历史 section")
		}
	}

	// 写 action 在 workspace 级 memory 写锁内做原子读-改-写（T-CONC-01）：
	// 并发 memory_edit 同一文件时不会因为"读旧内容→分别写回"而丢更新。
	// 锁内只做 Markdown 字符串变换与整文件护栏校验，毫秒级，不做 LLM/索引重建。
	var oldBytes, newBytes int
	updated := ""
	err = memorywrite.Update(t.store.workspace, resolved, func(current []byte) ([]byte, error) {
		currentText := string(current)
		oldBytes = len(current)
		var next string
		switch action {
		case "upsert_section":
			if strings.TrimSpace(section) == "" {
				return nil, fmt.Errorf("upsert_section 需要 section")
			}
			next = upsertMarkdownSection(currentText, section, content)
		case "append_section":
			if strings.TrimSpace(section) == "" {
				next = currentText + "\n" + content
			} else {
				next = appendMarkdownSection(currentText, section, content)
			}
		case "delete_section":
			if strings.TrimSpace(section) == "" {
				return nil, fmt.Errorf("delete_section 需要 section")
			}
			next = deleteMarkdownSection(currentText, section)
		default:
			return nil, fmt.Errorf("未知 action %q", action)
		}
		updated = next
		newBytes = len(next)
		return []byte(next), nil
	}, memorywrite.Options{Backup: true, RequireRevision: rev})
	if err != nil {
		if errors.Is(err, memorywrite.ErrRevisionConflict) {
			t.store.editConflicts.Add(1)
		}
		return toolshared.ErrorResult(err.Error())
	}

	t.store.editCount.Add(1)
	// T-MEM-03：事实文件变更只置脏，索引由下一次读取路径惰性重建；
	// MEMORY.md 自身是索引，不需要因自身写入而重建。
	if t.store.isFactMemoryPath(resolved) {
		t.store.MarkIndexDirty()
	}
	return toolshared.SilentResult(fmt.Sprintf("memory_edit ok: action=%s path=%s section=%s old_bytes=%d new_bytes=%d revision=%s",
		action, path, section, oldBytes, newBytes, memorywrite.Revision([]byte(updated))))
}

// executeAddFact 结构化写入一条事实：自动生成 frontmatter，写入 topics/experiences，
// 复用 memorywrite 护栏（密钥/体积/路径/原子写/.bak），返回 fact id/path。
// 索引只置脏，不在工具调用内重建（非阻断纪律）。
func (t *MemoryEditTool) executeAddFact(args map[string]any) *toolshared.ToolResult {
	title := strings.TrimSpace(memoryStringArg(args, "title"))
	if title == "" {
		return toolshared.ErrorResult("add_fact 需要 title")
	}
	content := strings.TrimSpace(memoryStringArg(args, "content"))
	why := strings.TrimSpace(memoryStringArg(args, "why"))
	evidence := strings.TrimSpace(memoryStringArg(args, "evidence"))
	if content == "" && why == "" && evidence == "" {
		return toolshared.ErrorResult("add_fact 需要 content、why、evidence 至少一项")
	}
	typ := strings.ToLower(strings.TrimSpace(memoryStringArg(args, "type")))
	if typ == "" {
		typ = "project"
	}
	if !isMemoryFactType(typ) {
		return toolshared.ErrorResult(fmt.Sprintf("未知 type %q；可选 user/feedback/project/reference", typ))
	}
	tags := memoryStringSliceArg(args, "tags")
	slug := slugifyMemoryTitle(title)
	if slug == "" {
		slug = fmt.Sprintf("fact-%d", time.Now().UnixNano())
	}

	// 统一护栏：标题/正文/Why/Evidence 合并后做密钥与体积校验。
	if err := memorywrite.ValidateContent(strings.Join([]string{title, content, why, evidence}, "\n")); err != nil {
		if memorywrite.IsSecretError(err) {
			t.store.secretRejected.Add(1)
		}
		return toolshared.ErrorResult(err.Error())
	}

	dir := t.store.factDirForType(typ)
	t.store.addFactMu.Lock()
	reserved, resolved, factID, err := t.store.reserveFactFile(dir, slug)
	if err != nil {
		t.store.addFactMu.Unlock()
		return toolshared.ErrorResult(err.Error())
	}
	body := buildAddFactBody(addFactSpec{
		ID:       factID,
		Type:     typ,
		Title:    frontmatterSafeText(title),
		Content:  content,
		Why:      why,
		Evidence: evidence,
		Tags:     frontmatterSafeTags(tags),
		Date:     time.Now().Format("2006-01-02"),
	})
	if err := memorywrite.ValidateFileContent(resolved, body); err != nil {
		t.store.addFactMu.Unlock()
		_ = os.Remove(reserved)
		return toolshared.ErrorResult(err.Error())
	}
	if err := memorywrite.Write(t.store.workspace, resolved, body, memorywrite.Options{Backup: false}); err != nil {
		t.store.addFactMu.Unlock()
		_ = os.Remove(reserved)
		return toolshared.ErrorResult(err.Error())
	}
	t.store.addFactMu.Unlock()

	t.store.editCount.Add(1)
	t.store.MarkIndexDirty()
	return toolshared.SilentResult(fmt.Sprintf("memory_edit ok: action=%s id=%s path=%s type=%s bytes=%d revision=%s",
		memoryAddFactAction, factID, relativeMemoryPath(resolved), typ, len(body), memorywrite.Revision([]byte(body))))
}

// isFactMemoryPath 报告路径是否位于 memory/topics 或 memory/experiences。
func (ms *MemoryStore) isFactMemoryPath(resolved string) bool {
	if ms == nil || strings.TrimSpace(resolved) == "" {
		return false
	}
	clean := filepath.Clean(resolved)
	for _, dir := range []string{ms.topicsDir, ms.expDir} {
		rel, err := filepath.Rel(dir, clean)
		if err != nil {
			continue
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "." {
			return true
		}
	}
	return false
}

// factDirForType 按事实类型选择目录：reference（外部入口/案例材料）归档 experiences，
// 其余稳定事实（user/feedback/project）归档 topics。
func (ms *MemoryStore) factDirForType(typ string) string {
	if typ == "reference" {
		return ms.expDir
	}
	return ms.topicsDir
}

// reserveFactFile 以 O_EXCL 占位，保证并发 add_fact 生成互不覆盖的唯一 fact id。
// 调用方必须持有 addFactMu（进程内串行）；O_EXCL 兜底跨进程竞争。
func (ms *MemoryStore) reserveFactFile(dir, slug string) (reserved, resolved, factID string, err error) {
	for i := 0; i < 100; i++ {
		id := slug
		if i > 0 {
			id = fmt.Sprintf("%s-%d", slug, i+1)
		}
		candidate := filepath.Join(dir, id+".md")
		file, openErr := os.OpenFile(candidate, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if openErr == nil {
			_ = file.Close()
			return candidate, candidate, id, nil
		}
		if !os.IsExist(openErr) {
			return "", "", "", fmt.Errorf("创建事实文件失败：%v", openErr)
		}
	}
	return "", "", "", fmt.Errorf("无法为标题生成唯一 fact id（同名文件过多）")
}

// addFactSpec 是 add_fact 渲染 frontmatter/正文所需的输入。
type addFactSpec struct {
	ID       string
	Type     string
	Title    string
	Content  string
	Why      string
	Evidence string
	Tags     []string
	Date     string
}

// buildAddFactBody 生成事实文件内容（frontmatter + Why/Evidence 段落）。
func buildAddFactBody(spec addFactSpec) string {
	var sb strings.Builder
	sb.WriteString("---\n")
	fmt.Fprintf(&sb, "id: %s\n", spec.ID)
	fmt.Fprintf(&sb, "type: %s\n", spec.Type)
	sb.WriteString("scope: project\n")
	fmt.Fprintf(&sb, "title: %s\n", spec.Title)
	fmt.Fprintf(&sb, "created_at: %s\n", spec.Date)
	fmt.Fprintf(&sb, "updated_at: %s\n", spec.Date)
	fmt.Fprintf(&sb, "confidence: medium\n")
	sb.WriteString("source: memory_edit:add_fact\n")
	if len(spec.Tags) > 0 {
		fmt.Fprintf(&sb, "tags: [%s]\n", strings.Join(spec.Tags, ", "))
	}
	sb.WriteString("---\n")
	fmt.Fprintf(&sb, "# %s\n", spec.Title)
	if spec.Content != "" {
		sb.WriteString("\n")
		sb.WriteString(spec.Content)
		sb.WriteString("\n")
	}
	if spec.Why != "" {
		sb.WriteString("\nWhy: ")
		sb.WriteString(spec.Why)
		sb.WriteString("\n")
	}
	if spec.Evidence != "" {
		sb.WriteString("\nEvidence: ")
		sb.WriteString(spec.Evidence)
		sb.WriteString("\n")
	}
	return sb.String()
}

func isMemoryFactType(typ string) bool {
	switch typ {
	case "user", "feedback", "project", "reference":
		return true
	default:
		return false
	}
}

// frontmatterSafeText 把标题压成单行，避免正文/换行破坏 frontmatter。
func frontmatterSafeText(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

// frontmatterSafeTags 清理标签中的 frontmatter 分隔符与换行。
func frontmatterSafeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		tag = strings.NewReplacer(",", " ", "]", " ", "[", " ", "\n", " ", "\r", " ").Replace(tag)
		tag = frontmatterSafeText(tag)
		if tag != "" {
			out = append(out, tag)
		}
	}
	return out
}

func memoryStringArg(args map[string]any, key string) string {
	value, _ := args[key].(string)
	return value
}

func memoryStringSliceArg(args map[string]any, key string) []string {
	var out []string
	switch raw := args[key].(type) {
	case []any:
		for _, item := range raw {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case []string:
		for _, s := range raw {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func (t *MemoryEditTool) resolveMemoryPath(path string) (string, error) {
	resolved, err := memorywrite.ResolveMemoryPath(t.store.workspace, path)
	if err != nil {
		if errors.Is(err, memorywrite.ErrPathEscape) {
			return "", fmt.Errorf("拒绝访问：符号链接指向 memory 目录之外")
		}
		return "", fmt.Errorf("拒绝访问：只能编辑 memory 目录内的文件")
	}
	if !strings.HasSuffix(strings.ToLower(resolved), ".md") {
		return "", fmt.Errorf("拒绝访问：只允许 Markdown 文件")
	}
	return resolved, nil
}

func findMemorySecret(content string) string {
	return memorywrite.SecretPattern(content)
}

func formatMemorySections(content string) string {
	var lines []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) == 0 {
		return "没有 sections。"
	}
	return "sections:\n" + strings.Join(lines, "\n")
}

func readMarkdownSection(content, section string) (string, bool) {
	start, end, ok := sectionBounds(content, section)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(content[start:end]), true
}

func upsertMarkdownSection(content, section, body string) string {
	start, end, ok := sectionBounds(content, section)
	block := "## " + section + "\n\n" + strings.TrimSpace(body)
	if ok {
		return content[:start] + block + "\n" + content[end:]
	}
	trimmed := strings.TrimRight(content, "\n")
	if trimmed == "" {
		return "# Memory\n\n" + block
	}
	return trimmed + "\n\n" + block + "\n"
}

func appendMarkdownSection(content, section, body string) string {
	start, end, ok := sectionBounds(content, section)
	if !ok {
		return upsertMarkdownSection(content, section, body)
	}
	block := strings.TrimRight(content[start:end], "\n") + "\n\n" + strings.TrimSpace(body) + "\n"
	return content[:start] + block + content[end:]
}

func deleteMarkdownSection(content, section string) string {
	start, end, ok := sectionBounds(content, section)
	if !ok {
		return content
	}
	out := content[:start] + content[end:]
	return strings.TrimRight(out, "\n") + "\n"
}

// sectionBounds 返回标题行起点到下一个标题之前的位置。
func sectionBounds(content, section string) (int, int, bool) {
	lines := strings.SplitAfter(content, "\n")
	offset := 0
	start := -1
	level := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\n"))
		if strings.HasPrefix(trimmed, "#") {
			hashes := 0
			for hashes < len(trimmed) && trimmed[hashes] == '#' {
				hashes++
			}
			title := strings.TrimSpace(trimmed[hashes:])
			if start < 0 {
				if title == section {
					start = offset
					level = hashes
				}
			} else if hashes <= level {
				return start, offset, true
			}
		}
		offset += len(line)
	}
	if start >= 0 {
		return start, len(content), true
	}
	return 0, 0, false
}
