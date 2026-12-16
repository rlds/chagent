package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rlds/chagent/cmd/chagent/internal"
	"github.com/rlds/chagent/pkg/config"
)

func TestNewChagentCommand(t *testing.T) {
	cmd := NewChagentCommand()

	require.NotNil(t, cmd)

	short := fmt.Sprintf("%s Chagent — 个人 AI 助手", internal.Logo)
	longHas := strings.Contains(cmd.Long, config.FormatVersion())

	assert.Equal(t, "chagent", cmd.Use)
	assert.Equal(t, short, cmd.Short)
	assert.True(t, longHas)

	assert.True(t, cmd.HasSubCommands())
	assert.True(t, cmd.HasAvailableSubCommands())

	assert.True(t, cmd.PersistentFlags().Lookup("no-color") != nil)

	assert.Nil(t, cmd.Run)
	assert.Nil(t, cmd.RunE)

	assert.Nil(t, cmd.PersistentPreRun)
	assert.Nil(t, cmd.PersistentPostRun)

	allowedCommands := []string{
		"gateway",
		"version",
	}

	subcommands := cmd.Commands()
	assert.Len(t, subcommands, len(allowedCommands))

	for _, subcmd := range subcommands {
		found := slices.Contains(allowedCommands, subcmd.Name())
		assert.True(t, found, "unexpected subcommand %q", subcmd.Name())

		assert.False(t, subcmd.Hidden)
	}
}

func TestIsVersionInvocation(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"version"}, true},
		{[]string{"version", "--json"}, true},
		{[]string{"v"}, true},
		{[]string{"--no-color", "version", "--json"}, true},
		{[]string{"gateway", "--name", "x"}, false},
		{[]string{"--no-color", "gateway"}, false},
		{nil, false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, isVersionInvocation(tc.args), "args=%v", tc.args)
	}
}
