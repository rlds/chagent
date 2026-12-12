package tools

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestJSONQueryTool_QueryErrorsIncludeAvailableKeys(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(workspace, "result.json")
	if err := os.WriteFile(path, []byte(`{"alpha":1,"beta":[1,2]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewJSONQueryTool(workspace, true)

	missing := tool.Execute(context.Background(), map[string]any{"path": "result.json", "query": "gamma"})
	if !missing.IsError || !strings.Contains(missing.ContentForLLM(), "可用字段: alpha, beta") {
		t.Fatalf("missing field error = %q, want available keys", missing.ContentForLLM())
	}

	outOfRange := tool.Execute(context.Background(), map[string]any{"path": "result.json", "query": "beta[9]"})
	if !outOfRange.IsError || !strings.Contains(outOfRange.ContentForLLM(), "数组长度 2") {
		t.Fatalf("index error = %q, want array length", outOfRange.ContentForLLM())
	}
}

func TestJSONQueryTool_MissingFileErrorOmitsAbsoluteWorkspacePath(t *testing.T) {
	workspace := t.TempDir()
	tool := NewJSONQueryTool(workspace, true)
	result := tool.Execute(context.Background(), map[string]any{
		"path":  "missing.json",
		"query": ".a",
	})
	if !result.IsError {
		t.Fatal("missing file should error")
	}
	if strings.Contains(result.ForLLM, workspace) {
		t.Fatalf("error leaks absolute workspace path: %q", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "missing.json") {
		t.Fatalf("error should mention caller path: %q", result.ForLLM)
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

func TestJSONQueryTool_TruncatesLargeOutputWithHint(t *testing.T) {
	workspace := t.TempDir()

	items := make([]map[string]string, 800)
	blob := strings.Repeat("payload-", 60)
	for i := range items {
		items[i] = map[string]string{
			"name": fmt.Sprintf("item-%03d", i),
			"blob": blob,
		}
	}
	raw, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "big.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	tool := NewJSONQueryTool(workspace, true)
	if tool.maxOutputBytes != jsonQueryMaxOutputBytes {
		t.Fatalf("default maxOutputBytes = %d, want %d", tool.maxOutputBytes, jsonQueryMaxOutputBytes)
	}

	res := tool.Execute(context.Background(), map[string]any{
		"path":  "big.json",
		"query": "items",
		"limit": float64(jsonQueryMaxLimit),
	})
	if res.IsError {
		t.Fatalf("Execute() error = %s", res.ContentForLLM())
	}
	got := res.ContentForLLM()
	if !strings.Contains(got, "json_query 输出已截断") {
		t.Fatalf("expected truncation hint, got prefix %q", got[:min(len(got), 200)])
	}
	if len(got) > jsonQueryMaxOutputBytes+512 {
		t.Fatalf("output len = %d bytes, want <= %d (cap + marker)", len(got), jsonQueryMaxOutputBytes+512)
	}
	// 截断发生在 query/limit 生效之后：输出仍是本次查询结果的头部。
	if !strings.Contains(got, "payload-") {
		t.Fatalf("expected queried array items in output head, got %q", got[:min(len(got), 200)])
	}
}

func TestJSONQueryTool_OutputCapConfigurable(t *testing.T) {
	workspace := t.TempDir()
	content := `{"items":["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","cccccccccccccccccccccccccccccccccccccccc"]}`
	if err := os.WriteFile(filepath.Join(workspace, "cap.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	tool := NewJSONQueryTool(workspace, true)
	tool.SetMaxOutputBytes(120)

	res := tool.Execute(context.Background(), map[string]any{"path": "cap.json", "query": "items", "limit": float64(3)})
	if res.IsError {
		t.Fatalf("Execute() error = %s", res.ContentForLLM())
	}
	got := res.ContentForLLM()
	if !strings.Contains(got, "json_query 输出已截断") {
		t.Fatalf("expected truncation hint, got %q", got)
	}
	if len(got) > 120+512 {
		t.Fatalf("output len = %d bytes, want <= configured cap + marker", len(got))
	}

	// SetMaxOutputBytes 只影响体积，不改变查询结果本身。
	tool.SetMaxOutputBytes(jsonQueryMaxOutputBytes)
	res = tool.Execute(context.Background(), map[string]any{"path": "cap.json", "query": "items"})
	if res.IsError {
		t.Fatalf("Execute() error = %s", res.ContentForLLM())
	}
	var decoded []string
	if err := json.Unmarshal([]byte(res.ContentForLLM()), &decoded); err != nil {
		t.Fatalf("under-cap output should stay valid JSON: %v\n%s", err, res.ContentForLLM())
	}
	if len(decoded) != 3 {
		t.Fatalf("decoded items = %d, want 3", len(decoded))
	}
}
