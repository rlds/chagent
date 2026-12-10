package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFileTool_RegistryValidationSupportsModeAndMaxLinesAndRejectsLimit(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "registry_lines.txt")

	err := os.WriteFile(testFile, []byte("line 1\nline 2\nline 3\n"), 0o644)
	if err != nil {
		t.Fatalf("Failed to write test file: %v", err)
	}

	reg := NewToolRegistry()
	reg.Register(NewReadFileToolWithMode(tmpDir, false, MaxReadFileSize, ReadFileModeLines))

	result := reg.Execute(context.Background(), "read_file", map[string]any{
		"path":       testFile,
		"mode":       "lines",
		"start_line": 1,
		"max_lines":  1,
	})
	if result.IsError {
		t.Fatalf("expected max_lines to pass registry validation, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "1|line 1\n") {
		t.Fatalf("expected first line via max_lines, got: %s", result.ForLLM)
	}

	// 同一 schema 也接受字节模式及其分页参数。
	reg.Register(NewReadFileTool(tmpDir, false, MaxReadFileSize))
	result = reg.Execute(context.Background(), "read_file", map[string]any{
		"path":   testFile,
		"mode":   "bytes",
		"offset": 0,
		"length": 6,
	})
	if result.IsError {
		t.Fatalf("expected bytes mode to pass registry validation, got: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "字节 0-5") || !strings.Contains(result.ForLLM, "line 1") {
		t.Fatalf("expected byte-mode output, got: %s", result.ForLLM)
	}

	result = reg.Execute(context.Background(), "read_file", map[string]any{
		"path":       testFile,
		"start_line": 2,
		"limit":      1,
	})
	if !result.IsError {
		t.Fatalf("expected limit to be rejected, got success: %s", result.ForLLM)
	}
	if !strings.Contains(result.ForLLM, "unexpected property \"limit\"") {
		t.Fatalf("expected registry validation error for limit, got: %s", result.ForLLM)
	}
}
