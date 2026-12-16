package fssearch

import (
	"context"
	"fmt"
	"github.com/rlds/chagent/pkg/access"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

// defaultGlobPattern 是 pattern 省略（或显式传 "*"）时使用的默认 glob 模式。
// 当 path 指向目录时，该模式表示“列举目录下一级条目”。
const defaultGlobPattern = "*"

// GlobTool 查找路径匹配 glob 模式的文件。
//
// 它实现了 toolshared.Tool，且为只读工具：绝不创建、修改或删除文件。
// 零值不可用，请用 NewGlobTool 构造。
type GlobTool struct {
	workspace      string
	restrict       bool
	allowReadPaths []*regexp.Regexp
	// accessEngine 是显式注入的访问控制引擎（nil 时读取进程级引擎）。
	accessEngine *access.Engine

	// MaxResults 限制返回的路径数量（默认 100）。
	MaxResults int
	// MaxEntries 限制单次调用访问的目录条目数（默认 20000）。
	MaxEntries int
	// Timeout 限制单次调用的时长（默认 10s）。
	Timeout time.Duration
	// IgnoreDirs 是遍历时跳过的目录名集合。
	// nil 表示使用 DefaultIgnoreDirs；空的非 nil 切片表示不忽略任何目录。
	IgnoreDirs []string
}

// NewGlobTool 创建一个绑定到 workspace 的 glob 工具。当 restrict 为 true 时，
// 除非路径匹配 allowReadPaths，否则搜索被限制在工作区内
// （语义与 pkg/tools/fs 的读取工具相同）。
func NewGlobTool(workspace string, restrict bool, allowReadPaths []*regexp.Regexp) *GlobTool {
	return &GlobTool{
		workspace:      workspace,
		restrict:       restrict,
		allowReadPaths: allowReadPaths,
		MaxResults:     DefaultGlobMaxResults,
		MaxEntries:     DefaultMaxEntries,
		Timeout:        DefaultTimeout,
	}
}

// 编译期接口检查（该工具必须能作为独立能力接入，并保留其独立的提示词组元数据）。
var (
	_ toolshared.Tool                   = (*GlobTool)(nil)
	_ toolshared.PromptMetadataProvider = (*GlobTool)(nil)
)

// Name 实现 toolshared.Tool。
func (t *GlobTool) Name() string { return ToolNameGlob }

// Description 实现 toolshared.Tool。该描述面向模型，使用中文。
func (t *GlobTool) Description() string {
	return "查找工作区文件或列举目录。省略 pattern（或 \"*\"）且 path 是目录时，列举该目录一级条目（目录 `目录：`、文件 `文件：`，按名排序、含隐藏项，）。其他 pattern 按 glob 递归查找并返回相对路径：支持 **、*、?、[...]、{a,b}；pattern 不含 / 时按文件名任意深度匹配；默认跳过 .git/.svn/node_modules 等，按修改时间新到旧排序。" +
		fmt.Sprintf("max_results 同时约束列举与搜索（默认 %d）。", t.maxResults())
}

// Parameters 实现 toolshared.Tool。
func (t *GlobTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"pattern": map[string]any{
				"type":        "string",
				"description": "glob 模式（如 **/*.go、*.md）；不含 / 时按文件名匹配任意深度。省略或 \"*\" 且 path 为目录时列举一级条目。",
				"default":     defaultGlobPattern,
			},
			"path": map[string]any{
				"type":        "string",
				"description": "搜索或列举的目录/文件；默认工作区根。",
			},
			"max_results": map[string]any{
				"type":        "integer",
				"description": fmt.Sprintf("结果条数上限（默认 %d）。", t.maxResults()),
				"default":     t.maxResults(),
			},
		},
		"required": []string{},
	}
}

// PromptMetadata 实现 toolshared.PromptMetadataProvider：该工具属于文件搜索类别。
func (t *GlobTool) PromptMetadata() toolshared.PromptMetadata { return metadataFor() }

func (t *GlobTool) maxResults() int {
	if t.MaxResults <= 0 {
		return DefaultGlobMaxResults
	}
	return t.MaxResults
}

func (t *GlobTool) maxEntries() int {
	if t.MaxEntries <= 0 {
		return DefaultMaxEntries
	}
	return t.MaxEntries
}

// Execute 实现 toolshared.Tool。
func (t *GlobTool) Execute(ctx context.Context, args map[string]any) *toolshared.ToolResult {
	rawPattern, present, err := stringArg(args, "pattern")
	if err != nil {
		return toolshared.ErrorResult(err.Error())
	}
	pattern := defaultGlobPattern
	patternProvided := false
	if present {
		trimmed := strings.TrimSpace(rawPattern)
		if trimmed == "" {
			return toolshared.ErrorResult("参数错误: pattern 不能为空字符串（省略该参数表示列举目录）")
		}
		pattern = trimmed
		patternProvided = true
	}
	rawPath, hasPath, err := stringArg(args, "path")
	if err != nil {
		return toolshared.ErrorResult(err.Error())
	}
	if hasPath && strings.TrimSpace(rawPath) == "" {
		return toolshared.ErrorResult("参数错误: path 不能为空字符串（省略该参数表示使用工作区根目录）")
	}

	maxResults := t.maxResults()
	if _, exists := args["max_results"]; exists {
		parsed, parseErr := intArg(args, "max_results", maxResults)
		if parseErr != nil {
			return toolshared.ErrorResult("参数错误: " + parseErr.Error())
		}
		if parsed <= 0 {
			return toolshared.ErrorResult("参数错误: max_results 必须 > 0")
		}
		maxResults = parsed
	}

	ctx = searchAccess{tool: ToolNameGlob, workspace: t.workspace, engine: t.accessEngine}.withCall(ctx, args)
	rootAbs, err := resolveRootWithAccess(
		ctx,
		searchAccess{tool: ToolNameGlob, workspace: t.workspace, engine: t.accessEngine},
		rawPath, t.restrict, t.allowReadPaths, args,
	)
	if err != nil {
		return toolshared.ErrorResult(err.Error())
	}

	rootInfo, statErr := os.Stat(rootAbs)
	if statErr != nil {
		return toolshared.ErrorResult(fmt.Sprintf("无法访问路径: %v", statErr))
	}

	// 目录列举模式：只有显式给出非 "*" 的 pattern
	// 才进入 glob 递归搜索，避免同一次调用同时表达两种语义。
	if rootInfo.IsDir() && (!patternProvided || pattern == defaultGlobPattern) {
		return t.listDirectory(rootAbs, maxResults)
	}

	matcher, err := compileGlob(pattern)
	if err != nil {
		return toolshared.ErrorResult("参数错误: " + err.Error())
	}

	searchCtx, cancel := searchContext(ctx, t.Timeout)
	defer cancel()

	var candidates []globCandidate
	addCandidate := func(relPath, absPath string, info fs.FileInfo) {
		if matcher.Match(relPath) || matcher.Match(rootRelative(rootAbs, absPath)) {
			candidates = append(candidates, globCandidate{display: relPath, modTime: info.ModTime()})
		}
	}

	var stats walkStats
	if rootInfo.Mode().IsRegular() {
		addCandidate(displayPath(t.workspace, rootAbs, rootAbs), rootAbs, rootInfo)
	} else {
		stats, err = walkRegularFiles(
			searchCtx, rootAbs, t.workspace, ignoreDirSet(t.IgnoreDirs), t.maxEntries(),
			func(relPath, absPath string, info fs.FileInfo) error {
				addCandidate(relPath, absPath, info)
				return nil
			},
		)
		if err != nil {
			return toolshared.ErrorResult(fmt.Sprintf("搜索失败: %v", err))
		}
		if stats.timeout {
			return toolshared.ErrorResult(timeoutError(searchCtx, "glob").Error())
		}
		if stats.canceled {
			return toolshared.ErrorResult("glob 已取消")
		}
	}

	total := len(candidates)
	if total == 0 {
		result := "未找到匹配的文件"
		if stats.scanLimited {
			result += truncateFooter(fmt.Sprintf("扫描条目达到上限 %d，结果可能不完整", t.maxEntries()))
		}
		return toolshared.NewToolResult(result)
	}
	sortMatchesByModTimeDesc(candidates)
	shown := candidates
	truncated := false
	if len(shown) > maxResults {
		shown = shown[:maxResults]
		truncated = true
	}
	lines := make([]string, 0, len(shown))
	for _, c := range shown {
		lines = append(lines, c.display)
	}
	var footer []string
	if truncated {
		footer = append(footer, fmt.Sprintf("共找到 %d 个文件，仅显示前 %d 个；请收窄 pattern 或 path", total, maxResults))
	}
	if stats.scanLimited {
		footer = append(footer, fmt.Sprintf("扫描条目达到上限 %d，结果可能不完整", t.maxEntries()))
	}
	if stats.fatalWalkErr != nil {
		footer = append(footer, "部分目录不可读，结果可能不完整")
	}
	return toolshared.NewToolResult(strings.Join(lines, "\n") + truncateFooter(footer...))
}

// listDirectory 列举目录下一级条目：
// 目录以“目录：”前缀、文件以“文件：”前缀标记，按名称升序（os.ReadDir 顺序，
// 包含隐藏条目）；超过 maxResults 时截断并追加页脚。
func (t *GlobTool) listDirectory(rootAbs string, maxResults int) *toolshared.ToolResult {
	entries, err := os.ReadDir(rootAbs)
	if err != nil {
		return toolshared.ErrorResult(fmt.Sprintf("读取目录失败: %v", err))
	}
	if maxResults <= 0 {
		maxResults = t.maxResults()
	}

	total := len(entries)
	truncated := total > maxResults
	if truncated {
		entries = entries[:maxResults]
	}

	var result strings.Builder
	for _, entry := range entries {
		if entry.IsDir() {
			result.WriteString("目录：" + entry.Name() + "\n")
		} else {
			result.WriteString("文件：" + entry.Name() + "\n")
		}
	}

	if total == 0 {
		return toolshared.NewToolResult("目录为空")
	}

	out := result.String()
	if truncated {
		out += truncateFooter(fmt.Sprintf("共 %d 个条目，仅显示前 %d 个；请收窄 path 或增大 max_results", total, maxResults))
	}
	return toolshared.NewToolResult(out)
}

// intArg 读取可选的整数参数；键不存在或为 nil 时返回默认值。
// 兼容 JSON 反序列化得到的 float64 以及字符串形式的整数。
func intArg(args map[string]any, key string, defaultVal int) (int, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return defaultVal, nil
	}

	switch v := raw.(type) {
	case float64:
		if v != math.Trunc(v) {
			return 0, fmt.Errorf("%s 必须是整数，得到浮点数 %v", key, v)
		}
		if v > math.MaxInt64 || v < math.MinInt64 {
			return 0, fmt.Errorf("%s 的值 %v 超出整数范围", key, v)
		}
		return int(v), nil
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case string:
		parsed, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, fmt.Errorf("%s 参数的整数格式无效: %w", key, err)
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("%s 参数不支持类型 %T", key, raw)
	}
}

// rootRelative 将 absPath 表示为相对于搜索根目录的路径（使用斜杠分隔）。
func rootRelative(rootAbs, absPath string) string {
	rel, err := filepath.Rel(rootAbs, absPath)
	if err != nil {
		return filepath.ToSlash(absPath)
	}
	return filepath.ToSlash(rel)
}
