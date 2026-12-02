package integrationtools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rlds/chagent/pkg/config"
)

func TestWebSearchToolOptionsFromGenericConfig(t *testing.T) {
	cfg := &config.Config{}
	cfg.Tools.WebSearch = config.WebSearchConfig{
		Mode:       "api",
		APIBase:    "https://search.example.com/api",
		MaxResults: 7,
	}
	cfg.Tools.WebSearch.Enabled = true
	opts := WebSearchToolOptionsFromConfig(cfg)
	if opts.Provider != "custom" || !opts.CustomEnabled || opts.CustomAPIBase != "https://search.example.com/api" || opts.CustomMaxResults != 7 {
		t.Fatalf("unexpected custom options: %+v", opts)
	}

	cfg.Tools.WebSearch.Mode = ""
	opts = WebSearchToolOptionsFromConfig(cfg)
	if opts.Provider != "sogou" || !opts.SogouEnabled {
		t.Fatalf("builtin mode should use sogou, got %+v", opts)
	}
}

func TestGenericAPISearchProvider(t *testing.T) {
	var gotAuth, gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.Query().Get("q")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{{"title": "Example", "url": "https://example.com", "snippet": "hello"}},
		})
	}))
	defer server.Close()
	provider := &GenericAPISearchProvider{apiBase: server.URL, apiKey: "sk-test", client: server.Client()}
	out, err := provider.Search(context.Background(), "chess", 5, "")
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if gotAuth != "Bearer sk-test" || gotQuery != "chess" {
		t.Fatalf("request auth=%q query=%q", gotAuth, gotQuery)
	}
	if !strings.Contains(out, "Example") || !strings.Contains(out, "https://example.com") {
		t.Fatalf("unexpected output: %s", out)
	}
}
