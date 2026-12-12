package agent

import (
	"strings"
	"testing"
)

func TestToolArgsLogPreviewMasksSecrets(t *testing.T) {
	got := toolArgsLogPreview(nil, map[string]any{
		"api_key": "sk-super-secret",
		"query":   "普通参数",
		"nested":  map[string]any{"token": "tok-123"},
	})
	for _, leaked := range []string{"sk-super-secret", "tok-123"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("日志预览泄露敏感值 %q: %s", leaked, got)
		}
	}
	if !strings.Contains(got, "***") || !strings.Contains(got, "普通参数") {
		t.Fatalf("日志预览 = %s, want 掩码且保留普通参数", got)
	}
}
