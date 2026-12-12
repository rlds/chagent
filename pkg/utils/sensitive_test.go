package utils

import (
	"strings"
	"testing"
)

func TestMaskSensitiveJSONArguments(t *testing.T) {
	input := `{"api_key":"sk-secret","nested":{"token":"abc","password":12345},"note":"token: visible","normal":"keep"}`
	got := MaskSensitiveJSONArguments(input)
	for _, leaked := range []string{"sk-secret", `"abc"`, "12345"} {
		if strings.Contains(got, leaked) {
			t.Fatalf("敏感值 %q 未脱敏: %s", leaked, got)
		}
	}
	for _, kept := range []string{`"api_key":"***"`, `"token":"***"`, `"password":"***"`, `"normal":"keep"`} {
		if !strings.Contains(got, kept) {
			t.Fatalf("脱敏结果缺少 %s: %s", kept, got)
		}
	}
	if plain := "plain text token=abc"; MaskSensitiveJSONArguments(plain) != plain {
		t.Fatal("非 JSON 文本不应被改写")
	}
}
