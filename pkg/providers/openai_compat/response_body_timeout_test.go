package openai_compat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const validChatResponse = `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`

func TestProviderChat_ResponseBodyIdleTimeoutAfterFirstByte(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		_, _ = w.Write([]byte(`{"message":{"content":"late"},"finish_reason":"stop"}]}`))
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	p := NewProvider("key", server.URL, "",
		WithRequestTimeout(5*time.Second),
		WithResponseBodyIdleTimeout(100*time.Millisecond),
	)

	start := time.Now()
	_, err := p.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, "test-model", nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected idle timeout error, got nil")
	}
	if !errors.Is(err, errResponseBodyIdleTimeout) {
		t.Fatalf("error = %v, want errors.Is(err, errResponseBodyIdleTimeout)", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "idle timeout") {
		t.Fatalf("error = %v, want idle timeout text", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("elapsed = %s, want < 1s", elapsed)
	}
}

func TestProviderChat_ResponseBodyIdleTimeoutDoesNotFireBeforeFirstByte(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(validChatResponse))
	}))
	defer server.Close()

	p := NewProvider("key", server.URL, "",
		WithRequestTimeout(5*time.Second),
		WithResponseBodyIdleTimeout(100*time.Millisecond),
	)

	start := time.Now()
	resp, err := p.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, "test-model", nil)
	elapsed := time.Since(start)

	if err != nil {
		t.Fatalf("Chat() error = %v, want nil (idle timeout must not apply before first byte)", err)
	}
	if resp == nil || strings.TrimSpace(resp.Content) != "ok" {
		t.Fatalf("resp = %#v, want content ok", resp)
	}
	if elapsed < 300*time.Millisecond {
		t.Fatalf("elapsed = %s, want >= 300ms", elapsed)
	}
}

func TestProviderChat_ResponseBodyIdleTimeoutNormalResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(validChatResponse))
	}))
	defer server.Close()

	p := NewProvider("key", server.URL, "",
		WithRequestTimeout(5*time.Second),
		WithResponseBodyIdleTimeout(100*time.Millisecond),
	)

	resp, err := p.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, "test-model", nil)
	if err != nil {
		t.Fatalf("Chat() error = %v, want nil", err)
	}
	if resp == nil || strings.TrimSpace(resp.Content) != "ok" {
		t.Fatalf("resp = %#v, want content ok", resp)
	}
}

func TestResponseBodyIdleTimeoutBody_ZeroTimeoutPassesThrough(t *testing.T) {
	body := &stubReadCloser{reader: strings.NewReader("data")}
	got := newResponseBodyIdleTimeoutBody(body, 0, nil)
	if got != body {
		t.Fatal("zero timeout should return original body")
	}
}

type stubReadCloser struct {
	reader *strings.Reader
}

func (s *stubReadCloser) Read(p []byte) (int, error) { return s.reader.Read(p) }
func (s *stubReadCloser) Close() error               { return nil }
