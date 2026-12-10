package tools

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSessionManager_AddGet(t *testing.T) {
	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	session := &ProcessSession{
		ID:        "test-1",
		Command:   "echo hello",
		Status:    "running",
		StartTime: 1000,
	}

	sm.Add(session)

	got, err := sm.Get("test-1")
	require.NoError(t, err)
	require.Equal(t, "test-1", got.ID)
}

func TestSessionManager_Remove(t *testing.T) {
	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	session := &ProcessSession{
		ID:        "test-1",
		Command:   "echo hello",
		Status:    "running",
		StartTime: 1000,
	}
	sm.Add(session)
	sm.Remove("test-1")

	_, err := sm.Get("test-1")
	require.ErrorIs(t, err, ErrSessionNotFound)
}

func TestSessionManager_List(t *testing.T) {
	sm := NewSessionManager()
	t.Cleanup(sm.Stop)
	sm.Add(&ProcessSession{
		ID:        "test-1",
		Command:   "echo hello",
		Status:    "running",
		StartTime: 1000,
	})
	sm.Add(&ProcessSession{
		ID:        "test-2",
		Command:   "echo world",
		Status:    "running",
		StartTime: 1001,
	})
	sm.Add(&ProcessSession{
		ID:        "test-3",
		Command:   "echo done",
		Status:    "done",
		StartTime: 1002,
	})

	sessions := sm.List()
	require.Len(t, sessions, 3)

	ids := make(map[string]bool)
	for _, s := range sessions {
		ids[s.ID] = true
	}
	require.True(t, ids["test-1"])
	require.True(t, ids["test-2"])
	require.True(t, ids["test-3"])
}

func TestProcessSession_IsDone(t *testing.T) {
	session := &ProcessSession{Status: "running"}
	require.False(t, session.IsDone())

	session.Status = "done"
	require.True(t, session.IsDone())

	session.Status = "exited"
	require.True(t, session.IsDone())
}

func TestProcessSession_ToSessionInfo(t *testing.T) {
	session := &ProcessSession{
		ID:        "test-1",
		PID:       12345,
		Command:   "echo hello",
		Status:    "running",
		StartTime: 1000,
	}

	info := session.ToSessionInfo()
	require.Equal(t, "test-1", info.ID)
	require.Equal(t, "echo hello", info.Command)
	require.Equal(t, "running", info.Status)
	require.Equal(t, 12345, info.PID)
	require.Equal(t, int64(1000), info.StartedAt)
}

// TestProcessSession_ReadLimited 验证 tail_lines/max_bytes 读取语义（与旧
// job_output 对齐）以及总字节数/截断标记。
func TestProcessSession_ReadLimited(t *testing.T) {
	session := &ProcessSession{}
	session.appendOutput([]byte("l1\nl2\nl3\n"))

	output, total, truncated := session.ReadLimited(2, 0)
	require.Equal(t, "l2\nl3\n", output)
	require.Equal(t, int64(9), total)
	require.True(t, truncated)

	// 读取会消费缓冲。
	output, total, truncated = session.ReadLimited(0, 0)
	require.Empty(t, output)
	require.Zero(t, total)
	require.False(t, truncated)

	// tail + max_bytes 保留尾部最后 maxBytes 字节。
	session.appendOutput([]byte("abcdefghij"))
	output, total, truncated = session.ReadLimited(1, 4)
	require.Equal(t, "ghij", output)
	require.Equal(t, int64(10), total)
	require.True(t, truncated)
}

// TestProcessSession_OutputSnapshotDoesNotConsume 验证完成通知快照不消费输出。
func TestProcessSession_OutputSnapshotDoesNotConsume(t *testing.T) {
	session := &ProcessSession{}
	session.appendOutput([]byte("hello world"))

	output, total, truncated := session.OutputSnapshot(5)
	require.Equal(t, "world", output)
	require.Equal(t, int64(11), total)
	require.True(t, truncated)

	output, total, truncated = session.OutputSnapshot(0)
	require.Equal(t, "hello world", output)
	require.Equal(t, int64(11), total)
	require.False(t, truncated)
}

// TestProcessSession_WaitForActivity 验证等待“完成或新输出”的返回语义。
func TestProcessSession_WaitForActivity(t *testing.T) {
	session := &ProcessSession{Status: "running"}
	done, newOutput, timedOut := session.WaitForActivity(30 * time.Millisecond)
	require.False(t, done)
	require.False(t, newOutput)
	require.True(t, timedOut)

	// 新输出会唤醒等待者。
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(10 * time.Millisecond)
		session.appendOutput([]byte("tick\n"))
	}()
	done, newOutput, timedOut = session.WaitForActivity(2 * time.Second)
	wg.Wait()
	require.False(t, done)
	require.True(t, newOutput)
	require.False(t, timedOut)

	// 会话结束会唤醒等待者。
	go func() {
		time.Sleep(10 * time.Millisecond)
		session.finish("done", 0)
	}()
	done, _, timedOut = session.WaitForActivity(2 * time.Second)
	require.True(t, done)
	require.False(t, timedOut)

	// 已结束的会话立即返回 done。
	done, _, _ = session.WaitForActivity(time.Second)
	require.True(t, done)
}
