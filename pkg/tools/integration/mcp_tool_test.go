package integrationtools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	runtimeevents "github.com/rlds/chagent/pkg/events"
	"github.com/rlds/chagent/pkg/media"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

// MockMCPManager is a mock implementation of MCPManager interface for testing
type MockMCPManager struct {
	callToolFunc func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error)
}

func (m *MockMCPManager) CallTool(
	ctx context.Context,
	serverName, toolName string,
	arguments map[string]any,
) (*mcp.CallToolResult, error) {
	if m.callToolFunc != nil {
		return m.callToolFunc(ctx, serverName, toolName, arguments)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "mock result"},
		},
		IsError: false,
	}, nil
}

// TestNewMCPTool verifies MCP tool creation
func TestNewMCPTool(t *testing.T) {
	manager := &MockMCPManager{}
	tool := &mcp.Tool{
		Name:        "test_tool",
		Description: "A test tool",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"input": map[string]any{
					"type":        "string",
					"description": "Test input",
				},
			},
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", tool)

	if mcpTool == nil {
		t.Fatal("NewMCPTool should not return nil")
	}
	// Verify tool properties we can access
	if mcpTool.Name() != "mcp_test_server_test_tool" {
		t.Errorf("Expected tool name with prefix, got '%s'", mcpTool.Name())
	}
}

// TestMCPTool_Name verifies tool name with server prefix
func TestMCPTool_Name(t *testing.T) {
	tests := []struct {
		name       string
		serverName string
		toolName   string
		expected   string
	}{
		{
			name:       "simple name",
			serverName: "github",
			toolName:   "create_issue",
			expected:   "mcp_github_create_issue",
		},
		{
			name:       "filesystem server",
			serverName: "filesystem",
			toolName:   "read_file",
			expected:   "mcp_filesystem_read_file",
		},
		{
			name:       "remote server",
			serverName: "remote-api",
			toolName:   "fetch_data",
			expected:   "mcp_remote-api_fetch_data",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &MockMCPManager{}
			tool := &mcp.Tool{Name: tt.toolName}
			mcpTool := NewMCPTool(manager, tt.serverName, tool)

			result := mcpTool.Name()
			if result != tt.expected {
				t.Errorf("Expected name '%s', got '%s'", tt.expected, result)
			}
		})
	}
}

func TestMCPTool_PromptMetadata(t *testing.T) {
	manager := &MockMCPManager{}
	tool := NewMCPTool(manager, "GitHub Server", &mcp.Tool{Name: "create_issue"})

	metadata := tool.PromptMetadata()
	if metadata.Layer != toolshared.ToolPromptLayerCapability {
		t.Fatalf("metadata.Layer = %q, want %q", metadata.Layer, toolshared.ToolPromptLayerCapability)
	}
	if metadata.Slot != toolshared.ToolPromptSlotMCP {
		t.Fatalf("metadata.Slot = %q, want %q", metadata.Slot, toolshared.ToolPromptSlotMCP)
	}
	if metadata.Source != "mcp:github_server" {
		t.Fatalf("metadata.Source = %q, want mcp:github_server", metadata.Source)
	}
}

// TestMCPTool_Description verifies tool description generation
func TestMCPTool_Description(t *testing.T) {
	tests := []struct {
		name            string
		serverName      string
		toolDescription string
		expectContains  []string
	}{
		{
			name:            "with description",
			serverName:      "github",
			toolDescription: "Create a GitHub issue",
			expectContains:  []string{"[MCP:github]", "Create a GitHub issue"},
		},
		{
			name:            "empty description",
			serverName:      "filesystem",
			toolDescription: "",
			expectContains:  []string{"[MCP:filesystem]", "来自 filesystem 服务器的 MCP 工具"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &MockMCPManager{}
			tool := &mcp.Tool{
				Name:        "test_tool",
				Description: tt.toolDescription,
			}
			mcpTool := NewMCPTool(manager, tt.serverName, tool)

			result := mcpTool.Description()

			for _, expected := range tt.expectContains {
				if !strings.Contains(result, expected) {
					t.Errorf("Description should contain '%s', got: %s", expected, result)
				}
			}
		})
	}
}

// TestMCPTool_Parameters verifies parameter schema conversion
func TestMCPTool_Parameters(t *testing.T) {
	tests := []struct {
		name           string
		inputSchema    any
		expectType     string
		checkProperty  string
		expectProperty bool
	}{
		{
			name: "map schema",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "Search query",
					},
				},
				"required": []string{"query"},
			},
			expectType:     "object",
			checkProperty:  "query",
			expectProperty: true,
		},
		{
			name:           "nil schema",
			inputSchema:    nil,
			expectType:     "object",
			expectProperty: false,
		},
		{
			name: "json.RawMessage schema",
			inputSchema: []byte(`{
				"type": "object",
				"properties": {
					"repo": {
						"type": "string",
						"description": "Repository name"
					},
					"stars": {
						"type": "integer",
						"description": "Minimum stars"
					}
				},
				"required": ["repo"]
			}`),
			expectType:     "object",
			checkProperty:  "repo",
			expectProperty: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &MockMCPManager{}
			tool := &mcp.Tool{
				Name:        "test_tool",
				InputSchema: tt.inputSchema,
			}
			mcpTool := NewMCPTool(manager, "test_server", tool)

			params := mcpTool.Parameters()

			if params == nil {
				t.Fatal("Parameters should not be nil")
			}

			if params["type"] != tt.expectType {
				t.Errorf("Expected type '%s', got '%v'", tt.expectType, params["type"])
			}

			// Check if property exists when expected
			if tt.checkProperty != "" {
				properties, ok := params["properties"].(map[string]any)
				if !ok && tt.expectProperty {
					t.Errorf("Expected properties to be a map")
					return
				}
				if ok {
					_, hasProperty := properties[tt.checkProperty]
					if hasProperty != tt.expectProperty {
						t.Errorf("Expected property '%s' existence: %v, got: %v",
							tt.checkProperty, tt.expectProperty, hasProperty)
					}
				}
			}
		})
	}
}

// TestMCPTool_Execute_Success tests successful tool execution
func TestMCPTool_Execute_Success(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			// Verify correct parameters passed
			if serverName != "github" {
				t.Errorf("Expected serverName 'github', got '%s'", serverName)
			}
			if toolName != "search_repos" {
				t.Errorf("Expected toolName 'search_repos', got '%s'", toolName)
			}

			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "Found 3 repositories"},
				},
				IsError: false,
			}, nil
		},
	}

	tool := &mcp.Tool{
		Name:        "search_repos",
		Description: "Search GitHub repositories",
	}
	mcpTool := NewMCPTool(manager, "github", tool)

	ctx := context.Background()
	args := map[string]any{
		"query": "golang mcp",
	}

	result := mcpTool.Execute(ctx, args)

	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if result.IsError {
		t.Errorf("Expected no error, got error: %s", result.ForLLM)
	}
	if result.ForLLM != "Found 3 repositories" {
		t.Errorf("Expected 'Found 3 repositories', got '%s'", result.ForLLM)
	}
}

// TestMCPTool_Execute_StructuredContentAppended covers MCP 2025-06-18+
// structuredContent: the compact JSON is appended to the model-visible result
// after the unstructured text content.
func TestMCPTool_Execute_StructuredContentAppended(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "plain text"},
				},
				StructuredContent: map[string]any{
					"count": 3,
					"items": []any{"a", "b"},
				},
			}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "srv", &mcp.Tool{Name: "structured"})

	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil || result.IsError {
		t.Fatalf("unexpected result: %+v", result)
	}
	wantSuffix := `[MCP 结构化内容] {"count":3,"items":["a","b"]}`
	if !strings.Contains(result.ForLLM, "plain text") {
		t.Fatalf("ForLLM = %q, want unstructured text preserved", result.ForLLM)
	}
	if !strings.HasSuffix(result.ForLLM, wantSuffix) {
		t.Fatalf("ForLLM = %q, want it to end with %q", result.ForLLM, wantSuffix)
	}
}

// TestMCPTool_Execute_StructuredContentOnly ensures a tool that returns only
// structured content still produces a non-empty model-visible result.
func TestMCPTool_Execute_StructuredContentOnly(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				StructuredContent: map[string]any{"ok": true},
			}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "srv", &mcp.Tool{Name: "structured_only"})

	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil || result.IsError {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.ForLLM != `[MCP 结构化内容] {"ok":true}` {
		t.Fatalf("ForLLM = %q, want structured content only", result.ForLLM)
	}
}

// TestMCPTool_Execute_StructuredContentNotDuplicated ensures a server that also
// mirrors the structured output into Content does not produce duplicate context.
func TestMCPTool_Execute_StructuredContentNotDuplicated(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: `{"ok":true}`},
				},
				StructuredContent: map[string]any{"ok": true},
			}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "srv", &mcp.Tool{Name: "mirrored"})

	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil || result.IsError {
		t.Fatalf("unexpected result: %+v", result)
	}
	if strings.Contains(result.ForLLM, "[MCP 结构化内容]") {
		t.Fatalf("ForLLM = %q, want no duplicate structured content", result.ForLLM)
	}
	if result.ForLLM != `{"ok":true}` {
		t.Fatalf("ForLLM = %q, want original text only", result.ForLLM)
	}
}

// TestMCPTool_Execute_StructuredContentSpilledAsArtifact verifies structured
// content participates in the existing large-text artifact/spill mechanism.
func TestMCPTool_Execute_StructuredContentSpilledAsArtifact(t *testing.T) {
	workspace := t.TempDir()
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "summary"},
				},
				StructuredContent: map[string]any{
					"blob": strings.Repeat("x", 500),
				},
			}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "srv", &mcp.Tool{Name: "large_structured"})
	mcpTool.SetWorkspace(workspace)
	mcpTool.SetMaxInlineTextRunes(32)

	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil || result.IsError {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !strings.Contains(result.ForLLM, "较大的文本结果") {
		t.Fatalf("ForLLM = %q, want large-text artifact notice", result.ForLLM)
	}
	if len(result.ArtifactTags) != 1 || !strings.HasPrefix(result.ArtifactTags[0], "[file:") {
		t.Fatalf("ArtifactTags = %v, want one [file:...] tag", result.ArtifactTags)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(result.ArtifactTags[0], "[file:"), "]")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read artifact %q: %v", path, err)
	}
	if !strings.Contains(string(data), `"blob":"`) || !strings.Contains(string(data), strings.Repeat("x", 100)) {
		t.Fatalf("artifact does not contain structured content JSON: %q", string(data))
	}
}

// TestMCPTool_Execute_StructuredContentBelowInlineThresholdStillArtifact
// 结构化 MCP 结果即使低于 16KiB 内联上限，也应在 4KiB 结构化阈值后落盘 artifact，
// 保证 skill 能直接读取 JSON 文件而不是由模型手工重建。
func TestMCPTool_Execute_StructuredContentBelowInlineThresholdStillArtifact(t *testing.T) {
	workspace := t.TempDir()
	blob := strings.Repeat("x", 6000)
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: "summary"}},
				StructuredContent: map[string]any{"blob": blob},
			}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "srv", &mcp.Tool{Name: "structured_6k"})
	mcpTool.SetWorkspace(workspace)
	// 使用默认 16KiB 内联上限，验证 6KiB 结构化结果仍会落盘。
	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil || result.IsError {
		t.Fatalf("unexpected result: %+v", result)
	}
	if !strings.Contains(result.ForLLM, "较大的文本结果") {
		t.Fatalf("ForLLM = %q, want artifact notice", result.ForLLM)
	}
	if len(result.ArtifactTags) != 1 || !strings.HasPrefix(result.ArtifactTags[0], "[file:") {
		t.Fatalf("ArtifactTags = %v, want one [file:...] tag", result.ArtifactTags)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(result.ArtifactTags[0], "[file:"), "]")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read artifact %q: %v", path, err)
	}
	if !strings.Contains(string(data), blob[:100]) {
		t.Fatalf("artifact does not contain structured content")
	}
	if !strings.Contains(result.ContentForLLM(), "本地工件路径") {
		t.Fatalf("ContentForLLM = %q, want local artifact path", result.ContentForLLM())
	}
}

// TestMCPTool_Execute_SmallStructuredStillArtifact 验证 1.6KiB 结构化结果（低于旧 4KiB
// 阈值）也会落盘 artifact，避免 Agent 手工复制 IP 白名单等小 JSON 时产生笔误。
func TestMCPTool_Execute_SmallStructuredStillArtifact(t *testing.T) {
	workspace := t.TempDir()
	blob := strings.Repeat("x", 1600)
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: "summary"}},
				StructuredContent: map[string]any{"blob": blob},
			}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "srv", &mcp.Tool{Name: "structured_1_6k"})
	mcpTool.SetWorkspace(workspace)
	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil || result.IsError {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(result.ArtifactTags) != 1 || !strings.HasPrefix(result.ArtifactTags[0], "[file:") {
		t.Fatalf("ArtifactTags = %v, want one artifact", result.ArtifactTags)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(result.ArtifactTags[0], "[file:"), "]")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read artifact %q: %v", path, err)
	}
	if !strings.Contains(string(data), blob[:100]) {
		t.Fatal("artifact does not contain small structured content")
	}
}

// TestMCPTool_Execute_JSONTextStillArtifact 验证没有 structuredContent、仅返回
// JSON 文本的 1.6KiB MCP 结果也会落盘 artifact（白名单类工具常见形态）。
func TestMCPTool_Execute_JSONTextStillArtifact(t *testing.T) {
	workspace := t.TempDir()
	payload := `{"complete":true,"results":[{"found":true,"count":2,"ip":"180.152.70.27","blob":"` + strings.Repeat("x", 1600) + `"}]}`
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: payload}},
			}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "srv", &mcp.Tool{Name: "json_text_1_6k"})
	mcpTool.SetWorkspace(workspace)
	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil || result.IsError {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(result.ArtifactTags) != 1 || !strings.HasPrefix(result.ArtifactTags[0], "[file:") {
		t.Fatalf("ArtifactTags = %v, want JSON text artifact", result.ArtifactTags)
	}
}

// TestCleanupOldMCPArtifacts 验证 MCP artifact 生命周期清理只删除过期文件。
func TestCleanupOldMCPArtifacts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".artifacts", "mcp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(dir, "old.txt")
	newPath := filepath.Join(dir, "new.txt")
	if err := os.WriteFile(oldPath, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newPath, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-mcpArtifactMaxAge - time.Hour)
	if err := os.Chtimes(oldPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	mcpArtifactCleanupMu.Lock()
	mcpArtifactCleanupLast = map[string]time.Time{}
	mcpArtifactCleanupMu.Unlock()

	if removed := cleanupOldMCPArtifacts(dir); removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old artifact should be removed: %v", err)
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("new artifact should be kept: %v", err)
	}
}

// TestMCPTool_Execute_UnmarshalableStructuredContentSkipped ensures a structured
// value that cannot be JSON-marshaled does not fail the tool call.
func TestMCPTool_Execute_UnmarshalableStructuredContentSkipped(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "text result"},
				},
				StructuredContent: map[string]any{"bad": func() {}},
			}, nil
		},
	}
	mcpTool := NewMCPTool(manager, "srv", &mcp.Tool{Name: "bad_structured"})

	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil || result.IsError {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.ForLLM != "text result" {
		t.Fatalf("ForLLM = %q, want text content only when structured content is unmarshalable", result.ForLLM)
	}
}

func TestMCPTool_Execute_PublishesRuntimeEvents(t *testing.T) {
	eventBus := runtimeevents.NewBus()
	defer func() {
		if err := eventBus.Close(); err != nil {
			t.Errorf("event bus close failed: %v", err)
		}
	}()

	_, eventsCh, err := eventBus.Channel().OfKind(
		runtimeevents.KindMCPToolCallStart,
		runtimeevents.KindMCPToolCallEnd,
	).SubscribeChan(t.Context(), runtimeevents.SubscribeOptions{Name: "mcp-tool-events", Buffer: 2})
	if err != nil {
		t.Fatalf("SubscribeChan failed: %v", err)
	}

	manager := &MockMCPManager{}
	mcpTool := NewMCPTool(manager, "github", &mcp.Tool{Name: "search_repos"})
	mcpTool.SetEventPublisher(eventBus)

	ctx := toolshared.WithToolContext(context.Background(), "telegram", "chat-1")
	ctx = toolshared.WithToolMessageContext(ctx, "msg-1", "")
	ctx = toolshared.WithToolSessionContext(ctx, "main", "session-1", nil)
	result := mcpTool.Execute(ctx, map[string]any{"query": "chagent"})
	if result == nil || result.IsError {
		t.Fatalf("Execute result = %+v", result)
	}

	started := receiveMCPToolRuntimeEvent(t, eventsCh)
	if started.Kind != runtimeevents.KindMCPToolCallStart ||
		started.Scope.AgentID != "main" ||
		started.Scope.SessionKey != "session-1" ||
		started.Scope.Channel != "telegram" ||
		started.Scope.ChatID != "chat-1" ||
		started.Scope.MessageID != "msg-1" {
		t.Fatalf("started event = %+v", started)
	}

	ended := receiveMCPToolRuntimeEvent(t, eventsCh)
	if ended.Kind != runtimeevents.KindMCPToolCallEnd || ended.Severity != runtimeevents.SeverityInfo {
		t.Fatalf("ended event = %+v", ended)
	}
	payload, ok := ended.Payload.(MCPToolCallPayload)
	if !ok {
		t.Fatalf("ended payload = %T, want MCPToolCallPayload", ended.Payload)
	}
	if payload.Server != "github" || payload.Tool != "search_repos" || payload.IsError {
		t.Fatalf("ended payload = %+v", payload)
	}
	if ended.Attrs["server"] != "github" ||
		ended.Attrs["tool"] != "search_repos" ||
		ended.Attrs["duration_ms"] == nil {
		t.Fatalf("ended attrs = %#v", ended.Attrs)
	}
}

func receiveMCPToolRuntimeEvent(t *testing.T, ch <-chan runtimeevents.Event) runtimeevents.Event {
	t.Helper()

	select {
	case evt, ok := <-ch:
		if !ok {
			t.Fatal("runtime event channel closed before expected event")
		}
		return evt
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for runtime event")
		return runtimeevents.Event{}
	}
}

// TestMCPTool_Execute_ManagerError tests execution when manager returns error
func TestMCPTool_Execute_ManagerError(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return nil, fmt.Errorf("connection failed")
		},
	}

	tool := &mcp.Tool{Name: "test_tool"}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	ctx := context.Background()
	result := mcpTool.Execute(ctx, map[string]any{})

	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if !result.IsError {
		t.Error("Expected IsError to be true")
	}
	if !strings.Contains(result.ForLLM, "MCP 工具执行失败") {
		t.Errorf("Error message should mention execution failure, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "connection failed") {
		t.Errorf("Error message should include original error, got: %s", result.ForLLM)
	}
}

// TestMCPTool_Execute_ServerError tests execution when server returns error
func TestMCPTool_Execute_ServerError(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "Invalid API key"},
				},
				IsError: true,
			}, nil
		},
	}

	tool := &mcp.Tool{Name: "test_tool"}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	ctx := context.Background()
	result := mcpTool.Execute(ctx, map[string]any{})

	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if !result.IsError {
		t.Error("Expected IsError to be true")
	}
	if !strings.Contains(result.ForLLM, "MCP 工具返回错误") {
		t.Errorf("Error message should mention server error, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "Invalid API key") {
		t.Errorf("Error message should include server message, got: %s", result.ForLLM)
	}
}

// TestMCPTool_Execute_MultipleContent tests execution with multiple content items
func TestMCPTool_Execute_MultipleContent(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "First line"},
					&mcp.TextContent{Text: "Second line"},
					&mcp.TextContent{Text: "Third line"},
				},
				IsError: false,
			}, nil
		},
	}

	tool := &mcp.Tool{Name: "multi_output"}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	ctx := context.Background()
	result := mcpTool.Execute(ctx, map[string]any{})

	if result.IsError {
		t.Errorf("Expected no error, got: %s", result.ForLLM)
	}

	expected := "First line\nSecond line\nThird line"
	if result.ForLLM != expected {
		t.Errorf("Expected '%s', got '%s'", expected, result.ForLLM)
	}
}

// TestExtractContentText_TextContent tests text content extraction
func TestExtractContentText_TextContent(t *testing.T) {
	content := []mcp.Content{
		&mcp.TextContent{Text: "Hello World"},
		&mcp.TextContent{Text: "Second message"},
	}

	result := extractContentText(content)
	expected := "Hello World\nSecond message"

	if result != expected {
		t.Errorf("Expected '%s', got '%s'", expected, result)
	}
}

// TestExtractContentText_ImageContent tests image content extraction
func TestExtractContentText_ImageContent(t *testing.T) {
	content := []mcp.Content{
		&mcp.ImageContent{
			Data:     []byte("base64data"),
			MIMEType: "image/png",
		},
	}

	result := extractContentText(content)

	if !strings.Contains(result, "[图片：") {
		t.Errorf("Expected image indicator, got: %s", result)
	}
	if !strings.Contains(result, "image/png") {
		t.Errorf("Expected MIME type in output, got: %s", result)
	}
}

// TestExtractContentText_MixedContent tests mixed content types
func TestExtractContentText_MixedContent(t *testing.T) {
	content := []mcp.Content{
		&mcp.TextContent{Text: "Description"},
		&mcp.ImageContent{
			Data:     []byte("data"),
			MIMEType: "image/jpeg",
		},
		&mcp.TextContent{Text: "More text"},
	}

	result := extractContentText(content)

	if !strings.Contains(result, "Description") {
		t.Errorf("Should contain text content, got: %s", result)
	}
	if !strings.Contains(result, "[图片：") {
		t.Errorf("Should contain image indicator, got: %s", result)
	}
	if !strings.Contains(result, "More text") {
		t.Errorf("Should contain second text, got: %s", result)
	}
}

// TestExtractContentText_EmptyContent tests empty content array
func TestExtractContentText_EmptyContent(t *testing.T) {
	content := []mcp.Content{}

	result := extractContentText(content)

	if result != "" {
		t.Errorf("Expected empty string for empty content, got: %s", result)
	}
}

// TestMCPTool_InterfaceCompliance verifies MCPTool implements Tool interface
func TestMCPTool_InterfaceCompliance(t *testing.T) {
	manager := &MockMCPManager{}
	tool := &mcp.Tool{Name: "test"}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	// Verify it implements Tool interface
	var _ Tool = mcpTool
}

// TestMCPTool_Parameters_MapSchema tests schema that's already a map
func TestMCPTool_Parameters_MapSchema(t *testing.T) {
	manager := &MockMCPManager{}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "The name parameter",
			},
		},
		"required": []string{"name"},
	}

	tool := &mcp.Tool{
		Name:        "test_tool",
		InputSchema: schema,
	}
	mcpTool := NewMCPTool(manager, "test_server", tool)

	params := mcpTool.Parameters()

	// Should return the schema as-is when it's already a map
	if params["type"] != "object" {
		t.Errorf("Expected type 'object', got '%v'", params["type"])
	}

	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Error("Properties should be a map")
	}

	nameParam, ok := props["name"].(map[string]any)
	if !ok {
		t.Error("Name parameter should exist")
	}

	if nameParam["type"] != "string" {
		t.Errorf("Name type should be 'string', got '%v'", nameParam["type"])
	}
}

func TestMCPTool_Execute_ImageContentStoredAsMedia(t *testing.T) {
	store := media.NewFileMediaStore()
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.ImageContent{
						Data:     []byte("fake-image-bytes"),
						MIMEType: "image/png",
					},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "screenshoto", &mcp.Tool{Name: "take_screenshot"})
	mcpTool.SetMediaStore(store)

	result := mcpTool.Execute(WithToolContext(context.Background(), "telegram", "chat-42"), nil)

	if result.IsError {
		t.Fatalf("expected success, got %q", result.ForLLM)
	}
	if len(result.Media) != 1 {
		t.Fatalf("expected 1 media ref, got %d", len(result.Media))
	}
	if result.ResponseHandled {
		t.Fatal("expected MCP image artifact not to mark response as handled")
	}
	if !strings.Contains(result.ForLLM, "本地媒体 artifact") {
		t.Fatalf("expected local media artifact note, got %q", result.ForLLM)
	}

	path, meta, err := store.ResolveWithMeta(result.Media[0])
	if err != nil {
		t.Fatalf("expected stored media ref to resolve: %v", err)
	}
	if meta.ContentType != "image/png" {
		t.Fatalf("expected image/png content type, got %q", meta.ContentType)
	}
	if filepath.Ext(path) != ".png" {
		t.Fatalf("expected png temp file, got %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected stored media file to be readable: %v", err)
	}
	if string(data) != "fake-image-bytes" {
		t.Fatalf("expected stored media bytes to match input, got %q", string(data))
	}
}

func TestMCPTool_Execute_EmbeddedResourceBlobStoredAsMedia(t *testing.T) {
	store := media.NewFileMediaStore()
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.EmbeddedResource{
						Resource: &mcp.ResourceContents{
							URI:      "file:///tmp/report.png",
							MIMEType: "image/png",
							Blob:     []byte("blob-bytes"),
						},
					},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "grafana", &mcp.Tool{Name: "get_dashboard_image"})
	mcpTool.SetMediaStore(store)

	result := mcpTool.Execute(WithToolContext(context.Background(), "telegram", "chat-42"), nil)

	if len(result.Media) != 1 {
		t.Fatalf("expected 嵌入资源 blob to be stored as media, got %d refs", len(result.Media))
	}
	path, _, err := store.ResolveWithMeta(result.Media[0])
	if err != nil {
		t.Fatalf("expected stored media ref to resolve: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected stored media file to be readable: %v", err)
	}
	if string(data) != "blob-bytes" {
		t.Fatalf("expected stored blob bytes to match input, got %q", string(data))
	}
}

func TestMCPTool_Execute_RespectsUserAudienceForBinaryContent(t *testing.T) {
	store := media.NewFileMediaStore()
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.ImageContent{
						Data:        []byte("assistant-only"),
						MIMEType:    "image/png",
						Annotations: &mcp.Annotations{Audience: []mcp.Role{"assistant"}},
					},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "screenshoto", &mcp.Tool{Name: "take_screenshot"})
	mcpTool.SetMediaStore(store)

	result := mcpTool.Execute(WithToolContext(context.Background(), "telegram", "chat-42"), nil)

	if len(result.Media) != 0 {
		t.Fatalf("expected no media ref for 非 user 受众, got %d", len(result.Media))
	}
	if !strings.Contains(result.ForLLM, "非 user 受众") {
		t.Fatalf("expected audience note, got %q", result.ForLLM)
	}
}

func TestMCPTool_Execute_LargeBase64TextIsOmittedFromContext(t *testing.T) {
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: strings.Repeat("QUJD", 400)},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})

	result := mcpTool.Execute(context.Background(), nil)

	if result.ForLLM != largeBase64OmittedMessage {
		t.Fatalf("expected sanitized large base64 note, got %q", result.ForLLM)
	}
}

func TestMCPTool_Execute_LargeBase64TextArtifactPreservesRawPayload(t *testing.T) {
	workspace := t.TempDir()
	largeBase64 := strings.Repeat("QUJD", 400)
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: largeBase64},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(workspace)
	mcpTool.SetMaxInlineTextRunes(32)

	result := mcpTool.Execute(context.Background(), nil)

	if !strings.Contains(result.ForLLM, "保存为本地 artifact") {
		t.Fatalf("expected artifact note, got %q", result.ForLLM)
	}
	if result.ForLLM == largeBase64OmittedMessage {
		t.Fatalf("expected artifact note instead of sanitized base64 placeholder")
	}
	if len(result.ArtifactTags) != 1 {
		t.Fatalf("expected 1 artifact tag, got %d", len(result.ArtifactTags))
	}
	tag := result.ArtifactTags[0]
	const prefix = "[file:"
	if !strings.HasPrefix(tag, prefix) || !strings.HasSuffix(tag, "]") {
		t.Fatalf("expected file artifact tag, got %q", tag)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(tag, prefix), "]")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected artifact file to be readable: %v", err)
	}
	if string(data) != largeBase64 {
		t.Fatalf("expected artifact file contents to preserve raw MCP payload")
	}
}

func TestMCPTool_Execute_LargeTextStoredAsArtifact(t *testing.T) {
	workspace := t.TempDir()
	largeText := strings.Repeat("This is a large MCP text payload.\n", 800)
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: largeText},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(workspace)

	result := mcpTool.Execute(context.Background(), nil)

	if strings.Contains(result.ForLLM, "This is a large MCP text payload") {
		t.Fatalf("expected large MCP text to be omitted from ForLLM, got %q", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "保存为本地 artifact") {
		t.Fatalf("expected artifact note, got %q", result.ForLLM)
	}
	if len(result.ArtifactTags) != 1 {
		t.Fatalf("expected 1 artifact tag, got %d", len(result.ArtifactTags))
	}
	tag := result.ArtifactTags[0]
	const prefix = "[file:"
	if !strings.HasPrefix(tag, prefix) || !strings.HasSuffix(tag, "]") {
		t.Fatalf("expected file artifact tag, got %q", tag)
	}
	path := strings.TrimSuffix(strings.TrimPrefix(tag, prefix), "]")
	if !strings.HasPrefix(path, workspace) {
		t.Fatalf("expected artifact inside workspace, got %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("expected artifact file to be readable: %v", err)
	}
	if string(data) != strings.TrimSpace(largeText) {
		t.Fatalf("expected artifact file contents to match source text")
	}
}

func TestMCPTool_Execute_CustomInlineTextThreshold(t *testing.T) {
	workspace := t.TempDir()
	text := strings.Repeat("small custom threshold text\n", 20)
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: text},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(workspace)
	mcpTool.SetMaxInlineTextRunes(32)

	result := mcpTool.Execute(context.Background(), nil)

	if len(result.ArtifactTags) != 1 {
		t.Fatalf("expected custom threshold to persist artifact, got %+v", result)
	}
	if strings.Contains(result.ForLLM, "small custom threshold text") {
		t.Fatalf("expected text to be omitted from ForLLM, got %q", result.ForLLM)
	}
}

func TestMCPTool_Execute_LargeTextArtifactFailureStillOmitsContext(t *testing.T) {
	workspaceRoot := t.TempDir()
	workspaceFile := filepath.Join(workspaceRoot, "not-a-directory")
	if err := os.WriteFile(workspaceFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("failed to create workspace file: %v", err)
	}

	largeText := strings.Repeat("This is a large MCP text payload.\n", 800)
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: largeText},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(workspaceFile)

	result := mcpTool.Execute(context.Background(), nil)

	if strings.Contains(result.ForLLM, "This is a large MCP text payload") {
		t.Fatalf("expected large MCP text to be omitted from ForLLM, got %q", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "artifact 落盘失败") {
		t.Fatalf("expected persistence failure note, got %q", result.ForLLM)
	}
	if len(result.ArtifactTags) != 0 {
		t.Fatalf("expected no artifact tags on persistence failure, got %+v", result.ArtifactTags)
	}
}

func TestMCPTool_Execute_WhitespaceWorkspaceDisablesArtifactPersistence(t *testing.T) {
	largeText := strings.Repeat("This is a large MCP text payload.\n", 800)
	manager := &MockMCPManager{
		callToolFunc: func(ctx context.Context, serverName, toolName string, arguments map[string]any) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: largeText},
				},
			}, nil
		},
	}

	mcpTool := NewMCPTool(manager, "test_server", &mcp.Tool{Name: "dump_payload"})
	mcpTool.SetWorkspace(" \n\t ")

	result := mcpTool.Execute(context.Background(), nil)

	if len(result.ArtifactTags) != 0 {
		t.Fatalf("expected no artifact tags for whitespace workspace, got %+v", result.ArtifactTags)
	}
	if !strings.Contains(result.ForLLM, "This is a large MCP text payload") {
		t.Fatalf("expected large text to remain inline when workspace is blank, got %q", result.ForLLM)
	}
}

// TestMCPTool_Execute_RejectsInputRequired 验证 MCP 2026-07-28 的 MRTR：
// 服务端返回 resultType=input_required 时，工具层必须明确失败而不是把
// 半成品内容交给模型（chagent 无交互式输入通道）。
func TestMCPTool_Execute_RejectsInputRequired(t *testing.T) {
	var inputRequired mcp.CallToolResult
	if err := json.Unmarshal([]byte(`{
		"content": [{"type": "text", "text": "partial"}],
		"resultType": "input_required",
		"inputRequests": {"confirm": {"method": "roots/list"}}
	}`), &inputRequired); err != nil {
		t.Fatalf("构造 input_required 结果失败: %v", err)
	}
	if !inputRequired.NeedsInput() {
		t.Fatal("precondition: 结果应被标记为 NeedsInput")
	}

	manager := &MockMCPManager{
		callToolFunc: func(context.Context, string, string, map[string]any) (*mcp.CallToolResult, error) {
			return &inputRequired, nil
		},
	}
	mcpTool := NewMCPTool(manager, "server", &mcp.Tool{Name: "needs_input"})

	result := mcpTool.Execute(context.Background(), map[string]any{})
	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if !result.IsError {
		t.Fatalf("input_required 结果应返回错误，got %+v", result)
	}
	if !strings.Contains(result.ForLLM, "input_required") {
		t.Fatalf("错误信息应包含 input_required，got %q", result.ForLLM)
	}
}
