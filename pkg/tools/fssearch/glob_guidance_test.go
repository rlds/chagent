package fssearch

import (
	"strings"
	"testing"
)

func TestGlobToolGuidesWorkspaceRelativePath(t *testing.T) {
	tool := NewGlobTool(t.TempDir(), true, nil)
	desc := tool.Description()
	for _, want := range []string{"仅限工作区相对路径", "越界需审批", "查找工作区文件"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("glob 描述缺少 %q：%q", want, desc)
		}
	}
	props := tool.Parameters()["properties"].(map[string]any)
	pathSchema := props["path"].(map[string]any)
	pathDesc, _ := pathSchema["description"].(string)
	for _, want := range []string{"工作区内相对路径", "默认工作区根", "勿传父目录", "宿主绝对路径"} {
		if !strings.Contains(pathDesc, want) {
			t.Fatalf("glob path 参数说明缺少 %q：%q", want, pathDesc)
		}
	}
}
