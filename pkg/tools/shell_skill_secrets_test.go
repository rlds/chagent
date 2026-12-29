package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

const skillSecretTestManifest = `apiVersion: mole.secrets/v1
name: cost-center
secrets:
  scopes:
    - skill:cost-center
  environment: prod
required_env:
  - DEMO_AUTH_TOKEN
optional_env:
  - DEMO_API_BASE_URL
`

const skillSecretTestScript = `#!/bin/sh
set -eu
if [ "${DEMO_AUTH_TOKEN:-}" != "demo-token-value-xyz" ]; then
  echo "missing-token"
  exit 9
fi
if [ -n "${UNDECLARED_SECRET:-}" ]; then
  echo "unexpected-extra-key"
  exit 7
fi
if [ -n "${DEMO_API_BASE_URL:-}" ] && [ "${DEMO_API_BASE_URL}" != "http://demo.internal" ]; then
  echo "bad-url"
  exit 8
fi
printf 'value=%s\nurl=%s\n' "$DEMO_AUTH_TOKEN" "${DEMO_API_BASE_URL:-}"
`

func createSkillFixture(t *testing.T, workspace, skillName, manifest, script string) string {
	t.Helper()
	skillDir := filepath.Join(workspace, "skills", skillName)
	scriptsDir := filepath.Join(skillDir, "scripts")
	require.NoError(t, os.MkdirAll(scriptsDir, 0o755))
	if manifest != "" {
		require.NoError(t, os.WriteFile(filepath.Join(skillDir, "skill.manifest.yaml"), []byte(manifest), 0o644))
	}
	if script != "" {
		require.NoError(t, os.WriteFile(filepath.Join(scriptsDir, "check.sh"), []byte(script), 0o755))
	}
	return skillDir
}

func skillSecretResultOutput(t *testing.T, result *ToolResult) string {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError, "命令不应失败：%s", result.ForLLM)
	return result.ForLLM
}

func TestExecSkillSecrets_StructuredProgramInjectsAndRedacts(t *testing.T) {
	workspace := t.TempDir()
	createSkillFixture(t, workspace, "cost-center", skillSecretTestManifest, skillSecretTestScript)
	tool, err := NewExecTool(workspace, true)
	require.NoError(t, err)

	var calls atomic.Int32
	var captured SkillSecretRequest
	tool.SetSkillSecretResolver(func(_ context.Context, req SkillSecretRequest) (map[string]string, error) {
		calls.Add(1)
		captured = req
		return map[string]string{
			"DEMO_AUTH_TOKEN":    "demo-token-value-xyz",
			"DEMO_API_BASE_URL":  "http://demo.internal",
			"UNDECLARED_SECRET":  "must-not-be-injected",
			"ANOTHER_UNDECLARED": "ignored",
		}, nil
	})

	ctx := toolshared.WithToolSessionContext(context.Background(), "main", "session-test", nil)
	result := tool.Execute(ctx, map[string]any{
		"program": "sh",
		"args":    []any{"scripts/check.sh"},
		"cwd":     "skills/cost-center",
	})
	output := skillSecretResultOutput(t, result)

	require.Equal(t, int32(1), calls.Load(), "同一次执行只应解析一次密钥")
	require.Equal(t, "cost-center", captured.SkillName)
	require.Equal(t, "prod", captured.Environment)
	require.Equal(t, []string{"skill:cost-center"}, captured.Scopes)
	require.Equal(t, []string{"DEMO_AUTH_TOKEN"}, captured.RequiredEnv)
	require.Equal(t, []string{"DEMO_API_BASE_URL"}, captured.OptionalEnv)
	require.Equal(t, "session-test", captured.SessionID)

	// 子进程确认拿到了声明键，同时未拿到额外键；输出中的必填密钥被脱敏。
	require.Contains(t, output, "url=http://demo.internal")
	require.Contains(t, output, "value="+secretRedactionMask)
	require.NotContains(t, output, "demo-token-value-xyz")
}

func TestExecSkillSecrets_ShellFromWorkspaceRoot(t *testing.T) {
	workspace := t.TempDir()
	createSkillFixture(t, workspace, "cost-center", skillSecretTestManifest, skillSecretTestScript)
	tool, err := NewExecTool(workspace, true)
	require.NoError(t, err)
	tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
		return map[string]string{
			"DEMO_AUTH_TOKEN":   "demo-token-value-xyz",
			"DEMO_API_BASE_URL": "http://demo.internal",
		}, nil
	})

	result := tool.Execute(context.Background(), map[string]any{
		"command": "sh skills/cost-center/scripts/check.sh",
	})
	output := skillSecretResultOutput(t, result)
	require.Contains(t, output, "value="+secretRedactionMask)
	require.NotContains(t, output, "demo-token-value-xyz")
}

func TestExecSkillSecrets_SkipsWhenNotNeeded(t *testing.T) {
	t.Run("普通命令无 manifest 不解析", func(t *testing.T) {
		workspace := t.TempDir()
		createSkillFixture(t, workspace, "plain-tool", "", "#!/bin/sh\necho plain-ok\n")
		tool, err := NewExecTool(workspace, true)
		require.NoError(t, err)
		var calls atomic.Int32
		tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
			calls.Add(1)
			return nil, errors.New("不应调用解析器")
		})
		result := tool.Execute(context.Background(), map[string]any{
			"cwd":     "skills/plain-tool",
			"command": "sh scripts/check.sh",
		})
		require.Contains(t, skillSecretResultOutput(t, result), "plain-ok")
		require.Zero(t, calls.Load())
	})

	t.Run("必填环境变量已存在时不访问密钥库", func(t *testing.T) {
		workspace := t.TempDir()
		createSkillFixture(t, workspace, "cost-center", skillSecretTestManifest, skillSecretTestScript)
		t.Setenv("DEMO_AUTH_TOKEN", "demo-token-value-xyz")
		tool, err := NewExecTool(workspace, true)
		require.NoError(t, err)
		var calls atomic.Int32
		tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
			calls.Add(1)
			return nil, errors.New("不应调用解析器")
		})
		result := tool.Execute(context.Background(), map[string]any{
			"cwd":     "skills/cost-center",
			"command": "sh scripts/check.sh",
		})
		output := skillSecretResultOutput(t, result)
		// 调用方已有环境变量不是本次注入值，保持原样由既有敏感过滤处理。
		require.Contains(t, output, "demo-token-value-xyz")
		require.Zero(t, calls.Load())
	})

	t.Run("仅可选变量且无必填项时不访问密钥库", func(t *testing.T) {
		workspace := t.TempDir()
		manifest := strings.Replace(skillSecretTestManifest, "required_env:\n  - DEMO_AUTH_TOKEN\n", "required_env: []\n", 1)
		script := "#!/bin/sh\necho optional-only-ok\n"
		createSkillFixture(t, workspace, "cost-center", manifest, script)
		tool, err := NewExecTool(workspace, true)
		require.NoError(t, err)
		var calls atomic.Int32
		tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
			calls.Add(1)
			return nil, errors.New("不应调用解析器")
		})
		result := tool.Execute(context.Background(), map[string]any{
			"cwd":     "skills/cost-center",
			"command": "sh scripts/check.sh",
		})
		require.Contains(t, skillSecretResultOutput(t, result), "optional-only-ok")
		require.Zero(t, calls.Load())
	})
}

func TestExecSkillSecrets_MissingOrFailedBeforeSpawn(t *testing.T) {
	workspace := t.TempDir()
	script := "#!/bin/sh\necho should-not-run\n"
	skillDir := createSkillFixture(t, workspace, "cost-center", skillSecretTestManifest, script)
	marker := filepath.Join(skillDir, "spawned.marker")
	scriptWithMarker := "#!/bin/sh\ntouch " + marker + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "scripts", "check.sh"), []byte(scriptWithMarker), 0o755))

	t.Run("缺少必填密钥时失败关闭", func(t *testing.T) {
		tool, err := NewExecTool(workspace, true)
		require.NoError(t, err)
		tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
			return map[string]string{"DEMO_API_BASE_URL": "http://demo.internal"}, nil
		})
		result := tool.Execute(context.Background(), map[string]any{
			"cwd":     "skills/cost-center",
			"command": "sh scripts/check.sh",
		})
		require.True(t, result.IsError)
		require.Contains(t, result.ForLLM, "DEMO_AUTH_TOKEN")
		require.Contains(t, result.ForLLM, "environment=prod")
		require.Contains(t, result.ForLLM, "scopes=skill:cost-center")
		_, statErr := os.Stat(marker)
		require.ErrorIs(t, statErr, os.ErrNotExist, "解析失败时子进程不应启动")
	})

	t.Run("解析器报错时不启动子进程且不回显内容", func(t *testing.T) {
		tool, err := NewExecTool(workspace, true)
		require.NoError(t, err)
		tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
			return nil, errors.New("连接断开")
		})
		result := tool.Execute(context.Background(), map[string]any{
			"cwd":     "skills/cost-center",
			"command": "sh scripts/check.sh",
		})
		require.True(t, result.IsError)
		require.Contains(t, result.ForLLM, "密钥解析失败")
		require.Contains(t, result.ForLLM, "连接断开")
		_, statErr := os.Stat(marker)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("未绑定解析器时给出明确阻塞", func(t *testing.T) {
		tool, err := NewExecTool(workspace, true)
		require.NoError(t, err)
		result := tool.Execute(context.Background(), map[string]any{
			"cwd":     "skills/cost-center",
			"command": "sh scripts/check.sh",
		})
		require.True(t, result.IsError)
		require.Contains(t, result.ForLLM, "DEMO_AUTH_TOKEN")
		require.Contains(t, result.ForLLM, "skillruntime")
		_, statErr := os.Stat(marker)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})
}

func TestExecSkillSecrets_AmbiguousSkillsRejected(t *testing.T) {
	workspace := t.TempDir()
	skillA := filepath.Join(workspace, "skills", "a")
	skillB := filepath.Join(workspace, "skills", "b")
	for _, dir := range []string{skillA, skillB} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "scripts"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "skill.manifest.yaml"), []byte(strings.Replace(skillSecretTestManifest, "cost-center", filepath.Base(dir), -1)), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "scripts", "check.sh"), []byte("#!/bin/sh\necho run\n"), 0o755))
	}
	tool, err := NewExecTool(workspace, true)
	require.NoError(t, err)
	var calls atomic.Int32
	tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
		calls.Add(1)
		return map[string]string{"DEMO_AUTH_TOKEN": "demo-token-value-xyz"}, nil
	})
	result := tool.Execute(context.Background(), map[string]any{
		"command": "sh skills/a/scripts/check.sh && sh skills/b/scripts/check.sh",
	})
	require.True(t, result.IsError)
	require.Contains(t, result.ForLLM, "同时引用多个技能")
	require.Zero(t, calls.Load())
}

// 内联代码（sh -c / python3 -c）里出现的 skills/... 只是代码字符串，不是被执行的脚本，
// 不应触发密钥解析与审计噪声（排查报告 R-08 / secret-injection §9）。
func TestExecSkillSecrets_InlineCodeDoesNotTriggerResolver(t *testing.T) {
	workspace := t.TempDir()
	createSkillFixture(t, workspace, "cost-center", skillSecretTestManifest, skillSecretTestScript)
	tool, err := NewExecTool(workspace, true)
	require.NoError(t, err)
	var calls atomic.Int32
	tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
		calls.Add(1)
		return map[string]string{"DEMO_AUTH_TOKEN": "demo-token-value-xyz"}, nil
	})

	t.Run("shell 命令串中的 sh -c 代码不触发", func(t *testing.T) {
		result := tool.Execute(context.Background(), map[string]any{
			"command": `sh -c 'echo code-skills/cost-center/scripts/check.sh'`,
		})
		require.Contains(t, skillSecretResultOutput(t, result), "code-skills/cost-center/scripts/check.sh")
		require.Zero(t, calls.Load(), "内联代码中的 skills 路径不应触发密钥解析")
	})

	t.Run("结构化 sh -c 代码不触发", func(t *testing.T) {
		result := tool.Execute(context.Background(), map[string]any{
			"program": "sh",
			"args":    []any{"-c", "cat skills/cost-center/scripts/check.sh"},
		})
		require.Contains(t, skillSecretResultOutput(t, result), "missing-token")
		require.Zero(t, calls.Load(), "内联代码中的 skills 路径不应触发密钥解析")
	})

	t.Run("python3 -c 代码含 skills 路径不触发", func(t *testing.T) {
		code := "import runpy\nrunpy.run_path('skills/cost-center/scripts/check.sh')\n"
		candidates := executableScriptPaths([]string{"python3", "-c", code}, workspace)
		require.Empty(t, candidates)
		require.Zero(t, calls.Load())
	})

	t.Run("真实执行技能脚本仍然注入", func(t *testing.T) {
		result := tool.Execute(context.Background(), map[string]any{
			"command": "sh skills/cost-center/scripts/check.sh",
		})
		require.Contains(t, skillSecretResultOutput(t, result), "value="+secretRedactionMask)
		require.Equal(t, int32(1), calls.Load())
	})
}

// executableScriptPaths 只识别“将被执行的真实脚本文件”参数。
func TestExecutableScriptPaths(t *testing.T) {
	workspace := t.TempDir()
	createSkillFixture(t, workspace, "cost-center", skillSecretTestManifest, skillSecretTestScript)
	script := filepath.Join(workspace, "skills", "cost-center", "scripts", "check.sh")

	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"shell 命令串执行脚本", []string{"sh", "-c", "sh skills/cost-center/scripts/check.sh"}, []string{script}},
		{"shell 命令串带选项并跟踪 cd", []string{"sh", "-eu", "-c", "cd skills/cost-center && sh scripts/check.sh"}, []string{script}},
		{"直接执行工作区脚本", []string{script}, []string{script}},
		{"结构化解释器脚本", []string{"/usr/bin/python3", "skills/cost-center/scripts/check.sh"}, []string{script}},
		{"选项值不是脚本", []string{"python3", "--config", "skills/cost-center/conf.yaml", "skills/cost-center/scripts/check.sh", "--output", "skills/cost-center/out.json"}, []string{script}},
		{"python -c 内联代码无脚本", []string{"python3", "-c", "runpy.run_path('skills/cost-center/scripts/check.sh')"}, nil},
		{"sh -c 内联代码无脚本", []string{"sh", "-c", "python3 -c \"runpy.run_path('skills/cost-center/scripts/check.sh')\""}, nil},
		{"-m 模块名不是脚本", []string{"python3", "-m", "pytest", "skills/cost-center"}, nil},
		{"非解释器程序的参数不是脚本", []string{"git", "status", "skills/cost-center/scripts/check.sh"}, nil},
		{"env 包装器定位真实解释器", []string{"env", "FOO=bar", "python3", "skills/cost-center/scripts/check.sh"}, []string{script}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := executableScriptPaths(tc.args, workspace)
			// cd 跟踪后的基准目录会做符号链接解析（macOS /var → /private/var），比较前统一解析。
			for i := range got {
				if resolved, err := filepath.EvalSymlinks(got[i]); err == nil {
					got[i] = resolved
				}
			}
			want := append([]string(nil), tc.want...)
			for i := range want {
				if resolved, err := filepath.EvalSymlinks(want[i]); err == nil {
					want[i] = resolved
				}
			}
			require.Equal(t, want, got)
		})
	}
}

func TestExecSkillSecrets_BackgroundInjectAndRedact(t *testing.T) {
	workspace := t.TempDir()
	script := `#!/bin/sh
set -eu
[ "${DEMO_AUTH_TOKEN:-}" = "background-secret-value" ] || { echo missing-token; exit 9; }
printf 'bg-output=%s\n' "$DEMO_AUTH_TOKEN"
`
	createSkillFixture(t, workspace, "cost-center", skillSecretTestManifest, script)
	tool, err := NewExecTool(workspace, true)
	require.NoError(t, err)
	tool.SetSkillSecretResolver(func(_ context.Context, _ SkillSecretRequest) (map[string]string, error) {
		return map[string]string{"DEMO_AUTH_TOKEN": "background-secret-value"}, nil
	})

	start := tool.Execute(context.Background(), map[string]any{
		"cwd":        "skills/cost-center",
		"command":    "sh scripts/check.sh",
		"background": true,
	})
	require.NotNil(t, start)
	require.False(t, start.IsError, "启动后台会话失败：%s", start.ForLLM)
	var started struct {
		SessionID string `json:"sessionId"`
	}
	require.NoError(t, json.Unmarshal([]byte(start.ForLLM), &started))
	require.NotEmpty(t, started.SessionID)

	var output, status string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		readResult := tool.Execute(context.Background(), map[string]any{
			"action":       "read",
			"sessionId":    started.SessionID,
			"wait_seconds": 1,
		})
		require.NotNil(t, readResult)
		require.False(t, readResult.IsError, "读取后台输出失败：%s", readResult.ForLLM)
		var read struct {
			Output   string `json:"output"`
			Status   string `json:"status"`
			ExitCode int    `json:"exitCode"`
		}
		require.NoError(t, json.Unmarshal([]byte(readResult.ForLLM), &read))
		output += read.Output
		status = read.Status
		if status == "done" || status == "error" {
			break
		}
	}
	require.Equal(t, "done", status, "后台进程应正常结束")
	require.Contains(t, output, "bg-output="+secretRedactionMask)
	require.NotContains(t, output, "background-secret-value")
}

func TestLoadSkillManifest_LegacyScopeAndStringScopes(t *testing.T) {
	t.Run("旧 secret_scope 兜底", func(t *testing.T) {
		root := t.TempDir()
		manifest := `apiVersion: mole.secrets/v1
name: old-skill
secret_scope: shared
required_env: [OLD_TOKEN]
`
		require.NoError(t, os.WriteFile(filepath.Join(root, "skill.manifest.yaml"), []byte(manifest), 0o644))
		spec, _, err := loadSkillManifest(root)
		require.NoError(t, err)
		require.Equal(t, []string{"shared"}, []string(spec.Secrets.Scopes))
		require.Equal(t, "prod", spec.Secrets.Environment)
	})

	t.Run("scopes 支持单字符串", func(t *testing.T) {
		root := t.TempDir()
		manifest := `apiVersion: mole.secrets/v1
name: str-scope
secrets:
  scopes: skill:str-scope
  environment: staging
required_env: [DEMO_TOKEN]
`
		require.NoError(t, os.WriteFile(filepath.Join(root, "skill.manifest.yaml"), []byte(manifest), 0o644))
		spec, _, err := loadSkillManifest(root)
		require.NoError(t, err)
		require.Equal(t, []string{"skill:str-scope"}, []string(spec.Secrets.Scopes))
		require.Equal(t, "staging", spec.Secrets.Environment)
	})
}
