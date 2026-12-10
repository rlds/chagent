package agent

// T-FLOW-02 / T-MEM-06 测试：
//   - 调度器：并发置脏单飞合并、活动回合延后、数据阈值、deadline/失败告警、
//     Stop/Close 取消与等待退出（无 goroutine 泄漏）、job 串行、workspace 单飞；
//   - capture：20 会话并行追加零丢失/无交错、队列有界、滚动保留最新；
//   - consolidate：并发触发单飞、输入/调用有界、阈值跳过、CAS 冲突回退、
//     revision 原子应用；
//   - AgentLoop 接线：初始化、capture 执行器注册、Stop 清理。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/memorywrite"
)

func waitForMaintenance(t *testing.T, timeout time.Duration, cond func() bool, description string) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	if cond() {
		return true
	}
	t.Fatalf("timeout waiting for %s", description)
	return false
}

func newTestMaintenanceScheduler(t *testing.T, opts MaintenanceOptions) *MaintenanceScheduler {
	t.Helper()
	if strings.TrimSpace(opts.Workspace) == "" {
		opts.Workspace = t.TempDir()
	}
	if opts.IdleThreshold == 0 {
		opts.IdleThreshold = 20 * time.Millisecond
	}
	if opts.JobDeadline == 0 {
		opts.JobDeadline = 5 * time.Second
	}
	if opts.ActivePollInterval == 0 {
		opts.ActivePollInterval = 5 * time.Millisecond
	}
	s := NewMaintenanceScheduler(opts)
	t.Cleanup(s.Stop)
	return s
}

func TestMaintenanceSchedulerCoalescesConcurrentMarks(t *testing.T) {
	var runs atomic.Int64
	ran := make(chan struct{}, 4)
	s := newTestMaintenanceScheduler(t, MaintenanceOptions{
		IdleThreshold: 200 * time.Millisecond,
		DataThreshold: 1000,
	})
	if !s.RegisterExecutor(MaintenanceJobIndexRebuild, func(context.Context, MaintenanceJob) error {
		runs.Add(1)
		select {
		case ran <- struct{}{}:
		default:
		}
		return nil
	}) {
		t.Fatal("RegisterExecutor returned false")
	}
	s.Start()

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.MarkDirty(MaintenanceJobIndexRebuild)
		}()
	}
	wg.Wait()

	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenance job did not run after marks")
	}
	// 所有置脏都在空闲阈值前完成，因此只应执行一次（合并/去抖）。
	time.Sleep(150 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		t.Fatalf("executor runs = %d, want 1 (single-flight/coalesced)", got)
	}
	stats := s.Stats()
	if stats.Executed != 1 {
		t.Fatalf("Executed = %d, want 1", stats.Executed)
	}
	if stats.Merged == 0 && stats.Queued != 1 {
		t.Fatalf("expected marks to be merged: %+v", stats)
	}
}

func TestMaintenanceSchedulerSerializesJobs(t *testing.T) {
	var inFlight atomic.Int64
	var maxInFlight atomic.Int64
	var orderMu sync.Mutex
	var order []MaintenanceJob

	record := func(job MaintenanceJob) {
		orderMu.Lock()
		order = append(order, job)
		orderMu.Unlock()
	}
	executor := func(_ context.Context, job MaintenanceJob) error {
		current := inFlight.Add(1)
		for {
			observed := maxInFlight.Load()
			if current <= observed || maxInFlight.CompareAndSwap(observed, current) {
				break
			}
		}
		record(job)
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		return nil
	}

	s := newTestMaintenanceScheduler(t, MaintenanceOptions{IdleThreshold: 10 * time.Millisecond})
	s.RegisterExecutor(MaintenanceJobCapture, executor)
	s.RegisterExecutor(MaintenanceJobConsolidate, executor)
	s.RegisterExecutor(MaintenanceJobIndexRebuild, executor)
	s.Start()

	s.MarkDirty(MaintenanceJobIndexRebuild)
	s.MarkDirty(MaintenanceJobConsolidate)
	s.MarkDirty(MaintenanceJobCapture)

	waitForMaintenance(t, 5*time.Second, func() bool {
		orderMu.Lock()
		defer orderMu.Unlock()
		return len(order) == 3
	}, "three maintenance jobs to run")

	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent maintenance jobs = %d, want 1", got)
	}
	orderMu.Lock()
	defer orderMu.Unlock()
	want := []MaintenanceJob{MaintenanceJobCapture, MaintenanceJobConsolidate, MaintenanceJobIndexRebuild}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("job order = %v, want %v", order, want)
		}
	}
}

func TestMaintenanceSchedulerDefersDuringActiveTurn(t *testing.T) {
	var active atomic.Int64
	active.Store(1)
	executed := make(chan struct{}, 1)

	s := newTestMaintenanceScheduler(t, MaintenanceOptions{
		IdleThreshold:      20 * time.Millisecond,
		ActivePollInterval: 5 * time.Millisecond,
		ActiveTurns:        func() int { return int(active.Load()) },
	})
	s.RegisterExecutor(MaintenanceJobIndexRebuild, func(context.Context, MaintenanceJob) error {
		select {
		case executed <- struct{}{}:
		default:
		}
		return nil
	})
	s.Start()
	s.MarkDirty(MaintenanceJobIndexRebuild)

	select {
	case <-executed:
		t.Fatal("maintenance ran while a turn was active")
	case <-time.After(150 * time.Millisecond):
	}

	active.Store(0)
	select {
	case <-executed:
	case <-time.After(5 * time.Second):
		t.Fatal("maintenance did not run after active turn finished")
	}
	if stats := s.Stats(); stats.Deferred == 0 {
		t.Fatalf("expected at least one deferral, stats=%+v", stats)
	}
}

func TestMaintenanceSchedulerDataThresholdTriggersEarly(t *testing.T) {
	executed := make(chan struct{}, 1)
	s := newTestMaintenanceScheduler(t, MaintenanceOptions{
		IdleThreshold: time.Hour,
		DataThreshold: 3,
	})
	s.RegisterExecutor(MaintenanceJobIndexRebuild, func(context.Context, MaintenanceJob) error {
		select {
		case executed <- struct{}{}:
		default:
		}
		return nil
	})
	s.Start()

	s.MarkDirty(MaintenanceJobIndexRebuild)
	s.MarkDirty(MaintenanceJobIndexRebuild)
	select {
	case <-executed:
		t.Fatal("maintenance ran before data threshold")
	case <-time.After(60 * time.Millisecond):
	}

	s.MarkDirty(MaintenanceJobIndexRebuild)
	select {
	case <-executed:
	case <-time.After(5 * time.Second):
		t.Fatal("data threshold did not trigger maintenance")
	}
}

func TestMaintenanceSchedulerDeadlineFailureOnlyWarns(t *testing.T) {
	var calls atomic.Int64
	s := newTestMaintenanceScheduler(t, MaintenanceOptions{
		IdleThreshold: 10 * time.Millisecond,
		JobDeadline:   40 * time.Millisecond,
	})
	s.RegisterExecutor(MaintenanceJobIndexRebuild, func(ctx context.Context, _ MaintenanceJob) error {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	})
	s.Start()

	s.MarkDirty(MaintenanceJobIndexRebuild)
	waitForMaintenance(t, 5*time.Second, func() bool {
		return s.Stats().Failed == 1
	}, "first job to fail with deadline")
	stats := s.Stats()
	if stats.LastError == "" {
		t.Fatalf("expected LastError to record failure, stats=%+v", stats)
	}

	// 维护失败只告警：调度器必须继续接受并执行下一个作业。
	s.MarkDirty(MaintenanceJobIndexRebuild)
	waitForMaintenance(t, 5*time.Second, func() bool {
		return s.Stats().Executed == 1
	}, "maintenance to recover after failure")
	if calls.Load() != 2 {
		t.Fatalf("executor calls = %d, want 2", calls.Load())
	}
}

func TestMaintenanceSchedulerStopCancelsAndWaits(t *testing.T) {
	started := make(chan struct{})
	var cancelSeen atomic.Bool
	s := newTestMaintenanceScheduler(t, MaintenanceOptions{
		IdleThreshold: 5 * time.Millisecond,
		JobDeadline:   10 * time.Second,
	})
	s.RegisterExecutor(MaintenanceJobConsolidate, func(ctx context.Context, _ MaintenanceJob) error {
		close(started)
		<-ctx.Done()
		cancelSeen.Store(true)
		return ctx.Err()
	})
	s.Start()
	s.MarkDirty(MaintenanceJobConsolidate)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("executor did not start")
	}

	done := s.doneChan()
	stopReturned := make(chan struct{})
	go func() {
		s.Stop()
		close(stopReturned)
	}()
	select {
	case <-stopReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after canceling executor")
	}
	if !cancelSeen.Load() {
		t.Fatal("executor context was not canceled by Stop")
	}
	select {
	case <-done:
	default:
		t.Fatal("maintenance goroutine did not exit before Stop returned")
	}
	if stats := s.Stats(); !stats.Stopped || stats.Pending != 0 {
		t.Fatalf("unexpected stats after Stop: %+v", stats)
	}

	// Stop 后置脏被跳过，且 Stop 幂等。
	before := s.Stats().Skipped
	s.MarkDirty(MaintenanceJobIndexRebuild)
	if got := s.Stats().Skipped; got <= before {
		t.Fatalf("expected mark after stop to be skipped, before=%d after=%d", before, got)
	}
	s.Stop()
}

func TestMaintenanceSchedulerWorkspaceSingleFlight(t *testing.T) {
	workspace := t.TempDir()
	var inFlight atomic.Int64
	var maxInFlight atomic.Int64
	var runs atomic.Int64

	executor := func(context.Context, MaintenanceJob) error {
		current := inFlight.Add(1)
		for {
			observed := maxInFlight.Load()
			if current <= observed || maxInFlight.CompareAndSwap(observed, current) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		runs.Add(1)
		return nil
	}

	first := newTestMaintenanceScheduler(t, MaintenanceOptions{Workspace: workspace, IdleThreshold: 5 * time.Millisecond})
	second := newTestMaintenanceScheduler(t, MaintenanceOptions{Workspace: workspace, IdleThreshold: 5 * time.Millisecond})
	first.RegisterExecutor(MaintenanceJobIndexRebuild, executor)
	second.RegisterExecutor(MaintenanceJobIndexRebuild, executor)

	first.MarkDirty(MaintenanceJobIndexRebuild)
	second.MarkDirty(MaintenanceJobIndexRebuild)

	waitForMaintenance(t, 5*time.Second, func() bool { return runs.Load() == 2 }, "both workspaces schedulers to run")
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("same workspace maintenance overlapped: max in flight = %d, want 1", got)
	}
}

// ---------------------------------------------------------------------------
// capture
// ---------------------------------------------------------------------------

func readDailyNoteLines(t *testing.T, workspace string) []string {
	t.Helper()
	path := dailyNotePath(workspace, time.Now())
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read daily note %s: %v", path, err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "# ") {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

func TestAppendDailyLineParallel20SessionsNoLoss(t *testing.T) {
	workspace := t.TempDir()
	const sessions = 20
	const perSession = 10

	expected := make([]string, 0, sessions*perSession)
	var expectedMu sync.Mutex
	var wg sync.WaitGroup
	for session := 0; session < sessions; session++ {
		wg.Add(1)
		go func(session int) {
			defer wg.Done()
			for i := 0; i < perSession; i++ {
				ev := CaptureEvent{
					SessionKey: fmt.Sprintf("session-%02d", session),
					TurnID:     fmt.Sprintf("turn-%03d", i),
					AgentID:    "agent-test",
					Summary:    fmt.Sprintf("summary session %02d step %02d", session, i),
					At:         time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC),
				}
				line := FormatCaptureLine(ev)
				if line == "" {
					t.Errorf("FormatCaptureLine returned empty line")
					return
				}
				if err := AppendDailyLine(workspace, line); err != nil {
					t.Errorf("AppendDailyLine failed: %v", err)
					return
				}
				expectedMu.Lock()
				expected = append(expected, line)
				expectedMu.Unlock()
			}
		}(session)
	}
	wg.Wait()

	lines := readDailyNoteLines(t, workspace)
	if len(lines) != sessions*perSession {
		t.Fatalf("daily note line count = %d, want %d", len(lines), sessions*perSession)
	}
	counts := make(map[string]int, len(lines))
	for _, line := range lines {
		counts[line]++
	}
	expectedMu.Lock()
	defer expectedMu.Unlock()
	for _, line := range expected {
		if counts[line] != 1 {
			t.Fatalf("capture line appeared %d times, want 1: %q", counts[line], line)
		}
	}
}

func TestMemoryCaptureQueueParallel20SessionsNoLoss(t *testing.T) {
	workspace := t.TempDir()
	capture := NewMemoryCapture(workspace)
	const sessions = 20
	const perSession = 5

	var wg sync.WaitGroup
	for session := 0; session < sessions; session++ {
		wg.Add(1)
		go func(session int) {
			defer wg.Done()
			for i := 0; i < perSession; i++ {
				ev := CaptureEvent{
					SessionKey: fmt.Sprintf("session-%02d", session),
					TurnID:     fmt.Sprintf("turn-%03d", i),
					Summary:    fmt.Sprintf("queued session %02d step %02d", session, i),
					At:         time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC),
				}
				if !capture.Enqueue(ev) {
					t.Errorf("Enqueue returned false for valid event")
					return
				}
			}
		}(session)
	}
	wg.Wait()

	var flushWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		flushWG.Add(1)
		go func() {
			defer flushWG.Done()
			_ = capture.Flush(context.Background())
		}()
	}
	flushWG.Wait()

	stats := capture.Stats()
	want := uint64(sessions * perSession)
	if stats.Enqueued != want || stats.Appended != want || stats.Pending != 0 || stats.Failed != 0 {
		t.Fatalf("unexpected capture stats: %+v (want enqueued/appended=%d)", stats, want)
	}
	lines := readDailyNoteLines(t, workspace)
	if len(lines) != int(want) {
		t.Fatalf("daily note line count = %d, want %d", len(lines), want)
	}
	counts := make(map[string]int, len(lines))
	for _, line := range lines {
		counts[line]++
	}
	for session := 0; session < sessions; session++ {
		for i := 0; i < perSession; i++ {
			line := FormatCaptureLine(CaptureEvent{
				SessionKey: fmt.Sprintf("session-%02d", session),
				TurnID:     fmt.Sprintf("turn-%03d", i),
				Summary:    fmt.Sprintf("queued session %02d step %02d", session, i),
				At:         time.Date(2026, 12, 10, 13, 0, 0, 0, time.UTC),
			})
			if counts[line] != 1 {
				t.Fatalf("capture line appeared %d times, want 1: %q", counts[line], line)
			}
		}
	}
}

func TestMemoryCaptureQueueBoundedAndNoop(t *testing.T) {
	capture := NewMemoryCapture(t.TempDir())
	if capture.Enqueue(CaptureEvent{SessionKey: "s", Summary: "   "}) {
		t.Fatal("empty summary must be a no-op")
	}
	if !capture.Enqueue(CaptureEvent{SessionKey: "s", Summary: "first"}) {
		t.Fatal("valid event should be enqueued")
	}
	for i := 0; i < captureQueueLimit+10; i++ {
		capture.Enqueue(CaptureEvent{SessionKey: "s", Summary: fmt.Sprintf("queued-%d", i)})
	}
	stats := capture.Stats()
	if stats.Pending != captureQueueLimit {
		t.Fatalf("Pending = %d, want %d", stats.Pending, captureQueueLimit)
	}
	wantDropped := uint64(1 + captureQueueLimit + 10 - captureQueueLimit)
	if stats.Dropped != wantDropped {
		t.Fatalf("Dropped = %d, want %d", stats.Dropped, wantDropped)
	}
	if err := capture.Flush(context.Background()); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	if pending := capture.Pending(); pending != 0 {
		t.Fatalf("Pending after flush = %d, want 0", pending)
	}
}

func TestTrimDailyKeepNewest(t *testing.T) {
	unchanged := "line-a\nline-b\n"
	if got := trimDailyKeepNewest(unchanged, 1024); got != unchanged {
		t.Fatalf("under-limit content changed: %q", got)
	}

	content := strings.Repeat("a", 100) + "\n" + strings.Repeat("b", 100) + "\n" + strings.Repeat("c", 100) + "\n"
	trimmed := trimDailyKeepNewest(content, 250)
	if len(trimmed) > 250 {
		t.Fatalf("trimmed length = %d, want <= 250", len(trimmed))
	}
	if !strings.Contains(trimmed, strings.Repeat("c", 100)) {
		t.Fatal("trimmed content lost the newest line")
	}
	if strings.Contains(trimmed, strings.Repeat("a", 100)) {
		t.Fatal("trimmed content kept the oldest line")
	}

	hugeLine := strings.Repeat("z", 1000)
	single := trimDailyKeepNewest(hugeLine, 400)
	if len(single) > 400 {
		t.Fatalf("single-line trim length = %d, want <= 400", len(single))
	}
	if !strings.HasSuffix(hugeLine, single) {
		t.Fatal("single-line trim must keep the newest tail")
	}
}

func TestAppendDailyLineRolloverKeepsNewest(t *testing.T) {
	workspace := t.TempDir()
	const limit = 600
	var lastLine string
	for i := 0; i < 6; i++ {
		lastLine = fmt.Sprintf("line-%d %s", i, strings.Repeat("x", 180))
		if err := AppendDailyLineWithMax(workspace, lastLine, limit); err != nil {
			t.Fatalf("AppendDailyLineWithMax failed: %v", err)
		}
	}
	path := dailyNotePath(workspace, time.Now())
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read daily note: %v", err)
	}
	if len(data) > limit {
		t.Fatalf("daily note size = %d, want <= %d", len(data), limit)
	}
	if !strings.Contains(string(data), lastLine) {
		t.Fatal("rollover dropped the newest line")
	}
	if strings.Contains(string(data), "line-0") {
		t.Fatal("rollover kept the oldest line")
	}
}

func TestMemoryStoreAppendTodayRollingKeepsNewest(t *testing.T) {
	store := NewMemoryStore(t.TempDir())
	oldContent := strings.Repeat("a", 50000)
	newestContent := strings.Repeat("b", 30000)
	if err := store.AppendTodayRolling(oldContent); err != nil {
		t.Fatalf("AppendTodayRolling(old) failed: %v", err)
	}
	if err := store.AppendTodayRolling(newestContent); err != nil {
		t.Fatalf("AppendTodayRolling(new) failed: %v", err)
	}
	content := store.ReadToday()
	if len(content) > memoryDailyMax {
		t.Fatalf("daily content size = %d, want <= %d", len(content), memoryDailyMax)
	}
	if !strings.HasSuffix(content, newestContent) {
		t.Fatal("rolling append must keep the newest content intact")
	}
	if strings.Contains(content, oldContent) {
		t.Fatal("rolling append must drop the oldest content")
	}
}

func TestCaptureExecutorInjectedAppendCallback(t *testing.T) {
	var gotWorkspace, gotLine string
	executor := &CaptureExecutor{
		Workspace: "/tmp/fake-workspace",
		AppendLine: func(workspace, line string) error {
			gotWorkspace = workspace
			gotLine = line
			return nil
		},
	}
	ev := CaptureEvent{SessionKey: "s-1", TurnID: "t-1", Summary: "callback works"}
	if err := executor.AppendEvent(ev); err != nil {
		t.Fatalf("AppendEvent failed: %v", err)
	}
	if gotWorkspace != "/tmp/fake-workspace" {
		t.Fatalf("workspace = %q", gotWorkspace)
	}
	if !strings.Contains(gotLine, "callback works") || !strings.Contains(gotLine, "session:s-1") {
		t.Fatalf("unexpected capture line: %q", gotLine)
	}
}

// ---------------------------------------------------------------------------
// consolidate
// ---------------------------------------------------------------------------

func newTestConsolidator(t *testing.T, workspace string, opts ConsolidationOptions) *MemoryConsolidator {
	t.Helper()
	if strings.TrimSpace(workspace) == "" {
		workspace = t.TempDir()
	}
	c := NewMemoryConsolidator(workspace, opts)
	c.Snapshot = func(_ context.Context, ws string) (ConsolidationSnapshot, error) {
		return ConsolidationSnapshot{
			Workspace:     ws,
			Index:         "# index\n",
			IndexRevision: "sha256:index-revision",
			Facts: []MemoryFact{
				{ID: "fact-1", Title: "Fact 1", Content: "content 1", UpdatedAt: "2026-12-10", Tags: []string{"a"}},
			},
			FactCount:  1,
			DailyBytes: 10,
		}, nil
	}
	c.Generate = func(context.Context, ConsolidationSnapshot) (ConsolidationPlan, error) {
		return ConsolidationPlan{NoOp: true}, nil
	}
	c.Apply = func(context.Context, ConsolidationSnapshot, ConsolidationPlan) error { return nil }
	return c
}

func TestConsolidateConcurrentTriggersSingleFlight(t *testing.T) {
	c := newTestConsolidator(t, "", ConsolidationOptions{FactThreshold: 1})
	var generated atomic.Int64
	genStarted := make(chan struct{})
	release := make(chan struct{})
	c.Generate = func(context.Context, ConsolidationSnapshot) (ConsolidationPlan, error) {
		generated.Add(1)
		close(genStarted)
		<-release
		return ConsolidationPlan{NoOp: true}, nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Execute(context.Background(), MaintenanceJobConsolidate); err != nil {
				t.Errorf("Execute failed: %v", err)
			}
		}()
	}

	select {
	case <-genStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("winning consolidation did not reach LLM stage")
	}
	waitForMaintenance(t, 5*time.Second, func() bool {
		return c.Stats().Skipped == 19
	}, "19 concurrent consolidation triggers to be skipped")
	if got := generated.Load(); got != 1 {
		t.Fatalf("LLM calls = %d, want 1 while first run is in flight", got)
	}
	close(release)
	wg.Wait()

	stats := c.Stats()
	if stats.Runs != 1 || stats.LLMCalls != 1 {
		t.Fatalf("unexpected stats after single-flight: %+v", stats)
	}
	if stats.Skipped != 19 {
		t.Fatalf("Skipped = %d, want 19", stats.Skipped)
	}
}

func TestConsolidateBoundedInputAndCallLimit(t *testing.T) {
	c := newTestConsolidator(t, "", ConsolidationOptions{
		FactThreshold:  1,
		MaxFacts:       5,
		MaxInputTokens: 300,
		LLMTimeout:     time.Second,
	})
	facts := make([]MemoryFact, 0, 100)
	for i := 0; i < 100; i++ {
		facts = append(facts, MemoryFact{
			ID:        fmt.Sprintf("fact-%03d", i),
			Title:     fmt.Sprintf("Fact %03d", i),
			Content:   strings.Repeat("x", 200),
			UpdatedAt: fmt.Sprintf("2026-12-%02d", (i%28)+1),
		})
	}
	c.Snapshot = func(_ context.Context, ws string) (ConsolidationSnapshot, error) {
		return ConsolidationSnapshot{
			Workspace:     ws,
			Index:         "# index\n",
			IndexRevision: "sha256:index",
			Facts:         facts,
			FactCount:     len(facts),
		}, nil
	}
	var calls atomic.Int64
	var gotFacts, gotTokens int
	c.Generate = func(_ context.Context, snapshot ConsolidationSnapshot) (ConsolidationPlan, error) {
		calls.Add(1)
		gotFacts = len(snapshot.Facts)
		gotTokens = snapshot.InputTokens
		return ConsolidationPlan{NoOp: true}, nil
	}

	if err := c.Execute(context.Background(), MaintenanceJobConsolidate); err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("LLM calls = %d, want 1 (MaxLLMCalls=1)", calls.Load())
	}
	if gotFacts > 5 {
		t.Fatalf("facts sent to LLM = %d, want <= 5 (MaxFacts)", gotFacts)
	}
	if gotTokens > 300 {
		t.Fatalf("input tokens = %d, want <= 300 (MaxInputTokens)", gotTokens)
	}
	if gotTokens <= 0 {
		t.Fatal("expected non-zero input token estimate")
	}
}

func TestConsolidateThresholdsSkip(t *testing.T) {
	c := newTestConsolidator(t, "", ConsolidationOptions{})
	c.Snapshot = func(_ context.Context, ws string) (ConsolidationSnapshot, error) {
		return ConsolidationSnapshot{
			Workspace:  ws,
			Facts:      []MemoryFact{{ID: "f", Title: "t", Content: "c", UpdatedAt: "2026-12-10"}},
			FactCount:  1,
			DailyBytes: 10,
			LastRunAt:  time.Now().Add(-time.Second),
		}, nil
	}
	var calls atomic.Int64
	c.Generate = func(context.Context, ConsolidationSnapshot) (ConsolidationPlan, error) {
		calls.Add(1)
		return ConsolidationPlan{NoOp: true}, nil
	}
	if err := c.Execute(context.Background(), MaintenanceJobConsolidate); err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("LLM calls = %d, want 0 (thresholds not met)", calls.Load())
	}
	if stats := c.Stats(); stats.Skipped != 1 {
		t.Fatalf("Skipped = %d, want 1", stats.Skipped)
	}
}

func TestConsolidateCASConflictFallsBack(t *testing.T) {
	c := newTestConsolidator(t, "", ConsolidationOptions{FactThreshold: 1})
	var generated, applied atomic.Int64
	c.Generate = func(context.Context, ConsolidationSnapshot) (ConsolidationPlan, error) {
		generated.Add(1)
		return ConsolidationPlan{Index: "# consolidated\n", ExpectedRevision: "sha256:stale"}, nil
	}
	c.Apply = func(context.Context, ConsolidationSnapshot, ConsolidationPlan) error {
		applied.Add(1)
		return memorywrite.ErrRevisionConflict
	}

	if err := c.Execute(context.Background(), MaintenanceJobConsolidate); err != nil {
		t.Fatalf("CAS conflict must be a soft fallback, got error: %v", err)
	}
	stats := c.Stats()
	if stats.Conflicts != 1 || stats.Runs != 0 || stats.Failed != 0 {
		t.Fatalf("unexpected stats after CAS conflict: %+v", stats)
	}
	if generated.Load() != 1 || applied.Load() != 1 {
		t.Fatalf("generated=%d applied=%d, want 1/1", generated.Load(), applied.Load())
	}

	// 下一次触发可以正常应用（冲突不毒化后续运行）。
	c.Apply = func(context.Context, ConsolidationSnapshot, ConsolidationPlan) error {
		applied.Add(1)
		return nil
	}
	if err := c.Execute(context.Background(), MaintenanceJobConsolidate); err != nil {
		t.Fatalf("second Execute failed: %v", err)
	}
	stats = c.Stats()
	if stats.Runs != 1 || stats.Conflicts != 1 {
		t.Fatalf("unexpected stats after recovery: %+v", stats)
	}
}

func TestApplyConsolidationIndexCAS(t *testing.T) {
	workspace := t.TempDir()
	indexPath := memorywrite.DirName + "/" + memorywrite.IndexFile
	initial := "# old index\n"
	if err := memorywrite.Write(workspace, indexPath, initial, memorywrite.Options{}); err != nil {
		t.Fatalf("seed index failed: %v", err)
	}
	revision := memorywrite.Revision([]byte(initial))

	plan := ConsolidationPlan{Index: "# new index\n", ExpectedRevision: revision}
	if err := ApplyConsolidationIndexCAS(workspace, plan); err != nil {
		t.Fatalf("CAS apply failed: %v", err)
	}
	data, err := os.ReadFile(workspace + "/" + indexPath)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	if string(data) != "# new index\n" {
		t.Fatalf("index content = %q", string(data))
	}
	backup, err := os.ReadFile(workspace + "/" + indexPath + ".bak")
	if err != nil {
		t.Fatalf("read index backup: %v", err)
	}
	if string(backup) != initial {
		t.Fatalf("backup content = %q, want %q", string(backup), initial)
	}

	// 过期 revision：CAS 冲突、不覆盖他人写入。
	stale := ConsolidationPlan{Index: "# stale write\n", ExpectedRevision: revision}
	err = ApplyConsolidationIndexCAS(workspace, stale)
	if !errors.Is(err, memorywrite.ErrRevisionConflict) {
		t.Fatalf("stale apply error = %v, want ErrRevisionConflict", err)
	}
	data, _ = os.ReadFile(workspace + "/" + indexPath)
	if string(data) != "# new index\n" {
		t.Fatalf("stale write overwrote index: %q", string(data))
	}
}

func TestSnapshotFromMemoryStore(t *testing.T) {
	store := NewMemoryStore(t.TempDir())
	if err := store.AppendTodayRolling("daily note content"); err != nil {
		t.Fatalf("AppendTodayRolling failed: %v", err)
	}
	snapshot, err := SnapshotFromMemoryStore(context.Background(), store)
	if err != nil {
		t.Fatalf("SnapshotFromMemoryStore failed: %v", err)
	}
	if !strings.HasPrefix(snapshot.IndexRevision, memorywrite.RevisionPrefix) {
		t.Fatalf("IndexRevision = %q", snapshot.IndexRevision)
	}
	if snapshot.DailyBytes == 0 {
		t.Fatal("expected non-zero DailyBytes")
	}
}

// ---------------------------------------------------------------------------
// AgentLoop wiring
// ---------------------------------------------------------------------------

func TestAgentLoopMemoryMaintenanceWiringAndStop(t *testing.T) {
	al, cfg, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()
	workspace := cfg.Agents.Defaults.Workspace

	// 未 Run 直接置脏：hot-path API 必须懒初始化 scheduler 与 capture 队列。
	if !al.ScheduleMemoryCapture(CaptureEvent{SessionKey: "s-wire", TurnID: "t-wire", Summary: "wiring works"}) {
		t.Fatal("ScheduleMemoryCapture returned false before Run")
	}

	scheduler := al.MemoryMaintenanceScheduler()
	if scheduler == nil {
		t.Fatal("expected maintenance scheduler to be initialized")
	}
	if scheduler.Workspace() != workspace {
		t.Fatalf("scheduler workspace = %q, want %q", scheduler.Workspace(), workspace)
	}
	if !scheduler.hasExecutorForTest(MaintenanceJobCapture) {
		t.Fatal("capture executor must be registered by default")
	}

	if capture := al.MemoryCapture(); capture == nil || capture.Pending() != 1 {
		t.Fatalf("expected one pending capture event, got %+v", al.MemoryCaptureStats())
	}
	al.ScheduleMemoryMaintenance()
	if stats := al.MemoryMaintenanceStats(); stats.Pending < 2 {
		t.Fatalf("expected maintenance jobs to be queued, stats=%+v", stats)
	}

	done := scheduler.doneChan()
	al.Stop()
	select {
	case <-done:
	default:
		t.Fatal("maintenance goroutine did not exit on Stop")
	}
	if stats := al.MemoryMaintenanceStats(); !stats.Stopped || stats.Pending != 0 {
		t.Fatalf("unexpected stats after Stop: %+v", stats)
	}
}

func TestAgentLoopRegisterMaintenanceExecutorBeforeRun(t *testing.T) {
	al, _, _, _, cleanup := newTestAgentLoop(t)
	defer cleanup()

	called := make(chan struct{}, 1)
	if !al.RegisterMemoryMaintenanceExecutor(MaintenanceJobIndexRebuild, func(context.Context, MaintenanceJob) error {
		select {
		case called <- struct{}{}:
		default:
		}
		return nil
	}) {
		t.Fatal("RegisterMemoryMaintenanceExecutor returned false before Run")
	}
	al.MarkMemoryMaintenanceDirty(MaintenanceJobIndexRebuild)
	if stats := al.MemoryMaintenanceStats(); stats.Pending != 1 {
		t.Fatalf("expected one pending maintenance job, stats=%+v", stats)
	}
	al.Stop()
}

// hasExecutorForTest 是测试用的小助手（不导出，避免进入生产 API）。
func (s *MaintenanceScheduler) hasExecutorForTest(job MaintenanceJob) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executors[job] != nil
}
