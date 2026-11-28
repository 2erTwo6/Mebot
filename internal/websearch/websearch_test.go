package websearch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
)

func testClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	cfg := config.WebSearchConfig{
		Enabled:     true,
		Provider:    "tavily",
		APIKey:      "test-key",
		BaseURL:     srv.URL,
		Timeout:     config.Duration(5 * time.Second),
		MaxResults:  5,
		SearchDepth: "basic",
	}
	t.Cleanup(srv.Close)
	return New(cfg, nil), srv
}

func TestSearchAndExtract(t *testing.T) {
	var searchBody map[string]any
	var extractBody map[string]any
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("authorization = %q", got)
		}
		switch r.URL.Path {
		case "/search":
			_ = json.NewDecoder(r.Body).Decode(&searchBody)
			_, _ = w.Write([]byte(`{"results":[
				{"title":"Go 1.28","url":"https://go.dev/blog/go1.28","content":"Go 1.28 released","published_date":"2026-11-01"},
				{"title":"Release notes","url":"https://go.dev/doc","content":"notes"}
			]}`))
		case "/extract":
			_ = json.NewDecoder(r.Body).Decode(&extractBody)
			_, _ = w.Write([]byte(`{"results":[{"url":"https://example.com","raw_content":"page body"}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	results, err := client.Search(context.Background(), "Go 1.28", SearchOptions{
		MaxResults: 2, Topic: "news", Days: 2, TimeRange: "week",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].Title != "Go 1.28" || !strings.Contains(results[0].Snippet, "released") {
		t.Fatalf("results = %#v", results)
	}
	if searchBody["query"] != "Go 1.28" || searchBody["max_results"] != float64(2) ||
		searchBody["topic"] != "news" || searchBody["days"] != float64(2) {
		t.Fatalf("search body = %#v", searchBody)
	}
	if searchBody["time_range"] != "week" {
		t.Fatalf("time_range = %#v", searchBody["time_range"])
	}

	content, err := client.Extract(context.Background(), "https://example.com", "advanced")
	if err != nil || content != "page body" {
		t.Fatalf("content = %q err=%v", content, err)
	}
	urls, _ := extractBody["urls"].([]any)
	if len(urls) != 1 || urls[0] != "https://example.com" || extractBody["extract_depth"] != "advanced" {
		t.Fatalf("extract body = %#v", extractBody)
	}
}

func TestSearchErrorAndEmpty(t *testing.T) {
	client, srv := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"detail":{"error":"quota exceeded"}}`))
	})
	if _, err := client.Search(context.Background(), "x", SearchOptions{}); err == nil ||
		!strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "quota exceeded") {
		t.Fatalf("error = %v", err)
	}
	srv.Close()

	client, _ = testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	})
	if _, err := client.Search(context.Background(), "x", SearchOptions{}); err != ErrNoResults {
		t.Fatalf("empty search error = %v", err)
	}
}

func TestToolsExecute(t *testing.T) {
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":"T","url":"https://e.test/a","content":"S"}]}`))
	})
	names := map[string]bool{}
	for _, tool := range Tools() {
		names[tool.Function.Name] = true
	}
	if !names["web_search"] || !names["web_extract"] {
		t.Fatalf("tools = %#v", names)
	}
	out, err := client.Execute(context.Background(), "web_search",
		json.RawMessage(`{"query":"test","max_results":1}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"T", "https://e.test/a", "摘要", "互联网"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output %q missing %q", out, want)
		}
	}
	if _, err := client.Execute(context.Background(), "web_extract",
		json.RawMessage(`{"url":"file:///etc/passwd"}`)); err == nil {
		t.Fatal("expected invalid url error")
	}
	if _, err := client.Execute(context.Background(), "web_search",
		json.RawMessage(`{"query":""}`)); err == nil {
		t.Fatal("expected empty query error")
	}
}

func TestMissingKey(t *testing.T) {
	cfg := config.WebSearchConfig{Enabled: true, Provider: "tavily", BaseURL: "http://127.0.0.1:1"}
	client := New(cfg, nil)
	if _, err := client.Search(context.Background(), "x", SearchOptions{}); err == nil ||
		!strings.Contains(err.Error(), "API key") {
		t.Fatalf("error = %v", err)
	}
}
