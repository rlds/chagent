package access

import "testing"

// TestLeaseMatchesRequestAgentAlias 验证多 Server 运行名（serverkey_nickname）
// 与纯昵称租约的绑定等价，且不接受不含下划线后缀的其它 Agent。
func TestLeaseMatchesRequestAgentAlias(t *testing.T) {
	lease := Lease{AgentID: "chagent-test01", Resource: Resource{Kind: KindFS, Path: "/tmp/a"}, Ops: []Op{OpRead}}
	req := Request{AgentID: "online_chagent-test01", Resource: Resource{Kind: KindFS, Path: "/tmp/a"}, Ops: []Op{OpRead}}
	if !leaseMatchesRequest(&lease, req) {
		t.Fatal("server-key 前缀运行名应匹配纯昵称租约")
	}
	req.AgentID = "other_chagent-test01x"
	if leaseMatchesRequest(&lease, req) {
		t.Fatal("非下划线后缀的其它 Agent 不得匹配")
	}
}
