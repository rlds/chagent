package tools

import (
	"testing"

	fstools "github.com/rlds/chagent/pkg/tools/fs"
)

// TestEditFilePatchSchemaValidation 验证 edit_file 的 replace/patch 二选一 schema
// 能被统一参数校验器接受，且非法组合被拒绝。
func TestEditFilePatchSchemaValidation(t *testing.T) {
	tool := fstools.NewEditFileTool(t.TempDir(), false)
	params := tool.Parameters()

	valid := []map[string]any{
		{"path": "a.txt", "old_text": "old", "new_text": "new"},
		{"mode": "replace", "path": "a.txt", "old_text": "old", "new_text": "new"},
		{"mode": "patch", "patch": "*** Begin Patch\n*** End Patch\n"},
		{"patch": "*** Begin Patch\n*** End Patch\n"},
	}
	for i, args := range valid {
		if err := validateToolArgs(params, args); err != nil {
			t.Fatalf("valid case %d rejected: %v", i, err)
		}
	}

	invalid := []map[string]any{
		{},                              // path/old/new 与 patch 都缺
		{"path": "a.txt"},               // replace 缺少 old/new
		{"mode": "replace"},             // replace 缺少全部
		{"mode": "bogus", "patch": "x"}, // enum 非法
	}
	for i, args := range invalid {
		if err := validateToolArgs(params, args); err == nil {
			t.Fatalf("invalid case %d should be rejected: %+v", i, args)
		}
	}
}
