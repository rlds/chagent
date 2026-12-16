// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

import (
	"context"

	"github.com/rlds/chagent/pkg/access"
)

// 本文件是工具执行前的访问控制 Gate 接入点（WS5 / T31-081）。
//
// 接线位置：Pipeline.ExecuteTools（串行路径）与 executeToolCallForBatch（并发
// 批次路径）。fs/shell 工具本身不在此改动：T31-082/083 会改为在工具层调用
// pkg/access.Engine（通过 AgentLoop.AccessEngine 取得），届时可用
// SetAccessChecker 注入工具层判定实现，避免重复判定。

// toolAccessDeniedContent 在工具执行前做访问控制判定。
//
// 返回 (deniedContent, true) 表示拒绝执行，deniedContent 是模型可见的失败文案；
// ( "", false) 表示放行（含 shadow 模式下“本应拒绝但放行”的审计）。
func (p *Pipeline) toolAccessDeniedContent(
	ctx context.Context,
	ts *turnState,
	toolName string,
	toolArgs map[string]any,
	toolCallID string,
) (string, bool) {
	if p == nil || p.al == nil || ts == nil {
		return "", false
	}
	decision, _, governed, err := p.al.checkToolAccess(ctx, ts, toolName, toolArgs, toolCallID)
	if !governed {
		return "", false
	}
	if err != nil {
		return access.FormatDeniedToolContent(decision, err), true
	}
	if !decision.Allowed() {
		return access.FormatDeniedToolContent(decision, nil), true
	}
	return "", false
}
