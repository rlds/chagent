package version

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rlds/chagent/pkg/config"
)

func TestNewVersionCommand(t *testing.T) {
	cmd := NewVersionCommand()

	require.NotNil(t, cmd)

	assert.Equal(t, "version", cmd.Use)

	assert.Len(t, cmd.Aliases, 1)
	assert.True(t, cmd.HasAlias("v"))

	assert.True(t, cmd.Flags().Lookup("json") != nil)

	assert.Equal(t, "显示版本信息", cmd.Short)

	assert.False(t, cmd.HasSubCommands())

	assert.NotNil(t, cmd.Run)
	assert.Nil(t, cmd.RunE)

	assert.Nil(t, cmd.PersistentPreRun)
	assert.Nil(t, cmd.PersistentPostRun)
}

func TestVersionCommandJSON输出(t *testing.T) {
	oldVersion, oldCommit, oldBuild, oldGo := config.Version, config.GitCommit, config.BuildTime, config.GoVersion
	t.Cleanup(func() {
		config.Version, config.GitCommit, config.BuildTime, config.GoVersion = oldVersion, oldCommit, oldBuild, oldGo
	})
	config.Version = "2.3.4"
	config.GitCommit = "abc123"
	config.BuildTime = "2026-12-15T10:00:00Z"
	config.GoVersion = "go1.27.3"

	cmd := NewVersionCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--json"})
	require.NoError(t, cmd.Execute())

	var info buildInfo
	require.NoError(t, json.Unmarshal(out.Bytes(), &info))
	assert.Equal(t, "2.3.4", info.Version)
	assert.Equal(t, "abc123", info.GitCommit)
	assert.Equal(t, "2026-12-15T10:00:00Z", info.BuildTime)
	assert.Equal(t, "go1.27.3", info.GoVersion)
	assert.Equal(t, config.CurrentVersion, info.ConfigVersion)
}

func TestVersionCommand文本输出保留(t *testing.T) {
	cmd := NewVersionCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "chagent")
	assert.Contains(t, out.String(), "Go 版本：")
}
