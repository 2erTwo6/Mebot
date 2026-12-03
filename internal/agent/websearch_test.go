package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/websearch"
)

func TestWorkerWebToolsOnlyWhenConfigured(t *testing.T) {
	m := New(nil, &config.Config{}, nil, nil, nil, nil)
	tools, _ := m.workerTools(&taskRun{task: &model.Task{ID: "t"}})
	if names := workerToolNames(tools); names["web_search"] {
		t.Fatal("web_search should be absent before configuration")
	}
	if strings.Contains(m.workerBriefing(t.TempDir(), "t"), "web_search") {
		t.Fatal("worker system should not mention web_search before configuration")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":"最新资料","url":"https://example.test/a","content":"摘要内容"}]}`))
	}))
	defer srv.Close()
	search := websearch.New(config.WebSearchConfig{
		Enabled: true, Provider: "tavily", APIKey: "k", BaseURL: srv.URL,
		Timeout: config.Duration(5 * time.Second), MaxResults: 3, SearchDepth: "basic",
	}, nil)
	m.SetWebSearch(search)

	tools, _ = m.workerTools(&taskRun{task: &model.Task{ID: "t"}})
	names := workerToolNames(tools)
	if !names["web_search"] || !names["web_extract"] {
		t.Fatalf("worker tools = %#v", names)
	}
	if !strings.Contains(m.workerBriefing(t.TempDir(), "t"), "web_search") {
		t.Fatal("worker system should mention web_search")
	}
	out, _, err := m.execWorkerTool(context.Background(), &taskRun{task: &model.Task{ID: "t"}},
		nil, llm.ToolCall{Function: llm.CallFunc{
			Name: "web_search", Arguments: `{"query":"最新资料","max_results":1}`,
		}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "最新资料") || !strings.Contains(out, "https://example.test/a") {
		t.Fatalf("tool output = %q", out)
	}

	// The frontdesk must not get search tools; it can only dispatch workers.
	for _, tool := range m.frontdeskTools(nil) {
		switch tool.Function.Name {
		case "web_search", "web_extract":
			t.Fatalf("frontdesk must not expose %s", tool.Function.Name)
		}
	}
}

func workerToolNames(tools []llm.Tool) map[string]bool {
	out := make(map[string]bool, len(tools))
	for _, tool := range tools {
		out[tool.Function.Name] = true
	}
	return out
}
