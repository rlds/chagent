package cron

// T-01 回归测试：cron 任务 panic 隔离、单任务超时与并发上限。
// 对应审计发现 CHA-103（回调无 recover 且同步执行于调度循环）。

import (
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newAuditCron(t *testing.T, handler JobHandler) *CronService {
	t.Helper()
	return NewCronService(filepath.Join(t.TempDir(), "cron.json"), handler)
}

// TestAuditT01PanicDoesNotStopScheduler 验证：任务 panic 被隔离为失败状态，
// 且调度循环继续运行（后续任务仍能执行）。
func TestAuditT01PanicDoesNotStopScheduler(t *testing.T) {
	var panicCalls, okCalls atomic.Int32
	handler := func(job *CronJob) (string, error) {
		if strings.HasPrefix(job.Name, "panic") {
			panicCalls.Add(1)
			panic("boom")
		}
		okCalls.Add(1)
		return "ok", nil
	}

	cs := newAuditCron(t, handler)
	cs.jobTimeout = 2 * time.Second
	if err := cs.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer cs.Stop()

	every := int64(40)
	panicJob, err := cs.AddJob("panic-job", CronSchedule{Kind: "every", EveryMS: &every}, "m", "", "")
	if err != nil {
		t.Fatalf("AddJob panic: %v", err)
	}

	// 等待 panic 任务被记录为 error，且错误信息包含 panic。
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got, ok := cs.GetJob(panicJob.ID); ok && got.State.LastStatus == "error" &&
			strings.Contains(got.State.LastError, "panic") {
			if got.State.NextRunAtMS == nil {
				t.Fatalf("panic 后未重算 next run")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("panic 任务未在预期时间内被记录为 error（panicCalls=%d）", panicCalls.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 调度循环必须仍然存活：新增正常任务应能执行。
	okJob, err := cs.AddJob("ok-job", CronSchedule{Kind: "every", EveryMS: &every}, "m", "", "")
	if err != nil {
		t.Fatalf("AddJob ok: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if got, ok := cs.GetJob(okJob.ID); ok && got.State.LastStatus == "ok" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("panic 之后正常任务未能执行（okCalls=%d）", okCalls.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAuditT01JobTimeoutRecordsError 验证：超时任务被记为 timeout 错误，
// 且不会阻塞其它任务（并发槽被释放）。
func TestAuditT01JobTimeoutRecordsError(t *testing.T) {
	release := make(chan struct{})
	var fastDone atomic.Bool
	handler := func(job *CronJob) (string, error) {
		if strings.HasPrefix(job.Name, "slow") {
			<-release // 阻塞直到测试结束
			return "late", nil
		}
		fastDone.Store(true)
		return "ok", nil
	}

	cs := newAuditCron(t, handler)
	cs.jobTimeout = 100 * time.Millisecond
	cs.jobSem = make(chan struct{}, 2)
	if err := cs.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		close(release)
		cs.Stop()
	}()

	every := int64(40)
	slowJob, err := cs.AddJob("slow-job", CronSchedule{Kind: "every", EveryMS: &every}, "m", "", "")
	if err != nil {
		t.Fatalf("AddJob slow: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got, ok := cs.GetJob(slowJob.ID); ok && got.State.LastStatus == "error" &&
			strings.Contains(got.State.LastError, "timeout") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("超时任务未被记录为 timeout")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 超时后并发槽应释放：正常任务仍可执行。
	if _, err := cs.AddJob("fast-job", CronSchedule{Kind: "every", EveryMS: &every}, "m", "", ""); err != nil {
		t.Fatalf("AddJob fast: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for !fastDone.Load() {
		if time.Now().After(deadline) {
			t.Fatalf("超时任务占用了并发槽，正常任务未执行")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAuditT01ConcurrencyLimit 验证：同时到期的任务受 jobSem 限制，不会无限并发。
func TestAuditT01ConcurrencyLimit(t *testing.T) {
	const limit = 2
	var inflight, maxInflight, executed atomic.Int32
	var mu sync.Mutex

	handler := func(job *CronJob) (string, error) {
		cur := inflight.Add(1)
		mu.Lock()
		if cur > maxInflight.Load() {
			maxInflight.Store(cur)
		}
		mu.Unlock()
		time.Sleep(80 * time.Millisecond)
		inflight.Add(-1)
		executed.Add(1)
		return "ok", nil
	}

	cs := newAuditCron(t, handler)
	cs.jobSem = make(chan struct{}, limit)
	if err := cs.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer cs.Stop()

	// 预留足够余量：AddJob 逐个调用，若 at 太近，慢机器上后续任务会因 at 已过期而
	// 得不到 next run（computeNextRun 对过期 at 返回 nil），导致用例时序性失败。
	at := time.Now().Add(2 * time.Second).UnixMilli()
	for _, name := range []string{"j1", "j2", "j3", "j4", "j5", "j6"} {
		if _, err := cs.AddJob(name, CronSchedule{Kind: "at", AtMS: &at}, "m", "", ""); err != nil {
			t.Fatalf("AddJob %s: %v", name, err)
		}
	}

	deadline := time.Now().Add(20 * time.Second)
	for executed.Load() < 6 {
		if time.Now().After(deadline) {
			t.Fatalf("任务未全部执行：executed=%d", executed.Load())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := maxInflight.Load(); got > limit {
		t.Fatalf("并发上限失效：观测到最大并发 %d，上限 %d", got, limit)
	}
}
