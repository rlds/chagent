// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

// T-MEM-06：运行期 capture（确定性、无 LLM，append-only 日记）。
//
// 本文件是 memory_capture.go（候选事实捕获）的**运行期执行器**补充：
//   - hot path 只 Enqueue 一个 CaptureEvent（有界队列、非阻塞）；
//   - cold path 的 capture 维护作业把队列 drain 成 memory/YYYYMM/YYYYMMDD.md
//     的单行追加（O_APPEND 单次 write，跨进程不交错；进程内短锁做滚动裁剪）；
//   - 失败只告警，绝不阻塞/回滚用户回合；
//   - 超限滚动保留**最新**内容（修正旧 AppendToday 保留最旧头部的截断方向）。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rlds/chagent/pkg/fileutil"
	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/memorywrite"
)

const (
	// captureQueueLimit 是 MemoryCapture 事件队列的上限（有界，队列满丢最旧）。
	captureQueueLimit = 128
	// captureLineMax 是单条 capture 笔记的最大字节数（超长摘要按字节截断）。
	captureLineMax = 4 * 1024
	// captureSummaryMax 是 capture 摘要正文的最大字节数。
	captureSummaryMax = 2 * 1024
	// captureTagMax 是 session/turn/agent 标识的最大字节数。
	captureTagMax = 256
	// dailyNoteMaxBytes 是每日笔记的滚动上限（与 MemoryStore 侧一致）。
	dailyNoteMaxBytes = memoryDailyMax
)

// CaptureEvent 是回合正常结束后写入当日笔记的最小事实。
//
// 只保留 session/turn 标识与一行摘要，不写入任务 ID 时间线、完整过程或
// 密钥；摘要为空即 no-op（Enqueue 返回 false）。
type CaptureEvent struct {
	SessionKey string    `json:"session_key,omitempty"`
	TurnID     string    `json:"turn_id,omitempty"`
	AgentID    string    `json:"agent_id,omitempty"`
	Summary    string    `json:"summary,omitempty"`
	At         time.Time `json:"at,omitempty"`
}

// CaptureStats 是 capture 队列的可观测快照。
type CaptureStats struct {
	Enqueued uint64 `json:"enqueued"`
	Appended uint64 `json:"appended"`
	Dropped  uint64 `json:"dropped"`
	Failed   uint64 `json:"failed"`
	Pending  int    `json:"pending"`
}

// FormatCaptureLine 把 CaptureEvent 格式化为单行确定性笔记：
//
//   - 2026-12-10T13:45:00+08:00 [session:<key> turn:<id> agent:<id>] <summary>
//
// 字段顺序固定、无 map 遍历，保证并发追加结果可复现；换行被压成空格，
// 超长内容按字节截断且不切坏 UTF-8。
func FormatCaptureLine(ev CaptureEvent) string {
	at := ev.At
	if at.IsZero() {
		at = time.Now()
	}
	summary := normalizeDailyLine(ev.Summary)
	if summary == "" {
		return ""
	}
	summary = truncateUTF8ToBytes(summary, captureSummaryMax)

	var tags []string
	if sessionKey := strings.TrimSpace(ev.SessionKey); sessionKey != "" {
		tags = append(tags, "session:"+truncateUTF8ToBytes(sessionKey, captureTagMax))
	}
	if turnID := strings.TrimSpace(ev.TurnID); turnID != "" {
		tags = append(tags, "turn:"+truncateUTF8ToBytes(turnID, captureTagMax))
	}
	if agentID := strings.TrimSpace(ev.AgentID); agentID != "" {
		tags = append(tags, "agent:"+truncateUTF8ToBytes(agentID, captureTagMax))
	}

	var sb strings.Builder
	sb.WriteString("- ")
	sb.WriteString(at.Format(time.RFC3339))
	if len(tags) > 0 {
		sb.WriteString(" [")
		sb.WriteString(strings.Join(tags, " "))
		sb.WriteString("]")
	}
	sb.WriteString(" ")
	sb.WriteString(summary)
	return truncateUTF8ToBytes(sb.String(), captureLineMax)
}

// CaptureExecutor 是回调式 capture 执行器：单条事件 → 当日一行笔记。
//
// AppendLine 可注入（默认使用 AppendDailyLineWithMax 的 O_APPEND 单行写），
// 便于 Lead/测试替换写入路径而不改调度器。
type CaptureExecutor struct {
	// Workspace 是目标 workspace 根目录。
	Workspace string
	// MaxBytes 是当日笔记的滚动上限；<=0 使用默认 64 KiB。
	MaxBytes int
	// AppendLine 是可选写入回调；nil 时使用 AppendDailyLineWithMax。
	AppendLine func(workspace, line string) error
	// Now 是时间源（测试注入）；nil 时使用 time.Now。
	Now func() time.Time
}

// NewCaptureExecutor 创建默认 capture 执行器。
func NewCaptureExecutor(workspace string) *CaptureExecutor {
	return &CaptureExecutor{
		Workspace: strings.TrimSpace(workspace),
		MaxBytes:  dailyNoteMaxBytes,
		Now:       time.Now,
	}
}

// AppendEvent 同步追加一条 capture 事件（确定性、无 LLM）。失败返回错误，
// 由上层只告警、不影响回合。
func (c *CaptureExecutor) AppendEvent(ev CaptureEvent) error {
	if c == nil || strings.TrimSpace(c.Workspace) == "" {
		return errors.New("capture: workspace 为空")
	}
	if ev.At.IsZero() {
		ev.At = c.now()
	}
	line := FormatCaptureLine(ev)
	if line == "" {
		return nil
	}
	if c.AppendLine != nil {
		return c.AppendLine(c.Workspace, line)
	}
	return AppendDailyLineWithMax(c.Workspace, line, c.MaxBytes)
}

func (c *CaptureExecutor) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// MemoryCapture 是有界、异步的 capture 队列：hot path 只 Enqueue，cold path
// 的维护作业把队列 drain 成当日笔记的 O_APPEND 单行写。
//
// 队列有界（captureQueueLimit）：满时丢弃最旧事件并打点，绝不阻塞回合。
type MemoryCapture struct {
	executor *CaptureExecutor

	mu      sync.Mutex
	flushMu sync.Mutex
	queue   []CaptureEvent

	enqueued atomic.Uint64
	appended atomic.Uint64
	dropped  atomic.Uint64
	failed   atomic.Uint64
}

// NewMemoryCapture 创建绑定 workspace 的 capture 队列；不会创建任何文件/goroutine。
func NewMemoryCapture(workspace string) *MemoryCapture {
	return &MemoryCapture{executor: NewCaptureExecutor(workspace)}
}

// NewMemoryCaptureWithOptions 创建可配置当日笔记滚动上限的 capture 队列。
// maxBytes<=0 时使用默认 64KiB（memory.maintenance.capture_max_bytes）。
func NewMemoryCaptureWithOptions(workspace string, maxBytes int) *MemoryCapture {
	executor := NewCaptureExecutor(workspace)
	if maxBytes > 0 {
		executor.MaxBytes = maxBytes
	}
	return &MemoryCapture{executor: executor}
}

// Workspace 返回绑定工作区。
func (mc *MemoryCapture) Workspace() string {
	if mc == nil || mc.executor == nil {
		return ""
	}
	return mc.executor.Workspace
}

// Enqueue 把一条 capture 事件放入有界队列（非阻塞）。摘要为空即 no-op 并返回
// false；队列满时丢弃最旧事件（Dropped 打点）。
func (mc *MemoryCapture) Enqueue(ev CaptureEvent) bool {
	if mc == nil || mc.executor == nil || strings.TrimSpace(mc.executor.Workspace) == "" {
		return false
	}
	if strings.TrimSpace(ev.Summary) == "" {
		return false
	}
	if ev.At.IsZero() {
		ev.At = mc.executor.now()
	}

	mc.mu.Lock()
	if len(mc.queue) >= captureQueueLimit {
		mc.queue = mc.queue[1:]
		mc.dropped.Add(1)
	}
	mc.queue = append(mc.queue, ev)
	pending := len(mc.queue)
	mc.mu.Unlock()

	mc.enqueued.Add(1)
	if pending >= captureQueueLimit {
		logger.WarnCF("agent", "Memory capture queue is full; dropped oldest event", map[string]any{
			"workspace": mc.executor.Workspace,
			"capacity":  captureQueueLimit,
			"pending":   pending,
		})
	}
	return true
}

// Pending 返回队列中尚未落盘的事件数。
func (mc *MemoryCapture) Pending() int {
	if mc == nil {
		return 0
	}
	mc.mu.Lock()
	defer mc.mu.Unlock()
	return len(mc.queue)
}

// Stats 返回 capture 队列统计。
func (mc *MemoryCapture) Stats() CaptureStats {
	if mc == nil {
		return CaptureStats{}
	}
	mc.mu.Lock()
	pending := len(mc.queue)
	mc.mu.Unlock()
	return CaptureStats{
		Enqueued: mc.enqueued.Load(),
		Appended: mc.appended.Load(),
		Dropped:  mc.dropped.Load(),
		Failed:   mc.failed.Load(),
		Pending:  pending,
	}
}

// Flush 把队列中的事件按入队顺序追加到当日笔记。单飞（flushMu）；失败只告警，
// 不重排/不阻塞。ctx 取消时保留未处理事件，等待下一次维护触发。
func (mc *MemoryCapture) Flush(ctx context.Context) error {
	if mc == nil || mc.executor == nil {
		return nil
	}
	mc.flushMu.Lock()
	defer mc.flushMu.Unlock()

	for {
		if ctx != nil && ctx.Err() != nil {
			return nil
		}
		mc.mu.Lock()
		if len(mc.queue) == 0 {
			mc.mu.Unlock()
			return nil
		}
		ev := mc.queue[0]
		mc.mu.Unlock()

		err := mc.executor.AppendEvent(ev)
		if err != nil {
			mc.failed.Add(1)
			logger.WarnCF("agent", "Memory capture append failed (non-blocking)", map[string]any{
				"workspace":   mc.executor.Workspace,
				"session_key": ev.SessionKey,
				"turn_id":     ev.TurnID,
				"error":       err.Error(),
			})
		} else {
			mc.appended.Add(1)
		}

		mc.mu.Lock()
		if len(mc.queue) > 0 {
			mc.queue = mc.queue[1:]
		}
		mc.mu.Unlock()
	}
}

// Executor 返回供维护调度器使用的 capture 作业执行器。
func (mc *MemoryCapture) Executor() MaintenanceExecutor {
	return func(ctx context.Context, job MaintenanceJob) error {
		if job != MaintenanceJobCapture {
			return fmt.Errorf("capture executor 收到非 capture 作业: %s", job)
		}
		return mc.Flush(ctx)
	}
}

// AppendDailyLine 以 O_APPEND 单行写追加到当日笔记（默认 64 KiB 滚动上限）。
//
// 单次 write 保证并发追加的行不交错（POSIX O_APPEND）；进程内再以短锁串行化
// header 判定与滚动裁剪，避免读-改-写竞争。失败返回错误，调用方只告警即可。
func AppendDailyLine(workspace, line string) error {
	return AppendDailyLineWithMax(workspace, line, dailyNoteMaxBytes)
}

// AppendDailyLineWithMax 与 AppendDailyLine 相同，但可指定滚动上限（测试/接线）。
func AppendDailyLineWithMax(workspace, line string, maxBytes int) error {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return errors.New("append daily line: workspace 为空")
	}
	line = normalizeDailyLine(line)
	if line == "" {
		return nil
	}
	if pattern := memorywrite.SecretPattern(line); pattern != "" {
		return fmt.Errorf("拒绝写入疑似密钥/凭据（匹配 %s）", pattern)
	}
	if maxBytes <= 0 {
		maxBytes = dailyNoteMaxBytes
	}

	now := time.Now()
	path := dailyNotePath(workspace, now)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	lock := dailyNoteLock(path)
	lock.Lock()
	defer lock.Unlock()

	empty := true
	if info, err := os.Stat(path); err == nil {
		empty = info.Size() == 0
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}

	var payload strings.Builder
	if empty {
		payload.WriteString("# ")
		payload.WriteString(now.Format("2006-01-02"))
		payload.WriteString("\n\n")
	}
	payload.WriteString(line)
	payload.WriteString("\n")

	_, writeErr := file.WriteString(payload.String())
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}

	info, err := os.Stat(path)
	if err != nil || info.Size() <= int64(maxBytes) {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	trimmed := trimDailyKeepNewest(string(data), maxBytes)
	if trimmed == string(data) {
		return nil
	}
	return fileutil.WriteFileAtomic(path, []byte(trimmed), 0o600)
}

// AppendTodayRolling 与 MemoryStore.AppendToday 语义相同，但超限时保留**最新**
// 内容（滚动丢弃最旧的头部），而不是保留最旧、丢掉最新。
//
// capture/维护链路使用本方法；它定义在新文件里（本任务约定不改 memory.go），
// 行为向后兼容，Lead 可据此替换旧 AppendToday 的截断方向。
func (ms *MemoryStore) AppendTodayRolling(content string) error {
	if ms == nil || strings.TrimSpace(ms.memoryDir) == "" {
		return errors.New("memory store 为空")
	}
	content = strings.TrimRight(content, "\n")
	if strings.TrimSpace(content) == "" {
		return nil
	}
	if pattern := memorywrite.SecretPattern(content); pattern != "" {
		return fmt.Errorf("拒绝写入疑似密钥/凭据（匹配 %s）", pattern)
	}

	path := ms.getTodayFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	lock := dailyNoteLock(path)
	lock.Lock()
	defer lock.Unlock()

	existing := ""
	if data, err := os.ReadFile(path); err == nil {
		existing = string(data)
	}
	var newContent string
	if existing == "" {
		newContent = fmt.Sprintf("# %s\n\n%s", time.Now().Format("2006-01-02"), content)
	} else {
		newContent = existing + "\n" + content
	}
	newContent = trimDailyKeepNewest(newContent, memoryDailyMax)
	return fileutil.WriteFileAtomic(path, []byte(newContent), 0o600)
}

// dailyNotePath 返回 memory/YYYYMM/YYYYMMDD.md（与 MemoryStore 布局一致）。
func dailyNotePath(workspace string, t time.Time) string {
	return filepath.Join(
		workspace,
		memorywrite.DirName,
		t.Format("200601"),
		t.Format("20060102")+".md",
	)
}

// dailyNoteLocks 是进程内 per-file 短锁，串行化 header 判定与滚动裁剪。
var dailyNoteLocks sync.Map // map[string]*sync.Mutex

func dailyNoteLock(path string) *sync.Mutex {
	key := filepath.Clean(path)
	if existing, ok := dailyNoteLocks.Load(key); ok {
		return existing.(*sync.Mutex)
	}
	created := &sync.Mutex{}
	actual, _ := dailyNoteLocks.LoadOrStore(key, created)
	return actual.(*sync.Mutex)
}

// normalizeDailyLine 把任意内容压成单行（append-only 日记的一行一条）。
func normalizeDailyLine(line string) string {
	line = strings.ReplaceAll(line, "\r\n", " ")
	line = strings.ReplaceAll(line, "\n", " ")
	line = strings.ReplaceAll(line, "\r", " ")
	return strings.TrimSpace(line)
}

// truncateUTF8ToBytes 按字节上限截断且不切坏 UTF-8 字符。
func truncateUTF8ToBytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// trimDailyKeepNewest 在超限时保留**最新**内容：从字节上限处向后对齐到行首，
// 丢弃更旧的头部。单行本身超限时退化为保留末尾 maxBytes 字节，保证不丢最新。
func trimDailyKeepNewest(content string, maxBytes int) string {
	if maxBytes <= 0 || len(content) <= maxBytes {
		return content
	}
	start := len(content) - maxBytes
	if start <= 0 {
		return content
	}
	if content[start-1] == '\n' {
		return content[start:]
	}
	if idx := strings.IndexByte(content[start:], '\n'); idx >= 0 {
		start += idx + 1
		return content[start:]
	}
	// 单行超过上限：保留最新末尾字节（不切坏 UTF-8）。
	tail := content[len(content)-maxBytes:]
	tail = truncateUTF8ToBytes(tail, maxBytes)
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return tail
}
