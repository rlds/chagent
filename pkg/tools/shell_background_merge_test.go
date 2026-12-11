package tools

// T-MERGE-02：exec 吸收后台命令族（job_*）后的全链路测试。
// 覆盖：后台 run -> list(status 过滤) -> read(tail_lines/max_bytes) ->
// poll/read 有界 wait_seconds -> kill；以及后台完成通知“恰好一次”且不消费输出。

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func newMergeExecTool(t *testing.T) *ExecTool {
	t.Helper()
	tool, err := NewExecTool("", false)
	require.NoError(t, err)
	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	tool.sessionManager = sm
	return tool
}

func runMergeBackground(t *testing.T, tool *ExecTool, command string) string {
	t.Helper()
	result := tool.Execute(context.Background(), map[string]any{
		"action":     "run",
		"command":    command,
		"background": true,
	})
	require.False(t, result.IsError, "background run should succeed: %s", result.ForLLM)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(result.ForLLM), &resp))
	require.NotEmpty(t, resp.SessionID)
	return resp.SessionID
}

func waitSessionOutput(t *testing.T, tool *ExecTool, sessionID, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		session, err := tool.sessionManager.Get(sessionID)
		if err != nil {
			t.Fatalf("session %s disappeared: %v", sessionID, err)
		}
		snapshot, _, _ := session.OutputSnapshot(0)
		if strings.Contains(snapshot, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for output %q in session %s", want, sessionID)
}

func waitSessionDone(t *testing.T, tool *ExecTool, sessionID string) {
	t.Helper()
	session, err := tool.sessionManager.Get(sessionID)
	require.NoError(t, err)
	select {
	case <-session.DoneChannel():
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for session %s to finish", sessionID)
	}
}

func listSessions(t *testing.T, tool *ExecTool, args map[string]any) []SessionInfo {
	t.Helper()
	full := map[string]any{"action": "list"}
	for k, v := range args {
		full[k] = v
	}
	result := tool.Execute(context.Background(), full)
	require.False(t, result.IsError, "list should succeed: %s", result.ForLLM)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(result.ForLLM), &resp))
	return resp.Sessions
}

func containsSession(sessions []SessionInfo, id string) bool {
	for _, info := range sessions {
		if info.ID == id {
			return true
		}
	}
	return false
}

// TestExecBackground_FullChainRunListReadKill 覆盖后台命令全链路：
// run -> list(status) -> read(tail_lines) -> kill -> list 为空。
func TestExecBackground_FullChainRunListReadKill(t *testing.T) {
	tool := newMergeExecTool(t)
	sessionID := runMergeBackground(t, tool, `printf 'l1\nl2\nl3\n'; sleep 30`)

	waitSessionOutput(t, tool, sessionID, "l3")

	running := listSessions(t, tool, map[string]any{"status": "running"})
	require.True(t, containsSession(running, sessionID), "running filter should include session")

	finished := listSessions(t, tool, map[string]any{"status": "finished"})
	require.False(t, containsSession(finished, sessionID), "finished filter must exclude running session")

	readResult := tool.Execute(context.Background(), map[string]any{
		"action":     "read",
		"sessionId":  sessionID,
		"tail_lines": 2,
	})
	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)
	var readResp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(readResult.ForLLM), &readResp))
	require.Contains(t, readResp.Output, "l2")
	require.Contains(t, readResp.Output, "l3")
	require.NotContains(t, readResp.Output, "l1", "tail_lines=2 must drop the first line")
	require.True(t, readResp.OutputTruncated)
	require.Equal(t, int64(len("l1\nl2\nl3\n")), readResp.TotalBytes)
	require.Equal(t, "running", readResp.Status)

	killResult := tool.Execute(context.Background(), map[string]any{
		"action":    "kill",
		"sessionId": sessionID,
	})
	require.False(t, killResult.IsError, "kill should succeed: %s", killResult.ForLLM)

	require.Empty(t, listSessions(t, tool, nil), "killed session should be removed from the session list")
}

// TestExecBackground_ReadMaxBytes 验证 max_bytes 默认与显式上限语义。
func TestExecBackground_ReadMaxBytes(t *testing.T) {
	tool := newMergeExecTool(t)
	sessionID := runMergeBackground(t, tool, "printf abcdefghij")
	waitSessionOutput(t, tool, sessionID, "abcdefghij")
	waitSessionDone(t, tool, sessionID)

	readResult := tool.Execute(context.Background(), map[string]any{
		"action":    "read",
		"sessionId": sessionID,
		"max_bytes": 4,
	})
	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(readResult.ForLLM), &resp))
	require.Equal(t, "abcd", resp.Output)
	require.Equal(t, int64(10), resp.TotalBytes)
	require.True(t, resp.OutputTruncated)

	// 越界参数必须显式报错，不静默接受。
	bad := tool.Execute(context.Background(), map[string]any{
		"action":    "read",
		"sessionId": sessionID,
		"max_bytes": maxExecReadMaxBytes + 1,
	})
	require.True(t, bad.IsError)

	badTail := tool.Execute(context.Background(), map[string]any{
		"action":     "read",
		"sessionId":  sessionID,
		"tail_lines": maxExecTailLines + 1,
	})
	require.True(t, badTail.IsError)
}

// TestExecRead_DefaultMaxBytes 验证 read 默认最多读取 64KiB。
func TestExecRead_DefaultMaxBytes(t *testing.T) {
	tool := newMergeExecTool(t)
	// 输出 70KiB 的 'x'。
	sessionID := runMergeBackground(t, tool, "head -c 71680 /dev/zero | tr '\\0' 'x'")
	waitSessionDone(t, tool, sessionID)

	readResult := tool.Execute(context.Background(), map[string]any{
		"action":    "read",
		"sessionId": sessionID,
	})
	require.False(t, readResult.IsError, "read should succeed: %s", readResult.ForLLM)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(readResult.ForLLM), &resp))
	require.Len(t, resp.Output, defaultExecReadMaxBytes)
	require.Equal(t, int64(71680), resp.TotalBytes)
	require.True(t, resp.OutputTruncated)
}

// TestExecPollWaitSeconds_BoundedByConfiguredTimeout 验证 wait_seconds 被
// 配置的 exec 超时截断，超时返回当前状态而不是无限等待。
func TestExecPollWaitSeconds_BoundedByConfiguredTimeout(t *testing.T) {
	tool := newMergeExecTool(t)
	tool.SetTimeout(300 * time.Millisecond)
	sessionID := runMergeBackground(t, tool, "sleep 30")

	start := time.Now()
	pollResult := tool.Execute(context.Background(), map[string]any{
		"action":       "poll",
		"sessionId":    sessionID,
		"wait_seconds": 30,
	})
	elapsed := time.Since(start)
	require.False(t, pollResult.IsError, "poll should succeed: %s", pollResult.ForLLM)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(pollResult.ForLLM), &resp))
	require.Equal(t, "running", resp.Status)
	require.True(t, resp.WaitTimedOut)
	require.Less(t, elapsed, 5*time.Second, "wait_seconds must be bounded by configured exec timeout")
	require.GreaterOrEqual(t, elapsed, 200*time.Millisecond)

	tool.Execute(context.Background(), map[string]any{"action": "kill", "sessionId": sessionID})
}

// TestExecPollWaitSeconds_ReturnsOnCompletion 验证 wait_seconds 在会话结束时提前返回。
func TestExecPollWaitSeconds_ReturnsOnCompletion(t *testing.T) {
	tool := newMergeExecTool(t)
	// 命令不产生输出，poll 只能通过“会话结束”提前返回。
	id := runMergeBackground(t, tool, "sleep 0.2")

	start := time.Now()
	pollResult := tool.Execute(context.Background(), map[string]any{
		"action":       "poll",
		"sessionId":    id,
		"wait_seconds": 20,
	})
	require.False(t, pollResult.IsError)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(pollResult.ForLLM), &resp))
	require.Equal(t, "done", resp.Status)
	require.False(t, resp.WaitTimedOut)
	require.Less(t, time.Since(start), 5*time.Second)
}

// TestExecPollWaitSeconds_ReturnsOnNewOutput 验证等待“新输出”也会提前返回。
func TestExecPollWaitSeconds_ReturnsOnNewOutput(t *testing.T) {
	tool := newMergeExecTool(t)
	id := runMergeBackground(t, tool, "sleep 0.3; echo tick; sleep 30")

	start := time.Now()
	pollResult := tool.Execute(context.Background(), map[string]any{
		"action":       "poll",
		"sessionId":    id,
		"wait_seconds": 20,
	})
	elapsed := time.Since(start)
	require.False(t, pollResult.IsError)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(pollResult.ForLLM), &resp))
	require.Equal(t, "running", resp.Status)
	require.False(t, resp.WaitTimedOut)
	require.Less(t, elapsed, 5*time.Second, "poll should return promptly after new output")

	tool.Execute(context.Background(), map[string]any{"action": "kill", "sessionId": id})
}

// TestExecReadWaitSeconds_WaitsForOutput 验证 read 的 wait_seconds 会等到新输出再读取。
func TestExecReadWaitSeconds_WaitsForOutput(t *testing.T) {
	tool := newMergeExecTool(t)
	id := runMergeBackground(t, tool, "sleep 0.3; echo late")

	start := time.Now()
	readResult := tool.Execute(context.Background(), map[string]any{
		"action":       "read",
		"sessionId":    id,
		"wait_seconds": 20,
	})
	elapsed := time.Since(start)
	require.False(t, readResult.IsError)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(readResult.ForLLM), &resp))
	require.Contains(t, resp.Output, "late")
	require.GreaterOrEqual(t, elapsed, 200*time.Millisecond)
}

// TestExecList_StatusFilters 验证 list 的 status 过滤与别名语义。
func TestExecList_StatusFilters(t *testing.T) {
	tool := newMergeExecTool(t)
	runningID := runMergeBackground(t, tool, "sleep 30")
	okID := runMergeBackground(t, tool, "echo ok")
	failID := runMergeBackground(t, tool, "exit 3")

	waitSessionDone(t, tool, okID)
	waitSessionDone(t, tool, failID)

	running := listSessions(t, tool, map[string]any{"status": "running"})
	require.True(t, containsSession(running, runningID))
	require.False(t, containsSession(running, okID))

	finished := listSessions(t, tool, map[string]any{"status": "finished"})
	require.True(t, containsSession(finished, okID))
	require.True(t, containsSession(finished, failID))
	require.False(t, containsSession(finished, runningID))

	done := listSessions(t, tool, map[string]any{"status": "done"})
	require.True(t, containsSession(done, okID))
	require.False(t, containsSession(done, runningID))

	failed := listSessions(t, tool, map[string]any{"status": "failed"})
	require.Len(t, failed, 1)
	require.Equal(t, failID, failed[0].ID)
	require.Equal(t, 3, failed[0].ExitCode)

	invalid := tool.Execute(context.Background(), map[string]any{"action": "list", "status": "bogus"})
	require.True(t, invalid.IsError)

	tool.Execute(context.Background(), map[string]any{"action": "kill", "sessionId": runningID})
}

// TestExecBackground_CompletionNotificationOnce 验证后台完成通知恰好投递一次，
// 且包含 sessionId/退出码/输出摘要，同时不消费输出缓冲。
func TestExecBackground_CompletionNotificationOnce(t *testing.T) {
	tool := newMergeExecTool(t)
	notifications := make(chan *ToolResult, 4)
	var calls int
	var mu sync.Mutex
	cb := func(_ context.Context, result *ToolResult) {
		mu.Lock()
		calls++
		mu.Unlock()
		notifications <- result
	}

	result := tool.ExecuteAsync(context.Background(), map[string]any{
		"action":     "run",
		"command":    "echo notify-hello",
		"background": true,
	}, cb)
	require.False(t, result.IsError, "async background run should succeed: %s", result.ForLLM)
	var ack ExecResponse
	require.NoError(t, json.Unmarshal([]byte(result.ForLLM), &ack))
	require.NotEmpty(t, ack.SessionID)

	var notification *ToolResult
	select {
	case notification = <-notifications:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background completion notification")
	}
	require.Contains(t, notification.ForLLM, ack.SessionID)
	require.Contains(t, notification.ForLLM, "exitCode=0")
	require.Contains(t, notification.ForLLM, "notify-hello")
	require.Contains(t, notification.ForLLM, "输出摘要")

	// 去重：完成通知只投递一次。
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	require.Equal(t, 1, calls, "completion notification must be delivered exactly once")
	mu.Unlock()

	// 通知读取的是快照，不应消费 exec read 的输出。
	readResult := tool.Execute(context.Background(), map[string]any{
		"action":    "read",
		"sessionId": ack.SessionID,
	})
	require.False(t, readResult.IsError)
	var readResp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(readResult.ForLLM), &readResp))
	require.Contains(t, readResp.Output, "notify-hello")
}

// TestExecBackground_KillSuppressesCompletionNotification 显式 kill 不应再投递
// 完成通知（kill 调用本身已返回结果）。
func TestExecBackground_KillSuppressesCompletionNotification(t *testing.T) {
	tool := newMergeExecTool(t)
	notified := make(chan struct{}, 2)
	cb := func(_ context.Context, _ *ToolResult) { notified <- struct{}{} }

	result := tool.ExecuteAsync(context.Background(), map[string]any{
		"action":     "run",
		"command":    "sleep 30",
		"background": true,
	}, cb)
	require.False(t, result.IsError)
	var ack ExecResponse
	require.NoError(t, json.Unmarshal([]byte(result.ForLLM), &ack))

	killResult := tool.Execute(context.Background(), map[string]any{
		"action":    "kill",
		"sessionId": ack.SessionID,
	})
	require.False(t, killResult.IsError)

	select {
	case <-notified:
		t.Fatal("killed session must not emit a completion notification")
	case <-time.After(500 * time.Millisecond):
	}
}

func TestExecBackground_CompletionNotificationContainsFailureExitCode(t *testing.T) {
	tool := newMergeExecTool(t)
	notifications := make(chan *ToolResult, 2)
	cb := func(_ context.Context, result *ToolResult) { notifications <- result }

	result := tool.ExecuteAsync(context.Background(), map[string]any{
		"action":     "run",
		"command":    "echo failing; exit 7",
		"background": true,
	}, cb)
	require.False(t, result.IsError)

	select {
	case notification := <-notifications:
		require.Contains(t, notification.ForLLM, "exitCode=7")
		require.Contains(t, notification.ForLLM, "failing")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for failure completion notification")
	}
}

func TestExecList_StatusFilterIsCaseInsensitive(t *testing.T) {
	tool := newMergeExecTool(t)
	id := runMergeBackground(t, tool, "sleep 30")
	sessions := listSessions(t, tool, map[string]any{"status": " RUNNING "})
	require.True(t, containsSession(sessions, id))
	tool.Execute(context.Background(), map[string]any{"action": "kill", "sessionId": id})
}

func TestExecRead_UnknownSession(t *testing.T) {
	tool := newMergeExecTool(t)
	result := tool.Execute(context.Background(), map[string]any{
		"action":    "read",
		"sessionId": "does-not-exist",
	})
	require.True(t, result.IsError)
	require.Contains(t, result.ForLLM, "会话不存在")
}

// TestExecReadAfterPollCompleted 回归：完成前多次 poll 不应消费输出，
// 完成后首次 read 必须拿到完整输出（真实链路中曾出现 read 为空）。
func TestExecReadAfterPollCompleted(t *testing.T) {
	tool := newMergeExecTool(t)
	sessionID := runMergeBackground(t, tool, "sleep 0.2; echo ONE")
	// 连续 poll 直到 done（模拟真实 agent 的等待方式）。
	for i := 0; i < 10; i++ {
		res := tool.Execute(context.Background(), map[string]any{
			"action":       "poll",
			"sessionId":    sessionID,
			"wait_seconds": 2,
		})
		require.False(t, res.IsError, "poll: %s", res.ForLLM)
		var pollResp ExecResponse
		require.NoError(t, json.Unmarshal([]byte(res.ForLLM), &pollResp))
		if pollResp.Status == "done" {
			break
		}
	}
	read := tool.Execute(context.Background(), map[string]any{
		"action":    "read",
		"sessionId": sessionID,
	})
	require.False(t, read.IsError, "read: %s", read.ForLLM)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(read.ForLLM), &resp))
	require.Equal(t, "ONE\n", resp.Output)
	require.Equal(t, int64(4), resp.TotalBytes)
}

// TestExecReadWithWaitAfterBackgroundCompletion 回归：read 带 wait_seconds
// 在后台完成时应返回本次输出，而不是空 output。
func TestExecReadWithWaitAfterBackgroundCompletion(t *testing.T) {
	tool := newMergeExecTool(t)
	var callbackResult chan *ToolResult
	callbackResult = make(chan *ToolResult, 1)
	run := tool.ExecuteAsync(context.Background(), map[string]any{
		"action":     "run",
		"command":    "sleep 0.2; echo READTEST",
		"background": true,
	}, func(_ context.Context, r *ToolResult) { callbackResult <- r })
	require.False(t, run.IsError, "run: %s", run.ForLLM)
	var runResp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(run.ForLLM), &runResp))

	// 模拟 agent 在完成通知前后调用 read 等待输出。
	read := tool.Execute(context.Background(), map[string]any{
		"action":       "read",
		"sessionId":    runResp.SessionID,
		"wait_seconds": 10,
	})
	require.False(t, read.IsError, "read: %s", read.ForLLM)
	var resp ExecResponse
	require.NoError(t, json.Unmarshal([]byte(read.ForLLM), &resp))
	// read 的 wait_seconds 语义是“等待完成或新输出”：输出先到达时可能仍返回 running，
	// 但本次读到的输出必须非空。
	require.Contains(t, []string{"running", "done"}, resp.Status, "read 状态 = %q", resp.Status)
	require.Contains(t, resp.Output, "READTEST", "read 输出 = %q", resp.Output)
	require.Equal(t, int64(9), resp.TotalBytes)
}
