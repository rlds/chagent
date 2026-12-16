package version

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/rlds/chagent/cmd/chagent/internal"
	"github.com/rlds/chagent/pkg/config"
)

// buildInfo 是 --json 输出结构；Client 更新器依赖该结构稳定解析。
type buildInfo struct {
	Version       string `json:"version"`
	GitCommit     string `json:"git_commit"`
	BuildTime     string `json:"build_time"`
	GoVersion     string `json:"go_version"`
	ConfigVersion int    `json:"config_version"`
}

// NewVersionCommand 创建 version 子命令；默认文本输出，--json 输出机器可读信息。
func NewVersionCommand() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:     "version",
		Aliases: []string{"v"},
		Short:   "显示版本信息",
		Run: func(cmd *cobra.Command, _ []string) {
			_ = printVersion(cmd.OutOrStdout(), jsonOutput)
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "以 JSON 格式输出（保留文本输出作为默认行为）")
	return cmd
}

func printVersion(w io.Writer, jsonOutput bool) error {
	build, goVer := config.FormatBuildInfo()
	if jsonOutput {
		return json.NewEncoder(w).Encode(buildInfo{
			Version:       config.Version,
			GitCommit:     config.GitCommit,
			BuildTime:     build,
			GoVersion:     goVer,
			ConfigVersion: config.CurrentVersion,
		})
	}
	// 纯文本输出；取代了已移除的 internal/cliui 渲染器。
	fmt.Fprintf(w, "%s %s\n", internal.Logo, "chagent "+config.FormatVersion())
	if build != "" {
		fmt.Fprintf(w, "  构建时间：%s\n", build)
	}
	if goVer != "" {
		fmt.Fprintf(w, "  Go 版本：%s\n", goVer)
	}
	return nil
}
