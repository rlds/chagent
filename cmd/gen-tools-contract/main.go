// gen-tools-contract 从 chagent 权威配置结构导出工具键契约（T-26 / X-004、X-009）。
//
// chagent 是工具键的唯一权威：分组键来自 config.ToolsConfig（标准形状），
// 扁平键来自 config.FlatToolAliases（外部界面兼容形状）。server/web/mole 的
// 工具键清单与“未知键丢弃”逻辑应基于本契约，避免 5 处各自维护。
//
// 用法（chagent/ 下）：
//
//	go run ./cmd/gen-tools-contract [-out 路径]
//
// 默认产物：
//   - agent/docs/analysis/code-audit-202612/contracts/tools.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/rlds/chagent/pkg/config"
)

type toolsContract struct {
	// GroupKeys 是 tools.<key> 的标准分组键（chagent 配置结构认识）。
	GroupKeys []string `json:"group_keys"`
	// FlatKeys 是兼容外部界面的扁平工具键（tools.<key>.enabled 形式）。
	FlatKeys []string `json:"flat_keys"`
}

func jsonKeys(v interface{}) []string {
	typ := reflect.TypeOf(v)
	keys := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		tag := field.Tag.Get("json")
		name := strings.Split(tag, ",")[0]
		if name == "" || name == "-" {
			continue
		}
		keys = append(keys, name)
	}
	sort.Strings(keys)
	return keys
}

func main() {
	root := flag.String("root", "..", "仓库根目录（chagent 的上一级）")
	flag.Parse()

	contract := toolsContract{
		GroupKeys: jsonKeys(config.ToolsConfig{}),
		FlatKeys:  jsonKeys(config.FlatToolAliases{}),
	}
	data, err := json.MarshalIndent(contract, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "序列化工具契约失败:", err)
		os.Exit(1)
	}
	out := filepath.Join(*root, "agent/docs/analysis/code-audit-202612/contracts/tools.json")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "创建目录失败:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(out, append(data, '\n'), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "写入契约失败:", err)
		os.Exit(1)
	}
	// 两前端常量由同一契约生成，禁止手写第二份工具键表（T-26）。
	webConst := filepath.Join(*root, "web/src/constants/toolsContract.ts")
	if err := os.MkdirAll(filepath.Dir(webConst), 0o755); err == nil {
		_ = os.WriteFile(webConst, []byte(buildTS(contract)), 0o644)
	}
	moleConst := filepath.Join(*root, "mole/src/utils/toolsContract.js")
	if err := os.MkdirAll(filepath.Dir(moleConst), 0o755); err == nil {
		_ = os.WriteFile(moleConst, []byte(buildJS(contract)), 0o644)
	}
	fmt.Printf("已生成工具键契约: group_keys=%d flat_keys=%d\n  %s\n  %s\n  %s\n",
		len(contract.GroupKeys), len(contract.FlatKeys), out, webConst, moleConst)
}

// buildTS 生成 Web 可直接 import 的工具键契约常量。
func buildTS(c toolsContract) string {
	var b strings.Builder
	b.WriteString("/**\n * chagent 工具键契约（由 chagent/cmd/gen-tools-contract 生成，禁止手改）。\n")
	b.WriteString(" * 权威来源：chagent/pkg/config（ToolsConfig + FlatToolAliases）。\n */\n\n")
	b.WriteString("export const TOOL_GROUP_KEYS: readonly string[] = [\n")
	for _, k := range c.GroupKeys {
		fmt.Fprintf(&b, "  %q,\n", k)
	}
	b.WriteString("]\n\nexport const TOOL_FLAT_KEYS: readonly string[] = [\n")
	for _, k := range c.FlatKeys {
		fmt.Fprintf(&b, "  %q,\n", k)
	}
	b.WriteString("]\n")
	return b.String()
}

// buildJS 生成 Mole 可直接 import 的工具键契约常量。
func buildJS(c toolsContract) string {
	var b strings.Builder
	b.WriteString("/**\n * chagent 工具键契约（由 chagent/cmd/gen-tools-contract 生成，禁止手改）。\n")
	b.WriteString(" * 权威来源：chagent/pkg/config（ToolsConfig + FlatToolAliases）。\n */\n\n")
	b.WriteString("export const TOOL_GROUP_KEYS = [\n")
	for _, k := range c.GroupKeys {
		fmt.Fprintf(&b, "  %q,\n", k)
	}
	b.WriteString("]\n\nexport const TOOL_FLAT_KEYS = [\n")
	for _, k := range c.FlatKeys {
		fmt.Fprintf(&b, "  %q,\n", k)
	}
	b.WriteString("]\n")
	return b.String()
}
