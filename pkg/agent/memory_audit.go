package agent

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/memorywrite"
)

// T-MEM-02：exec 回合末审计。
//
// 通用文件工具与 memory_edit 都走统一写入护栏，但 exec 可以绕过它直接写
// memory/ 文件。这里在回合内第一次执行 exec 前记录 memory 目录文件指纹，
// 回合结束时对比并审计被改动的文件（密钥/体积）。
//
// 限制：后台 exec 在本回合结束后才完成时，其后续写入会落到下一回合的
// 首次 exec 基线上，无法在本次回合末捕获；生产上仍由 memorywrite 写锁、
// 原子写与 prompt 禁令兜底。

type memoryFileFingerprint struct {
	size    int64
	modTime time.Time
}

// SnapshotMemoryFiles 记录 memory 目录下 Markdown 文件的轻量指纹（不读内容，毫秒级）。
func (ms *MemoryStore) SnapshotMemoryFiles() map[string]memoryFileFingerprint {
	if ms == nil || strings.TrimSpace(ms.memoryDir) == "" {
		return nil
	}
	out := make(map[string]memoryFileFingerprint)
	_ = filepath.WalkDir(ms.memoryDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		out[path] = memoryFileFingerprint{size: info.Size(), modTime: info.ModTime()}
		return nil
	})
	return out
}

// AuditMemoryChanges 对比回合前指纹，返回被改动/新增/删除的文件与违规项。
// 违规项来自统一 memory 护栏（密钥正则、体积上限）。
func (ms *MemoryStore) AuditMemoryChanges(before map[string]memoryFileFingerprint) (changed []string, violations []string) {
	if ms == nil || before == nil {
		return nil, nil
	}
	after := ms.SnapshotMemoryFiles()
	for path, fp := range after {
		old, existed := before[path]
		if existed && old.size == fp.size && old.modTime.Equal(fp.modTime) {
			continue
		}
		changed = append(changed, path)
		content, err := os.ReadFile(path)
		if err != nil {
			violations = append(violations, path+"：读取失败："+err.Error())
			continue
		}
		if err := memorywrite.ValidateFileContent(path, string(content)); err != nil {
			violations = append(violations, path+"："+err.Error())
		}
	}
	for path := range before {
		if _, exists := after[path]; !exists {
			changed = append(changed, path+"（已删除）")
		}
	}
	return changed, violations
}

// captureMemoryAuditBaseline 在回合内首次 exec 前记录基线（nil-safe，幂等）。
func (ts *turnState) captureMemoryAuditBaseline() {
	if ts == nil || ts.memoryAuditBefore != nil || ts.agent == nil || ts.agent.MemoryStore == nil {
		return
	}
	ts.memoryAuditBefore = ts.agent.MemoryStore.SnapshotMemoryFiles()
}

// auditMemoryAfterTurn 在回合结束时审计 exec 引起的 memory 变更并清理基线。
func (ts *turnState) auditMemoryAfterTurn() {
	if ts == nil || ts.memoryAuditBefore == nil || ts.agent == nil || ts.agent.MemoryStore == nil {
		return
	}
	store := ts.agent.MemoryStore
	changed, violations := store.AuditMemoryChanges(ts.memoryAuditBefore)
	ts.memoryAuditBefore = nil
	if len(changed) > 0 {
		logger.WarnCF("agent", "Memory files changed during exec; audited at turn end", map[string]any{
			"agent_id":   ts.agent.ID,
			"sessionKey": ts.sessionKey,
			"changed":    changed,
		})
	}
	for _, violation := range violations {
		logger.ErrorCF("agent", "Memory guard violation detected after exec", map[string]any{
			"agent_id":   ts.agent.ID,
			"sessionKey": ts.sessionKey,
			"violation":  violation,
			"hint":       "exec 写入 memory/ 会绕过写入护栏；请改用 memory_edit（统一 revision/密钥/体积/.bak）",
		})
	}
}
