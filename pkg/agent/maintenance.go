// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

// T-FLOW-02：非阻断维护调度器（hot/cold 分离）。
//
// 设计约束（任务书 §4.3 非阻断原则、§9.3 T-FLOW-02）：
//
//   - hot path（回合内）只做置脏：MarkDirty 只加锁改内存状态，微秒级返回，
//     绝不在回合内执行维护、扫描或 LLM 调用；
//   - cold path（本文件的 scheduler goroutine）按 workspace 单飞，空闲阈值
//     （默认 3s）+ 数据阈值触发；有活动回合时延后；每个作业有独立 deadline；
//   - 执行函数通过 MaintenanceExecutor 回调注入（由 Lead 用 MemoryStore 接线），
//     因此本文件不依赖 memory.go/context.go 的后续演化；
//   - 同一 workspace 内作业串行（进程级 workspace 锁），consolidate 与
//     index_rebuild 天然串行，不会出现半个索引；
//   - Stop/Close 取消上下文并等待 goroutine 退出；失败只告警，不影响回合。

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/logger"
)

// MaintenanceJob 是冷通道维护作业类型。
type MaintenanceJob string

const (
	// MaintenanceJobIndexRebuild 重建 memory/MEMORY.md 索引（确定性、只读事实后原子写）。
	MaintenanceJobIndexRebuild MaintenanceJob = "index_rebuild"
	// MaintenanceJobCapture 把回合结束事件确定性追加到当日笔记（无 LLM）。
	MaintenanceJobCapture MaintenanceJob = "capture"
	// MaintenanceJobConsolidate 冷通道记忆整理（可含一次 LLM 调用，有界）。
	MaintenanceJobConsolidate MaintenanceJob = "consolidate"
)

// String 返回作业名，便于日志/统计。
func (j MaintenanceJob) String() string { return string(j) }

// MaintenanceExecutor 执行一个维护作业。
//
// ctx 携带有 deadline（默认 60s），实现必须响应 ctx 取消；executor 运行在
// scheduler 的独立 goroutine 中，绝不能阻塞用户回合。scheduler 保证同一
// workspace 内单飞，因此 executor 不需要自己处理并发（同一作业也不会并发）。
//
// Lead 接线：用 MemoryStore 实现 index_rebuild/consolidate；capture 由本包
// 默认注册（CaptureEvent → AppendDailyLine）。
type MaintenanceExecutor func(ctx context.Context, job MaintenanceJob) error

const (
	// DefaultMaintenanceIdleThreshold 是无活动回合时的空闲触发阈值。
	DefaultMaintenanceIdleThreshold = 3 * time.Second
	// DefaultMaintenanceJobDeadline 是单个维护作业的执行上限。
	DefaultMaintenanceJobDeadline = 60 * time.Second
	// DefaultMaintenanceDataThreshold 是置脏次数阈值：达到后不再等待空闲阈值。
	DefaultMaintenanceDataThreshold = 8
	// DefaultMaintenanceActivePollInterval 是有活动回合时检查空闲状态的轮询间隔。
	DefaultMaintenanceActivePollInterval = 200 * time.Millisecond
	// maintenanceStopGrace 是 Stop 在作业 deadline 之外额外等待的回收时间。
	maintenanceStopGrace = 5 * time.Second
)

// MaintenanceOptions 配置一个 workspace 的维护调度器。
type MaintenanceOptions struct {
	// Workspace 是该调度器负责的工作区（只用于日志、统计与 workspace 单飞锁）。
	Workspace string
	// IdleThreshold 是最后一次置脏后需要等待的空闲时间；<=0 使用默认值。
	IdleThreshold time.Duration
	// JobDeadline 是单个作业的执行上限；<=0 使用默认值。
	JobDeadline time.Duration
	// DataThreshold 是置脏次数阈值；达到后立即触发；<=0 使用默认值。
	DataThreshold int
	// ActivePollInterval 是有活动回合时的轮询间隔；<=0 使用默认值。
	ActivePollInterval time.Duration
	// ActiveTurns 返回当前活动回合数；>0 时维护延后。为 nil 视为始终空闲。
	ActiveTurns func() int
	// Executors 是初始执行器（之后仍可通过 RegisterExecutor 注入）。
	Executors map[MaintenanceJob]MaintenanceExecutor
}

func (o MaintenanceOptions) normalized() MaintenanceOptions {
	o.Workspace = strings.TrimSpace(o.Workspace)
	if o.IdleThreshold <= 0 {
		o.IdleThreshold = DefaultMaintenanceIdleThreshold
	}
	if o.JobDeadline <= 0 {
		o.JobDeadline = DefaultMaintenanceJobDeadline
	}
	if o.DataThreshold <= 0 {
		o.DataThreshold = DefaultMaintenanceDataThreshold
	}
	if o.ActivePollInterval <= 0 {
		o.ActivePollInterval = DefaultMaintenanceActivePollInterval
	}
	return o
}

// maintenanceDirty 记录单个作业的置脏状态，用于去抖与数据阈值判断。
type maintenanceDirty struct {
	count   int
	firstAt time.Time
	lastAt  time.Time
}

// MaintenanceStats 是调度器的可观测快照（日志/测试使用）。
type MaintenanceStats struct {
	Workspace       string         `json:"workspace"`
	Queued          uint64         `json:"queued"`
	Merged          uint64         `json:"merged"`
	Deferred        uint64         `json:"deferred"`
	Executed        uint64         `json:"executed"`
	Failed          uint64         `json:"failed"`
	Skipped         uint64         `json:"skipped"`
	Pending         int            `json:"pending"`
	Running         bool           `json:"running"`
	Started         bool           `json:"started"`
	Stopped         bool           `json:"stopped"`
	LastJob         MaintenanceJob `json:"last_job,omitempty"`
	LastRunAt       time.Time      `json:"last_run_at,omitempty"`
	LastRunDuration time.Duration  `json:"last_run_duration,omitempty"`
	LastError       string         `json:"last_error,omitempty"`
}

var maintenanceJobs = [...]MaintenanceJob{
	MaintenanceJobCapture,
	MaintenanceJobConsolidate,
	MaintenanceJobIndexRebuild,
}

// maintenanceJobOrder 定义同一批次内的执行顺序：
// 先 flush capture（廉价、无 LLM），再 consolidate（读取最新日记/事实），
// 最后重建索引，避免索引先重建后被 consolidate 覆盖。
func maintenanceJobOrder(job MaintenanceJob) int {
	switch job {
	case MaintenanceJobCapture:
		return 0
	case MaintenanceJobConsolidate:
		return 1
	case MaintenanceJobIndexRebuild:
		return 2
	default:
		return 99
	}
}

func validMaintenanceJob(job MaintenanceJob) bool {
	for _, known := range maintenanceJobs {
		if job == known {
			return true
		}
	}
	return false
}

// maintenanceWorkspaceLocks 提供进程级 per-workspace 单飞锁。
// 即使配置重载导致新旧调度器短暂共存，同一 workspace 的维护作业也不会并发。
var maintenanceWorkspaceLocks sync.Map // map[string]*sync.Mutex

func maintenanceWorkspaceLock(workspace string) *sync.Mutex {
	key := strings.TrimSpace(workspace)
	if key == "" {
		key = "."
	}
	key = filepath.Clean(key)
	if existing, ok := maintenanceWorkspaceLocks.Load(key); ok {
		return existing.(*sync.Mutex)
	}
	created := &sync.Mutex{}
	actual, _ := maintenanceWorkspaceLocks.LoadOrStore(key, created)
	return actual.(*sync.Mutex)
}

// MaintenanceScheduler 是每个 workspace 一个的冷通道维护调度器。
//
// 生命周期：Lazy Start（首次 MarkDirty 或显式 Start），Stop 之后不再启动。
// 所有导出方法并发安全。
type MaintenanceScheduler struct {
	workspace     string
	idleThreshold time.Duration
	jobDeadline   time.Duration
	dataThreshold int
	activePoll    time.Duration
	activeTurns   func() int
	workspaceLock *sync.Mutex

	mu        sync.Mutex
	executors map[MaintenanceJob]MaintenanceExecutor
	dirty     map[MaintenanceJob]*maintenanceDirty
	started   bool
	stopped   bool
	running   bool
	deferred  bool
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	wake      chan struct{}

	lastRunAt       time.Time
	lastRunDuration time.Duration
	lastJob         MaintenanceJob
	lastError       string

	queued        atomic.Uint64
	merged        atomic.Uint64
	deferredCount atomic.Uint64
	executed      atomic.Uint64
	failed        atomic.Uint64
	skipped       atomic.Uint64
}

// NewMaintenanceScheduler 创建一个调度器；不会启动 goroutine，直到首次
// MarkDirty/Start。Workspace 为空时仍可用（仅不做 workspace 级互斥语义）。
func NewMaintenanceScheduler(opts MaintenanceOptions) *MaintenanceScheduler {
	opts = opts.normalized()
	s := &MaintenanceScheduler{
		workspace:     opts.Workspace,
		idleThreshold: opts.IdleThreshold,
		jobDeadline:   opts.JobDeadline,
		dataThreshold: opts.DataThreshold,
		activePoll:    opts.ActivePollInterval,
		activeTurns:   opts.ActiveTurns,
		workspaceLock: maintenanceWorkspaceLock(opts.Workspace),
		executors:     make(map[MaintenanceJob]MaintenanceExecutor),
		dirty:         make(map[MaintenanceJob]*maintenanceDirty),
		wake:          make(chan struct{}, 1),
	}
	for job, exec := range opts.Executors {
		if exec != nil && validMaintenanceJob(job) {
			s.executors[job] = exec
		}
	}
	return s
}

// Workspace 返回调度器绑定的工作区。
func (s *MaintenanceScheduler) Workspace() string {
	if s == nil {
		return ""
	}
	return s.workspace
}

// RegisterExecutor 注册/替换某类作业的执行器。允许在启动前后任意时刻调用。
func (s *MaintenanceScheduler) RegisterExecutor(job MaintenanceJob, exec MaintenanceExecutor) bool {
	if s == nil || exec == nil || !validMaintenanceJob(job) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return false
	}
	s.executors[job] = exec
	return true
}

// Start 显式启动后台 goroutine；幂等。通常不需要调用——MarkDirty 会懒启动。
func (s *MaintenanceScheduler) Start() {
	if s == nil {
		return
	}
	s.ensureStarted()
}

// ensureStarted 在锁内切换到 started 状态，并保证 goroutine 与 done 通道同时
// 建立（否则 Stop 可能等不到从未启动的 goroutine）。返回 false 表示已停止。
func (s *MaintenanceScheduler) ensureStarted() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return false
	}
	if s.started {
		return true
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.done = make(chan struct{})
	s.started = true
	go s.run()
	return true
}

// MarkDirty 在 hot path 置脏一个维护作业：只改内存状态并唤醒后台 goroutine，
// 绝不等待维护执行。同一 workspace 的多次置脏会被去抖/合并。
func (s *MaintenanceScheduler) MarkDirty(job MaintenanceJob) {
	if s == nil {
		return
	}
	if !validMaintenanceJob(job) {
		logger.WarnCF("agent", "Ignored unknown memory maintenance job", map[string]any{
			"job":       string(job),
			"workspace": s.workspace,
		})
		return
	}
	if !s.ensureStarted() {
		s.skipped.Add(1)
		logger.DebugCF("agent", "Ignored memory maintenance mark after scheduler stop", map[string]any{
			"job":       job.String(),
			"workspace": s.workspace,
		})
		return
	}

	now := time.Now()
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		s.skipped.Add(1)
		return
	}
	d := s.dirty[job]
	if d == nil {
		d = &maintenanceDirty{firstAt: now}
		s.dirty[job] = d
		s.queued.Add(1)
	} else {
		s.merged.Add(1)
	}
	d.count++
	d.lastAt = now
	pending := len(s.dirty)
	s.mu.Unlock()

	s.queuedLog(job, pending)
	s.signalWake()
}

func (s *MaintenanceScheduler) queuedLog(job MaintenanceJob, pending int) {
	logger.DebugCF("agent", "Queued memory maintenance job", map[string]any{
		"job":       job.String(),
		"pending":   pending,
		"workspace": s.workspace,
	})
}

// signalWake 非阻塞唤醒后台 goroutine。
func (s *MaintenanceScheduler) signalWake() {
	if s == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Stop 取消维护并等待后台 goroutine 退出（幂等）。
//
// 正在执行的 executor 会收到被取消的 ctx；若其忽略取消，Stop 最多等待
// jobDeadline + 5s，之后记录错误（避免关闭流程永久阻塞）。
func (s *MaintenanceScheduler) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		done := s.done
		s.mu.Unlock()
		s.waitDone(done)
		return
	}
	s.stopped = true
	cancel := s.cancel
	done := s.done
	cleared := len(s.dirty)
	s.dirty = nil
	s.mu.Unlock()

	if cleared > 0 {
		s.skipped.Add(uint64(cleared))
		logger.InfoCF("agent", "Cleared pending memory maintenance jobs on stop", map[string]any{
			"cleared":   cleared,
			"workspace": s.workspace,
		})
	}
	if cancel != nil {
		cancel()
	}
	s.signalWake()
	s.waitDone(done)
}

// waitDone 等待 run goroutine 退出。
func (s *MaintenanceScheduler) waitDone(done <-chan struct{}) {
	if done == nil {
		return
	}
	timeout := s.jobDeadline + maintenanceStopGrace
	if timeout < 2*time.Second {
		timeout = 2 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		logger.ErrorCF("agent", "Timed out waiting for memory maintenance goroutine to exit", map[string]any{
			"workspace": s.workspace,
			"timeout":   timeout.String(),
		})
	}
}

// doneChan 返回后台 goroutine 的退出信号（仅测试/诊断使用）。
func (s *MaintenanceScheduler) doneChan() <-chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// Stats 返回调度器的可观测快照。
func (s *MaintenanceScheduler) Stats() MaintenanceStats {
	if s == nil {
		return MaintenanceStats{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return MaintenanceStats{
		Workspace:       s.workspace,
		Queued:          s.queued.Load(),
		Merged:          s.merged.Load(),
		Deferred:        s.deferredCount.Load(),
		Executed:        s.executed.Load(),
		Failed:          s.failed.Load(),
		Skipped:         s.skipped.Load(),
		Pending:         len(s.dirty),
		Running:         s.running,
		Started:         s.started,
		Stopped:         s.stopped,
		LastJob:         s.lastJob,
		LastRunAt:       s.lastRunAt,
		LastRunDuration: s.lastRunDuration,
		LastError:       s.lastError,
	}
}

// run 是唯一的维护 goroutine：所有作业在它内部串行执行（单飞）。
func (s *MaintenanceScheduler) run() {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done == nil {
		return
	}
	defer close(done)

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	for {
		jobs, wait := s.plan()
		if len(jobs) > 0 {
			s.runJobs(jobs)
			continue
		}

		var timerC <-chan time.Time
		if wait > 0 {
			timer.Reset(wait)
			timerC = timer.C
		}

		select {
		case <-s.workCtx().Done():
			stopAndDrainTimer(timer)
			return
		case <-s.wake:
			stopAndDrainTimer(timer)
		case <-timerC:
		}
	}
}

// workCtx 返回后台 goroutine 使用的上下文。
func (s *MaintenanceScheduler) workCtx() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// stopAndDrainTimer 停止并清空 timer，避免下一次 Reset 时误触发。
func stopAndDrainTimer(timer *time.Timer) {
	if timer == nil {
		return
	}
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

// plan 计算下一批可执行作业与等待时间。
//
//   - 有活动回合：延后，等待 activePoll（若空闲阈值未到则等到阈值）；
//   - 未到空闲阈值：等待剩余去抖时间；
//   - 已达阈值：按固定顺序取出一批作业执行。
func (s *MaintenanceScheduler) plan() ([]MaintenanceJob, time.Duration) {
	now := time.Now()

	s.mu.Lock()
	if s.stopped || len(s.dirty) == 0 {
		s.mu.Unlock()
		return nil, 0
	}

	active := 0
	if s.activeTurns != nil {
		active = s.activeTurns()
	}

	var minDue time.Time
	for _, d := range s.dirty {
		due := s.jobDueAt(d, now)
		if minDue.IsZero() || due.Before(minDue) {
			minDue = due
		}
	}

	if active > 0 {
		logDeferred := false
		if !s.deferred {
			s.deferred = true
			s.deferredCount.Add(1)
			logDeferred = true
		}
		pending := len(s.dirty)
		wait := s.activePoll
		if now.Before(minDue) {
			if remaining := minDue.Sub(now); remaining > wait {
				wait = remaining
			}
		}
		s.mu.Unlock()
		if logDeferred {
			// 日志放在锁外，避免 hot path 的 MarkDirty 被慢日志阻塞。
			logger.InfoCF("agent", "Deferred memory maintenance: active turn(s) in progress", map[string]any{
				"workspace":    s.workspace,
				"active_turns": active,
				"pending":      pending,
			})
		}
		return nil, wait
	}
	s.deferred = false

	if now.Before(minDue) {
		wait := minDue.Sub(now)
		s.mu.Unlock()
		return nil, wait
	}

	jobs := make([]MaintenanceJob, 0, len(s.dirty))
	for job, d := range s.dirty {
		if !now.Before(s.jobDueAt(d, now)) {
			jobs = append(jobs, job)
		}
	}
	if len(jobs) == 0 {
		s.mu.Unlock()
		return nil, s.activePoll
	}
	sort.Slice(jobs, func(i, j int) bool {
		return maintenanceJobOrder(jobs[i]) < maintenanceJobOrder(jobs[j])
	})
	for _, job := range jobs {
		delete(s.dirty, job)
	}
	s.mu.Unlock()
	return jobs, 0
}

// jobDueAt 计算作业的最早执行时间：数据阈值优先（立即），否则按最后一次置脏去抖。
func (s *MaintenanceScheduler) jobDueAt(d *maintenanceDirty, now time.Time) time.Time {
	if d == nil {
		return now
	}
	if d.count >= s.dataThreshold {
		return d.firstAt
	}
	return d.lastAt.Add(s.idleThreshold)
}

// runJobs 串行执行一批作业（持有 workspace 级锁保证跨调度器单飞）。
func (s *MaintenanceScheduler) runJobs(jobs []MaintenanceJob) {
	s.workspaceLock.Lock()
	defer s.workspaceLock.Unlock()

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.running = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
	}()

	for _, job := range jobs {
		if s.isStopping() {
			s.skipped.Add(1)
			return
		}
		s.runOne(job)
	}
}

// runOne 执行单个作业，带 deadline、panic 恢复与失败告警。
func (s *MaintenanceScheduler) runOne(job MaintenanceJob) {
	exec := s.executorFor(job)
	if exec == nil {
		s.skipped.Add(1)
		logger.InfoCF("agent", "Skipped memory maintenance job: no executor registered", map[string]any{
			"job":       job.String(),
			"workspace": s.workspace,
		})
		return
	}

	ctx, cancel := context.WithTimeout(s.workCtx(), s.jobDeadline)
	defer cancel()

	s.mu.Lock()
	s.lastJob = job
	s.mu.Unlock()

	logger.InfoCF("agent", "Starting memory maintenance job", map[string]any{
		"job":       job.String(),
		"workspace": s.workspace,
		"deadline":  s.jobDeadline.String(),
	})

	startedAt := time.Now()
	err := executeMaintenanceSafely(ctx, exec, job)
	duration := time.Since(startedAt)

	s.mu.Lock()
	s.lastRunAt = startedAt
	s.lastRunDuration = duration
	if err != nil {
		s.lastError = err.Error()
	}
	stopping := s.stopped
	s.mu.Unlock()

	if err != nil {
		if stopping {
			s.skipped.Add(1)
			logger.InfoCF("agent", "Memory maintenance job canceled on shutdown", map[string]any{
				"job":       job.String(),
				"workspace": s.workspace,
				"duration":  duration.String(),
			})
			return
		}
		s.failed.Add(1)
		logger.WarnCF("agent", "Memory maintenance job failed (non-blocking, will retry on next trigger)", map[string]any{
			"job":       job.String(),
			"workspace": s.workspace,
			"duration":  duration.String(),
			"error":     err.Error(),
		})
		return
	}

	s.executed.Add(1)
	logger.InfoCF("agent", "Memory maintenance job finished", map[string]any{
		"job":       job.String(),
		"workspace": s.workspace,
		"duration":  duration.String(),
	})
}

func (s *MaintenanceScheduler) executorFor(job MaintenanceJob) MaintenanceExecutor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executors[job]
}

func (s *MaintenanceScheduler) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

// executeMaintenanceSafely 执行 executor 并把 panic 转成错误，保证维护失败
// 不会击穿后台 goroutine（失败只告警）。
func executeMaintenanceSafely(
	ctx context.Context,
	exec MaintenanceExecutor,
	job MaintenanceJob,
) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic in %s maintenance executor: %v", job, r)
		}
	}()
	return exec(ctx, job)
}

// ---------------------------------------------------------------------------
// AgentLoop 接线（hot path 侧只暴露置脏 API，执行器由 Lead 注入）
// ---------------------------------------------------------------------------

// memoryMaintenanceScheduler 返回当前的维护调度器；workspace 为空时为 nil。
func (al *AgentLoop) memoryMaintenanceScheduler() *MaintenanceScheduler {
	if al == nil {
		return nil
	}
	return al.maintenance.Load()
}

// ensureMemoryMaintenance 幂等地按当前 workspace 初始化维护调度器。
// Run 启动时与首次 hot-path 置脏都会调用；只做一次（sync.Once）。
func (al *AgentLoop) ensureMemoryMaintenance() {
	if al == nil || al.maintenanceClosed.Load() {
		return
	}
	al.maintenanceOnce.Do(func() {
		al.refreshMemoryMaintenance()
	})
}

// MemoryMaintenanceScheduler 返回当前维护调度器（可能为 nil）。
// 供 Lead/测试观测；正常路径不需要直接操作。
func (al *AgentLoop) MemoryMaintenanceScheduler() *MaintenanceScheduler {
	al.ensureMemoryMaintenance()
	return al.memoryMaintenanceScheduler()
}

// MemoryCapture 返回当前 workspace 的确定性 capture 队列（可能为 nil）。
func (al *AgentLoop) MemoryCapture() *MemoryCapture {
	if al == nil {
		return nil
	}
	return al.memoryCapture.Load()
}

// RegisterMemoryMaintenanceExecutor 为某类作业注入执行器（由 Lead 用
// MemoryStore 实现接线）。返回 false 表示调度器不存在（workspace 为空）或
// 调度器已停止。
func (al *AgentLoop) RegisterMemoryMaintenanceExecutor(job MaintenanceJob, exec MaintenanceExecutor) bool {
	al.ensureMemoryMaintenance()
	s := al.memoryMaintenanceScheduler()
	if s == nil {
		logger.WarnCF("agent", "Cannot register memory maintenance executor: scheduler not initialized", map[string]any{
			"job": job.String(),
		})
		return false
	}
	return s.RegisterExecutor(job, exec)
}

// MarkMemoryMaintenanceDirty 在回合结束/记忆写入后置脏指定作业。
// 只改内存状态，不阻塞回合；真正的维护在空闲后由后台调度器执行。
func (al *AgentLoop) MarkMemoryMaintenanceDirty(jobs ...MaintenanceJob) {
	al.ensureMemoryMaintenance()
	s := al.memoryMaintenanceScheduler()
	if s == nil {
		return
	}
	for _, job := range jobs {
		s.MarkDirty(job)
	}
}

// ScheduleMemoryMaintenance 是回合正常结束后的统一置脏入口（供 Lead 在
// Finalize 中调用）：capture（flush 当日笔记）→ consolidate → index_rebuild。
//
// 调用本方法绝不会执行维护或阻塞回合；p95 增量仅为两次原子指针读取 + 锁内标记。
func (al *AgentLoop) ScheduleMemoryMaintenance() {
	al.MarkMemoryMaintenanceDirty(
		MaintenanceJobCapture,
		MaintenanceJobConsolidate,
		MaintenanceJobIndexRebuild,
	)
}

// ScheduleMemoryCapture 在回合正常结束后把一条确定性 capture 事件入队，
// 并置脏 capture 作业。返回 false 表示没有 capture 队列（workspace 为空）
// 或事件为空（no-op）。
func (al *AgentLoop) ScheduleMemoryCapture(ev CaptureEvent) bool {
	al.ensureMemoryMaintenance()
	c := al.MemoryCapture()
	if c == nil {
		return false
	}
	if !c.Enqueue(ev) {
		return false
	}
	al.MarkMemoryMaintenanceDirty(MaintenanceJobCapture)
	return true
}

// MemoryMaintenanceStats 返回维护调度器的统计快照（用于日志/启动信息/测试）。
func (al *AgentLoop) MemoryMaintenanceStats() MaintenanceStats {
	return al.memoryMaintenanceScheduler().Stats()
}

// MemoryCaptureStats 返回 capture 队列统计。
func (al *AgentLoop) MemoryCaptureStats() CaptureStats {
	c := al.MemoryCapture()
	if c == nil {
		return CaptureStats{}
	}
	return c.Stats()
}

// stopMemoryMaintenance 停止维护调度器并等待 goroutine 退出；幂等。
func (al *AgentLoop) stopMemoryMaintenance() {
	if al == nil {
		return
	}
	if al.maintenanceClosed.Swap(true) {
		return
	}
	if capture := al.memoryCapture.Load(); capture != nil {
		if pending := capture.Pending(); pending > 0 {
			logger.WarnCF("agent", "Dropping pending memory capture events on shutdown", map[string]any{
				"workspace": capture.Workspace(),
				"pending":   pending,
			})
		}
	}
	s := al.memoryMaintenanceScheduler()
	if s == nil {
		return
	}
	s.Stop()
}

// refreshMemoryMaintenance 在 AgentLoop 初始化/配置重载后按当前默认 agent 的
// workspace 建立（或重建）维护调度器。
//
// 仅当 workspace 非空时创建；workspace 变化时先安装新调度器再停止旧调度器，
// MarkDirty 不会看到 nil 窗口。capture 执行器由本包默认注入（确定性、无 LLM）；
// index_rebuild/consolidate 由 Lead 通过 RegisterMemoryMaintenanceExecutor 接线。
func (al *AgentLoop) refreshMemoryMaintenance() {
	if al == nil || al.maintenanceClosed.Load() {
		return
	}
	workspace := al.defaultWorkspaceForMaintenance()
	old := al.maintenance.Load()

	cfg := al.GetConfig()
	maintenanceCfg := config.DefaultMemoryConfig().Maintenance
	if cfg != nil {
		maintenanceCfg = cfg.Memory.Maintenance
	}
	if !maintenanceCfg.MaintenanceEnabled() {
		// 关闭维护：不创建调度器/capture；已存在的旧调度器停止并回收。
		if old != nil {
			al.maintenance.Store(nil)
			al.memoryCapture.Store(nil)
			old.Stop()
		}
		logger.InfoCF("agent", "Memory maintenance disabled by config", map[string]any{
			"workspace": workspace,
		})
		return
	}

	if (old == nil && workspace == "") || (old != nil && old.Workspace() == workspace) {
		return
	}

	var next *MaintenanceScheduler
	var capture *MemoryCapture
	if workspace != "" {
		capture = NewMemoryCaptureWithOptions(workspace, maintenanceCfg.CaptureMaxBytes)
		next = NewMaintenanceScheduler(MaintenanceOptions{
			Workspace:     workspace,
			IdleThreshold: time.Duration(maintenanceCfg.IdleSeconds) * time.Second,
			JobDeadline:   time.Duration(maintenanceCfg.JobTimeoutSeconds) * time.Second,
			DataThreshold: maintenanceCfg.DataThreshold,
			ActiveTurns:   func() int { return al.activeSessionCount() },
		})
		next.RegisterExecutor(MaintenanceJobCapture, capture.Executor())

		// reload 可能切换 workspace/registry：按新 registry 的 MemoryStore 重新注入执行器。
		if agent := al.GetRegistry().GetDefaultAgent(); agent != nil && agent.MemoryStore != nil {
			store := agent.MemoryStore
			rebuild := func(context.Context, MaintenanceJob) error { return store.RebuildIndexNow() }
			next.RegisterExecutor(MaintenanceJobIndexRebuild, rebuild)
			if maintenanceCfg.IsConsolidateEnabled() {
				if maintenanceCfg.ConsolidateLLMEnabled() && agent.Provider != nil {
					next.RegisterExecutor(MaintenanceJobConsolidate, newConsolidationExecutor(
						agent,
						workspace,
						ConsolidationOptions{
							MinInterval:    time.Duration(maintenanceCfg.ConsolidateIntervalMinutes) * time.Minute,
							FactThreshold:  maintenanceCfg.ConsolidateFactThreshold,
							MaxInputTokens: maintenanceCfg.ConsolidateMaxInputTokens,
							MaxLLMCalls:    1,
						},
					))
				} else {
					// 关闭 LLM 或 provider 不可用时退化为确定性索引重建（零 LLM 成本）。
					next.RegisterExecutor(MaintenanceJobConsolidate, rebuild)
				}
			}
		}
	}

	if next != nil {
		al.maintenance.Store(next)
		al.memoryCapture.Store(capture)
	} else {
		al.maintenance.Store(nil)
		al.memoryCapture.Store(nil)
	}

	if old != nil {
		old.Stop()
	}

	logger.InfoCF("agent", "Memory maintenance scheduler initialized", map[string]any{
		"workspace": workspace,
		"idle":      next.IdleThreshold().String(),
		"deadline":  next.JobDeadline().String(),
	})
}

// IdleThreshold 返回空闲触发阈值（日志/诊断用）。
func (s *MaintenanceScheduler) IdleThreshold() time.Duration {
	if s == nil {
		return 0
	}
	return s.idleThreshold
}

// JobDeadline 返回单作业执行上限（日志/诊断用）。
func (s *MaintenanceScheduler) JobDeadline() time.Duration {
	if s == nil {
		return 0
	}
	return s.jobDeadline
}

func (al *AgentLoop) defaultWorkspaceForMaintenance() string {
	if al == nil {
		return ""
	}
	agent := al.GetRegistry().GetDefaultAgent()
	if agent == nil {
		return ""
	}
	return strings.TrimSpace(agent.Workspace)
}
