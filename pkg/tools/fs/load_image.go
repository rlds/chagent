package fstools

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/media"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
	"github.com/rlds/chagent/pkg/utils"
)

// LoadImageTool 将本地图片文件或服务端下发的图片直链加载到 MediaStore，
// 并返回一个 media:// 引用。
// 随后 agent 循环中的 resolveMediaRefs 会对其做 base64 编码，并作为 image_url
// 部分附加到下一次 LLM 请求中，从而让本地文件也具备视觉能力 —— 这与用户通过
// 聊天渠道发送图片时使用的是同一条处理管线。
//
// 它与 SendFileTool 有刻意区别：
//   - SendFileTool  → MediaResult + WithResponseHandled() → 将文件发送给用户并结束本轮
//   - LoadImageTool → 在 ForLLM 中带 media:// 的普通 ToolResult  → LLM 在下一轮看到图片
type LoadImageTool struct {
	workspace   string
	restrict    bool
	maxFileSize int
	mediaStore  media.MediaStore
	allowPaths  []*regexp.Regexp
	access      *accessGuard
	// privateHostWhitelist 是 URL 下载允许的私网地址（IP/CIDR），
	// 仅在 privateHostGuardEnabled=true 时生效。
	privateHostWhitelist []string
	// privateHostGuardEnabled 是否启用私网/域名白名单校验；默认 false 表示不拦截任意 http/https 目标。
	privateHostGuardEnabled bool

	defaultChannel string
	defaultChatID  string
}

func NewLoadImageTool(
	workspace string,
	restrict bool,
	maxFileSize int,
	store media.MediaStore,
	allowPaths ...[]*regexp.Regexp,
) *LoadImageTool {
	if maxFileSize <= 0 {
		maxFileSize = config.DefaultMaxMediaSize
	}
	var patterns []*regexp.Regexp
	if len(allowPaths) > 0 {
		patterns = allowPaths[0]
	}
	return &LoadImageTool{
		workspace:   workspace,
		restrict:    restrict,
		maxFileSize: maxFileSize,
		mediaStore:  store,
		allowPaths:  patterns,
		access:      newAccessGuard("load_image", workspace, restrict, patterns),
	}
}

func (t *LoadImageTool) Name() string { return "load_image" }

func (t *LoadImageTool) Description() string {
	return "加载本地图片或服务端图片直链以进行视觉分析。支持 JPEG/PNG/GIF/WebP/BMP。[图片N] 已自动进入视觉上下文无需调用；本工具用于工作区其他图片或正文直链。"
}

func (t *LoadImageTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "本地图片文件路径。相对路径从工作区解析。",
			},
			"url": map[string]any{
				"type":        "string",
				"description": "图片下载链接（http/https），由服务端下发的通用直链；用户消息中已自动加载的 [图片N] 不需要再传。",
			},
		},
		"anyOf": []any{
			map[string]any{"required": []string{"path"}},
			map[string]any{"required": []string{"url"}},
		},
	}
}

func (t *LoadImageTool) SetContext(channel, chatID string) {
	t.defaultChannel = channel
	t.defaultChatID = chatID
}

func (t *LoadImageTool) SetMediaStore(store media.MediaStore) {
	t.mediaStore = store
}

// SetPrivateHostWhitelist 设置 URL 下载允许的私网地址（IP/CIDR）。
// 仅在 SetPrivateHostGuardEnabled(true) 时生效。
func (t *LoadImageTool) SetPrivateHostWhitelist(entries []string) {
	t.privateHostWhitelist = append([]string(nil), entries...)
}

// SetPrivateHostGuardEnabled 控制 URL 下载是否启用私网/域名白名单校验。
// 默认关闭：任意 http/https 目标均放行、不拦截；true 时恢复回环/私网/元数据阻断基线。
func (t *LoadImageTool) SetPrivateHostGuardEnabled(enabled bool) {
	t.privateHostGuardEnabled = enabled
}

func (t *LoadImageTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	path, _ := args["path"].(string)
	path = strings.TrimSpace(path)
	rawURL, _ := args["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	if path == "" && rawURL == "" {
		return ErrorResult("path 或 url 参数至少提供一个")
	}

	// 优先使用上下文注入的 channel/chatID（由 ExecuteWithContext 设置），否则回退到 SetContext 的值。
	channel := ToolChannel(ctx)
	if channel == "" {
		channel = t.defaultChannel
	}
	chatID := ToolChatID(ctx)
	if chatID == "" {
		chatID = t.defaultChatID
	}
	if channel == "" || chatID == "" {
		return ErrorResult("没有可用的目标 channel/chat")
	}

	if t.mediaStore == nil {
		return ErrorResult("未配置 media store")
	}

	var (
		resolved    string
		filename    string
		mediaType   string
		tempFile    bool
		cleanupPath string
	)

	if path != "" {
		// path：先经访问控制判定（T31-082），再沿用既有校验/媒体登记流程。
		ctx = t.access.withCall(ctx, args)
		var err error
		resolved, err = t.access.resolveForMedia(ctx, path)
		if err != nil {
			return ErrorResult(fmt.Sprintf("无效路径：%v", err))
		}

		info, err := os.Stat(resolved)
		if err != nil {
			return ErrorResult(fmt.Sprintf("文件不存在：%v", err))
		}
		if info.IsDir() {
			return ErrorResult("路径是目录，应为图片文件")
		}
		if info.Size() > int64(t.maxFileSize) {
			return ErrorResult(fmt.Sprintf(
				"文件过大：%d 字节（上限 %d 字节）", info.Size(), t.maxFileSize,
			))
		}

		// 检测 MIME 类型 —— 复用 send_file.go 中已有的辅助函数
		mediaType = detectMediaType(resolved)
		if !strings.HasPrefix(mediaType, "image/") {
			return ErrorResult(fmt.Sprintf(
				"文件看起来不是图片（检测到类型：%s）", mediaType,
			))
		}
		filename = filepath.Base(resolved)
	} else {
		// url 新行为：复用 chagent 已有 utils.DownloadFile 下载通用直链；
		// 私网/域名白名单校验默认关闭（任意 http/https 目标放行），
		// 仅当 privateHostGuardEnabled=true 时启用 SSRF 阻断与白名单；
		// 下载后仍走 MediaStore + Media 管线。
		filename = imageFilenameFromURL(rawURL, "")
		downloaded := utils.DownloadFile(rawURL, filename, utils.DownloadOptions{
			Timeout:              toolshared.EffectiveTimeout(ctx, 15*time.Second),
			LoggerPrefix:         "load_image",
			BlockPrivateTargets:  t.privateHostGuardEnabled,
			PrivateHostWhitelist: t.privateHostWhitelist,
		})
		if downloaded == "" {
			return ErrorResult("下载图片失败：URL 不可访问或服务端返回非 200（若因下载超时，可设置 tool_timeout_seconds 后重试）")
		}
		cleanupPath = downloaded
		info, statErr := os.Stat(downloaded)
		if statErr != nil {
			_ = os.Remove(downloaded)
			return ErrorResult(fmt.Sprintf("读取下载图片失败：%v", statErr))
		}
		if info.Size() > int64(t.maxFileSize) {
			_ = os.Remove(downloaded)
			return ErrorResult(fmt.Sprintf(
				"图片过大：%d 字节（上限 %d 字节）", info.Size(), t.maxFileSize,
			))
		}
		mediaType = detectMediaType(downloaded)
		if !strings.HasPrefix(mediaType, "image/") {
			_ = os.Remove(downloaded)
			return ErrorResult(fmt.Sprintf(
				"下载内容不是图片（检测到类型：%s）", mediaType,
			))
		}
		// 按实际检测到的类型补全展示扩展名（URL 无扩展名时不再是 .img）。
		filename = imageFilenameFromURL(rawURL, mediaType)
		resolved = downloaded
		tempFile = true
	}

	scope := fmt.Sprintf("tool:load_image:%s:%s", channel, chatID)
	cleanupPolicy := media.CleanupPolicyForgetOnly
	if tempFile {
		// 下载的临时文件由 MediaStore 在 scope 释放时删除，避免堆积。
		cleanupPolicy = media.CleanupPolicyDeleteOnCleanup
	}

	ref, err := t.mediaStore.Store(resolved, media.MediaMeta{
		Filename:      filename,
		ContentType:   mediaType,
		Source:        "tool:load_image",
		CleanupPolicy: cleanupPolicy,
	}, scope)
	if err != nil {
		if cleanupPath != "" {
			_ = os.Remove(cleanupPath)
		}
		return ErrorResult(fmt.Sprintf("将图片登记到 media store 失败：%v", err))
	}

	// 构造工具结果文本。Media 中的 media:// 引用会被 agent_media.go 中的
	// resolveMediaRefs 拾取，并做 base64 编码后放入工具结果消息（role="tool"），
	// 这样 LLM 就能看到图片内容。
	msg := fmt.Sprintf("图片已加载：%s\n[image: photo]", filename)

	return &ToolResult{
		ForLLM:  msg,
		ForUser: fmt.Sprintf("已加载图片：%s", filename),
		// ForLLM 中的媒体引用会在下一次 LLM 调用前由 agent 循环中的
		// resolveMediaRefs 解析。此处不要使用 MediaResult —— 那会把文件发送到
		// 用户渠道，而不是交给 LLM。
		Media: []string{ref},
	}
}

// imageFilenameFromURL 从 URL 路径提取展示文件名；文件名做安全归一。
// 下载路径由 utils.DownloadFile 生成（UUID 前缀），这里只决定展示名。
func imageFilenameFromURL(rawURL, mediaType string) string {
	ext := ".img"
	switch strings.ToLower(mediaType) {
	case "image/jpeg":
		ext = ".jpg"
	case "image/png":
		ext = ".png"
	case "image/webp":
		ext = ".webp"
	case "image/gif":
		ext = ".gif"
	case "image/bmp":
		ext = ".bmp"
	}
	name := ""
	if parsed, err := url.Parse(rawURL); err == nil {
		name = filepath.Base(strings.TrimSuffix(parsed.Path, "/"))
	}
	if name == "" || name == "." || name == "/" {
		name = "image" + ext
	}
	// 去掉路径分隔符与控制字符，限制长度，避免把 URL 中的怪字符写进展示名。
	name = regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(name, "_")
	name = strings.Trim(name, ".")
	if name == "" {
		name = "image" + ext
	}
	if len(name) > 120 {
		name = name[:120]
	}
	if !strings.Contains(name, ".") {
		name += ext
	}
	return name
}
