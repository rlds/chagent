package utils

import "regexp"

// sensitiveArgumentKeyPattern 匹配常见密钥类 JSON 键，并把其值替换为 ***。
//
// 工具参数会以预览形式写入 gateway 日志（本地文件），而 FilterSensitiveData
// 只作用于送入 LLM 的内容。日志侧在这里做一次结构化掩码，避免 api_key/token
// 等以明文落盘。
var sensitiveArgumentKeyPattern = regexp.MustCompile(
	`(?i)"([^"]*(?:api[_-]?key|token|secret|password|passwd|authorization|credential|private[_-]?key|access[_-]?key|cookie)[^"]*)"(\s*:\s*)("(?:[^"\\]|\\.)*"|[^,}\s]+)`,
)

// MaskSensitiveJSONArguments 对 JSON 文本中常见密钥键的值做掩码。
// 非 JSON 文本原样返回；只处理键值对形式，不改变键名与结构。
func MaskSensitiveJSONArguments(text string) string {
	if text == "" {
		return text
	}
	return sensitiveArgumentKeyPattern.ReplaceAllString(text, `"$1"$2"***"`)
}
