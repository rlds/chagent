package pico

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/h2non/filetype"

	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/utils"
)

const (
	// maxInboundAttachments 是单条消息允许的最大附件数（与 Server 端一致）。
	maxInboundAttachments = 10
	// maxInboundTotalBytes 是单条消息附件总大小上限（与 Server 端一致）。
	maxInboundTotalBytes int64 = 50 * 1024 * 1024
	// inboundAttachmentDir 是 URL 文件落盘的 workspace 相对目录。
	inboundAttachmentDir = ".chagent/attachments"
	// inboundDownloadTimeout 是单个 URL 的下载超时。
	inboundDownloadTimeout = 15 * time.Second
)

// allowedDownloadedImageMIMETypes 是 pico 入站 URL 图片允许的 MIME。
// 与 load_image 的图片能力保持一致：jpeg/png/webp/gif/bmp。
var allowedDownloadedImageMIMETypes = map[string]struct{}{
	"image/jpeg": {},
	"image/png":  {},
	"image/webp": {},
	"image/gif":  {},
	"image/bmp":  {},
}

// inboundMediaError 携带 pico error code，便于 Client 区分可重试的下载失败与协议错误。
type inboundMediaError struct {
	Code    string
	Message string
}

func (e *inboundMediaError) Error() string {
	return e.Message
}

func newInboundMediaError(code, format string, args ...any) error {
	return &inboundMediaError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// inboundMediaErrorCode 返回错误对应的 pico error code；未知错误回退 invalid_media。
func inboundMediaErrorCode(err error) string {
	var mediaErr *inboundMediaError
	if errors.As(err, &mediaErr) && strings.TrimSpace(mediaErr.Code) != "" {
		return mediaErr.Code
	}
	return "invalid_media"
}

// inboundMediaPlan 描述一个待下载的 URL 媒体。
type inboundMediaPlan struct {
	kind string // image / file
	url  string
	name string
	mime string
	size int64
}

// inboundDownloadWhitelist 返回入站 URL 下载允许的私网地址（IP/CIDR）。
//
// 基线来自 tools.web.private_host_whitelist（与 web_fetch 一致），
// 再叠加 channels.pico.media_download.allowed_hosts 兼容旧配置。
// 两者均为空时，回环/私网/链路本地/元数据地址全部阻断。
func (c *PicoChannel) inboundDownloadWhitelist() []string {
	if c == nil {
		return nil
	}
	entries := make([]string, 0, len(c.privateHostWhitelist))
	entries = append(entries, c.privateHostWhitelist...)
	if c.config != nil {
		entries = append(entries, c.config.MediaDownload.AllowedHosts...)
	}
	return entries
}

// inboundDownloadOptions 构造入站下载参数。
// 私网/域名白名单校验默认关闭（BlockPrivateTargets=false），任意 http/https 目标均放行；
// 仅当 privateHostGuardEnabled=true 时启用 SSRF 基线并叠加显式白名单。
func (c *PicoChannel) inboundDownloadOptions(loggerPrefix string) utils.DownloadOptions {
	guardEnabled := c != nil && c.privateHostGuardEnabled
	return utils.DownloadOptions{
		Timeout:              inboundDownloadTimeout,
		LoggerPrefix:         loggerPrefix,
		BlockPrivateTargets:  guardEnabled,
		PrivateHostWhitelist: c.inboundDownloadWhitelist(),
	}
}

// prepareInboundMedia 解析入站 payload 的 media/attachments：
//   - data URL 图片保持原样进入 Media（兼容旧行为）；
//   - http(s) URL 图片用 utils.DownloadFile 下载到本地，校验 MIME/魔数与大小后
//     转 base64 data URL 进入 Media；
//   - http(s) URL 文件用 utils.DownloadFile 下载后移动到 workspace 的
//     .chagent/attachments/<safe-name>，返回追加到 content 末尾的附件说明。
//
// 下载默认不做私网白名单拦截（任意 http/https 目标均放行）；仅当启用
// privateHostGuardEnabled 时才走 BlockPrivateTargets 基线并在 DNS/重定向时阻断。
func (c *PicoChannel) prepareInboundMedia(ctx context.Context, payload map[string]any) ([]string, string, error) {
	if len(payload) == 0 {
		return nil, "", nil
	}

	media, imagePlans, err := parseInboundMediaValues(payload["media"])
	if err != nil {
		return nil, "", err
	}
	fileMedia, filePlans, err := parseInboundAttachmentValues(payload["attachments"])
	if err != nil {
		return nil, "", err
	}
	media = append(media, fileMedia...)
	plans := append(imagePlans, filePlans...)

	if len(media)+len(plans) > maxInboundAttachments {
		return nil, "", newInboundMediaError("too_many_attachments",
			"单条消息附件数量超过上限 %d", maxInboundAttachments)
	}

	// data URL 已经内联在 payload 中，也计入单条消息总大小。
	totalBytes := int64(0)
	for _, value := range media {
		totalBytes += estimateDataURLBytes(value)
	}
	if totalBytes > maxInboundTotalBytes {
		return nil, "", newInboundMediaError("attachment_too_large",
			"单条消息附件总大小超过上限 %d 字节", maxInboundTotalBytes)
	}

	var suffixLines []string
	for _, plan := range plans {
		maxBytes := c.maxInboundFileBytes()
		if plan.kind == "image" {
			maxBytes = c.maxInboundImageBytes()
		}
		if plan.size > maxBytes {
			return nil, "", newInboundMediaError("attachment_too_large",
				"附件超过大小上限: %d > %d 字节", plan.size, maxBytes)
		}

		name := strings.TrimSpace(plan.name)
		if name == "" {
			name = attachmentNameFromURL(plan.url)
		}
		localPath := utils.DownloadFile(plan.url, name, c.inboundDownloadOptions("pico"))
		if localPath == "" {
			return nil, "", newInboundMediaError("media_download_failed",
				"媒体下载失败(%s): %s", plan.kind, plan.url)
		}

		size, statErr := fileSize(localPath)
		if statErr != nil {
			_ = os.Remove(localPath)
			return nil, "", newInboundMediaError("media_download_failed",
				"读取下载文件失败: %v", statErr)
		}
		if size > maxBytes {
			_ = os.Remove(localPath)
			return nil, "", newInboundMediaError("attachment_too_large",
				"附件超过大小上限: %d > %d 字节", size, maxBytes)
		}
		totalBytes += size
		if totalBytes > maxInboundTotalBytes {
			_ = os.Remove(localPath)
			return nil, "", newInboundMediaError("attachment_too_large",
				"单条消息附件总大小超过上限 %d 字节", maxInboundTotalBytes)
		}

		if plan.kind == "image" {
			mimeType, mimeErr := detectDownloadedImageMIME(localPath)
			if mimeErr != nil {
				_ = os.Remove(localPath)
				return nil, "", newInboundMediaError("media_download_failed",
					"图片校验失败: %v", mimeErr)
			}
			data, readErr := os.ReadFile(localPath)
			_ = os.Remove(localPath)
			if readErr != nil {
				return nil, "", newInboundMediaError("media_download_failed",
					"读取图片失败: %v", readErr)
			}
			media = append(media, "data:"+mimeType+";base64,"+base64.StdEncoding.EncodeToString(data))
			continue
		}

		dir := c.attachmentDir()
		if dir == "" {
			_ = os.Remove(localPath)
			return nil, "", newInboundMediaError("media_download_failed",
				"worker workspace 未配置，无法保存文件附件")
		}
		savedPath, savedName, moveErr := moveDownloadedAttachment(dir, name, localPath)
		if moveErr != nil {
			_ = os.Remove(localPath)
			return nil, "", newInboundMediaError("media_download_failed",
				"保存文件附件失败: %v", moveErr)
		}
		mimeType := plan.mime
		if mimeType == "" {
			mimeType = detectDownloadedMIME(savedPath)
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		suffixLines = append(suffixLines, fmt.Sprintf("[附件] %s (%s, %s) 路径: %s",
			savedName, mimeType, humanSize(size), savedPath))
	}

	if len(suffixLines) == 0 {
		return media, "", nil
	}
	return media, "\n\n" + strings.Join(suffixLines, "\n"), nil
}

// parseInboundMediaValues 解析 payload.media：字符串/对象/数组，元素可为
// data URL 或 http(s) URL。返回可直接使用的 data URL 与待下载计划。
func parseInboundMediaValues(raw any) ([]string, []inboundMediaPlan, error) {
	if raw == nil {
		return nil, nil, nil
	}

	var items []any
	switch values := raw.(type) {
	case []any:
		items = values
	case []string:
		items = make([]any, len(values))
		for i, value := range values {
			items[i] = value
		}
	case string:
		items = []any{values}
	default:
		return nil, nil, newInboundMediaError("invalid_media", "media must be a string or array of strings")
	}

	media := make([]string, 0, len(items))
	plans := make([]inboundMediaPlan, 0, len(items))
	for i, item := range items {
		value, err := inlineImageValue(item)
		if err != nil {
			return nil, nil, newInboundMediaError("invalid_media", "media[%d]: %v", i, err)
		}
		if strings.HasPrefix(value, "data:") {
			if err := validateInlineImageDataURL(value); err != nil {
				return nil, nil, newInboundMediaError("invalid_media", "media[%d]: %v", i, err)
			}
			media = append(media, value)
			continue
		}
		if isHTTPURL(value) {
			plans = append(plans, inboundMediaPlan{kind: "image", url: value})
			continue
		}
		return nil, nil, newInboundMediaError("invalid_media",
			"media[%d]: only inline image data URLs or http(s) URLs are supported", i)
	}
	return media, plans, nil
}

// parseInboundAttachmentValues 解析 payload.attachments：
// {type:image|file,url,name,mime,size}。图片 data URL 保持旧行为直接使用；
// 图片/文件 http(s) URL 进入下载计划；文件 data URL 不支持。
func parseInboundAttachmentValues(raw any) ([]string, []inboundMediaPlan, error) {
	if raw == nil {
		return nil, nil, nil
	}
	values, ok := raw.([]any)
	if !ok {
		return nil, nil, newInboundMediaError("invalid_media", "attachments must be an array")
	}

	media := make([]string, 0, len(values))
	plans := make([]inboundMediaPlan, 0, len(values))
	for i, item := range values {
		attachment, ok := item.(map[string]any)
		if !ok {
			return nil, nil, newInboundMediaError("invalid_media",
				"attachments[%d]: attachment must be an object", i)
		}

		attachmentType := strings.ToLower(strings.TrimSpace(stringField(attachment, "type")))
		name := firstStringField(attachment, "name", "filename")
		mimeType := strings.ToLower(firstStringField(attachment, "mime", "content_type"))
		size := int64Field(attachment, "size")

		value, valueErr := inlineImageValue(attachment)
		if attachmentType == "" && valueErr == nil {
			// 兼容旧格式：attachments 不带 type 时按 data URL/MIME/文件名推断。
			attachmentType = inferInboundAttachmentType(mimeType, name, value)
		}
		switch attachmentType {
		case "image":
			if valueErr != nil {
				return nil, nil, newInboundMediaError("invalid_media",
					"attachments[%d]: %v", i, valueErr)
			}
			if strings.HasPrefix(value, "data:") {
				if err := validateInlineImageDataURL(value); err != nil {
					return nil, nil, newInboundMediaError("invalid_media",
						"attachments[%d]: %v", i, err)
				}
				media = append(media, value)
				continue
			}
			if isHTTPURL(value) {
				plans = append(plans, inboundMediaPlan{kind: "image", url: value, name: name, mime: mimeType, size: size})
				continue
			}
			return nil, nil, newInboundMediaError("invalid_media",
				"attachments[%d]: only inline image data URLs or http(s) URLs are supported", i)
		case "file":
			// Client 显式带 type=file；未声明 type 时已在上方推断。
			if valueErr != nil {
				return nil, nil, newInboundMediaError("invalid_media",
					"attachments[%d]: %v", i, valueErr)
			}
			if strings.HasPrefix(value, "data:") {
				return nil, nil, newInboundMediaError("invalid_media",
					"attachments[%d]: file attachments must use http(s) URLs", i)
			}
			if !isHTTPURL(value) {
				return nil, nil, newInboundMediaError("invalid_media",
					"attachments[%d]: only http(s) URLs are supported", i)
			}
			plans = append(plans, inboundMediaPlan{kind: "file", url: value, name: name, mime: mimeType, size: size})
		default:
			return nil, nil, newInboundMediaError("invalid_media",
				"attachments[%d]: unsupported attachment type %q", i, attachmentType)
		}
	}
	return media, plans, nil
}

// maxInboundImageBytes 返回 URL 图片大小上限；未配置时 16MB。
func (c *PicoChannel) maxInboundImageBytes() int64 {
	if c.config != nil && c.config.MediaDownload.MaxImageBytes > 0 {
		return c.config.MediaDownload.MaxImageBytes
	}
	return 16 * 1024 * 1024
}

// maxInboundFileBytes 返回 URL 文件大小上限；未配置时 50MB。
func (c *PicoChannel) maxInboundFileBytes() int64 {
	if c.config != nil && c.config.MediaDownload.MaxFileBytes > 0 {
		return c.config.MediaDownload.MaxFileBytes
	}
	return 50 * 1024 * 1024
}

// inferInboundAttachmentType 在 attachments 未声明 type 时按内联 data URL/MIME/
// 文件名推断 image/file，保持旧 data URL 图片兼容。
func inferInboundAttachmentType(mimeType, name, value string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "data:image/") ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "image/") {
		return "image"
	}
	lowerName := strings.ToLower(strings.TrimSpace(name))
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".bmp"} {
		if strings.HasSuffix(lowerName, ext) {
			return "image"
		}
	}
	return "file"
}

// attachmentDir 返回 URL 文件的落盘目录；workspace 未配置时返回空串。
func (c *PicoChannel) attachmentDir() string {
	workspace := strings.TrimSpace(c.workspace)
	if workspace == "" {
		return ""
	}
	return filepath.Join(workspace, filepath.FromSlash(inboundAttachmentDir))
}

// moveDownloadedAttachment 把下载到临时目录的文件移动到 dir，返回绝对路径与实际文件名。
// 文件名做安全归一，重名时追加 -N，避免覆盖既有附件。
func moveDownloadedAttachment(dir, name, tempPath string) (string, string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", fmt.Errorf("创建附件目录失败: %w", err)
	}
	safeName := safeAttachmentName(name)

	for attempt := 0; attempt < 100; attempt++ {
		candidate := safeName
		if attempt > 0 {
			ext := filepath.Ext(safeName)
			base := strings.TrimSuffix(safeName, ext)
			candidate = fmt.Sprintf("%s-%d%s", base, attempt, ext)
		}
		fullPath := filepath.Join(dir, candidate)
		if err := copyFileExclusive(fullPath, tempPath); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", "", err
		}
		absPath, absErr := filepath.Abs(fullPath)
		if absErr != nil {
			absPath = fullPath
		}
		return absPath, candidate, nil
	}
	return "", "", fmt.Errorf("无法生成唯一附件文件名: %s", safeName)
}

// copyFileExclusive 复制 src 到 dst（要求 dst 不存在），成功后删除 src。
func copyFileExclusive(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("打开下载文件失败: %w", err)
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return fmt.Errorf("写入附件文件失败: %w", err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("关闭附件文件失败: %w", err)
	}
	_ = os.Remove(src)
	return nil
}

// safeAttachmentName 归一文件名：仅保留字母/数字/常用符号，去掉路径与控制字符。
func safeAttachmentName(name string) string {
	name = filepath.Base(strings.TrimSpace(strings.ReplaceAll(name, "\\", "/")))
	if name == "." || name == "/" || name == "" {
		return "attachment"
	}
	var builder strings.Builder
	builder.Grow(len(name))
	for _, r := range name {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '.', r == '-', r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteRune('_')
		}
	}
	safe := strings.Trim(builder.String(), ".")
	if safe == "" {
		safe = "attachment"
	}
	if len([]rune(safe)) > 120 {
		runes := []rune(safe)
		safe = string(runes[:120])
	}
	return safe
}

// attachmentNameFromURL 从 URL 路径提取文件名；无可用文件名时回退 attachment。
func attachmentNameFromURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "attachment"
	}
	name := filepath.Base(strings.TrimSuffix(parsed.Path, "/"))
	if name == "." || name == "/" || name == "" {
		return "attachment"
	}
	return name
}

// detectDownloadedImageMIME 用文件魔数校验下载图片，允许 jpeg/png/webp/gif/bmp。
func detectDownloadedImageMIME(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("打开图片失败: %w", err)
	}
	defer file.Close()

	head := make([]byte, 261)
	n, readErr := file.Read(head)
	if readErr != nil && readErr != io.EOF {
		return "", fmt.Errorf("读取图片失败: %w", readErr)
	}
	kind, err := filetype.Match(head[:n])
	if err != nil || kind == filetype.Unknown {
		return "", fmt.Errorf("无法识别的图片格式")
	}
	mimeType := strings.ToLower(kind.MIME.Value)
	if _, ok := allowedDownloadedImageMIMETypes[mimeType]; !ok {
		return "", fmt.Errorf("不支持的图片格式: %s", mimeType)
	}
	return mimeType, nil
}

// detectDownloadedMIME 用文件魔数/扩展名推断 MIME，失败返回空串。
func detectDownloadedMIME(path string) string {
	file, err := os.Open(path)
	if err == nil {
		head := make([]byte, 261)
		n, _ := file.Read(head)
		_ = file.Close()
		if kind, matchErr := filetype.Match(head[:n]); matchErr == nil && kind != filetype.Unknown {
			return strings.ToLower(kind.MIME.Value)
		}
	}
	if byExt := mime.TypeByExtension(strings.ToLower(filepath.Ext(path))); byExt != "" {
		return strings.ToLower(strings.Split(byExt, ";")[0])
	}
	return ""
}

func fileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// estimateDataURLBytes 估算 data URL 解码后的字节数。
func estimateDataURLBytes(value string) int64 {
	_, data, found := strings.Cut(value, ",")
	if !found {
		return int64(len(value))
	}
	data = strings.TrimSpace(data)
	if data == "" {
		return 0
	}
	if decodedLen := base64.StdEncoding.DecodedLen(len(data)); decodedLen > 0 {
		return int64(decodedLen)
	}
	return int64(len(data))
}

// humanSize 把字节数格式化为 B/KB/MB，仅用于附件说明文本。
func humanSize(bytes int64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%dB", bytes)
	}
	units := []string{"KB", "MB", "GB"}
	value := float64(bytes)
	for _, unit := range units {
		value /= 1024
		if value < 1024 || unit == units[len(units)-1] {
			return fmt.Sprintf("%.1f%s", value, unit)
		}
	}
	return fmt.Sprintf("%dB", bytes)
}

func isHTTPURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	return (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Hostname() != ""
}

func stringField(raw map[string]any, key string) string {
	value, _ := raw[key].(string)
	return value
}

func firstStringField(raw map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(stringField(raw, key)); value != "" {
			return value
		}
	}
	return ""
}

// int64Field 兼容 JSON number(float64)/int/string 的 size 字段。
func int64Field(raw map[string]any, key string) int64 {
	switch value := raw[key].(type) {
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return 0
		}
		return int64(value)
	case int64:
		return value
	case int:
		return int64(value)
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || parsed < 0 {
			return 0
		}
		return parsed
	default:
		return 0
	}
}

// logInboundMedia 记录下载结果，便于排障（不输出完整 URL）。
func logInboundMedia(sessionID string, media int, suffix string, err error) {
	if err != nil {
		logger.WarnCF("pico", "Inbound media rejected", map[string]any{
			"session_id": sessionID, "error": err.Error(),
		})
		return
	}
	if media > 0 || suffix != "" {
		logger.DebugCF("pico", "Inbound media prepared", map[string]any{
			"session_id": sessionID, "media": media, "has_file_suffix": suffix != "",
		})
	}
}

// inboundTextLinkImageRe 匹配 Server 为旧 Client 追加的图片直链标记。
// 例：`[图片1] http://server/api/v1/attachments/att-x/content?expires=..&token=..`
var inboundTextLinkImageRe = regexp.MustCompile(`(?m)^\[图片(\d+)\]\s+(https?://\S+)\s*$`)

// inboundTextLinkFileRe 匹配文件直链标记。
// 例：`[附件1] a.pdf (application/pdf) http://server/...`
var inboundTextLinkFileRe = regexp.MustCompile(`(?m)^\[附件(\d+)\]\s+(.+?)\s+\(([^)]*)\)\s+(https?://\S+)\s*$`)

// prepareInboundTextLinks 解析 content 中的附件直链标记：
//   - 下载图片→data URL 追加到 media，标记替换为 [图片N] 占位；
//   - 下载文件→workspace 本地路径，标记替换为本地路径提示。
//
// 这是“Client 零改动”兼容路径：Server 只在 pending 拉取响应中把直链追加到
// content.text，旧 Client 原样透传，Chagent 在这里识别并落地。
func (c *PicoChannel) prepareInboundTextLinks(ctx context.Context, content string) (string, []string, error) {
	if strings.TrimSpace(content) == "" {
		return content, nil, nil
	}
	type textLink struct {
		start, end int
		kind       string
		index      string
		name       string
		mime       string
		url        string
	}
	var links []textLink
	for _, m := range inboundTextLinkImageRe.FindAllStringSubmatchIndex(content, -1) {
		links = append(links, textLink{
			start: m[0], end: m[1], kind: "image", index: content[m[2]:m[3]], url: content[m[4]:m[5]],
		})
	}
	for _, m := range inboundTextLinkFileRe.FindAllStringSubmatchIndex(content, -1) {
		links = append(links, textLink{
			start: m[0], end: m[1], kind: "file", index: content[m[2]:m[3]],
			name: strings.TrimSpace(content[m[4]:m[5]]), mime: strings.TrimSpace(content[m[6]:m[7]]),
			url: content[m[8]:m[9]],
		})
	}
	if len(links) == 0 {
		return content, nil, nil
	}
	sort.Slice(links, func(i, j int) bool { return links[i].start < links[j].start })

	var media []string
	var suffix []string
	var builder strings.Builder
	cursor := 0
	totalBytes := int64(0)
	for _, link := range links {
		if link.start < cursor {
			continue
		}
		builder.WriteString(content[cursor:link.start])
		cursor = link.end
		// 去掉行首换行，避免留下空行。
		trimmed := strings.TrimRight(builder.String(), " \t")
		if strings.HasSuffix(trimmed, "\n") {
			builder.Reset()
			builder.WriteString(trimmed)
		}

		maxBytes := c.maxInboundFileBytes()
		if link.kind == "image" {
			maxBytes = c.maxInboundImageBytes()
		}
		name := link.name
		if name == "" {
			name = attachmentNameFromURL(link.url)
		}
		localPath := utils.DownloadFile(link.url, name, c.inboundDownloadOptions("pico-text-link"))
		if localPath == "" {
			return content, nil, newInboundMediaError("media_download_failed",
				"文本附件下载失败(%s): %s", link.kind, link.url)
		}
		size, statErr := fileSize(localPath)
		if statErr != nil {
			_ = os.Remove(localPath)
			return content, nil, newInboundMediaError("media_download_failed", "读取下载文件失败: %v", statErr)
		}
		if size > maxBytes {
			_ = os.Remove(localPath)
			return content, nil, newInboundMediaError("attachment_too_large",
				"附件超过大小上限: %d > %d 字节", size, maxBytes)
		}
		totalBytes += size
		if totalBytes > maxInboundTotalBytes {
			_ = os.Remove(localPath)
			return content, nil, newInboundMediaError("attachment_too_large",
				"单条消息附件总大小超过上限 %d 字节", maxInboundTotalBytes)
		}

		if link.kind == "image" {
			mimeType, mimeErr := detectDownloadedImageMIME(localPath)
			if mimeErr != nil {
				_ = os.Remove(localPath)
				return content, nil, newInboundMediaError("media_download_failed", "图片校验失败: %v", mimeErr)
			}
			data, readErr := os.ReadFile(localPath)
			_ = os.Remove(localPath)
			if readErr != nil {
				return content, nil, newInboundMediaError("media_download_failed", "读取图片失败: %v", readErr)
			}
			media = append(media, "data:"+mimeType+";base64,"+base64.StdEncoding.EncodeToString(data))
			builder.WriteString("[图片" + link.index + "]")
			continue
		}

		dir := c.attachmentDir()
		if dir == "" {
			_ = os.Remove(localPath)
			return content, nil, newInboundMediaError("media_download_failed", "worker workspace 未配置，无法保存文件附件")
		}
		savedPath, savedName, moveErr := moveDownloadedAttachment(dir, name, localPath)
		if moveErr != nil {
			_ = os.Remove(localPath)
			return content, nil, newInboundMediaError("media_download_failed", "保存文件附件失败: %v", moveErr)
		}
		mimeType := link.mime
		if mimeType == "" {
			mimeType = detectDownloadedMIME(savedPath)
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		suffix = append(suffix, fmt.Sprintf("[附件] %s (%s, %s) 路径: %s",
			savedName, mimeType, humanSize(size), savedPath))
		builder.WriteString("[附件" + link.index + "]")
	}
	builder.WriteString(content[cursor:])
	cleaned := strings.TrimSpace(builder.String())
	if len(suffix) > 0 {
		cleaned = strings.TrimSpace(cleaned + "\n\n" + strings.Join(suffix, "\n"))
	}
	if cleaned == "" && len(media) > 0 {
		cleaned = "[用户发送了图片]"
	}
	return cleaned, media, nil
}
