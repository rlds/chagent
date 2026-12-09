package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/rlds/chagent/pkg/fileutil"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

const (
	memorySearchToolName = "memory_search"
	memoryEditToolName   = "memory_edit"
)

var memorySecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`(?i)bearer\s+[a-z0-9._\-]{16,}`),
	regexp.MustCompile(`sk-[a-zA-Z0-9]{16,}`),
	regexp.MustCompile(`(?i)(password|passwd|secret|token)\s*[:=]\s*\S+`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
}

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
			"query": map[string]any{"type": "string", "description": "检索关键词，可为空。"},
			"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "标签过滤。"},
			"type":  map[string]any{"type": "string", "enum": []string{"user", "feedback", "project", "reference"}, "description": "事实类型过滤。"},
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
		sb.WriteString(fmt.Sprintf("- [%s] %s (%s, %s)\n  path: %s\n  updated: %s\n  %s\n",
			f.Type, f.Title, f.ID, f.Confidence, f.Path, f.UpdatedAt, firstLine(f.Content)))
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
	return "编辑 memory 目录内的 Markdown：list/read/upsert/append/delete section。禁止整文件覆盖，禁止 exec/python 编辑 memory。"
}

func (t *MemoryEditTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":            map[string]any{"type": "string", "enum": []string{"list_sections", "read_section", "upsert_section", "append_section", "delete_section"}},
			"path":              map[string]any{"type": "string", "description": "memory 目录内文件，默认 memory/MEMORY.md。"},
			"section":           map[string]any{"type": "string", "description": "Markdown 标题文本（不含 #）。"},
			"content":           map[string]any{"type": "string", "description": "section 内容。"},
			"expected_revision": map[string]any{"type": "string", "description": "可选：当前文件 sha256，用于并发冲突检测。"},
		},
		"required": []string{"action"},
	}
}

func (t *MemoryEditTool) Execute(_ context.Context, args map[string]any) *toolshared.ToolResult {
	action, _ := args["action"].(string)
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
	current, err := os.ReadFile(resolved)
	if err != nil && !os.IsNotExist(err) {
		return toolshared.ErrorResult(fmt.Sprintf("读取 memory 文件失败：%v", err))
	}
	currentText := string(current)

	if rev, ok := args["expected_revision"].(string); ok && strings.TrimSpace(rev) != "" {
		sum := sha256.Sum256(current)
		if "sha256:"+hex.EncodeToString(sum[:]) != strings.TrimSpace(rev) {
			t.store.editConflicts.Add(1)
			return toolshared.ErrorResult("memory revision 冲突：文件已被其他操作修改，请重新读取后再写。")
		}
	}

	if action == "list_sections" {
		return toolshared.SilentResult(formatMemorySections(currentText))
	}
	if action == "read_section" {
		if strings.TrimSpace(section) == "" {
			return toolshared.SilentResult(truncateMemoryText(currentText, memoryFactMax))
		}
		body, ok := readMarkdownSection(currentText, section)
		if !ok {
			return toolshared.ErrorResult(fmt.Sprintf("section %q 不存在", section))
		}
		return toolshared.SilentResult(truncateMemoryText(body, memoryFactMax))
	}

	if len(content) > memoryFactMax {
		return toolshared.ErrorResult(fmt.Sprintf("content 过大：%d bytes，上限 %d", len(content), memoryFactMax))
	}
	if re := findMemorySecret(content); re != "" {
		t.store.secretRejected.Add(1)
		return toolshared.ErrorResult(fmt.Sprintf("拒绝写入疑似密钥/凭据（匹配 %s）", re))
	}

	var updated string
	switch action {
	case "upsert_section":
		if strings.TrimSpace(section) == "" {
			return toolshared.ErrorResult("upsert_section 需要 section")
		}
		updated = upsertMarkdownSection(currentText, section, content)
	case "append_section":
		if strings.TrimSpace(section) == "" {
			updated = currentText + "\n" + content
		} else {
			updated = appendMarkdownSection(currentText, section, content)
		}
	case "delete_section":
		if strings.TrimSpace(section) == "" {
			return toolshared.ErrorResult("delete_section 需要 section")
		}
		updated = deleteMarkdownSection(currentText, section)
	default:
		return toolshared.ErrorResult(fmt.Sprintf("未知 action %q", action))
	}

	limit := memoryFactMax
	if filepath.Base(resolved) == memoryIndexFile {
		limit = memoryIndexMax
	}
	if len(updated) > limit {
		return toolshared.ErrorResult(fmt.Sprintf("写入后文件过大：%d bytes，上限 %d", len(updated), limit))
	}
	if err := t.backupBeforeWrite(resolved, current); err != nil {
		return toolshared.ErrorResult(fmt.Sprintf("备份 memory 文件失败：%v", err))
	}
	if err := fileutil.WriteFileAtomic(resolved, []byte(updated), 0o600); err != nil {
		return toolshared.ErrorResult(fmt.Sprintf("写入 memory 文件失败：%v", err))
	}

	t.store.editCount.Add(1)
	return toolshared.SilentResult(fmt.Sprintf("memory_edit ok: action=%s path=%s section=%s old_bytes=%d new_bytes=%d revision=sha256:%s",
		action, path, section, len(current), len(updated), fileRevision(updated)))
}

func (t *MemoryEditTool) resolveMemoryPath(path string) (string, error) {
	root, err := filepath.Abs(t.store.MemoryDir())
	if err != nil {
		return "", err
	}
	rootResolved := root
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		rootResolved = resolved
	}
	var candidate string
	if filepath.IsAbs(path) {
		candidate = filepath.Clean(path)
	} else {
		candidate = filepath.Clean(filepath.Join(t.store.workspace, path))
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("拒绝访问：只能编辑 memory 目录内的文件")
	}
	if !strings.HasSuffix(strings.ToLower(candidate), ".md") {
		return "", fmt.Errorf("拒绝访问：只允许 Markdown 文件")
	}
	// 已存在文件解析 symlink，避免逃逸；root 也使用解析后的路径，
	// 兼容 macOS /var -> /private/var 等系统级符号链接。
	if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
		if r, err := filepath.Rel(rootResolved, resolved); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("拒绝访问：符号链接指向 memory 目录之外")
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return candidate, nil
}

func (t *MemoryEditTool) backupBeforeWrite(path string, current []byte) error {
	if len(current) == 0 {
		return nil
	}
	return fileutil.WriteFileAtomic(path+".bak", current, 0o600)
}

func fileRevision(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func findMemorySecret(content string) string {
	for _, re := range memorySecretPatterns {
		if re.MatchString(content) {
			return re.String()
		}
	}
	return ""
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
