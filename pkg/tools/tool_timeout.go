package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

const (
	// ToolTimeoutParam 是框架注入所有工具定义的通用可选参数名，
	// 允许模型按本次调用自主控制执行超时（秒）。该参数由注册表消费，
	// 不会传给具体工具实现或 MCP 服务端。
	ToolTimeoutParam = "tool_timeout_seconds"

	// DefaultExecuteTimeout 是单次工具执行的默认超时上限。
	DefaultExecuteTimeout = 300 * time.Second
	// DefaultMaxExecuteTimeout 是模型通过 ToolTimeoutParam 可请求的默认上限。
	DefaultMaxExecuteTimeout = 3600 * time.Second
)

// toolTimeoutSpec 描述当前注册表的执行超时策略（默认值与模型可请求上限）。
type toolTimeoutSpec struct {
	defaultTimeout time.Duration
	maxTimeout     time.Duration
}

func (s toolTimeoutSpec) maxSeconds() int64 {
	if s.maxTimeout <= 0 {
		return 0
	}
	return int64(s.maxTimeout / time.Second)
}

// parseToolTimeoutParam 解析并从工具实参中分离通用超时参数。
// 返回剥离通用参数后的副本（不修改调用方 map）、请求的超时、是否显式指定。
func parseToolTimeoutParam(
	args map[string]any,
	maxTimeout time.Duration,
) (map[string]any, time.Duration, bool, error) {
	if args == nil {
		return nil, 0, false, nil
	}
	raw, exists := args[ToolTimeoutParam]
	if !exists {
		return args, 0, false, nil
	}

	clean := make(map[string]any, len(args))
	for key, value := range args {
		if key == ToolTimeoutParam {
			continue
		}
		clean[key] = value
	}
	node := toolTimeoutSpec{maxTimeout: maxTimeout}
	maxSec := node.maxSeconds()
	if raw == nil {
		return clean, 0, false, nil
	}

	seconds, ok := toolTimeoutSecondsValue(raw)
	if !ok {
		return nil, 0, false, fmt.Errorf(
			"%s 必须是 1-%d 之间的整数秒",
			ToolTimeoutParam, maxSec,
		)
	}
	if seconds < 1 {
		return nil, 0, false, fmt.Errorf(
			"%s 必须大于等于 1 秒（允许范围 1-%d 秒）",
			ToolTimeoutParam, maxSec,
		)
	}
	if maxSec > 0 && seconds > maxSec {
		return nil, 0, false, fmt.Errorf(
			"%s=%d 超出允许范围（1-%d 秒）；请调低后重试",
			ToolTimeoutParam, seconds, maxSec,
		)
	}
	if seconds > math.MaxInt64/int64(time.Second) {
		return nil, 0, false, fmt.Errorf(
			"%s=%d 超出允许范围（1-%d 秒）",
			ToolTimeoutParam, seconds, maxSec,
		)
	}
	return clean, time.Duration(seconds) * time.Second, true, nil
}

// toolTimeoutSecondsValue 把模型/JSON 传入的数字规范为整数秒。
func toolTimeoutSecondsValue(raw any) (int64, bool) {
	switch v := raw.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, false
		}
		if v < math.MinInt64 || v > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case float32:
		if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || math.Trunc(float64(v)) != float64(v) {
			return 0, false
		}
		return int64(v), true
	case int:
		return int64(v), true
	case int8:
		return int64(v), true
	case int16:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case uint8:
		return int64(v), true
	case uint16:
		return int64(v), true
	case uint32:
		return int64(v), true
	case uint64:
		if v > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case json.Number:
		parsed, err := strconv.ParseInt(v.String(), 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

// withToolTimeoutContext 把模型显式指定的超时预算写入工具上下文，
// 供内部带固定默认超时的工具（如网络请求/搜索）按模型预算放宽。
func withToolTimeoutContext(ctx context.Context, timeout time.Duration, explicit bool) context.Context {
	if !explicit || timeout <= 0 {
		return ctx
	}
	return toolshared.WithToolTimeoutOverride(ctx, timeout)
}
