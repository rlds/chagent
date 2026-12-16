package fstools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/rlds/chagent/pkg/memorywrite"
)

// EditFileTool 通过把 old_text 替换为 new_text 来编辑文件。
// old_text 必须与文件中的内容完全一致。
type EditFileTool struct {
	access    *accessGuard
	workspace string
}

// NewEditFileTool 创建一个带可选目录限制的新 EditFileTool。
func NewEditFileTool(workspace string, restrict bool, allowPaths ...[]*regexp.Regexp) *EditFileTool {
	var patterns []*regexp.Regexp
	if len(allowPaths) > 0 {
		patterns = allowPaths[0]
	}
	return &EditFileTool{
		access:    newAccessGuard("edit_file", workspace, restrict, patterns).asWriteFamily(),
		workspace: workspace,
	}
}

func (t *EditFileTool) Name() string {
	return "edit_file"
}

func (t *EditFileTool) Description() string {
	return "编辑文件。mode=replace（默认）old_text→new_text；mode=patch 多文件/多 hunk（格式见 patch）。JSON 转义：\\n 换行、\\\\n 字面量反斜杠+n。"
}

func (t *EditFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{
				"type":        "string",
				"description": "replace（默认）或 patch。",
				"enum":        []string{"replace", "patch"},
				"default":     "replace",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "replace：路径。",
			},
			"old_text": map[string]any{
				"type":        "string",
				"description": "replace：旧文本（须完全一致）。",
			},
			"new_text": map[string]any{
				"type":        "string",
				"description": "replace：新文本。",
			},
			"patch": map[string]any{
				"type":        "string",
				"description": "patch：Begin/Update/Add/Delete/End Patch；行首空格=上下文、-=删、+=增，@@ 分 hunk。",
			},
		},
		// 两种模式二选一；顶层不强制 required，由执行期给出精确错误。
		"anyOf": []any{
			map[string]any{"required": []string{"path", "old_text", "new_text"}},
			map[string]any{"required": []string{"patch"}},
		},
	}
}

func (t *EditFileTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	ctx = t.access.withCall(ctx, args)
	mode := ""
	if raw, exists := args["mode"]; exists && raw != nil {
		value, ok := raw.(string)
		if !ok {
			return ErrorResult("mode 参数必须是字符串（replace 或 patch）")
		}
		mode = strings.ToLower(strings.TrimSpace(value))
	}
	if mode == "" {
		// mode 省略时按参数形状推断：仅 patch 参数 → patch；仅 replace 参数 → replace；
		// 两者同时出现则要求显式 mode，避免静默走错路径。
		_, hasPath := args["path"]
		_, hasOld := args["old_text"]
		_, hasNew := args["new_text"]
		hasPatch := false
		if raw, ok := args["patch"].(string); ok && strings.TrimSpace(raw) != "" {
			hasPatch = true
		}
		hasReplace := hasPath || hasOld || hasNew
		switch {
		case hasPatch && !hasReplace:
			mode = "patch"
		case hasPatch && hasReplace:
			return ErrorResult("同时提供 patch 与 path/old_text/new_text 时必须显式指定 mode（replace 或 patch）")
		default:
			mode = "replace"
		}
	}
	switch mode {
	case "replace":
		return t.executeReplace(ctx, args)
	case "patch":
		return t.executePatch(ctx, args)
	default:
		return ErrorResult("mode 参数必须是 replace 或 patch")
	}
}

// executePatch 执行多文件/多 hunk 文本补丁（T-AUTO-04）。
func (t *EditFileTool) executePatch(ctx context.Context, args map[string]any) *ToolResult {
	raw, ok := args["patch"].(string)
	if !ok || strings.TrimSpace(raw) == "" {
		return ErrorResult("patch 模式需要非空 patch 参数")
	}
	ops, err := parseApplyPatch(raw)
	if err != nil {
		return ErrorResult(err.Error())
	}
	fsys := t.access.newCallFS(ctx)
	defer fsys.Close()
	results, err := applyPatchOps(fsys, t.workspace, ops)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return patchResult(results)
}

// executeReplace 是既有的单文件替换路径（mode 缺省/replace）。
func (t *EditFileTool) executeReplace(ctx context.Context, args map[string]any) *ToolResult {
	path, ok := args["path"].(string)
	if !ok {
		return ErrorResult("path 参数必填")
	}

	oldText, ok := args["old_text"].(string)
	if !ok {
		return ErrorResult("old_text 参数必填")
	}

	newText, ok := args["new_text"].(string)
	if !ok {
		return ErrorResult("new_text 参数必填")
	}

	// memory 路径统一走写入护栏；非 memory 路径行为不变。
	memoryPath, isMemory, guardErr := resolveMemoryGuardPath(t.workspace, path)
	if guardErr != nil {
		return ErrorResult(guardErr.Error())
	}
	if isMemory {
		beforeContent, afterContent, err := editMemoryFile(t.workspace, memoryPath, oldText, newText)
		if err != nil {
			return ErrorResult(err.Error())
		}
		return DiffResult(path, beforeContent, afterContent)
	}

	fsys := t.access.newCallFS(ctx)
	defer fsys.Close()
	beforeContent, afterContent, err := editFile(fsys, path, oldText, newText)
	if err != nil {
		return ErrorResult(err.Error())
	}
	return DiffResult(path, beforeContent, afterContent)
}

type AppendFileTool struct {
	access    *accessGuard
	workspace string
}

func NewAppendFileTool(workspace string, restrict bool, allowPaths ...[]*regexp.Regexp) *AppendFileTool {
	var patterns []*regexp.Regexp
	if len(allowPaths) > 0 {
		patterns = allowPaths[0]
	}
	return &AppendFileTool{
		access:    newAccessGuard("append_file", workspace, restrict, patterns).asWriteFamily(),
		workspace: workspace,
	}
}

func (t *AppendFileTool) Name() string {
	return "append_file"
}

func (t *AppendFileTool) Description() string {
	return "把内容追加到文件末尾。遵循标准 JSON 转义：\\n 表示换行，\\\\n 表示字面量反斜杠加 n。"
}

func (t *AppendFileTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "要追加内容的文件路径",
			},
			"content": map[string]any{
				"type":        "string",
				"description": "要追加的内容。遵循标准 JSON 转义：\\n 表示换行，\\\\n 表示字面量反斜杠加 n。",
			},
		},
		"required": []string{"path", "content"},
	}
}

func (t *AppendFileTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	ctx = t.access.withCall(ctx, args)
	path, ok := args["path"].(string)
	if !ok {
		return ErrorResult("path 参数必填")
	}

	content, ok := args["content"].(string)
	if !ok {
		return ErrorResult("content 参数必填")
	}

	// memory 路径统一走写入护栏；非 memory 路径行为不变。
	memoryPath, isMemory, guardErr := resolveMemoryGuardPath(t.workspace, path)
	if guardErr != nil {
		return ErrorResult(guardErr.Error())
	}
	if isMemory {
		if err := appendMemoryFile(t.workspace, memoryPath, content); err != nil {
			return ErrorResult(err.Error())
		}
		return SilentResult(fmt.Sprintf("已追加到 %s", path))
	}

	fsys := t.access.newCallFS(ctx)
	defer fsys.Close()
	if err := appendFile(fsys, path, content); err != nil {
		return ErrorResult(err.Error())
	}
	return SilentResult(fmt.Sprintf("已追加到 %s", path))
}

// editFile 通过 sysFs 读取文件，执行替换，然后写回。
// 它使用 fileSystem 接口，使同一套逻辑既可运行于受限模式也可运行于非受限模式。
func editFile(sysFs fileSystem, path, oldText, newText string) ([]byte, []byte, error) {
	content, err := sysFs.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}

	newContent, err := replaceEditContent(content, oldText, newText)
	if err != nil {
		return nil, nil, err
	}

	if err := sysFs.WriteFile(path, newContent); err != nil {
		return nil, nil, err
	}

	return content, newContent, nil
}

// appendFile 通过 sysFs 读取已有内容（如果存在），追加新内容，然后写回。
func appendFile(sysFs fileSystem, path, appendContent string) error {
	content, err := sysFs.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	newContent := append(content, []byte(appendContent)...)
	return sysFs.WriteFile(path, newContent)
}

// editMemoryFile 在 memory 路径上执行查找替换，并在 memory 写锁内原子写回
// （密钥/体积校验、.bak 备份、原子写）。读-改-写同锁完成，避免并发编辑丢更新。
func editMemoryFile(workspace, resolvedPath, oldText, newText string) ([]byte, []byte, error) {
	return updateMemoryGuarded(workspace, resolvedPath, func(current []byte) ([]byte, error) {
		return replaceEditContent(current, oldText, newText)
	})
}

// appendMemoryFile 在 memory 路径上追加内容，并在 memory 写锁内原子写回
// （密钥/体积校验、.bak 备份、原子写）。读-改-写同锁完成，避免并发追加丢更新。
func appendMemoryFile(workspace, resolvedPath, appendContent string) error {
	// 日报文件按 DailyMaxBytes 拆分分片，与运行时自动 capture 的语义保持一致；
	// 其它 memory 文件继续使用 FactMaxBytes 的整文件上限。
	if memorywrite.IsDailyNotePath(resolvedPath) {
		return memorywrite.AppendDaily(workspace, resolvedPath, appendContent, memorywrite.Options{Backup: true})
	}
	_, _, err := updateMemoryGuarded(workspace, resolvedPath, func(current []byte) ([]byte, error) {
		next := make([]byte, 0, len(current)+len(appendContent))
		next = append(next, current...)
		next = append(next, appendContent...)
		return next, nil
	})
	return err
}

// replaceEditContent 处理查找并替换 oldText 单次出现的核心逻辑。
func replaceEditContent(content []byte, oldText, newText string) ([]byte, error) {
	contentStr := string(content)

	if !strings.Contains(contentStr, oldText) {
		return nil, fmt.Errorf("文件中未找到 old_text。请确保完全匹配。")
	}

	count := strings.Count(contentStr, oldText)
	if count > 1 {
		return nil, fmt.Errorf("old_text 出现了 %d 次。请提供更多上下文使其唯一。", count)
	}

	newContent := strings.Replace(contentStr, oldText, newText, 1)
	return []byte(newContent), nil
}
