package pico

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/config"
)

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2ioAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatalf("decode png: %v", err)
	}
	return data
}

func newInboundMediaChannel(t *testing.T, workspace string) *PicoChannel {
	t.Helper()
	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	cfg.MediaDownload = config.PicoMediaDownloadConfig{
		AllowedHosts: []string{"127.0.0.1"},
	}
	ch, err := NewPicoChannel(bc, cfg, bus.NewMessageBus(), WithWorkspace(workspace))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()
	return ch
}

func TestHandleMessageSend_DownloadsImageURLAsDataURL(t *testing.T) {
	png := testPNGBytes(t)
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	msgBus := bus.NewMessageBus()
	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	cfg.MediaDownload = config.PicoMediaDownloadConfig{AllowedHosts: []string{"127.0.0.1"}}
	ch, err := NewPicoChannel(bc, cfg, msgBus, WithWorkspace(t.TempDir()))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	ch.handleMessageSend(&picoConn{id: "c1", sessionID: "s1"}, PicoMessage{
		Type: TypeMessageSend, ID: "m1", SessionID: "s1",
		Payload: map[string]any{
			PayloadKeyContent: "describe",
			"media":           []any{srv.URL + "/image.png?expires=1893456000&token=abc"},
		},
	})

	select {
	case inbound := <-msgBus.InboundChan():
		if inbound.Content != "describe" {
			t.Fatalf("content = %q, want describe", inbound.Content)
		}
		if len(inbound.Media) != 1 || !strings.HasPrefix(inbound.Media[0], "data:image/png;base64,") {
			t.Fatalf("media = %#v, want png data URL", inbound.Media)
		}
		payload := strings.TrimPrefix(inbound.Media[0], "data:image/png;base64,")
		decoded, err := base64.StdEncoding.DecodeString(payload)
		if err != nil || string(decoded) != string(png) {
			t.Fatalf("downloaded image bytes mismatch: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for inbound image message")
	}
	if gotQuery != "expires=1893456000&token=abc" {
		t.Fatalf("query = %q, want direct link params passed through", gotQuery)
	}
}

func TestHandleMessageSend_DownloadsFileURLToWorkspace(t *testing.T) {
	pdf := []byte("%PDF-1.4 test")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdf)
	}))
	defer srv.Close()

	workspace := t.TempDir()
	msgBus := bus.NewMessageBus()
	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	cfg.MediaDownload = config.PicoMediaDownloadConfig{AllowedHosts: []string{"127.0.0.1"}}
	ch, err := NewPicoChannel(bc, cfg, msgBus, WithWorkspace(workspace))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	ch.handleMessageSend(&picoConn{id: "c1", sessionID: "s1"}, PicoMessage{
		Type: TypeMessageSend, ID: "m2", SessionID: "s1",
		Payload: map[string]any{
			PayloadKeyContent: "see file",
			"attachments": []any{
				map[string]any{
					"type": "file",
					"url":  srv.URL + "/report.pdf",
					"name": "../evil report.pdf",
					"mime": "application/pdf",
					"size": 13,
				},
			},
		},
	})

	select {
	case inbound := <-msgBus.InboundChan():
		if !strings.Contains(inbound.Content, "[附件] evil_report.pdf") {
			t.Fatalf("content = %q, want attachment note", inbound.Content)
		}
		if !strings.Contains(inbound.Content, "路径: ") {
			t.Fatalf("content = %q, want local path", inbound.Content)
		}
		if len(inbound.Media) != 0 {
			t.Fatalf("file attachment must not enter media: %#v", inbound.Media)
		}
		path := strings.TrimSpace(inbound.Content[strings.LastIndex(inbound.Content, "路径: ")+len("路径: "):])
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read saved attachment: %v", err)
		}
		if string(data) != string(pdf) {
			t.Fatalf("saved bytes = %q", data)
		}
		expectedDir := filepath.Join(workspace, ".chagent", "attachments")
		if !strings.HasPrefix(path, expectedDir+string(os.PathSeparator)) {
			t.Fatalf("path = %q, want under %q", path, expectedDir)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for inbound file message")
	}
}

func TestPrepareInboundMedia_DownloadFailureCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	ch := newInboundMediaChannel(t, t.TempDir())
	_, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{
		"media": []any{srv.URL + "/missing.png"},
	})
	if err == nil {
		t.Fatal("expected download error")
	}
	if got := inboundMediaErrorCode(err); got != "media_download_failed" {
		t.Fatalf("error code = %q, want media_download_failed", got)
	}
}

func TestHandleMessageSend_DownloadFailureEmitsPicoError(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer failing.Close()

	ch, msgBus := newRunningChannel(t, func(cfg *config.PicoSettings) {
		cfg.MediaDownload = config.PicoMediaDownloadConfig{AllowedHosts: []string{"127.0.0.1"}}
	})
	ch.workspace = t.TempDir()
	srv := newPicoHTTPServer(t, ch)
	conn := mustDialPico(t, srv, "session_id=media-download-fail", authHeader())

	sendJSON(t, conn, PicoMessage{
		Type: TypeMessageSend, ID: "m-fail", SessionID: "media-download-fail",
		Payload: map[string]any{
			PayloadKeyContent: "hello",
			"media":           []any{failing.URL + "/image.png"},
		},
	})

	msg := readPicoMessage(t, conn, 3*time.Second)
	if msg.Type != TypeError {
		t.Fatalf("message type = %q, want error", msg.Type)
	}
	if code, _ := msg.Payload["code"].(string); code != "media_download_failed" {
		t.Fatalf("error code = %q, want media_download_failed", code)
	}
	select {
	case inbound := <-msgBus.InboundChan():
		t.Fatalf("download failure must not publish inbound message: %+v", inbound)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestPrepareInboundMedia_RejectsTooManyAttachments(t *testing.T) {
	ch := newInboundMediaChannel(t, t.TempDir())
	attachments := make([]any, 0, maxInboundAttachments+1)
	for i := 0; i <= maxInboundAttachments; i++ {
		attachments = append(attachments, map[string]any{
			"type": "file", "url": "https://example.com/a.pdf",
		})
	}
	_, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{"attachments": attachments})
	if err == nil || inboundMediaErrorCode(err) != "too_many_attachments" {
		t.Fatalf("err = %v, want too_many_attachments", err)
	}
}

func TestSafeAttachmentName(t *testing.T) {
	cases := map[string]string{
		"../a b.pdf":       "a_b.pdf",
		"/etc/passwd":      "passwd",
		"..":               "attachment",
		"报告 1.docx":        "报告_1.docx",
		"weird\\name?.txt": "name_.txt",
	}
	for input, want := range cases {
		if got := safeAttachmentName(input); got != want {
			t.Fatalf("safeAttachmentName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestConfig_MediaDownloadJSON(t *testing.T) {
	raw := []byte(`{"enabled":true,"type":"pico","token":"t","media_download":{"allowed_hosts":["server.internal"],"max_image_bytes":1024,"max_file_bytes":2048}}`)
	bc := &config.Channel{}
	if err := bc.UnmarshalJSON(raw); err != nil {
		t.Fatalf("UnmarshalJSON: %v", err)
	}
	decoded, err := bc.GetDecoded()
	if err != nil {
		t.Fatalf("GetDecoded: %v", err)
	}
	settings, ok := decoded.(*config.PicoSettings)
	if !ok {
		t.Fatalf("decoded = %T", decoded)
	}
	if len(settings.MediaDownload.AllowedHosts) != 1 || settings.MediaDownload.AllowedHosts[0] != "server.internal" {
		t.Fatalf("allowed hosts = %#v", settings.MediaDownload.AllowedHosts)
	}
	if settings.MediaDownload.MaxImageBytes != 1024 || settings.MediaDownload.MaxFileBytes != 2048 {
		t.Fatalf("limits = %+v", settings.MediaDownload)
	}
}

func TestPrepareInboundMedia_RejectsOversizedDownload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(make([]byte, 1024))
	}))
	defer srv.Close()

	msgBus := bus.NewMessageBus()
	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	cfg.MediaDownload = config.PicoMediaDownloadConfig{
		MaxFileBytes: 512,
		AllowedHosts: []string{"127.0.0.1"},
	}
	ch, err := NewPicoChannel(bc, cfg, msgBus, WithWorkspace(t.TempDir()))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	_, _, err = ch.prepareInboundMedia(context.Background(), map[string]any{
		"attachments": []any{
			map[string]any{"type": "file", "url": srv.URL + "/big.pdf", "name": "big.pdf"},
		},
	})
	if err == nil || inboundMediaErrorCode(err) != "attachment_too_large" {
		t.Fatalf("err = %v, want attachment_too_large", err)
	}
}

func TestHandleMessageSend_TypelessDataURLImageCompatibility(t *testing.T) {
	imageURL := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2ioAAAAASUVORK5CYII="
	msgBus := bus.NewMessageBus()
	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	ch, err := NewPicoChannel(bc, cfg, msgBus, WithWorkspace(t.TempDir()), WithPrivateHostWhitelist([]string{"127.0.0.1"}))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	ch.handleMessageSend(&picoConn{id: "c1", sessionID: "s1"}, PicoMessage{
		Type: TypeMessageSend, ID: "m-typeless", SessionID: "s1",
		Payload: map[string]any{
			PayloadKeyContent: "describe",
			"attachments":     []any{map[string]any{"url": imageURL}},
		},
	})

	select {
	case inbound := <-msgBus.InboundChan():
		if len(inbound.Media) != 1 || inbound.Media[0] != imageURL {
			t.Fatalf("media = %#v, want legacy data URL", inbound.Media)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for legacy data URL image")
	}
}

func TestHandleMessageSend_DownloadsTextLinkImage(t *testing.T) {
	png := testPNGBytes(t)
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	msgBus := bus.NewMessageBus()
	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	ch, err := NewPicoChannel(bc, cfg, msgBus, WithWorkspace(t.TempDir()), WithPrivateHostWhitelist([]string{"127.0.0.1"}))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	content := "describe\n\n[图片1] " + srv.URL + "/image.png?expires=1893456000&token=abc"
	ch.handleMessageSend(&picoConn{id: "c1", sessionID: "s1"}, PicoMessage{
		Type: TypeMessageSend, ID: "m1", SessionID: "s1",
		Payload: map[string]any{PayloadKeyContent: content},
	})

	select {
	case inbound := <-msgBus.InboundChan():
		if strings.Contains(inbound.Content, "http://") || strings.Contains(inbound.Content, "token=") {
			t.Fatalf("text link leaked into model content: %q", inbound.Content)
		}
		if !strings.Contains(inbound.Content, "[图片1]") {
			t.Fatalf("content = %q, want [图片1] placeholder", inbound.Content)
		}
		if len(inbound.Media) != 1 || !strings.HasPrefix(inbound.Media[0], "data:image/png;base64,") {
			t.Fatalf("media = %#v, want png data URL", inbound.Media)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for inbound text-link image")
	}
	if gotQuery != "expires=1893456000&token=abc" {
		t.Fatalf("query = %q, want direct link params passed through", gotQuery)
	}
}

func TestHandleMessageSend_DownloadsTextLinkFile(t *testing.T) {
	pdf := []byte("%PDF-1.4 text-link")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(pdf)
	}))
	defer srv.Close()

	workspace := t.TempDir()
	msgBus := bus.NewMessageBus()
	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	ch, err := NewPicoChannel(bc, cfg, msgBus, WithWorkspace(workspace), WithPrivateHostWhitelist([]string{"127.0.0.1"}))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	content := "[附件1] a.pdf (application/pdf) " + srv.URL + "/a.pdf?expires=1893456000&token=abc"
	ch.handleMessageSend(&picoConn{id: "c1", sessionID: "s1"}, PicoMessage{
		Type: TypeMessageSend, ID: "m1", SessionID: "s1",
		Payload: map[string]any{PayloadKeyContent: content},
	})

	select {
	case inbound := <-msgBus.InboundChan():
		if strings.Contains(inbound.Content, "http://") || strings.Contains(inbound.Content, "token=") {
			t.Fatalf("file link leaked into model content: %q", inbound.Content)
		}
		if !strings.Contains(inbound.Content, "路径:") {
			t.Fatalf("content = %q, want local path suffix", inbound.Content)
		}
		matches, _ := filepath.Glob(filepath.Join(workspace, ".chagent", "attachments", "a.pdf*"))
		if len(matches) == 0 {
			t.Fatalf("file not saved under workspace/.chagent/attachments")
		}
		data, err := os.ReadFile(matches[0])
		if err != nil || string(data) != string(pdf) {
			t.Fatalf("saved file mismatch: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for inbound text-link file")
	}
}

// newMediaGuardTestChannel 构造显式开启私网/域名白名单校验的 pico 渠道，用于验证选择性启用后的 SSRF 基线。
func newMediaGuardTestChannel(t *testing.T, mediaCfg config.PicoMediaDownloadConfig, whitelist []string) *PicoChannel {
	t.Helper()
	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{MediaDownload: mediaCfg}
	cfg.SetToken("test-token")
	ch, err := NewPicoChannel(
		bc, cfg, bus.NewMessageBus(),
		WithWorkspace(t.TempDir()),
		WithPrivateHostWhitelist(whitelist),
		WithPrivateHostGuardEnabled(true),
	)
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()
	return ch
}

// TestPrepareInboundMedia_BlocksLoopbackByDefault 校验未配置白名单时，入站 URL
// 下载默认阻断回环地址，且不会向目标发起请求。
func TestPrepareInboundMedia_BlocksLoopbackByDefault(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(testPNGBytes(t))
	}))
	defer srv.Close()

	ch := newMediaGuardTestChannel(t, config.PicoMediaDownloadConfig{}, nil)
	_, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{
		"media": []any{srv.URL + "/image.png"},
	})
	if err == nil {
		t.Fatal("loopback URL must be blocked by default")
	}
	if got := inboundMediaErrorCode(err); got != "media_download_failed" {
		t.Fatalf("error code = %q, want media_download_failed", got)
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked URL must not be requested, hits=%d", hits.Load())
	}
}

// TestPrepareInboundMedia_BlocksLocalhostIPv6AndMetadata 覆盖 localhost、
// IPv6 回环、私网与云元数据地址。
func TestPrepareInboundMedia_BlocksLocalhostIPv6AndMetadata(t *testing.T) {
	ch := newMediaGuardTestChannel(t, config.PicoMediaDownloadConfig{}, nil)
	for _, rawURL := range []string{
		"http://localhost:1/image.png",
		"http://[::1]:1/image.png",
		"http://10.0.0.1/image.png",
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
	} {
		_, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{
			"media": []any{rawURL},
		})
		if err == nil {
			t.Fatalf("%s must be blocked", rawURL)
		}
		if got := inboundMediaErrorCode(err); got != "media_download_failed" {
			t.Fatalf("%s error code = %q, want media_download_failed", rawURL, got)
		}
	}
}

// TestPrepareInboundMedia_BlocksRedirectToPrivateTarget 校验首跳被白名单放行时，
// 重定向到云元数据地址仍会被阻断。
func TestPrepareInboundMedia_BlocksRedirectToPrivateTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()

	ch := newMediaGuardTestChannel(t,
		config.PicoMediaDownloadConfig{AllowedHosts: []string{"127.0.0.1"}}, nil)
	_, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{
		"media": []any{srv.URL + "/image.png"},
	})
	if err == nil {
		t.Fatal("redirect to metadata must be blocked")
	}
	if got := inboundMediaErrorCode(err); got != "media_download_failed" {
		t.Fatalf("error code = %q, want media_download_failed", got)
	}
}

// TestPrepareInboundMedia_AllowsWhitelistedLoopback 确认显式白名单仍可用于
// 本机/内网合法下载（与 web_fetch 私网白名单语义一致）。
func TestPrepareInboundMedia_AllowsWhitelistedLoopback(t *testing.T) {
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	ch := newMediaGuardTestChannel(t, config.PicoMediaDownloadConfig{}, []string{"127.0.0.1"})
	media, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{
		"media": []any{srv.URL + "/image.png"},
	})
	if err != nil {
		t.Fatalf("whitelisted loopback must succeed: %v", err)
	}
	if len(media) != 1 || !strings.HasPrefix(media[0], "data:image/png;base64,") {
		t.Fatalf("media = %#v, want png data URL", media)
	}
}

// TestPrepareInboundMedia_DefaultAllowsLoopbackWithoutWhitelist 验证默认关闭私网/域名白名单校验后，
// 未配置白名单也可下载回环/内网地址（允许任意 http/https 目标通过，不拦截）。
func TestPrepareInboundMedia_DefaultAllowsLoopbackWithoutWhitelist(t *testing.T) {
	var hits atomic.Int64
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	ch, err := NewPicoChannel(bc, cfg, bus.NewMessageBus(), WithWorkspace(t.TempDir()))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	media, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{
		"media": []any{srv.URL + "/image.png"},
	})
	if err != nil {
		t.Fatalf("默认关闭校验后回环图片应可下载: %v", err)
	}
	if hits.Load() == 0 {
		t.Fatal("应实际向回环目标发起下载请求")
	}
	if len(media) != 1 || !strings.HasPrefix(media[0], "data:image/png;base64,") {
		t.Fatalf("media = %#v, want png data URL", media)
	}
}

// TestPrepareInboundTextLinks_DefaultAllowsLoopbackWithoutWhitelist 验证 Pico 正文附件直链下载
// 默认不拦截内网/回环地址，直接放行任意 http/https 链接。
func TestPrepareInboundTextLinks_DefaultAllowsLoopbackWithoutWhitelist(t *testing.T) {
	var hits atomic.Int64
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	ch, err := NewPicoChannel(bc, cfg, bus.NewMessageBus(), WithWorkspace(t.TempDir()))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	content := "[图片1] " + srv.URL + "/image.png"
	_, media, err := ch.prepareInboundTextLinks(context.Background(), content)
	if err != nil {
		t.Fatalf("默认关闭校验后正文图片直链应可下载: %v", err)
	}
	if hits.Load() == 0 {
		t.Fatal("应实际向回环目标发起下载请求")
	}
	if len(media) != 1 || !strings.HasPrefix(media[0], "data:image/png;base64,") {
		t.Fatalf("media = %#v, want png data URL", media)
	}
}

// TestPrepareInboundMedia_DefaultAllowsGIFAndBMP 验证默认放行时 GIF/BMP 图片链接也能下载并通过格式校验，
// 不再因仅允许 jpeg/png/webp 而拦截。
func TestPrepareInboundMedia_DefaultAllowsGIFAndBMP(t *testing.T) {
	gifBytes := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	bmpBytes := append([]byte("BM"), make([]byte, 54)...)
	mux := http.NewServeMux()
	mux.HandleFunc("/anim.gif", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/gif")
		_, _ = w.Write(gifBytes)
	})
	mux.HandleFunc("/pic.bmp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/bmp")
		_, _ = w.Write(bmpBytes)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	ch, err := NewPicoChannel(bc, cfg, bus.NewMessageBus(), WithWorkspace(t.TempDir()))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	media, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{
		"media": []any{srv.URL + "/anim.gif", srv.URL + "/pic.bmp"},
	})
	if err != nil {
		t.Fatalf("默认放行时 GIF/BMP 图片应可下载: %v", err)
	}
	if len(media) != 2 ||
		!strings.HasPrefix(media[0], "data:image/gif;base64,") ||
		!strings.HasPrefix(media[1], "data:image/bmp;base64,") {
		t.Fatalf("media = %#v, want gif/bmp data URLs", media)
	}
}

// TestPrepareInboundMedia_DefaultAllowsPrivateRedirect 验证默认关闭校验后，回环首跳重定向到内网/回环仍放行。
func TestPrepareInboundMedia_DefaultAllowsPrivateRedirect(t *testing.T) {
	var targetHits atomic.Int64
	png := testPNGBytes(t)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/image.png", http.StatusFound)
	}))
	defer redirector.Close()

	bc := &config.Channel{Type: config.ChannelPico, Enabled: true}
	cfg := &config.PicoSettings{}
	cfg.SetToken("test-token")
	ch, err := NewPicoChannel(bc, cfg, bus.NewMessageBus(), WithWorkspace(t.TempDir()))
	if err != nil {
		t.Fatalf("NewPicoChannel: %v", err)
	}
	ch.ctx = context.Background()

	media, _, err := ch.prepareInboundMedia(context.Background(), map[string]any{
		"media": []any{redirector.URL + "/redirect.png"},
	})
	if err != nil {
		t.Fatalf("默认放行时重定向到回环目标应通过: %v", err)
	}
	if targetHits.Load() == 0 || len(media) != 1 || !strings.HasPrefix(media[0], "data:image/png;base64,") {
		t.Fatalf("重定向下载结果异常: hits=%d media=%#v", targetHits.Load(), media)
	}
}
