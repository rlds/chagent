package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// Ensure imports are used.
var (
	_ = context.Background
	_ = strings.Contains
)

func TestValidateToolArgs(t *testing.T) {
	baseSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"age":  map[string]any{"type": "integer"},
		},
		"required": []string{"name"},
	}

	tests := []struct {
		name    string
		schema  map[string]any
		args    map[string]any
		wantErr string // empty means no error expected
	}{
		{
			name:   "valid args all required present",
			schema: baseSchema,
			args:   map[string]any{"name": "alice", "age": float64(30)},
		},
		{
			name:    "missing required field",
			schema:  baseSchema,
			args:    map[string]any{"age": float64(30)},
			wantErr: "missing required property \"name\"",
		},
		{
			name:    "wrong type string field gets number",
			schema:  baseSchema,
			args:    map[string]any{"name": float64(42)},
			wantErr: "expected string",
		},
		{
			name:    "nil args with required fields",
			schema:  baseSchema,
			args:    nil,
			wantErr: "missing required property \"name\"",
		},
		{
			name: "nil args no required fields",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
				},
			},
			args: nil,
		},
		{
			name: "empty args no required fields",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
				},
			},
			args: map[string]any{},
		},
		{
			name:   "optional field correct type",
			schema: baseSchema,
			args:   map[string]any{"name": "bob", "age": float64(25)},
		},
		{
			name:    "optional field wrong type",
			schema:  baseSchema,
			args:    map[string]any{"name": "bob", "age": "twenty"},
			wantErr: "expected integer",
		},
		{
			name:   "integer as float64 no fractional part",
			schema: baseSchema,
			args:   map[string]any{"name": "carol", "age": float64(42)},
		},
		{
			name:    "actual float for integer field",
			schema:  baseSchema,
			args:    map[string]any{"name": "dave", "age": float64(42.5)},
			wantErr: "expected integer, got float64 with fractional part",
		},
		{
			name: "number type accepts float",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"score": map[string]any{"type": "number"},
				},
			},
			args: map[string]any{"score": float64(3.14)},
		},
		{
			name: "number type accepts integer",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"score": map[string]any{"type": "number"},
				},
			},
			args: map[string]any{"score": float64(10)},
		},
		{
			name: "boolean type valid",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"flag": map[string]any{"type": "boolean"},
				},
			},
			args: map[string]any{"flag": true},
		},
		{
			// BeforeTool hook 可能在参数校验前把布尔值改写成字符串。
			name: "boolean type tolerates true/false strings",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"flag": map[string]any{"type": "boolean"},
				},
			},
			args: map[string]any{"flag": "true"},
		},
		{
			name: "boolean type tolerates false string",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"flag": map[string]any{"type": "boolean"},
				},
			},
			args: map[string]any{"flag": "false"},
		},
		{
			name: "boolean type rejects other strings",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"flag": map[string]any{"type": "boolean"},
				},
			},
			args:    map[string]any{"flag": "yes"},
			wantErr: "expected boolean",
		},
		{
			name: "boolean type rejects numbers",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"flag": map[string]any{"type": "boolean"},
				},
			},
			args:    map[string]any{"flag": float64(1)},
			wantErr: "expected boolean",
		},
		{
			name: "minimum and maximum within range",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"count": map[string]any{"type": "integer", "minimum": 1.0, "maximum": 10.0},
				},
			},
			args: map[string]any{"count": float64(5)},
		},
		{
			name: "minimum boundary value accepted",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"count": map[string]any{"type": "integer", "minimum": 1, "maximum": 10},
				},
			},
			args: map[string]any{"count": 1},
		},
		{
			name: "value below minimum rejected",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"count": map[string]any{"type": "integer", "minimum": 1.0, "maximum": 10.0},
				},
			},
			args:    map[string]any{"count": float64(0)},
			wantErr: "less than minimum",
		},
		{
			name: "value above maximum rejected",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"count": map[string]any{"type": "integer", "minimum": 1.0, "maximum": 10.0},
				},
			},
			args:    map[string]any{"count": float64(11)},
			wantErr: "greater than maximum",
		},
		{
			name: "minLength and maxLength within range",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "minLength": 2, "maxLength": 4},
				},
			},
			args: map[string]any{"name": "abcd"},
		},
		{
			name: "string shorter than minLength rejected",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "minLength": 2, "maxLength": 4},
				},
			},
			args:    map[string]any{"name": "a"},
			wantErr: "less than minLength",
		},
		{
			name: "string longer than maxLength rejected",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "minLength": 2, "maxLength": 4},
				},
			},
			args:    map[string]any{"name": "abcdef"},
			wantErr: "greater than maxLength",
		},
		{
			name: "pattern match accepted",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{"type": "string", "pattern": `^[a-z]+_[0-9]+$`},
				},
			},
			args: map[string]any{"id": "abc_123"},
		},
		{
			name: "pattern mismatch rejected",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{"type": "string", "pattern": `^[a-z]+_[0-9]+$`},
				},
			},
			args:    map[string]any{"id": "ABC-123"},
			wantErr: "does not match pattern",
		},
		{
			name: "anyOf one branch satisfied",
			schema: map[string]any{
				"anyOf": []any{
					map[string]any{"required": []string{"path"}},
					map[string]any{"required": []string{"url"}},
				},
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
					"url":  map[string]any{"type": "string"},
				},
			},
			args: map[string]any{"url": "https://example.com/a.png"},
		},
		{
			name: "anyOf no branch satisfied",
			schema: map[string]any{
				"anyOf": []any{
					map[string]any{"required": []string{"path"}},
					map[string]any{"required": []string{"url"}},
				},
				"properties": map[string]any{
					"path": map[string]any{"type": "string"},
					"url":  map[string]any{"type": "string"},
				},
			},
			args:    map[string]any{},
			wantErr: "do not match anyOf",
		},
		{
			name: "anyOf branch with type constraint",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"value": map[string]any{
						"anyOf": []any{
							map[string]any{"type": "string", "maxLength": 3},
							map[string]any{"type": "integer", "minimum": 100},
						},
					},
				},
			},
			args: map[string]any{"value": float64(200)},
		},
		{
			name: "anyOf branch type constraint violated",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"value": map[string]any{
						"anyOf": []any{
							map[string]any{"type": "string", "maxLength": 3},
							map[string]any{"type": "integer", "minimum": 100},
						},
					},
				},
			},
			args:    map[string]any{"value": "toolong"},
			wantErr: "does not match anyOf",
		},
		{
			name: "nested object keywords recurse",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"inner": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"score": map[string]any{"type": "number", "minimum": 0, "maximum": 1},
							"label": map[string]any{"type": "string", "maxLength": 5},
						},
					},
				},
			},
			args: map[string]any{
				"inner": map[string]any{"score": float64(2), "label": "ok"},
			},
			wantErr: "greater than maximum",
		},
		{
			name: "array item keywords recurse",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scores": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "number", "minimum": 0},
					},
				},
			},
			args:    map[string]any{"scores": []any{float64(1), float64(-1)}},
			wantErr: "less than minimum",
		},
		{
			name: "required as []any from MCP deserialization",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"cmd": map[string]any{"type": "string"},
				},
				"required": []any{"cmd"},
			},
			args:    map[string]any{},
			wantErr: "missing required property \"cmd\"",
		},
		{
			name: "enum valid value []any",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"color": map[string]any{"type": "string", "enum": []any{"red", "green", "blue"}},
				},
			},
			args: map[string]any{"color": "red"},
		},
		{
			name: "enum invalid value []any",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"color": map[string]any{"type": "string", "enum": []any{"red", "green", "blue"}},
				},
			},
			args:    map[string]any{"color": "yellow"},
			wantErr: "not in enum",
		},
		{
			name: "enum valid value []string",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"color": map[string]any{"type": "string", "enum": []string{"red", "green", "blue"}},
				},
			},
			args: map[string]any{"color": "green"},
		},
		{
			name: "enum invalid value []string",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"color": map[string]any{"type": "string", "enum": []string{"red", "green", "blue"}},
				},
			},
			args:    map[string]any{"color": "yellow"},
			wantErr: "not in enum",
		},
		{
			name:    "extra unexpected property rejected",
			schema:  baseSchema,
			args:    map[string]any{"name": "eve", "hobby": "chess"},
			wantErr: "unexpected property \"hobby\"",
		},
		{
			name: "extra property allowed with additionalProperties true",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
				},
				"additionalProperties": true,
			},
			args: map[string]any{"name": "eve", "hobby": "chess"},
		},
		{
			name: "nested object valid",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"address": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"city": map[string]any{"type": "string"},
						},
						"required": []string{"city"},
					},
				},
			},
			args: map[string]any{
				"address": map[string]any{"city": "Berlin"},
			},
		},
		{
			name: "nested object wrong type",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"address": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"city": map[string]any{"type": "string"},
						},
					},
				},
			},
			args:    map[string]any{"address": "not an object"},
			wantErr: "expected object",
		},
		{
			name: "array with valid element types",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tags": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
				},
			},
			args: map[string]any{"tags": []any{"a", "b", "c"}},
		},
		{
			name: "array with wrong element types",
			schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"tags": map[string]any{
						"type":  "array",
						"items": map[string]any{"type": "string"},
					},
				},
			},
			args:    map[string]any{"tags": []any{"a", float64(2)}},
			wantErr: "expected string",
		},
		{
			name: "schema with no properties key accepts any args",
			schema: map[string]any{
				"type": "object",
			},
			args: map[string]any{"anything": "goes"},
		},
		{
			name:   "empty schema accepts anything",
			schema: map[string]any{},
			args:   map[string]any{"foo": "bar"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateToolArgs(tc.schema, tc.args)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestValidateToolArgs_RegistryIntegration(t *testing.T) {
	r := NewToolRegistry()
	r.Register(&mockRegistryTool{
		name: "read_file",
		desc: "reads a file",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
			"required": []string{"path"},
		},
		result: SilentResult("file contents"),
	})

	// Valid args — should succeed
	result := r.Execute(context.Background(), "read_file", map[string]any{"path": "/tmp/x"})
	if result.IsError {
		t.Errorf("expected success, got error: %s", result.ForLLM)
	}

	// Missing required field — should fail with validation error
	result = r.Execute(context.Background(), "read_file", map[string]any{})
	if !result.IsError {
		t.Error("expected validation error for missing required field")
	}
	if !strings.Contains(result.ForLLM, "missing required p") {
		t.Errorf("expected 'missing required p...' in error, got %q", result.ForLLM)
	}
	if result.Err == nil {
		t.Error("expected Err to be set via WithError")
	}

	// Wrong type — should fail with validation error
	result = r.Execute(context.Background(), "read_file", map[string]any{"path": 123.0})
	if !result.IsError {
		t.Error("expected validation error for wrong type")
	}
	if !strings.Contains(result.ForLLM, "expected string") {
		t.Errorf("expected 'expected string' in error, got %q", result.ForLLM)
	}

	// Extra property — should fail with validation error
	result = r.Execute(context.Background(), "read_file", map[string]any{"path": "/x", "__inject": true})
	if !result.IsError {
		t.Error("expected validation error for extra property")
	}
	if !strings.Contains(result.ForLLM, "unexpected prop") {
		t.Errorf("expected 'unexpected prop...' in error, got %q", result.ForLLM)
	}
}

func TestValidateToolArgs_RealSchemas(t *testing.T) {
	execSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command":     map[string]any{"type": "string"},
			"working_dir": map[string]any{"type": "string"},
		},
		"required": []string{"command"},
	}

	webSearchSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string"},
			"count": map[string]any{"type": "integer"},
		},
		"required": []string{"query"},
	}

	tests := []struct {
		name    string
		schema  map[string]any
		args    map[string]any
		wantErr string
	}{
		// ExecTool
		{
			name:   "exec valid args",
			schema: execSchema,
			args:   map[string]any{"command": "ls -la", "working_dir": "/tmp"},
		},
		{
			name:    "exec missing required command",
			schema:  execSchema,
			args:    map[string]any{"working_dir": "/tmp"},
			wantErr: "missing required property \"command\"",
		},
		{
			name:    "exec wrong type for command",
			schema:  execSchema,
			args:    map[string]any{"command": float64(123)},
			wantErr: "expected string",
		},
		{
			name:    "exec extra injected arg",
			schema:  execSchema,
			args:    map[string]any{"command": "ls", "malicious": "payload"},
			wantErr: "unexpected property \"malicious\"",
		},

		// WebSearchTool
		{
			name:   "websearch valid args",
			schema: webSearchSchema,
			args:   map[string]any{"query": "golang testing", "count": float64(10)},
		},
		{
			name:    "websearch missing required query",
			schema:  webSearchSchema,
			args:    map[string]any{"count": float64(5)},
			wantErr: "missing required property \"query\"",
		},
		{
			name:    "websearch wrong type for count",
			schema:  webSearchSchema,
			args:    map[string]any{"query": "test", "count": "ten"},
			wantErr: "expected integer",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateToolArgs(tc.schema, tc.args)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

// stubMCPManager 是 MCPManager 的测试替身，只验证校验层，不发起真实调用。
type stubMCPManager struct{}

func (stubMCPManager) CallTool(
	_ context.Context,
	_, _ string,
	_ map[string]any,
) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: "stub mcp result"}},
	}, nil
}

// TestValidateToolArgsWithOptions_AdditionalPropertiesDefault 验证宽松模式只在
// schema 未显式声明 additionalProperties 时生效，且显式 false 仍然严格、
// 嵌套对象继承宽松模式。
func TestValidateToolArgsWithOptions_AdditionalPropertiesDefault(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string"},
		},
	}
	args := map[string]any{"query": "golang", "extra": float64(1)}

	// 首方工具默认严格。
	require.Error(t, validateToolArgsWithOptions(schema, args, validateOptions{}))

	// MCP/第三方工具的宽松默认。
	require.NoError(t, validateToolArgsWithOptions(schema, args, validateOptions{
		allowAdditionalByDefault: true,
	}))

	// 显式 additionalProperties:false 优先于宽松默认。
	explicitStrict := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"query": map[string]any{"type": "string"}},
		"additionalProperties": false,
	}
	require.Error(t, validateToolArgsWithOptions(explicitStrict, args, validateOptions{
		allowAdditionalByDefault: true,
	}))

	// 已知属性的类型约束在宽松模式下仍然生效。
	require.Error(t, validateToolArgsWithOptions(schema, map[string]any{
		"query": float64(1), "extra": true,
	}, validateOptions{allowAdditionalByDefault: true}))

	// 宽松模式递归作用于嵌套对象。
	nested := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"inner": map[string]any{
				"type":       "object",
				"properties": map[string]any{"a": map[string]any{"type": "string"}},
			},
		},
	}
	require.NoError(t, validateToolArgsWithOptions(nested, map[string]any{
		"inner": map[string]any{"a": "x", "b": float64(2)},
	}, validateOptions{allowAdditionalByDefault: true}))
	require.Error(t, validateToolArgsWithOptions(nested, map[string]any{
		"inner": map[string]any{"a": "x", "b": float64(2)},
	}, validateOptions{}))

	// 非布尔形式（additionalProperties 为子 schema）回退到调用方默认值：
	// MCP 宽松语义下不误判为严格。
	schemaForm := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"query": map[string]any{"type": "string"}},
		"additionalProperties": map[string]any{"type": "string"},
	}
	require.NoError(t, validateToolArgsWithOptions(schemaForm, args, validateOptions{
		allowAdditionalByDefault: true,
	}))
	require.Error(t, validateToolArgsWithOptions(schemaForm, args, validateOptions{}))
}

// TestValidateToolArgs_MCPToolAllowsUnknownProperties 验证 MCP 工具通过
// AdditionalPropertiesAllowed 能力在注册表校验中获得宽松模式，而首方工具
// 保持严格。
func TestValidateToolArgs_MCPToolAllowsUnknownProperties(t *testing.T) {
	mcpSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string"},
		},
		"required": []string{"query"},
	}

	mcpTool := NewMCPTool(stubMCPManager{}, "test_server", &mcp.Tool{
		Name:        "search",
		Description: "search tool",
		InputSchema: mcpSchema,
	})
	require.True(t, mcpTool.AdditionalPropertiesAllowed(), "MCP tools must opt into lenient additionalProperties")

	r := NewToolRegistry()
	r.Register(mcpTool)

	// 服务端 schema 未声明 additionalProperties 时允许未知属性。
	result := r.Execute(context.Background(), mcpTool.Name(), map[string]any{
		"query":           "golang",
		"new_server_flag": true,
	})
	require.False(t, result.IsError, "MCP unknown property should be accepted: %s", result.ForLLM)
	require.Contains(t, result.ForLLM, "stub mcp result")

	// 已知属性的类型约束仍然生效。
	result = r.Execute(context.Background(), mcpTool.Name(), map[string]any{"query": float64(1)})
	require.True(t, result.IsError)
	require.Contains(t, result.ForLLM, "expected string")

	// 首方工具默认严格：同样的 schema 拒绝未知属性。
	firstParty := NewToolRegistry()
	firstParty.Register(&mockRegistryTool{
		name:   "first_party_search",
		desc:   "first party tool",
		params: mcpSchema,
		result: SilentResult("ok"),
	})
	result = firstParty.Execute(context.Background(), "first_party_search", map[string]any{
		"query": "golang",
		"extra": true,
	})
	require.True(t, result.IsError)
	require.Contains(t, result.ForLLM, "unexpected property")
}

// TestValidateToolArgs_AnyOfMapListForm 验证 anyOf 以 []map[string]any 字面量
// 声明时同样生效（message 工具在启用本地媒体时使用该形式）。
func TestValidateToolArgs_AnyOfMapListForm(t *testing.T) {
	messageTool := NewMessageTool()
	messageTool.ConfigureLocalMedia(t.TempDir(), false, 0, nil)

	schema := messageTool.Parameters()
	anyOf, ok := schema["anyOf"].([]map[string]any)
	require.True(t, ok, "message tool with media must declare anyOf as []map[string]any")
	require.Len(t, anyOf, 2)

	// content 或 media 至少一个。
	require.Error(t, validateToolArgs(schema, map[string]any{}))
	require.NoError(t, validateToolArgs(schema, map[string]any{"content": "hi"}))
	require.NoError(t, validateToolArgs(schema, map[string]any{
		"media": []any{map[string]any{"path": "a.png"}},
	}))
}

// TestValidateToolArgs_LoadImageAnyOf 验证真实的 load_image schema 的 anyOf
// 约束通过注册表校验生效：path/url 至少提供一个。
func TestValidateToolArgs_LoadImageAnyOf(t *testing.T) {
	tool := NewLoadImageTool(t.TempDir(), false, 0, nil)
	params := tool.Parameters()

	r := NewToolRegistry()
	r.Register(tool)

	// 两者都不提供：校验层拒绝，且错误信息点明 anyOf。
	result := r.Execute(context.Background(), "load_image", map[string]any{})
	require.True(t, result.IsError, "load_image without path/url must fail validation")
	require.Contains(t, result.ForLLM, "参数无效")
	require.Contains(t, result.ForLLM, "anyOf")

	// 提供 path：通过校验（随后因测试环境缺少 channel 而失败，但不是参数校验失败）。
	result = r.Execute(context.Background(), "load_image", map[string]any{"path": "a.png"})
	require.NotContains(t, result.ForLLM, "参数无效")

	// 首方严格默认：未知属性仍被拒绝。
	require.ErrorContains(t,
		validateToolArgs(params, map[string]any{"path": "a.png", "hack": true}),
		"unexpected property",
	)
}

// TestValidateToolArgs_WebSearchCountBounds 验证真实的 web_search schema 的
// minimum/maximum 通过注册表校验生效：count 越界产生明确错误。
func TestValidateToolArgs_WebSearchCountBounds(t *testing.T) {
	tool, err := NewWebSearchTool(WebSearchToolOptions{
		KagiEnabled:    true,
		KagiAPIKeys:    []string{"test-key"},
		KagiMaxResults: 5,
	})
	require.NoError(t, err)
	require.NotNil(t, tool, "web_search tool should be constructed for kagi test provider")

	// 合法 count 通过 schema 校验（不实际执行，避免网络依赖）。
	require.NoError(t, validateToolArgs(tool.Parameters(), map[string]any{
		"query": "golang", "count": float64(5),
	}))

	r := NewToolRegistry()
	r.Register(tool)

	result := r.Execute(context.Background(), "web_search", map[string]any{
		"query": "golang", "count": float64(11),
	})
	require.True(t, result.IsError, "count above maximum must fail validation")
	require.Contains(t, result.ForLLM, "参数无效")
	require.Contains(t, result.ForLLM, "maximum")

	result = r.Execute(context.Background(), "web_search", map[string]any{
		"query": "golang", "count": float64(0),
	})
	require.True(t, result.IsError, "count below minimum must fail validation")
	require.Contains(t, result.ForLLM, "minimum")
}
