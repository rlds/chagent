package fstools

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rlds/chagent/pkg/media"
)

func loadImageTestPNG(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+X2ioAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatalf("decode png: %v", err)
	}
	return data
}

// TestLoadImage_ParametersSupportURL 校验工具名/数量不变，仅新增 url 参数与 anyOf。
func TestLoadImage_ParametersSupportURL(t *testing.T) {
	tool := NewLoadImageTool("/tmp", false, 0, nil)
	params := tool.Parameters()
	props, _ := params["properties"].(map[string]any)
	if _, ok := props["path"]; !ok {
		t.Fatal("path property must remain")
	}
	urlProp, ok := props["url"].(map[string]any)
	if !ok || urlProp["type"] != "string" {
		t.Fatalf("url property missing/wrong: %#v", props["url"])
	}
	if _, ok := params["required"]; ok {
		t.Fatal("required must be replaced by anyOf")
	}
	anyOf, ok := params["anyOf"].([]any)
	if !ok || len(anyOf) != 2 {
		t.Fatalf("anyOf = %#v, want path/url alternatives", params["anyOf"])
	}
	if tool.Name() != "load_image" {
		t.Fatalf("tool name = %q", tool.Name())
	}
}

func TestLoadImage_URLSuccess(t *testing.T) {
	png := loadImageTestPNG(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	tool.SetPrivateHostWhitelist([]string{"127.0.0.1"})
	ctx := WithToolContext(context.Background(), "pico", "chat-url")

	result := tool.Execute(ctx, map[string]any{"url": srv.URL + "/photo.png"})
	if result.IsError {
		t.Fatalf("url load failed: %s", result.ForLLM)
	}
	if len(result.Media) != 1 || !strings.HasPrefix(result.Media[0], "media://") {
		t.Fatalf("media = %#v", result.Media)
	}
	path, meta, err := store.ResolveWithMeta(result.Media[0])
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if meta.ContentType != "image/png" {
		t.Fatalf("content type = %q", meta.ContentType)
	}
	if meta.Filename != "photo.png" {
		t.Fatalf("filename = %q", meta.Filename)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read downloaded image: %v", err)
	}
	if string(data) != string(png) {
		t.Fatal("downloaded bytes mismatch")
	}
	if !strings.Contains(result.ForLLM, "[image: photo]") {
		t.Fatalf("ForLLM = %q", result.ForLLM)
	}

	// 临时文件由 MediaStore 管理：scope 释放后应被删除。
	if err := store.ReleaseAll("tool:load_image:pico:chat-url"); err != nil {
		t.Fatalf("ReleaseAll: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temp image should be removed on cleanup, err=%v", err)
	}
}

func TestLoadImage_URLDownloadFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer srv.Close()

	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	tool.SetPrivateHostWhitelist([]string{"127.0.0.1"})
	ctx := WithToolContext(context.Background(), "pico", "chat-url")

	result := tool.Execute(ctx, map[string]any{"url": srv.URL + "/a.png"})
	if !result.IsError || !strings.Contains(result.ForLLM, "下载图片失败") {
		t.Fatalf("expected download error, got %q", result.ForLLM)
	}
}

func TestLoadImage_URLRejectsNonImage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write([]byte("%PDF-1.4"))
	}))
	defer srv.Close()

	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	tool.SetPrivateHostWhitelist([]string{"127.0.0.1"})
	ctx := WithToolContext(context.Background(), "pico", "chat-url")

	result := tool.Execute(ctx, map[string]any{"url": srv.URL + "/a.pdf"})
	if !result.IsError || !strings.Contains(result.ForLLM, "不是图片") {
		t.Fatalf("non-image URL must fail, got %q", result.ForLLM)
	}
}

// TestLoadImage_URLPassesThroughExpiresToken 校验通用直链的查询参数原样透传，
// 不做签名/受众解析。
func TestLoadImage_URLPassesThroughExpiresToken(t *testing.T) {
	png := loadImageTestPNG(t)
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	tool.SetPrivateHostWhitelist([]string{"127.0.0.1"})
	ctx := WithToolContext(context.Background(), "pico", "chat-url")
	result := tool.Execute(ctx, map[string]any{
		"url": srv.URL + "/photo.png?expires=1893456000&token=abc123",
	})
	if result.IsError {
		t.Fatalf("url load failed: %s", result.ForLLM)
	}
	if gotQuery != "expires=1893456000&token=abc123" {
		t.Fatalf("query = %q, want passthrough", gotQuery)
	}
}

func TestLoadImage_MissingPathAndURL(t *testing.T) {
	tool := NewLoadImageTool("/tmp", false, 0, nil)
	ctx := WithToolContext(context.Background(), "test", "chat1")
	result := tool.Execute(ctx, map[string]any{})
	if !result.IsError || !strings.Contains(result.ForLLM, "path 或 url") {
		t.Fatalf("expected path/url required error, got %q", result.ForLLM)
	}
}

// TestLoadImage_URLBlocksPrivateTargetWithoutWhitelist 校验 load_image 的 URL
// 下载默认阻断回环地址（与 web_fetch 相同的 SSRF 基线），且不会发起请求。
func TestLoadImage_URLBlocksPrivateTargetWithoutWhitelist(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(loadImageTestPNG(t))
	}))
	defer srv.Close()

	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	tool.SetPrivateHostGuardEnabled(true)
	ctx := WithToolContext(context.Background(), "pico", "chat-url")

	result := tool.Execute(ctx, map[string]any{"url": srv.URL + "/photo.png"})
	if !result.IsError || !strings.Contains(result.ForLLM, "下载图片失败") {
		t.Fatalf("private URL must be blocked, got %q", result.ForLLM)
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked URL must not be requested, hits=%d", hits.Load())
	}
}

// TestLoadImage_URLBlocksLocalhostIPv6AndMetadata 覆盖 localhost/IPv6 回环/云元数据。
func TestLoadImage_URLBlocksLocalhostIPv6AndMetadata(t *testing.T) {
	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	tool.SetPrivateHostGuardEnabled(true)
	ctx := WithToolContext(context.Background(), "pico", "chat-url")

	for _, rawURL := range []string{
		"http://localhost:1/photo.png",
		"http://[::1]:1/photo.png",
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
		"http://10.0.0.1/photo.png",
	} {
		result := tool.Execute(ctx, map[string]any{"url": rawURL})
		if !result.IsError || !strings.Contains(result.ForLLM, "下载图片失败") {
			t.Fatalf("%s must be blocked, got %q", rawURL, result.ForLLM)
		}
	}
}

// TestLoadImage_URLBlocksRedirectToPrivateTarget 校验重定向后的私网目标同样被阻断。
func TestLoadImage_URLBlocksRedirectToPrivateTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()

	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	tool.SetPrivateHostGuardEnabled(true)
	// 只放行首跳的 127.0.0.1，重定向目标 169.254.169.254 仍应被阻断。
	tool.SetPrivateHostWhitelist([]string{"127.0.0.1"})
	ctx := WithToolContext(context.Background(), "pico", "chat-url")

	result := tool.Execute(ctx, map[string]any{"url": srv.URL + "/redirect.png"})
	if !result.IsError || !strings.Contains(result.ForLLM, "下载图片失败") {
		t.Fatalf("redirect to metadata must be blocked, got %q", result.ForLLM)
	}
}

// TestLoadImage_URLDefaultAllowsLoopbackWithoutWhitelist 验证默认关闭私网/域名白名单校验后，
// load_image 下载回环/内网图片不拦截，允许任意 http/https 目标通过。
func TestLoadImage_URLDefaultAllowsLoopbackWithoutWhitelist(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(loadImageTestPNG(t))
	}))
	defer srv.Close()

	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	ctx := WithToolContext(context.Background(), "pico", "chat-url")

	result := tool.Execute(ctx, map[string]any{"url": srv.URL + "/photo.png"})
	if result.IsError {
		t.Fatalf("默认关闭校验后应允许下载回环图片，got %q", result.ForLLM)
	}
	if hits.Load() == 0 {
		t.Fatal("应实际向回环目标发起下载请求")
	}
}

// TestLoadImage_URLDefaultAllowsPrivateRedirect 验证默认关闭校验后，回环地址重定向到另一回环目标仍放行。
func TestLoadImage_URLDefaultAllowsPrivateRedirect(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(loadImageTestPNG(t))
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/photo.png", http.StatusFound)
	}))
	defer redirector.Close()

	store := media.NewFileMediaStore()
	tool := NewLoadImageTool(t.TempDir(), false, 0, store)
	ctx := WithToolContext(context.Background(), "pico", "chat-url")
	result := tool.Execute(ctx, map[string]any{"url": redirector.URL + "/redirect.png"})
	if result.IsError {
		t.Fatalf("默认关闭校验后重定向到回环目标应放行，got %q", result.ForLLM)
	}
	if targetHits.Load() == 0 {
		t.Fatal("应实际请求重定向后的目标地址")
	}
}
