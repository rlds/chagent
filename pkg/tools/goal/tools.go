package goal

import (
	"encoding/json"
	"fmt"
	"math"

	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

// goal 工具对外声明的提示元数据。
// 并作为能力工具（capability tooling）呈现。
const (
	PromptLayer  = toolshared.ToolPromptLayerCapability
	PromptSlot   = toolshared.ToolPromptSlotTooling
	PromptSource = toolshared.ToolPromptSourceRegistry
)

const defaultListLimit = 20

// goalPromptMetadata 由三个 goal 工具共用。
func goalPromptMetadata() toolshared.PromptMetadata {
	return toolshared.PromptMetadata{Layer: PromptLayer, Slot: PromptSlot, Source: PromptSource}
}

// managerError 把 manager 初始化失败渲染为工具错误。
func managerError(name string) *toolshared.ToolResult {
	return toolshared.ErrorResult(fmt.Sprintf("错误：%s 不可用：goal manager 未初始化（需要工作区 workspace）", name))
}

// goalView 是面向模型的稳定 JSON 结构，用于描述单个 goal。
type goalView struct {
	ID        string   `json:"id"`
	Objective string   `json:"objective"`
	Status    string   `json:"status"`
	CreatedAt string   `json:"created_at"`
	UpdatedAt string   `json:"updated_at"`
	Evidence  []string `json:"evidence"`
	Note      string   `json:"note,omitempty"`
}

type goalEnvelope struct {
	Goal *goalView `json:"goal"`
}

type goalListEnvelope struct {
	Goals     []Summary     `json:"goals"`
	Count     int           `json:"count"`
	Limit     int           `json:"limit"`
	Truncated bool          `json:"truncated"`
	Skipped   []SkippedFile `json:"skipped,omitempty"`
}

func toGoalView(goal Goal) *goalView {
	evidence := append([]string{}, goal.Evidence...)
	if evidence == nil {
		evidence = []string{}
	}
	return &goalView{
		ID:        goal.ID,
		Objective: goal.Objective,
		Status:    goal.Status,
		CreatedAt: goal.CreatedAt,
		UpdatedAt: goal.UpdatedAt,
		Evidence:  evidence,
		Note:      goal.Note,
	}
}

func marshalResult(value any) *toolshared.ToolResult {
	data, err := json.Marshal(value)
	if err != nil {
		return toolshared.ErrorResult("错误：无法编码 goal 结果：" + err.Error())
	}
	return toolshared.NewToolResult(string(data))
}

func toolError(action string, err error) *toolshared.ToolResult {
	if err == nil {
		return toolshared.ErrorResult("错误：" + action)
	}
	return toolshared.ErrorResult("错误：" + action + "：" + err.Error())
}

// getStringArg 读取一个可选的字符串参数。
func getStringArg(args map[string]any, key string) (string, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return "", false, nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", false, fmt.Errorf("%s 必须是字符串，实际为 %T", key, raw)
	}
	return value, true, nil
}

// getIntArg 从 JSON 解码后的输入中读取一个可选的整数参数。
func getIntArg(args map[string]any, key string) (int, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	switch value := raw.(type) {
	case float64:
		if math.Trunc(value) != value {
			return 0, false, fmt.Errorf("%s 必须是整数，实际为 %v", key, value)
		}
		if value > math.MaxInt32 || value < math.MinInt32 {
			return 0, false, fmt.Errorf("%s 超出范围：%v", key, value)
		}
		return int(value), true, nil
	case int:
		return value, true, nil
	case int64:
		return int(value), true, nil
	default:
		return 0, false, fmt.Errorf("%s 必须是整数，实际为 %T", key, raw)
	}
}

// getStringSliceArg 读取一个可选的字符串数组参数；为便于模型使用，
// 单个字符串会被接受为只含一个元素的列表。
func getStringSliceArg(args map[string]any, key string) ([]string, bool, error) {
	raw, exists := args[key]
	if !exists || raw == nil {
		return nil, false, nil
	}
	switch value := raw.(type) {
	case string:
		return []string{value}, true, nil
	case []string:
		return append([]string{}, value...), true, nil
	case []any:
		out := make([]string, 0, len(value))
		for i, item := range value {
			text, ok := item.(string)
			if !ok {
				return nil, false, fmt.Errorf("%s[%d] 必须是字符串，实际为 %T", key, i, item)
			}
			out = append(out, text)
		}
		return out, true, nil
	default:
		return nil, false, fmt.Errorf("%s 必须是字符串数组，实际为 %T", key, raw)
	}
}
