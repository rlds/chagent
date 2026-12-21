package tools

import (
	"bytes"
	"errors"
	"io"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

const maxOutputBufferSize = 1 * 1024 * 1024 // 1MB

const outputTruncateMarker = "\n... [output truncated, exceeded 1MB]\n"

// exec 后台会话读取/等待的默认与硬上限：
// 单次读取默认最多 64KiB，尾部读取最多 5000 行。
const (
	defaultExecReadMaxBytes = 64 << 10
	maxExecReadMaxBytes     = maxOutputBufferSize
	maxExecTailLines        = 5000

	// defaultExecWaitCap 在 exec 未配置超时（t.timeout == 0）时作为
	// poll/read 的 wait_seconds 上限，避免模型要求无限等待。
	defaultExecWaitCap = 30 * time.Second

	// completionSummaryMaxBytes 是后台完成通知里输出摘要的最大字节数。
	completionSummaryMaxBytes = 2 << 10
)

// PtyKeyMode 表示 PTY 会话的方向键编码模式。
// 程序通过发送 smkx/rmkx 序列在 CSI 与 SS3 模式之间切换。
type PtyKeyMode uint8

const (
	PtyKeyModeCSI PtyKeyMode = iota // 由 rmkx (\x1b[?1l) 触发
	PtyKeyModeSS3                   // 由 smkx (\x1b[?1h) 触发
)

const PtyKeyModeNotFound PtyKeyMode = 255

var (
	ErrSessionNotFound = errors.New("session not found")
	ErrSessionDone     = errors.New("session already completed")
	ErrPTYNotSupported = errors.New("PTY is not supported on this platform")
	ErrNoStdin         = errors.New("no stdin available")
)

type ProcessSession struct {
	mu              sync.Mutex
	ID              string
	PID             int
	Command         string
	PTY             bool
	Background      bool
	StartTime       int64
	ExitCode        int
	Status          string
	stdinWriter     io.Writer
	stdoutPipe      io.Reader
	outputBuffer    *bytes.Buffer
	outputTruncated bool
	ptyMaster       *os.File
	// outputRedactions 保存本次 exec 注入的敏感值，读取或快照输出时统一替换，
	// 不改变原始缓冲语义，也避免密钥经 stdout/stderr 回显到模型或日志。
	outputRedactions []string

	// outputMark 是累计写入输出缓冲的字节数（单调递增，不受读取清零影响），
	// 用于 poll/read 判断等待期间是否产生了新输出。
	outputMark int64
	// changeCh 在输出追加或状态变化时收到一次信号（容量 1，合并通知）。
	changeCh chan struct{}
	// doneCh 在会话首次进入终态时关闭。
	doneCh   chan struct{}
	doneOnce sync.Once
	// suppressNotify 阻止后台完成通知（例如会话被显式 kill）。
	suppressNotify bool
	notifyOnce     sync.Once

	// orphanGuardStop 关闭本会话的父进程死亡看护管道。
	orphanGuardStop func()
	orphanGuardOnce sync.Once

	// ptyKeyMode 跟踪方向键编码模式（CSI 还是 SS3）
	ptyKeyMode PtyKeyMode
}

func isDoneStatus(status string) bool {
	return status == "done" || status == "exited" || status == "error"
}

// ensureSignalsLocked 惰性初始化通知 channel，使直接构造的 ProcessSession
// （例如测试里的结构体字面量）也能安全使用。
func (s *ProcessSession) ensureSignalsLocked() {
	if s.doneCh == nil {
		s.doneCh = make(chan struct{})
	}
	if s.changeCh == nil {
		s.changeCh = make(chan struct{}, 1)
	}
}

// signalChangeLocked 非阻塞地通知等待者“有新输出或状态变化”。
func (s *ProcessSession) signalChangeLocked() {
	s.ensureSignalsLocked()
	select {
	case s.changeCh <- struct{}{}:
	default:
	}
}

// closeDoneLocked 把会话标记为终态并唤醒所有等待者（幂等）。
// 调用方必须持有 s.mu。
func (s *ProcessSession) closeDoneLocked(status string, exitCode int) {
	s.Status = status
	s.ExitCode = exitCode
	s.ensureSignalsLocked()
	s.doneOnce.Do(func() { close(s.doneCh) })
	s.signalChangeLocked()
}

// finish 记录会话终态并唤醒等待者。
func (s *ProcessSession) finish(status string, exitCode int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeDoneLocked(status, exitCode)
}

// appendOutput 追加子进程输出（带 1MB 缓冲上限与截断标记），并通知等待者。
func (s *ProcessSession) appendOutput(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendOutputLocked(data)
}

// SetOutputRedactions 设置本会话输出需要脱敏的敏感值（仅保存在内存）。
func (s *ProcessSession) SetOutputRedactions(values []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outputRedactions = append([]string(nil), values...)
}

func (s *ProcessSession) redactOutputLocked(output string) string {
	return redactSensitiveValues(output, s.outputRedactions)
}

func (s *ProcessSession) appendOutputLocked(data []byte) {
	if s.outputBuffer == nil {
		s.outputBuffer = &bytes.Buffer{}
	}
	if s.outputBuffer.Len() >= maxOutputBufferSize {
		if !s.outputTruncated {
			s.outputBuffer.WriteString(outputTruncateMarker)
			s.outputTruncated = true
		}
	} else {
		s.outputBuffer.Write(data)
	}
	s.outputMark += int64(len(data))
	s.signalChangeLocked()
}

// WaitForActivity 等待会话结束或产生新输出，最多 timeout。
// 返回 done 表示会话已结束，newOutput 表示等待期间出现了新输出，
// timedOut 表示等待超时（会话仍未结束且没有新输出）。
// timeout <= 0 时不等待，立即返回当前状态。
func (s *ProcessSession) WaitForActivity(timeout time.Duration) (done, newOutput, timedOut bool) {
	s.mu.Lock()
	s.ensureSignalsLocked()
	if isDoneStatus(s.Status) {
		s.mu.Unlock()
		return true, false, false
	}
	doneCh, changeCh := s.doneCh, s.changeCh
	mark := s.outputMark
	s.mu.Unlock()

	if timeout <= 0 {
		return false, false, false
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-doneCh:
			return true, false, false
		case <-changeCh:
			s.mu.Lock()
			nowDone := isDoneStatus(s.Status)
			changed := s.outputMark > mark
			s.mu.Unlock()
			if nowDone {
				return true, changed, false
			}
			if changed {
				return false, true, false
			}
			// 进度信号可能来自状态变化（如 kill 请求）或过期事件，继续等待。
		case <-timer.C:
			s.mu.Lock()
			nowDone := isDoneStatus(s.Status)
			changed := s.outputMark > mark
			s.mu.Unlock()
			return nowDone, changed, !nowDone && !changed
		}
	}
}

// DoneChannel 返回在会话进入终态时关闭的 channel（只读用途）。
func (s *ProcessSession) DoneChannel() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureSignalsLocked()
	return s.doneCh
}

// SuppressCompletionNotify 阻止后台完成通知；用于显式 kill 的会话。
func (s *ProcessSession) SuppressCompletionNotify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.suppressNotify = true
}

// completionNotifySuppressed 报告是否应跳过完成通知。
func (s *ProcessSession) completionNotifySuppressed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.suppressNotify
}

// OutputSnapshot 返回当前输出缓冲的尾部快照，不消费缓冲。
// maxBytes <= 0 时使用默认摘要长度。
func (s *ProcessSession) OutputSnapshot(maxBytes int) (output string, totalBytes int64, truncated bool) {
	if maxBytes <= 0 {
		maxBytes = completionSummaryMaxBytes
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outputBuffer == nil || s.outputBuffer.Len() == 0 {
		return "", 0, s.outputTruncated
	}
	data := s.outputBuffer.Bytes()
	totalBytes = int64(len(data))
	if len(s.outputRedactions) > 0 {
		data = []byte(s.redactOutputLocked(string(data)))
	}
	if len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
		truncated = true
	}
	return string(data), totalBytes, truncated
}

// stopOrphanGuard 释放父进程死亡看护（幂等）。
func (s *ProcessSession) stopOrphanGuard() {
	if s == nil {
		return
	}
	s.orphanGuardOnce.Do(func() {
		if s.orphanGuardStop != nil {
			s.orphanGuardStop()
		}
	})
}

func (s *ProcessSession) IsDone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return isDoneStatus(s.Status)
}

func (s *ProcessSession) GetPtyKeyMode() PtyKeyMode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ptyKeyMode
}

func (s *ProcessSession) SetPtyKeyMode(mode PtyKeyMode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ptyKeyMode = mode
}

func (s *ProcessSession) GetStatus() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Status
}

func (s *ProcessSession) SetStatus(status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Status = status
}

func (s *ProcessSession) GetExitCode() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ExitCode
}

func (s *ProcessSession) SetExitCode(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ExitCode = code
}

func (s *ProcessSession) killProcess() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.Status != "running" {
		return ErrSessionDone
	}

	pid := s.PID
	if pid <= 0 {
		return ErrSessionNotFound
	}

	if err := killProcessGroup(pid); err != nil {
		return err
	}

	// 显式 kill 不再投递后台完成通知（kill 调用本身已经返回结果）。
	s.suppressNotify = true
	s.closeDoneLocked("done", -1)
	return nil
}

func (s *ProcessSession) Kill() error {
	return s.killProcess()
}

func (s *ProcessSession) Write(data string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.Status != "running" {
		return ErrSessionDone
	}

	var writer io.Writer
	if s.PTY && s.ptyMaster != nil {
		writer = s.ptyMaster
	} else if s.stdinWriter != nil {
		writer = s.stdinWriter
	} else {
		return ErrNoStdin
	}

	_, err := writer.Write([]byte(data))
	return err
}

func (s *ProcessSession) Read() string {
	output, _, _ := s.ReadLimited(0, 0)
	return output
}

// ReadLimited 消费当前输出缓冲，并可选地只返回最后 tailLines 行与最多
// maxBytes 字节（tail_lines/max_bytes 语义）。
// 返回消费掉的总字节数以及是否发生了截断（丢弃了部分已读取内容）。
// tailLines <= 0 表示不用行数限制；maxBytes <= 0 表示不按字节限制。
func (s *ProcessSession) ReadLimited(tailLines, maxBytes int) (output string, totalBytes int64, truncated bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.outputBuffer == nil || s.outputBuffer.Len() == 0 {
		return "", 0, false
	}

	data := append([]byte(nil), s.outputBuffer.Bytes()...)
	totalBytes = int64(len(data))
	s.outputBuffer.Reset()
	if len(s.outputRedactions) > 0 {
		data = []byte(s.redactOutputLocked(string(data)))
	}

	if tailLines > 0 {
		tail := lastLines(data, tailLines)
		if len(tail) < len(data) {
			truncated = true
		}
		data = tail
		if maxBytes > 0 && len(data) > maxBytes {
			// 尾部读取保留最后 maxBytes 字节。
			data = data[len(data)-maxBytes:]
			truncated = true
		}
	} else if maxBytes > 0 && len(data) > maxBytes {
		data = data[:maxBytes]
		truncated = true
	}
	return string(data), totalBytes, truncated
}

func (s *ProcessSession) ToSessionInfo() SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()

	return SessionInfo{
		ID:        s.ID,
		Command:   s.Command,
		Status:    s.Status,
		PID:       s.PID,
		StartedAt: s.StartTime,
		ExitCode:  s.ExitCode,
	}
}

type SessionManager struct {
	mu       sync.RWMutex
	sessions map[string]*ProcessSession
	stopCh   chan struct{}
	stopOnce sync.Once
}

func NewSessionManager() *SessionManager {
	sm := &SessionManager{
		sessions: make(map[string]*ProcessSession),
		stopCh:   make(chan struct{}),
	}

	// 启动清理 goroutine：每 5 分钟运行一次，清理已完成超过 30 分钟的会话
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-sm.stopCh:
				return
			case <-ticker.C:
				sm.cleanupOldSessions()
			}
		}
	}()

	return sm
}

// Stop 关闭后台清理 goroutine。从并发 goroutine 中多次调用是安全的。
// Stop 返回后 SessionManager 仍可继续使用——只是清理 goroutine 被终止。
func (sm *SessionManager) Stop() {
	sm.stopOnce.Do(func() {
		close(sm.stopCh)
	})
}

// cleanupOldSessions 删除已完成且超过 30 分钟的会话
func (sm *SessionManager) cleanupOldSessions() {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	cutoff := time.Now().Add(-30 * time.Minute)
	for id, session := range sm.sessions {
		if session.IsDone() && session.StartTime < cutoff.Unix() {
			delete(sm.sessions, id)
		}
	}
}

func (sm *SessionManager) Add(session *ProcessSession) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.sessions[session.ID] = session
}

func (sm *SessionManager) Get(sessionID string) (*ProcessSession, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session, ok := sm.sessions[sessionID]
	if !ok {
		return nil, ErrSessionNotFound
	}

	return session, nil
}

func (sm *SessionManager) Remove(sessionID string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	delete(sm.sessions, sessionID)
}

func (sm *SessionManager) List() []SessionInfo {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	result := make([]SessionInfo, 0, len(sm.sessions))
	for _, session := range sm.sessions {
		result = append(result, session.ToSessionInfo())
	}
	// 按启动时间与 ID 排序，保证工具输出确定性（KV 缓存友好）。
	sort.Slice(result, func(i, j int) bool {
		if result[i].StartedAt != result[j].StartedAt {
			return result[i].StartedAt < result[j].StartedAt
		}
		return result[i].ID < result[j].ID
	})

	return result
}

// lastLines 返回 data 的最后 n 行（与旧 jobs.lastLines 语义一致）。
func lastLines(data []byte, n int) []byte {
	if n <= 0 || len(data) == 0 {
		return nil
	}
	starts := make([]int, 1, n+1)
	starts[0] = 0
	for i, b := range data {
		if b == '\n' && i+1 < len(data) {
			starts = append(starts, i+1)
		}
	}
	if len(starts) <= n {
		return data
	}
	return data[starts[len(starts)-n]:]
}

func generateSessionID() string {
	return uuid.New().String()[:8]
}
