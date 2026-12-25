package access

import (
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/config"
)

// IsAllowedProgram：程序授权按全路径或文件名命中；过期、deny、未授权均不算已授权。
func TestPolicyIsAllowedProgram(t *testing.T) {
	cfg := config.DefaultConfig()
	expired := time.Now().Add(-time.Minute)
	cfg.Security.Exec.AllowPrograms = []config.AccessGrantConfig{
		{Program: "/opt/py312/python/bin/python3.12"},
		{Program: "/usr/bin/expired-tool", ExpiresAt: &expired},
	}
	cfg.Security.Grants = []config.AccessGrantConfig{
		{Kind: config.AccessResourceProc, Program: "/usr/bin/env", Mode: config.GrantModeAllow},
		{Kind: config.AccessResourceProc, Program: "/usr/bin/denied-tool", Mode: config.GrantModeDeny},
	}
	pol, err := NewPolicy(cfg)
	if err != nil {
		t.Fatalf("NewPolicy() error = %v", err)
	}

	cases := []struct {
		program string
		want    bool
	}{
		{program: "/opt/py312/python/bin/python3.12", want: true},
		// 程序名与引擎判定走同一套归一化：裸文件名只有在 PATH 中可解析时才会与授权路径对应。
		{program: "/usr/bin/env", want: true},
		{program: "/usr/bin/expired-tool", want: false},
		{program: "/usr/bin/denied-tool", want: false},
		{program: "/bin/ls", want: false},
		{program: "", want: false},
	}
	for _, tc := range cases {
		if got := pol.IsAllowedProgram(tc.program); got != tc.want {
			t.Fatalf("IsAllowedProgram(%q) = %v, want %v", tc.program, got, tc.want)
		}
	}

	var nilPolicy *Policy
	if nilPolicy.IsAllowedProgram("/bin/ls") {
		t.Fatal("nil 策略不应判定任何程序为已授权")
	}
}
