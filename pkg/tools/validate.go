package tools

import (
	"fmt"
	"math"
	"regexp"
	"unicode/utf8"
)

// AdditionalPropertiesAllowed 是工具可选实现的接口。实现该接口并返回 true
// 的工具（MCP/第三方工具）在参数 schema 未显式声明 "additionalProperties" 时
// 宽松处理未知属性；首方工具保持"缺省拒绝"的严格默认值。
type AdditionalPropertiesAllowed interface {
	AdditionalPropertiesAllowed() bool
}

// validateOptions 控制参数校验的严格程度。
type validateOptions struct {
	// allowAdditionalByDefault 在 schema 未显式声明 "additionalProperties" 时
	// 允许未知属性。JSON Schema 的默认语义是允许；首方工具历史上默认拒绝，
	// 因此这里显式区分两种模式，未显式声明时由工具的 AdditionalPropertiesAllowed
	// 能力决定。
	allowAdditionalByDefault bool
}

// validateToolArgs 根据类 JSON Schema 的 map 严格校验 args（首方工具默认）。
//
// 支持的 schema 关键字："type"、"properties"、"required"、
// "additionalProperties"、"enum"、"items"、"anyOf"、"minimum"、"maximum"、
// "minLength"、"maxLength"、"pattern"。关键字递归生效（嵌套对象与数组元素）。
func validateToolArgs(schema map[string]any, args map[string]any) error {
	return validateToolArgsWithOptions(schema, args, validateOptions{})
}

func validateToolArgsWithOptions(
	schema map[string]any,
	args map[string]any,
	opts validateOptions,
) error {
	if len(schema) == 0 {
		return nil
	}

	if args == nil {
		args = map[string]any{}
	}

	if err := checkRequired(schema, args); err != nil {
		return err
	}

	// 根级 anyOf：例如 load_image 的 {anyOf: [{required:[path]},{required:[url]}]}。
	if err := checkAnyOf("", args, schema, opts); err != nil {
		return err
	}

	propsRaw, ok := schema["properties"]
	if !ok {
		return nil // 未定义 properties —— 接受任意 args
	}

	props, ok := propsRaw.(map[string]any)
	if !ok {
		return nil
	}

	additional := allowsAdditional(schema, opts)

	for key, val := range args {
		propSchemaRaw, known := props[key]
		if !known {
			if !additional {
				return fmt.Errorf("unexpected property %q", key)
			}
			continue
		}
		propSchema, ok := propSchemaRaw.(map[string]any)
		if !ok {
			continue // 没有正确的 schema map 就无法校验
		}
		if err := validateValue(key, val, propSchema, opts); err != nil {
			return err
		}
	}

	return nil
}

// checkRequired 校验 schema["required"] 中列出的每个字段都存在于 args 中。
func checkRequired(schema map[string]any, args map[string]any) error {
	reqRaw, ok := schema["required"]
	if !ok {
		return nil
	}

	var required []string

	switch r := reqRaw.(type) {
	case []string:
		required = r
	case []any:
		for _, v := range r {
			s, ok := v.(string)
			if ok {
				required = append(required, s)
			}
		}
	default:
		return nil
	}

	for _, field := range required {
		if _, present := args[field]; !present {
			return fmt.Errorf("missing required property %q", field)
		}
	}
	return nil
}

// allowsAdditional 返回 schema 是否允许未声明的属性。显式 true/false 优先；
// 缺省（或 additionalProperties 为子 schema 等非布尔形式）时使用调用方提供的
// 默认值（首方工具拒绝，MCP/第三方工具允许）。
func allowsAdditional(schema map[string]any, opts validateOptions) bool {
	v, ok := schema["additionalProperties"]
	if !ok {
		return opts.allowAdditionalByDefault
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return opts.allowAdditionalByDefault
}

// validateValue 校验单个值是否匹配其属性的 schema：类型、anyOf、enum、
// 数值边界与字符串约束。
func validateValue(key string, val any, propSchema map[string]any, opts validateOptions) error {
	if err := checkType(key, val, propSchema, opts); err != nil {
		return err
	}
	if err := checkAnyOf(key, val, propSchema, opts); err != nil {
		return err
	}
	if err := checkEnum(key, val, propSchema); err != nil {
		return err
	}
	if err := checkNumericBounds(key, val, propSchema); err != nil {
		return err
	}
	return checkStringConstraints(key, val, propSchema)
}

// checkAnyOf 校验 value 至少满足 schema["anyOf"] 中的一个子 schema。
func checkAnyOf(key string, val any, schema map[string]any, opts validateOptions) error {
	raw, ok := schema["anyOf"]
	if !ok {
		return nil
	}
	branches := schemaMapList(raw)
	if len(branches) == 0 {
		return nil // 空的 anyOf 子句不产生约束
	}

	var firstErr error
	for _, branch := range branches {
		if err := validateAnyOfBranch(key, val, branch, opts); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		return nil
	}

	if key == "" {
		return fmt.Errorf("arguments do not match anyOf: %v", firstErr)
	}
	return fmt.Errorf("property %q: value does not match anyOf: %v", key, firstErr)
}

// validateAnyOfBranch 用单个 anyOf 子 schema 校验值。对象值还需要走
// required/properties/additionalProperties 的对象级校验。
func validateAnyOfBranch(key string, val any, branch map[string]any, opts validateOptions) error {
	if obj, ok := val.(map[string]any); ok {
		if err := validateToolArgsWithOptions(branch, obj, opts); err != nil {
			return err
		}
	}
	return validateValue(key, val, branch, opts)
}

// schemaMapList 把 anyOf 的多种可能表示（[]any、[]map[string]any）统一为
// map 切片。JSON 反序列化得到 []any，Go 字面量可能直接是 []map[string]any。
func schemaMapList(raw any) []map[string]any {
	switch list := raw.(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// checkType 校验 val 是否匹配 propSchema 中声明的 JSON Schema 类型。
// boolean 属性额外容忍字符串 "true"/"false"：BeforeTool hook 可能在参数
// 校验前把布尔值改写成字符串，工具侧的执行参数解析（getBoolArg）也保持
// 同样的字符串兼容。
func checkType(key string, val any, propSchema map[string]any, opts validateOptions) error {
	typeRaw, ok := propSchema["type"]
	if !ok {
		return nil // 无类型约束
	}
	typeName, ok := typeRaw.(string)
	if !ok {
		return nil
	}

	switch typeName {
	case "string":
		if _, ok := val.(string); !ok {
			return fmt.Errorf("property %q: expected string, got %T", key, val)
		}
	case "integer":
		switch v := val.(type) {
		case float64:
			if v != math.Trunc(v) {
				return fmt.Errorf("property %q: expected integer, got float64 with fractional part", key)
			}
		case int:
			// ok
		case int64:
			// ok
		default:
			return fmt.Errorf("property %q: expected integer, got %T", key, val)
		}
	case "number":
		switch val.(type) {
		case float64, int, int64:
			// ok
		default:
			return fmt.Errorf("property %q: expected number, got %T", key, val)
		}
	case "boolean":
		switch v := val.(type) {
		case bool:
			// ok
		case string:
			if v != "true" && v != "false" {
				return fmt.Errorf("property %q: expected boolean, got string %q", key, v)
			}
		default:
			return fmt.Errorf("property %q: expected boolean, got %T", key, val)
		}
	case "array":
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("property %q: expected array, got %T", key, val)
		}
		if err := checkArrayItems(key, arr, propSchema, opts); err != nil {
			return err
		}
	case "object":
		obj, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("property %q: expected object, got %T", key, val)
		}
		if err := validateToolArgsWithOptions(propSchema, obj, opts); err != nil {
			return fmt.Errorf("property %q: %w", key, err)
		}
	}

	return nil
}

// checkArrayItems 根据 "items" 子 schema 校验 arr 的每个元素。
func checkArrayItems(key string, arr []any, propSchema map[string]any, opts validateOptions) error {
	itemsRaw, ok := propSchema["items"]
	if !ok {
		return nil
	}
	itemSchema, ok := itemsRaw.(map[string]any)
	if !ok {
		return nil
	}
	for i, elem := range arr {
		elemKey := fmt.Sprintf("%s[%d]", key, i)
		if err := validateValue(elemKey, elem, itemSchema, opts); err != nil {
			return err
		}
	}
	return nil
}

// checkEnum 校验 val 是 propSchema 中允许的枚举值之一。
func checkEnum(key string, val any, propSchema map[string]any) error {
	enumRaw, ok := propSchema["enum"]
	if !ok {
		return nil
	}

	switch ev := enumRaw.(type) {
	case []any:
		for _, allowed := range ev {
			if val == allowed {
				return nil
			}
		}
	case []string:
		s, ok := val.(string)
		if ok {
			for _, allowed := range ev {
				if s == allowed {
					return nil
				}
			}
		}
	default:
		return nil // 未知的 enum 格式，跳过
	}

	return fmt.Errorf("property %q: value %v is not in enum", key, val)
}

// checkNumericBounds 校验 "minimum"/"maximum"。仅对数值生效。
func checkNumericBounds(key string, val any, propSchema map[string]any) error {
	num, ok := numericValue(val)
	if !ok {
		return nil
	}

	if minRaw, exists := propSchema["minimum"]; exists {
		if minVal, ok := numericValue(minRaw); ok && num < minVal {
			return fmt.Errorf("property %q: value %v is less than minimum %v", key, num, minVal)
		}
	}
	if maxRaw, exists := propSchema["maximum"]; exists {
		if maxVal, ok := numericValue(maxRaw); ok && num > maxVal {
			return fmt.Errorf("property %q: value %v is greater than maximum %v", key, num, maxVal)
		}
	}
	return nil
}

// checkStringConstraints 校验 "minLength"/"maxLength"/"pattern"。仅对字符串生效，
// 长度按 Unicode 码点计数（与 JSON Schema 一致）。
func checkStringConstraints(key string, val any, propSchema map[string]any) error {
	s, ok := val.(string)
	if !ok {
		return nil
	}

	length := utf8.RuneCountInString(s)

	if minRaw, exists := propSchema["minLength"]; exists {
		if minLen, ok := intValue(minRaw); ok && length < minLen {
			return fmt.Errorf("property %q: length %d is less than minLength %d", key, length, minLen)
		}
	}
	if maxRaw, exists := propSchema["maxLength"]; exists {
		if maxLen, ok := intValue(maxRaw); ok && length > maxLen {
			return fmt.Errorf("property %q: length %d is greater than maxLength %d", key, length, maxLen)
		}
	}
	if patternRaw, exists := propSchema["pattern"]; exists {
		pattern, ok := patternRaw.(string)
		if !ok || pattern == "" {
			return nil
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil // schema 中的无效模式不阻塞运行期调用
		}
		if !re.MatchString(s) {
			return fmt.Errorf("property %q: value %q does not match pattern %q", key, s, pattern)
		}
	}
	return nil
}

// numericValue 把 JSON/Go 数值统一为 float64。
func numericValue(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	}
	return 0, false
}

// intValue 把 schema 里的整数值（JSON 反序列化为 float64，Go 字面量可能是 int）
// 统一为 int。
func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	}
	return 0, false
}
