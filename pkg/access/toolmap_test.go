package access_test

import (
	"testing"

	"github.com/rlds/chagent/pkg/access"
)

func TestRequestForToolFSMapping(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]any
		ops  []access.Op
	}{
		{"read_file", map[string]any{"path": "/opt/a.txt"}, []access.Op{access.OpRead}},
		{"write_file", map[string]any{"path": "/opt/a.txt"}, []access.Op{access.OpWrite}},
		{"edit_file", map[string]any{"path": "/opt/a.txt"}, []access.Op{access.OpWrite}},
		{"append_file", map[string]any{"path": "/opt/a.txt"}, []access.Op{access.OpWrite}},
		{"load_image", map[string]any{"path": "/opt/a.png"}, []access.Op{access.OpRead}},
		{"send_file", map[string]any{"path": "/opt/a.txt"}, []access.Op{access.OpRead}},
		{"json_query", map[string]any{"path": "/opt/a.json"}, []access.Op{access.OpRead}},
		{"glob", map[string]any{"path": "/opt/dir"}, []access.Op{access.OpList, access.OpRead}},
		{"grep", map[string]any{"path": "/opt/dir"}, []access.Op{access.OpList, access.OpRead}},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			request, governed := access.RequestForTool(access.ToolCall{
				Tool: tc.tool, Args: tc.args, Workspace: "/tmp/ws", AgentID: "a1", SessionKey: "s1",
			})
			if !governed {
				t.Fatalf("%s 应受访问控制管辖", tc.tool)
			}
			if request.Resource.Kind != access.KindFS || request.Resource.Path != "/opt/a.txt" && request.Resource.Path != "/opt/a.png" && request.Resource.Path != "/opt/a.json" && request.Resource.Path != "/opt/dir" {
				t.Fatalf("resource = %+v", request.Resource)
			}
			if len(request.Ops) != len(tc.ops) {
				t.Fatalf("ops = %v, want %v", request.Ops, tc.ops)
			}
			for i := range tc.ops {
				if request.Ops[i] != tc.ops[i] {
					t.Fatalf("ops = %v, want %v", request.Ops, tc.ops)
				}
			}
			if request.ArgsDigest == "" {
				t.Fatal("应计算参数摘要")
			}
			if request.Risk == "" {
				t.Fatal("应给出风险等级")
			}
		})
	}
}

func TestRequestForToolExecMapping(t *testing.T) {
	// 裸命令名按“工作区命令”处理（保持 T31-083 落地前的存量行为）。
	request, governed := access.RequestForTool(access.ToolCall{
		Tool: "exec", Args: map[string]any{"command": "go test ./..."},
	})
	if !governed || request.Resource.Kind != access.KindProc || request.Resource.Program != "" {
		t.Fatalf("exec 映射 = %+v, governed=%v", request, governed)
	}
	if request.Risk != access.RiskHigh {
		t.Fatalf("exec 风险等级 = %q", request.Risk)
	}

	// 显式绝对路径识别为外部程序。
	request, _ = access.RequestForTool(access.ToolCall{
		Tool: "exec", Args: map[string]any{"command": `/usr/bin/python3 -c "print(1)"`},
	})
	if request.Resource.Program == "" {
		t.Fatal("绝对路径命令应识别为程序资源")
	}

	request, governed = access.RequestForTool(access.ToolCall{
		Tool: "exec_program", Args: map[string]any{"program": "/usr/bin/osascript"},
	})
	if !governed || request.Resource.Kind != access.KindProc {
		t.Fatalf("exec_program 映射 = %+v", request)
	}
}

func TestRequestForToolMCPAndUnknown(t *testing.T) {
	request, governed := access.RequestForTool(access.ToolCall{
		Tool: "mcp_github_create_issue", Args: map[string]any{"title": "x"},
	})
	if !governed || request.Resource.Kind != access.KindMCP {
		t.Fatalf("MCP 工具映射 = %+v, governed=%v", request, governed)
	}
	if len(request.Ops) != 1 || request.Ops[0] != access.OpCall {
		t.Fatalf("MCP ops = %v", request.Ops)
	}

	if _, governed := access.RequestForTool(access.ToolCall{Tool: "memory_search"}); governed {
		t.Fatal("工作区内部工具不应受访问控制管辖")
	}
	if _, governed := access.RequestForTool(access.ToolCall{Tool: "read_file"}); governed {
		t.Fatal("缺少 path 的 fs 调用不应受管辖（交由工具自身报错）")
	}
}

func TestCheckToolUngovernedAllows(t *testing.T) {
	// 引擎为 nil 时 CheckTool 也必须安全返回 allow/ungoverned。
	var engine *access.Engine
	decision, lease, governed, err := engine.CheckTool(nil, access.ToolCall{Tool: "memory_search"}) //nolint:staticcheck
	if governed || err != nil || !decision.Allowed() || lease != nil {
		t.Fatalf("ungoverned 结果 = %+v lease=%+v governed=%v err=%v", decision, lease, governed, err)
	}
}

func TestRiskForOps(t *testing.T) {
	if got := access.RiskForOps([]access.Op{access.OpRead}); got != access.RiskLow {
		t.Fatalf("read risk = %q", got)
	}
	if got := access.RiskForOps([]access.Op{access.OpWrite}); got != access.RiskMedium {
		t.Fatalf("write risk = %q", got)
	}
	if got := access.RiskForOps([]access.Op{access.OpExec}); got != access.RiskHigh {
		t.Fatalf("exec risk = %q", got)
	}
}

func TestRequestForToolPreservesConcreteArgs(t *testing.T) {
	args := map[string]any{"program": "/bin/echo", "args": []any{"concrete-param"}}
	request, governed := access.RequestForTool(access.ToolCall{Tool: "exec_program", Args: args})
	if !governed {
		t.Fatal("exec_program 应受访问控制管辖")
	}
	if got := request.Args["program"]; got != "/bin/echo" {
		t.Fatalf("具体参数 program = %v", got)
	}
	if request.ArgsDigest == "" {
		t.Fatal("参数摘要仍必须保留用于租约校验")
	}
}
