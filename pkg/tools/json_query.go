package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	fstools "github.com/rlds/chagent/pkg/tools/fs"
)

const (
	jsonQueryToolName     = "json_query"
	jsonQueryDefaultLimit = 50
	jsonQueryMaxLimit     = 500
	jsonQueryMaxBytes     = 16 * 1024 * 1024
	// jsonQueryMaxOutputBytes 限制单次查询返回给模型的序列化结果。
	// 硬边界工具自身兜底，避免一次查询物化出过大的输出；
	// 模型可见的 4k token 上限仍由 ToolRegistry 的统一限长层兜底。
	jsonQueryMaxOutputBytes = 64 * 1024
)

// JSONQueryTool 对文件中的 JSON 做只读结构化查询，避免 Agent 为读取
// MCP/工具生成的 JSON 结果而反复编写 Python 解析脚本。
type JSONQueryTool struct {
	workspace      string
	restrict       bool
	allowPaths     []*regexp.Regexp
	maxOutputBytes int
}

func NewJSONQueryTool(workspace string, restrict bool, allowPaths ...[]*regexp.Regexp) *JSONQueryTool {
	var patterns []*regexp.Regexp
	if len(allowPaths) > 0 {
		patterns = allowPaths[0]
	}
	return &JSONQueryTool{
		workspace:      workspace,
		restrict:       restrict,
		allowPaths:     patterns,
		maxOutputBytes: jsonQueryMaxOutputBytes,
	}
}

// SetMaxOutputBytes 覆盖单次查询输出的字节上限（<=0 时忽略，保留默认值）。
// 供配置接线使用；不改变查询参数语义。
func (t *JSONQueryTool) SetMaxOutputBytes(limit int) {
	if limit > 0 {
		t.maxOutputBytes = limit
	}
}

func (t *JSONQueryTool) Name() string { return jsonQueryToolName }

// ConcurrencySafe 声明该工具只读，可与其他只读工具并行执行。
func (t *JSONQueryTool) ConcurrencySafe() bool { return true }

func (t *JSONQueryTool) Description() string {
	return "读取 JSON 文件并按路径查询结构化结果（.json、.artifacts/mcp/*.txt、工具返回 JSON）。支持 a.b、a[0]、a[*].b，可跳过前置非 JSON 文本；简单提取不要写 Python/jq。"
}

func (t *JSONQueryTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "JSON 文件路径（相对/允许的绝对路径；支持带前置日志的 MCP artifact）。",
			},
			"query": map[string]any{
				"type":        "string",
				"description": "查询路径（如 nodes、nodes[0]、clusters[*].name；$ 可省；空=整个 JSON）。",
			},
			"limit": map[string]any{
				"type":        "integer",
				"description": "数组结果上限（默认 50，最大 500）。",
				"default":     jsonQueryDefaultLimit,
			},
		},
		"required": []string{"path"},
	}
}

func (t *JSONQueryTool) Execute(_ context.Context, args map[string]any) *ToolResult {
	path, ok := args["path"].(string)
	if !ok || strings.TrimSpace(path) == "" {
		return ErrorResult("path 参数必填")
	}
	query := ""
	if v, ok := args["query"].(string); ok {
		query = strings.TrimSpace(v)
	}
	limit := jsonQueryDefaultLimit
	if v, ok := args["limit"].(float64); ok {
		limit = int(v)
	}
	if limit <= 0 {
		limit = jsonQueryDefaultLimit
	}
	if limit > jsonQueryMaxLimit {
		limit = jsonQueryMaxLimit
	}

	resolved, err := fstools.ValidatePathWithAllowPaths(path, t.workspace, t.restrict, t.allowPaths)
	if err != nil {
		return ErrorResult(err.Error())
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		// 模型可见错误只展示调用方给出的相对路径，避免泄露工作区绝对路径。
		detail := strings.ReplaceAll(err.Error(), resolved, path)
		return ErrorResult(fmt.Sprintf("读取 JSON 文件失败：%s", detail))
	}
	if len(data) > jsonQueryMaxBytes {
		return ErrorResult(fmt.Sprintf("JSON 文件过大：%d bytes，上限 %d bytes", len(data), jsonQueryMaxBytes))
	}

	root, start, err := decodeFirstJSONValue(data)
	if err != nil {
		return ErrorResult(fmt.Sprintf("解析 JSON 失败：%v；json_query 会跳过前置文本，仍失败时请确认文件是否为 JSON，非 JSON 用 read_file/grep", err))
	}
	_ = start

	value, err := evalJSONQuery(root, query)
	if err != nil {
		return ErrorResult(fmt.Sprintf("%v；可先用空 query 查看整体结构，不要直接改用 Python/jq", err))
	}
	if arr, ok := value.([]any); ok && len(arr) > limit {
		value = map[string]any{
			"total":    len(arr),
			"returned": limit,
			"items":    arr[:limit],
		}
	}

	out, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return ErrorResult(fmt.Sprintf("序列化查询结果失败：%v", err))
	}
	return SilentResult(truncateJSONQueryOutput(out, t.maxOutputBytes))
}

// truncateJSONQueryOutput 在输出超过字节上限时按 rune 边界截断并追加提示。
// 提示引导模型改用更窄的 query/limit，而不是直接改用 Python/jq。
func truncateJSONQueryOutput(out []byte, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = jsonQueryMaxOutputBytes
	}
	if len(out) <= maxBytes {
		return string(out)
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	marker := fmt.Sprintf(
		"\n…[json_query 输出已截断：原始 %d 字节，上限 %d 字节；请使用 query/limit 缩小范围，或用 read_file 分段读取]…",
		len(out), maxBytes,
	)
	return string(out[:cut]) + marker
}

// decodeFirstJSONValue 跳过前置日志文本，找到第一个可解析的 JSON 值。
// 不能只看第一个 { 或 [：前置文本里可能含 [INFO] 等非 JSON 方括号。
func decodeFirstJSONValue(data []byte) (any, int, error) {
	attempts := 0
	for i, b := range data {
		if b != '{' && b != '[' {
			continue
		}
		attempts++
		if attempts > 64 {
			break
		}
		var root any
		dec := json.NewDecoder(bytes.NewReader(data[i:]))
		if err := dec.Decode(&root); err == nil {
			return root, i, nil
		}
	}
	return nil, -1, fmt.Errorf("未找到可解析的 JSON 对象或数组")
}

func evalJSONQuery(root any, query string) (any, error) {
	query = strings.TrimSpace(query)
	if query == "" || query == "$" {
		return root, nil
	}
	query = strings.TrimPrefix(query, "$")
	query = strings.TrimPrefix(query, ".")
	if query == "" {
		return root, nil
	}
	return evalJSONParts(root, strings.Split(query, "."))
}

func evalJSONParts(value any, parts []string) (any, error) {
	if len(parts) == 0 {
		return value, nil
	}
	part := strings.TrimSpace(parts[0])
	if part == "" {
		return evalJSONParts(value, parts[1:])
	}

	name, brackets, err := parseJSONPart(part)
	if err != nil {
		return nil, err
	}
	if name != "" {
		obj, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("查询 %q 失败：当前值不是对象（实际类型 %T）%s", name, value, jsonValueKeysHint(value))
		}
		value, ok = obj[name]
		if !ok {
			return nil, fmt.Errorf("查询 %q 失败：字段不存在；可用字段: %s", name, jsonObjectKeys(obj))
		}
	}

	for _, bracket := range brackets {
		arr, ok := value.([]any)
		if !ok {
			return nil, fmt.Errorf("查询 %q 失败：当前值不是数组（实际类型 %T）%s", part, value, jsonValueKeysHint(value))
		}
		if bracket == "*" {
			out := make([]any, 0, len(arr))
			for _, item := range arr {
				v, err := evalJSONParts(item, parts[1:])
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			return out, nil
		}
		idx, err := strconv.Atoi(bracket)
		if err != nil || idx < 0 || idx >= len(arr) {
			return nil, fmt.Errorf("查询 %q 失败：数组索引 %q 越界（数组长度 %d）", part, bracket, len(arr))
		}
		value = arr[idx]
	}
	return evalJSONParts(value, parts[1:])
}

// jsonObjectKeys 返回可用于下一步查询的对象字段摘要。
func jsonObjectKeys(obj map[string]any) string {
	if len(obj) == 0 {
		return "(空对象)"
	}
	keys := make([]string, 0, len(obj))
	for key := range obj {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	const maxKeys = 20
	if len(keys) > maxKeys {
		keys = append(keys[:maxKeys], "…")
	}
	return strings.Join(keys, ", ")
}

// jsonValueKeysHint 在类型不符时给出对象字段或数组长度提示。
func jsonValueKeysHint(value any) string {
	switch typed := value.(type) {
	case map[string]any:
		return "；可用字段: " + jsonObjectKeys(typed)
	case []any:
		return fmt.Sprintf("；数组长度: %d", len(typed))
	default:
		return ""
	}
}

func parseJSONPart(part string) (string, []string, error) {
	open := strings.IndexByte(part, '[')
	if open < 0 {
		return part, nil, nil
	}
	name := part[:open]
	if strings.Contains(part[open:], "]") == false {
		return "", nil, fmt.Errorf("查询路径 %q 的方括号未闭合", part)
	}
	var brackets []string
	rest := part[open:]
	for len(rest) > 0 {
		if rest[0] != '[' {
			return "", nil, fmt.Errorf("查询路径 %q 格式无效", part)
		}
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return "", nil, fmt.Errorf("查询路径 %q 的方括号未闭合", part)
		}
		brackets = append(brackets, rest[1:end])
		rest = rest[end+1:]
	}
	return name, brackets, nil
}
