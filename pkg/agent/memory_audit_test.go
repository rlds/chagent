package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMemoryAuditDetectsExecChangesAndViolations(t *testing.T) {
	workspace := t.TempDir()
	store := NewMemoryStore(workspace)
	topics := filepath.Join(workspace, "memory", "topics")
	if err := os.MkdirAll(topics, 0o755); err != nil {
		t.Fatal(err)
	}
	fact := filepath.Join(topics, "ok.md")
	if err := os.WriteFile(fact, []byte("---\ntitle: ok\n---\n内容\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseline := store.SnapshotMemoryFiles()
	if len(baseline) == 0 {
		t.Fatal("baseline should include memory markdown files")
	}

	// 非法体积（>32KB）的新文件应被审计为违规。
	huge := filepath.Join(topics, "huge.md")
	if err := os.WriteFile(huge, []byte(strings.Repeat("x", 40*1024)), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, violations := store.AuditMemoryChanges(baseline)
	if len(changed) == 0 || !containsSubstr(changed, "huge.md") {
		t.Fatalf("changed = %v, want huge.md", changed)
	}
	if len(violations) == 0 || !containsSubstr(violations, "huge.md") {
		t.Fatalf("violations = %v, want huge.md size violation", violations)
	}

	// 删除也要被记录。
	if err := os.Remove(fact); err != nil {
		t.Fatal(err)
	}
	changed, _ = store.AuditMemoryChanges(baseline)
	if !containsSubstr(changed, "已删除") {
		t.Fatalf("changed = %v, want deletion marker", changed)
	}
}

func TestTurnStateMemoryAuditBaselineLifecycle(t *testing.T) {
	workspace := t.TempDir()
	store := NewMemoryStore(workspace)
	ts := &turnState{agent: &AgentInstance{ID: "main", MemoryStore: store}, sessionKey: "s"}
	ts.captureMemoryAuditBaseline() // memory 目录不存在时基线为空 map（非 nil 也算已捕获）
	if ts.memoryAuditBefore == nil {
		t.Fatal("baseline should be captured for exec turn")
	}
	ts.captureMemoryAuditBaseline() // 幂等
	ts.auditMemoryAfterTurn()
	if ts.memoryAuditBefore != nil {
		t.Fatal("baseline should be cleared after audit")
	}
}

func containsSubstr(values []string, sub string) bool {
	for _, value := range values {
		if strings.Contains(value, sub) {
			return true
		}
	}
	return false
}

func TestMemoryAuditEmptyBaselineDetectsNewFiles(t *testing.T) {
	workspace := t.TempDir()
	store := NewMemoryStore(workspace)
	baseline := store.SnapshotMemoryFiles()
	if baseline == nil {
		t.Fatal("snapshot must be non-nil even when memory dir is absent")
	}
	topics := filepath.Join(workspace, "memory", "topics")
	if err := os.MkdirAll(topics, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topics, "new.md"), []byte(strings.Repeat("y", 40*1024)), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, violations := store.AuditMemoryChanges(baseline)
	if len(changed) == 0 || len(violations) == 0 {
		t.Fatalf("new oversized file not audited: changed=%v violations=%v", changed, violations)
	}
}
