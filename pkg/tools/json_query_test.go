package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONQueryTool_QueriesNestedAndWildcardValues(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "mcp-result.txt")
	content := "tool output:\n" + `{"nodes":[{"name":"a","ip":"10.0.0.1"},{"name":"b","ip":"10.0.0.2"}],"meta":{"total":2}}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	tool := NewJSONQueryTool(workspace, true)

	res := tool.Execute(context.Background(), map[string]any{
		"path":  "mcp-result.txt",
		"query": "nodes[*].ip",
	})
	if res == nil || res.IsError {
		t.Fatalf("Execute() = %#v", res)
	}
	got := res.ContentForLLM()
	if !strings.Contains(got, "10.0.0.1") || !strings.Contains(got, "10.0.0.2") {
		t.Fatalf("result = %q, want both IPs", got)
	}
}

func TestJSONQueryTool_ReturnsWholeDocumentAndRespectsLimit(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "result.json")
	content := `{"items":[1,2,3,4],"ok":true}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	tool := NewJSONQueryTool(workspace, true)
	res := tool.Execute(context.Background(), map[string]any{
		"path":  "result.json",
		"query": "items",
		"limit": float64(2),
	})
	if res.IsError {
		t.Fatalf("Execute() error = %s", res.ContentForLLM())
	}
	got := res.ContentForLLM()
	if !strings.Contains(got, `"total": 4`) || !strings.Contains(got, `"returned": 2`) {
		t.Fatalf("result = %q, want truncated array metadata", got)
	}
}

func TestJSONQueryTool_RejectsPathOutsideWorkspace(t *testing.T) {
	tool := NewJSONQueryTool(t.TempDir(), true)
	res := tool.Execute(context.Background(), map[string]any{"path": "/etc/passwd"})
	if res == nil || !res.IsError {
		t.Fatalf("Execute() = %#v, want path error", res)
	}
}

func TestJSONQueryTool_SkipsLeadingNonJSONBrackets(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "mcp-result.txt")
	content := "[INFO] tool finished\n" + `{"ok":true,"items":[1,2]}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewJSONQueryTool(workspace, true)
	res := tool.Execute(context.Background(), map[string]any{"path": "mcp-result.txt", "query": "items"})
	if res.IsError {
		t.Fatalf("Execute() error = %s", res.ContentForLLM())
	}
	if got := res.ContentForLLM(); !strings.Contains(got, "1") || !strings.Contains(got, "2") {
		t.Fatalf("result = %q, want items", got)
	}
}
