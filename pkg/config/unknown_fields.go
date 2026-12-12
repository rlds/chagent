package config

import (
	"encoding/json"
	"reflect"
	"sort"

	"github.com/rlds/chagent/pkg/logger"
)

// unknownConfigFields 扫描原始 JSON 中相对 Config 结构的未知字段路径。
//
// 语义保持“未知字段忽略”（向后兼容），仅用于启动/重载时输出一次 WARN，
// 让拼错键（例如 tools.tooling）不再静默失效。
func unknownConfigFields(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	issues := collectUnknownJSONFields(raw, reflect.TypeOf(Config{}), "")
	if len(issues) == 0 {
		return nil
	}
	sort.Strings(issues)
	return issues
}

// warnUnknownConfigFields 输出一次聚合 WARN；没有未知字段时为 no-op。
func warnUnknownConfigFields(data []byte) {
	issues := unknownConfigFields(data)
	if len(issues) == 0 {
		return
	}
	logger.WarnCF("config", "config.json 含未识别的字段（已忽略）",
		map[string]any{
			"count":  len(issues),
			"fields": issues,
			"hint":   "请检查拼写；如需该配置生效，请升级 chagent 或改用标准键",
		})
}
