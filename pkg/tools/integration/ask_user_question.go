package integrationtools

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rlds/chagent/pkg/constants"
)

// AskUserQuestionToolName 是交互提问工具的模型可见名称。
const AskUserQuestionToolName = "ask_user_question"

const (
	// AskUserQuestionDefaultTimeoutSeconds 是省略 timeout_seconds 时的默认等待秒数。
	AskUserQuestionDefaultTimeoutSeconds = 300
	// AskUserQuestionMaxTimeoutSeconds 是等待用户回答的硬上限（30 分钟）。
	AskUserQuestionMaxTimeoutSeconds = 1800
	// AskUserQuestionDefaultMaxOptions 是 options 允许的默认最大选项数。
	AskUserQuestionDefaultMaxOptions = 6
	// AskUserQuestionMinOptions 是提供 options 时的最少选项数。
	AskUserQuestionMinOptions = 2
	// AskUserQuestionMaxQuestionRunes 是 question 参数的最大字符数。
	AskUserQuestionMaxQuestionRunes = 2000
)

// AskStatus 是交互提问的终态。工具契约固定为四态：
// answered / timeout / canceled / error。
type AskStatus string

const (
	// AskStatusAnswered 表示用户已回答，Answer 携带回答内容。
	AskStatusAnswered AskStatus = "answered"
	// AskStatusTimeout 表示等待超过 timeout_seconds 仍无回答。
	AskStatusTimeout AskStatus = "timeout"
	// AskStatusCanceled 表示等待被取消（例如用户 /stop 或回合中止）。
	AskStatusCanceled AskStatus = "canceled"
	// AskStatusError 表示提问未开始等待即失败（无有效交互目标/已有 pending 等）。
	AskStatusError AskStatus = "error"
)

// AskRequest 是向宿主（agent 循环）发起的交互提问请求。
//
// Channel/ChatID 来自当前回合的工具上下文，是 pending 的唯一路由键；
// AgentID/SessionKey/Workspace 仅用于观测与取消作用域，不参与路由。
type AskRequest struct {
	Channel       string
	ChatID        string
	AgentID       string
	SessionKey    string
	Workspace     string
	Question      string
	Options       []string
	AllowFreeText bool
	Timeout       time.Duration
}

// AskResult 是宿主返回的提问结果。
type AskResult struct {
	Status AskStatus
	// Answer 是用户回答的原始文本（answered 态有效）。
	Answer string
	// OptionIndex 是命中的选项编号（1 起，0 表示未命中选项）。
	OptionIndex int
	// Message 是 error 态的失败原因（或宿主补充说明）。
	Message string
}

// AskFunc 由宿主注入：阻塞等待用户回答，并在四态之一返回。
// 无有效交互目标或同一目标已有 pending 时必须立即返回 error（不得阻塞）。
type AskFunc func(ctx context.Context, req AskRequest) AskResult

// AskUserQuestionOptions 配置 ask_user_question 的默认参数。
type AskUserQuestionOptions struct {
	// DefaultTimeoutSeconds 是省略 timeout_seconds 时的默认等待秒数；
	// 非正回退 300，超过 1800 夹紧。
	DefaultTimeoutSeconds int
	// MaxOptions 是 options 允许的最大元素数；非正回退 6，夹紧到 [2, 6]。
	MaxOptions int
}

// AskUserQuestionTool 是阻塞式交互提问工具。
//
// 提问等待只阻塞当前回合 worker，不占用 agent 主循环：问题经既有
// outbound 消息发送，用户在 web/mole 的回复经既有 client→server→pico
// 入站链路返回，由宿主按 channel+chatID 交付给等待中的调用。
type AskUserQuestionTool struct {
	askFn                 AskFunc
	defaultTimeoutSeconds int
	maxOptions            int
}

// NewAskUserQuestionTool 创建交互提问工具。
func NewAskUserQuestionTool(opts AskUserQuestionOptions) *AskUserQuestionTool {
	return &AskUserQuestionTool{
		defaultTimeoutSeconds: normalizeAskTimeoutSeconds(opts.DefaultTimeoutSeconds),
		maxOptions:            normalizeAskMaxOptions(opts.MaxOptions),
	}
}

// SetAskFunc 注入宿主的阻塞提问回调。未注入时工具返回 error（不阻塞）。
func (t *AskUserQuestionTool) SetAskFunc(fn AskFunc) {
	t.askFn = fn
}

// Name 实现 tools.Tool。
func (t *AskUserQuestionTool) Name() string {
	return AskUserQuestionToolName
}

// Description 实现 tools.Tool。该描述只在工具被注册（显式启用）后才会
// 出现在模型上下文中，因此默认关闭时模型看不到任何提问指引。
func (t *AskUserQuestionTool) Description() string {
	return "向当前对话的用户提问，并阻塞等待回答。仅在缺少关键信息、需要用户在多个方案间选择，或执行前必须获得确认时使用；" +
		"问题会以普通消息发送到 web/mole。options 可选（2~6 个纯文本选项，自动编号），用户可回复编号或自由文本。" +
		"等待有超时上限；同一对话同时只能有一个未回答的提问。返回 answered / timeout / canceled / error 四态之一。"
}

// Parameters 实现 tools.Tool。参数 schema 使用中文描述。
func (t *AskUserQuestionTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"question": map[string]any{
				"type":        "string",
				"description": "必填：要询问用户的问题，纯文本，最多 2000 字符。",
				"maxLength":   AskUserQuestionMaxQuestionRunes,
			},
			"options": map[string]any{
				"type":        "array",
				"description": "可选：2~6 个互不相同的纯文本选项；提供后会在问题消息中自动编号，用户可直接回复编号。",
				"items": map[string]any{
					"type": "string",
				},
				"minItems": AskUserQuestionMinOptions,
				"maxItems": AskUserQuestionDefaultMaxOptions,
			},
			"allow_free_text": map[string]any{
				"type":        "boolean",
				"description": "可选：是否允许用户回复选项之外的自由文本，默认 true。",
			},
			"timeout_seconds": map[string]any{
				"type":        "integer",
				"description": "可选：等待用户回答的秒数，默认 300，上限 1800。",
				"minimum":     1,
				"maximum":     AskUserQuestionMaxTimeoutSeconds,
			},
		},
		"required": []string{"question"},
	}
}

// ConcurrencySafe 声明该工具独占：等待用户回答期间不应与其他工具并批执行。
func (t *AskUserQuestionTool) ConcurrencySafe() bool { return false }

// Execute 实现 tools.Tool：校验参数并调用注入的 AskFunc 阻塞等待。
func (t *AskUserQuestionTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	question, _, err := getStringArg(args, "question")
	if err != nil {
		return ErrorResult("错误：question 参数无效：" + err.Error())
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return ErrorResult("错误：question 为必填项，且不能为空。")
	}
	if utf8.RuneCountInString(question) > AskUserQuestionMaxQuestionRunes {
		return ErrorResult(fmt.Sprintf(
			"错误：question 最多 %d 个字符，当前 %d 个。",
			AskUserQuestionMaxQuestionRunes, utf8.RuneCountInString(question),
		))
	}

	options, hasOptions, err := getStringSliceArg(args, "options")
	if err != nil {
		return ErrorResult("错误：options 参数无效：" + err.Error())
	}
	options = append([]string(nil), options...)
	if hasOptions {
		if len(options) < AskUserQuestionMinOptions {
			return ErrorResult(fmt.Sprintf(
				"错误：提供 options 时至少需要 %d 个选项，当前 %d 个。",
				AskUserQuestionMinOptions, len(options),
			))
		}
		if len(options) > t.maxOptions {
			return ErrorResult(fmt.Sprintf(
				"错误：options 最多允许 %d 个选项，当前 %d 个。",
				t.maxOptions, len(options),
			))
		}
	}

	allowFreeText := true
	if raw, exists := args["allow_free_text"]; exists && raw != nil {
		parsed, parseErr := askBoolArg(raw)
		if parseErr != nil {
			return ErrorResult("错误：allow_free_text 参数无效：" + parseErr.Error())
		}
		allowFreeText = parsed
	}

	timeoutSeconds := t.defaultTimeoutSeconds
	if raw, exists := args["timeout_seconds"]; exists && raw != nil {
		parsed, parseErr := getInt64Arg(args, "timeout_seconds", 0)
		if parseErr != nil {
			return ErrorResult("错误：timeout_seconds 参数无效：" + parseErr.Error())
		}
		timeoutSeconds = int(parsed)
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = t.defaultTimeoutSeconds
	}
	if timeoutSeconds > AskUserQuestionMaxTimeoutSeconds {
		timeoutSeconds = AskUserQuestionMaxTimeoutSeconds
	}

	channel := strings.TrimSpace(ToolChannel(ctx))
	chatID := strings.TrimSpace(ToolChatID(ctx))
	// 只校验“有效交互目标”：必须有 channel+chatID，且不能是 cli/system/subagent
	// 这类内部 channel（问题无法送达真实外部会话）。该失败立即返回，不阻塞。
	if channel == "" || chatID == "" || constants.IsInternalChannel(channel) {
		return ErrorResult(
			"错误：当前回合没有有效的交互目标（缺少可用的 channel/chatID），无法向用户提问；" +
				"请直接基于已有信息继续执行，或说明需要用户补充的信息。",
		)
	}
	if t.askFn == nil {
		return ErrorResult("错误：交互提问未配置，无法向用户提问。")
	}

	result := t.askFn(ctx, AskRequest{
		Channel:       channel,
		ChatID:        chatID,
		AgentID:       strings.TrimSpace(ToolAgentID(ctx)),
		SessionKey:    strings.TrimSpace(ToolSessionKey(ctx)),
		Question:      question,
		Options:       options,
		AllowFreeText: allowFreeText,
		Timeout:       time.Duration(timeoutSeconds) * time.Second,
	})

	switch result.Status {
	case AskStatusAnswered:
		answer := strings.TrimSpace(result.Answer)
		content := "用户回答：" + answer
		if answer == "" {
			content = "用户回答：（空回复）"
		}
		if result.OptionIndex > 0 {
			content += fmt.Sprintf("（选项 %d）", result.OptionIndex)
		}
		return &ToolResult{ForLLM: content}
	case AskStatusTimeout:
		return &ToolResult{
			ForLLM: fmt.Sprintf(
				"等待用户回答超时（%d 秒），用户未回复。请基于已有信息继续，或说明需要用户补充的信息。",
				timeoutSeconds,
			),
		}
	case AskStatusCanceled:
		return &ToolResult{
			ForLLM: "提问已取消（用户停止或回合中止），用户未回答。",
		}
	case AskStatusError:
		message := strings.TrimSpace(result.Message)
		if message == "" {
			message = "交互提问失败。"
		}
		return ErrorResult(message)
	default:
		return ErrorResult(fmt.Sprintf("错误：交互提问返回未知状态 %q。", result.Status))
	}
}

// FormatAskUserQuestionContent 把问题与编号选项渲染为普通 assistant 消息正文。
// 该正文不携带任何额外 payload 字段，web/mole 按普通消息展示。
func FormatAskUserQuestionContent(question string, options []string, allowFreeText bool) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(question))
	if len(options) > 0 {
		b.WriteString("\n\n")
		for i, option := range options {
			if i > 0 {
				b.WriteString("\n")
			}
			fmt.Fprintf(&b, "%d. %s", i+1, strings.TrimSpace(option))
		}
	}
	b.WriteString("\n\n")
	if len(options) > 0 && !allowFreeText {
		fmt.Fprintf(&b, "请回复选项编号（1~%d）；回复 /stop 可取消等待。", len(options))
	} else if len(options) > 0 {
		fmt.Fprintf(&b, "请回复选项编号（1~%d）或直接输入回答；回复 /stop 可取消等待。", len(options))
	} else {
		b.WriteString("请直接输入回答；回复 /stop 可取消等待。")
	}
	return b.String()
}

// MatchAskOption 在用户回答命中某个选项时返回 1 起的选项编号。
// 命中规则：忽略首尾空白与大小写后与选项文本完全一致，或等于选项编号。
func MatchAskOption(answer string, options []string) (int, bool) {
	trimmed := strings.TrimSpace(answer)
	if trimmed == "" {
		return 0, false
	}
	for i, option := range options {
		if strings.EqualFold(trimmed, strings.TrimSpace(option)) {
			return i + 1, true
		}
		if trimmed == strconv.Itoa(i+1) {
			return i + 1, true
		}
	}
	return 0, false
}

func normalizeAskTimeoutSeconds(value int) int {
	if value <= 0 {
		return AskUserQuestionDefaultTimeoutSeconds
	}
	if value > AskUserQuestionMaxTimeoutSeconds {
		return AskUserQuestionMaxTimeoutSeconds
	}
	return value
}

func normalizeAskMaxOptions(value int) int {
	if value <= 0 {
		return AskUserQuestionDefaultMaxOptions
	}
	if value < AskUserQuestionMinOptions {
		return AskUserQuestionMinOptions
	}
	if value > AskUserQuestionDefaultMaxOptions {
		return AskUserQuestionDefaultMaxOptions
	}
	return value
}

// askBoolArg 容忍 bool 与 "true"/"false" 字符串（hook 可能改写参数类型）。
func askBoolArg(raw any) (bool, error) {
	switch v := raw.(type) {
	case bool:
		return v, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return false, fmt.Errorf("期望布尔值，实际为 %q", v)
	default:
		return false, fmt.Errorf("期望布尔值，实际为 %T", raw)
	}
}
