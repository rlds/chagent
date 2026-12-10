package tools

import (
	"regexp"

	"github.com/rlds/chagent/pkg/media"
	fstools "github.com/rlds/chagent/pkg/tools/fs"
)

type (
	ReadFileTool   = fstools.ReadFileTool
	WriteFileTool  = fstools.WriteFileTool
	EditFileTool   = fstools.EditFileTool
	AppendFileTool = fstools.AppendFileTool
	LoadImageTool  = fstools.LoadImageTool
	SendFileTool   = fstools.SendFileTool
)

const MaxReadFileSize = fstools.MaxReadFileSize

const (
	ReadFileModeBytes = fstools.ReadFileModeBytes
	ReadFileModeLines = fstools.ReadFileModeLines
)

func NewReadFileTool(
	workspace string,
	restrict bool,
	maxReadFileSize int,
	allowPaths ...[]*regexp.Regexp,
) *ReadFileTool {
	return fstools.NewReadFileTool(workspace, restrict, maxReadFileSize, allowPaths...)
}

// NewReadFileToolWithMode 创建统一 read_file 工具，并指定 mode 缺省值
// （通常来自配置 tools.read_file.mode）。
func NewReadFileToolWithMode(
	workspace string,
	restrict bool,
	maxReadFileSize int,
	mode string,
	allowPaths ...[]*regexp.Regexp,
) *ReadFileTool {
	return fstools.NewReadFileToolWithMode(workspace, restrict, maxReadFileSize, mode, allowPaths...)
}

func NewWriteFileTool(
	workspace string,
	restrict bool,
	allowPaths ...[]*regexp.Regexp,
) *WriteFileTool {
	return fstools.NewWriteFileTool(workspace, restrict, allowPaths...)
}

func NewEditFileTool(
	workspace string,
	restrict bool,
	allowPaths ...[]*regexp.Regexp,
) *EditFileTool {
	return fstools.NewEditFileTool(workspace, restrict, allowPaths...)
}

func NewAppendFileTool(
	workspace string,
	restrict bool,
	allowPaths ...[]*regexp.Regexp,
) *AppendFileTool {
	return fstools.NewAppendFileTool(workspace, restrict, allowPaths...)
}

func NewLoadImageTool(
	workspace string,
	restrict bool,
	maxFileSize int,
	store media.MediaStore,
	allowPaths ...[]*regexp.Regexp,
) *LoadImageTool {
	return fstools.NewLoadImageTool(workspace, restrict, maxFileSize, store, allowPaths...)
}

func NewSendFileTool(
	workspace string,
	restrict bool,
	maxFileSize int,
	store media.MediaStore,
	allowPaths ...[]*regexp.Regexp,
) *SendFileTool {
	return fstools.NewSendFileTool(workspace, restrict, maxFileSize, store, allowPaths...)
}
