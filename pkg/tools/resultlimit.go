// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package tools

import (
	"fmt"
	"strings"
	"sync"

	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/tokenizer"
)

// 工具结果体积治理：所有工具结果在离开 ToolRegistry 之前都会经过
// ToolResultLimiter。它只改写模型可见文本（ForLLM），不会改变
// ToolResult 的结构、错误语义、媒体引用或 ForUser 内容。
//
// 设计目标（任务书 T-TOOL-02）：
//   - 默认单个结果 ≤ 4000 token（用 pkg/tokenizer 估算模型可见内容）；
//   - 超限时保留 head+tail，并给出明确的截断标记；
//   - 注入 SpillWriter 时先把完整内容落盘，再把定位符写入标记，
//     模型可以用 read_file 读取被省略的中段；
//   - 没有 SpillWriter（没有可用工作区）时降级为 head+tail 截断；
//   - 首方工具保留自己的字节级输出边界（read_file 64KiB/exec 1MiB），
//     MCP 工具对齐 16KiB；这些边界在配置调大 token 上限后仍然生效。
//
// 该层不导入 pkg/agent（避免循环依赖）；agent 侧只需把 SpillStore.Save
// 作为 SpillWriter 注入 ToolRegistry.SetResultSpillWriter 即可。

const (
	// DefaultResultMaxTokens 是单个工具结果模型可见部分的默认 token 上限。
	// 对应配置项 tools.result_limits.max_tokens（由 Lead 在 config 接线）。
	DefaultResultMaxTokens = 4000

	// 首方工具已有的字节级输出边界。保留为每工具上限，使配置调大
	// max_tokens 时也不会突破工具自身声明过的输出规模。
	ReadFileResultMaxBytes = 64 * 1024 // read_file 单次读取上限
	ExecResultMaxBytes     = 1 << 20   // exec 输出缓冲上限 1MiB
	MCPResultMaxBytes      = 16 * 1024 // MCP 内联文本上限 16KiB

	// 截断时保留内容在 head 与 tail 之间的比例（60% / 40%）。
	resultTruncationHeadParts = 6
	resultTruncationTailParts = 4

	// resultTruncationMarkerTag 用于幂等判断：已经带本层标记的内容不再重复截断。
	resultTruncationMarkerTag = "[工具结果已截断"
)

// SpillWriter 把超限工具结果的完整内容持久化，并返回模型之后可读取的定位符。
//
// 签名与 agent.SpillStore.Save 完全一致，因此 Lead 可以直接注入
// registry.SetResultSpillWriter(store.Save)。nil writer 表示禁用 spill，
// 限长层会降级为 head+tail 截断。
type SpillWriter func(sessionKey, label, content string) (path string, err error)

// ResultLimits 是工具结果限长策略。
//
// 零值字段会回退到默认值（DefaultResultLimits）。显式提供的
// PerToolMaxTokens / PerToolMaxBytes 映射会整体替换默认值，便于调用方
// 清空或完全自定义每工具上限。
type ResultLimits struct {
	// MaxTokens 是默认的模型可见 token 上限；<=0 时回退到 DefaultResultMaxTokens。
	MaxTokens int
	// PerToolMaxTokens 按工具名覆盖 token 上限；0 或负数条目被忽略。
	PerToolMaxTokens map[string]int
	// PerToolMaxBytes 按工具名覆盖模型可见文本的字节上限；0 表示不额外限制。
	// 未提供该映射时使用首方工具默认值（read_file/exec/MCP）。
	PerToolMaxBytes map[string]int
	// Spill 在内容超限时持久化完整内容；nil 时降级为 head+tail 截断。
	// SetLimits 在字段为空时会保留已有的 spill writer，因此配置接线与
	// spill 注入可以任意顺序执行。
	Spill SpillWriter
}

// DefaultResultLimits 返回默认策略：4000 token/结果，并保留首方工具的
// 字节级天花板（read_file 64KiB、exec 1MiB；MCP 工具由 metadata 识别后
// 应用 16KiB）。
func DefaultResultLimits() ResultLimits {
	return ResultLimits{
		MaxTokens: DefaultResultMaxTokens,
		PerToolMaxBytes: map[string]int{
			"read_file": ReadFileResultMaxBytes,
			"exec":      ExecResultMaxBytes,
		},
	}
}

func cloneIntMap(in map[string]int) map[string]int {
	if in == nil {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneResultLimits(in ResultLimits) ResultLimits {
	return ResultLimits{
		MaxTokens:        in.MaxTokens,
		PerToolMaxTokens: cloneIntMap(in.PerToolMaxTokens),
		PerToolMaxBytes:  cloneIntMap(in.PerToolMaxBytes),
		Spill:            in.Spill,
	}
}

// normalizeResultLimits 把调用方提供的策略补全为可用策略。
func normalizeResultLimits(in ResultLimits) ResultLimits {
	defaults := DefaultResultLimits()
	out := cloneResultLimits(in)
	if out.MaxTokens <= 0 {
		out.MaxTokens = defaults.MaxTokens
	}
	if out.PerToolMaxTokens == nil {
		out.PerToolMaxTokens = cloneIntMap(defaults.PerToolMaxTokens)
	}
	if out.PerToolMaxBytes == nil {
		out.PerToolMaxBytes = cloneIntMap(defaults.PerToolMaxBytes)
	}
	return out
}

// ToolResultLimiter 对工具结果施加统一上限，是 T-TOOL-02 与 T-MEM-05
// 共用的冻结接口。零值不可用；请用 NewToolResultLimiter 构造。
//
// 所有方法都可以并发调用。
type ToolResultLimiter struct {
	mu     sync.RWMutex
	limits ResultLimits
}

// NewToolResultLimiter 用给定策略构造限长器；零值字段回退到默认策略。
func NewToolResultLimiter(limits ResultLimits) *ToolResultLimiter {
	return &ToolResultLimiter{limits: normalizeResultLimits(limits)}
}

// SetLimits 原子替换限长策略。
//
// 若 limits.Spill 为空，则保留当前已注入的 spill writer（便于配置接线
// 与 spill 注入以任意顺序执行）；要禁用 spill 请调用 SetSpillWriter(nil)。
func (l *ToolResultLimiter) SetLimits(limits ResultLimits) {
	l.mu.Lock()
	defer l.mu.Unlock()
	normalized := normalizeResultLimits(limits)
	if normalized.Spill == nil {
		normalized.Spill = l.limits.Spill
	}
	l.limits = normalized
}

// SetSpillWriter 注入/替换 spill 写入器，保留其余上限配置。
func (l *ToolResultLimiter) SetSpillWriter(writer SpillWriter) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limits.Spill = writer
}

// Limits 返回当前策略的深拷贝，调用方可以安全修改返回值。
func (l *ToolResultLimiter) Limits() ResultLimits {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return cloneResultLimits(l.limits)
}

// estimatedResultTokens 估算模型可见文本的 token 数。
// 统一使用 pkg/tokenizer（与上下文预算共用同一套 CJK 加权启发式），
// 避免结果上限与预算检查各自使用不同口径。
func estimatedResultTokens(content string) int {
	return tokenizer.EstimateMessageTokens(providers.Message{Role: "tool", Content: content})
}

// EstimateResultTokens 返回一段模型可见文本的 token 估算值。
//
// 它复用 pkg/tokenizer 的 CJK 加权启发式，供 T-MEM-05 等每请求裁剪逻辑
// 与本限长层使用同一口径，避免两处预算口径不一致。
func EstimateResultTokens(content string) int {
	return estimatedResultTokens(content)
}

// LimitResult 对单个工具结果施加限长，返回（可能被改写的）同一结果。
//
// tool 用于识别 MCP 工具以选择字节级上限；toolName 用于每工具覆盖和
// spill 文件名标签。sessionKey 由 agent 通过 ToolSessionContext 注入，
// 作为 spill 的会话作用域；为空时由 SpillWriter 自行处理。
func (l *ToolResultLimiter) LimitResult(
	result *ToolResult,
	tool Tool,
	toolName, sessionKey string,
) *ToolResult {
	if result == nil {
		return nil
	}
	limits := l.Limits()

	maxTokens, maxBytes := limits.limitFor(tool, toolName)

	// ContentForLLM 会追加 ResponseHandled/工件提示；这些也是模型可见内容，
	// 必须计入上限。fallbackBase 与 ContentForLLM 的 Err 回退保持一致。
	base := result.ForLLM
	if base == "" && result.Err != nil {
		base = result.Err.Error()
	}
	if base == "" {
		return result
	}

	visible := result.ContentForLLM()
	if visible == "" {
		return result
	}

	// 幂等：已带本层标记的结果不再重复截断。
	if strings.Contains(base, resultTruncationMarkerTag) {
		return result
	}

	if !exceedsResultLimit(visible, maxTokens, maxBytes) {
		return result
	}

	// ContentForLLM 追加的固定后缀（可能为空）。截断后该后缀仍会被追加，
	// 所以在预算中预先扣除，保证最终模型可见文本不超限。
	notes := ""
	if strings.HasPrefix(visible, base) {
		notes = visible[len(base):]
	}

	spillPath, spillErr := l.saveSpill(limits.Spill, sessionKey, toolName, visible)
	if spillErr != nil {
		logger.WarnCF("tools", "Tool result spill failed; falling back to head+tail truncation",
			map[string]any{
				"tool":  toolName,
				"error": spillErr.Error(),
			})
	}

	marker := buildResultTruncationMarker(visible, maxTokens, spawnMarkerHint(spillPath, spillErr))
	limited := fitResultHeadTail(base, notes, marker, maxTokens, maxBytes)

	logger.DebugCF("tools", "Tool result truncated to model-visible limit",
		map[string]any{
			"tool":           toolName,
			"original_bytes": len(visible),
			"limited_bytes":  len(limited),
			"max_tokens":     maxTokens,
			"spilled":        spillPath != "",
		})

	result.ForLLM = limited
	return result
}

// limitFor 解析某个工具生效的 token/字节上限。
func (l ResultLimits) limitFor(tool Tool, toolName string) (maxTokens, maxBytes int) {
	maxTokens = l.MaxTokens
	if maxTokens <= 0 {
		maxTokens = DefaultResultMaxTokens
	}
	if override, ok := l.PerToolMaxTokens[toolName]; ok && override > 0 {
		maxTokens = override
	}

	if override, ok := l.PerToolMaxBytes[toolName]; ok {
		maxBytes = override
	}
	// MCP 工具（包括动态发现的未知工具）对齐内联文本上限。
	if maxBytes <= 0 && isMCPResultTool(tool) {
		maxBytes = MCPResultMaxBytes
	}
	return maxTokens, maxBytes
}

// isMCPResultTool 报告工具是否属于 MCP 组。
func isMCPResultTool(tool Tool) bool {
	provider, ok := tool.(PromptMetadataProvider)
	if !ok {
		return false
	}
	return provider.PromptMetadata().Slot == ToolPromptSlotMCP
}

func exceedsResultLimit(content string, maxTokens, maxBytes int) bool {
	if maxBytes > 0 && len(content) > maxBytes {
		return true
	}
	return maxTokens > 0 && estimatedResultTokens(content) > maxTokens
}

// saveSpill 在注入 writer 时把完整模型可见内容落盘。任何失败都只记录并降级。
func (l *ToolResultLimiter) saveSpill(
	writer SpillWriter,
	sessionKey, toolName, content string,
) (path string, err error) {
	if writer == nil {
		return "", nil
	}
	label := "tool-result-" + toolName
	path, err = writer(sessionKey, label, content)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("spill writer returned empty path")
	}
	return path, nil
}

// spawnMarkerHint 生成截断提示中关于完整内容的说明。
func spawnMarkerHint(spillPath string, spillErr error) string {
	switch {
	case spillPath != "":
		return fmt.Sprintf("完整内容已保存至 %s，可用 read_file 读取", spillPath)
	case spillErr != nil:
		return "spill 保存失败，仅保留头尾；请缩小查询范围或分页读取"
	default:
		return "无可用 spill 存储，仅保留头尾；请缩小查询范围或分页读取"
	}
}

// buildResultTruncationMarker 构造模型可见的截断标记，包含原始规模、
// 上限以及完整内容的定位符（若有）。
func buildResultTruncationMarker(content string, maxTokens int, hint string) string {
	return fmt.Sprintf(
		"\n…%s：原始 %d 字节 / 约 %d tokens，模型可见上限 %d tokens。%s]…\n",
		resultTruncationMarkerTag,
		len(content),
		estimatedResultTokens(content),
		maxTokens,
		hint,
	)
}

// fitResultHeadTail 在 token/字节双预算下寻找能保留的最长 head+tail。
//
// 候选文本 = head + marker + tail + notes。因为 token 估算对字符数单调不减，
// 可以二分搜索保留的 rune 数。若连 marker 本身都超限（配置了极小的上限），
// 返回 marker+notes 作为尽力而为的结果，绝不放大结果。
func fitResultHeadTail(base, notes, marker string, maxTokens, maxBytes int) string {
	runes := []rune(base)

	candidate := func(keep int) string {
		if keep <= 0 {
			return marker + notes
		}
		if keep > len(runes) {
			keep = len(runes)
		}
		head := keep * resultTruncationHeadParts /
			(resultTruncationHeadParts + resultTruncationTailParts)
		if head < 1 {
			head = 1
		}
		tail := keep - head
		var b strings.Builder
		b.Grow(len(base) + len(marker) + len(notes))
		b.WriteString(string(runes[:head]))
		b.WriteString(marker)
		if tail > 0 {
			b.WriteString(string(runes[len(runes)-tail:]))
		}
		b.WriteString(notes)
		return b.String()
	}

	fits := func(candidate string) bool {
		return !exceedsResultLimit(candidate, maxTokens, maxBytes)
	}

	// 极限情况：marker 自身超过上限时只能返回 marker（best effort）。
	if !fits(candidate(0)) {
		return candidate(0)
	}

	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if fits(candidate(mid)) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return candidate(lo)
}
