package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
)

func newTestClient(t *testing.T, h http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	c := New(config.Endpoint{
		BaseURL: ts.URL,
		APIKey:  "key",
		Model:   "test-model",
		Timeout: config.Duration(5 * time.Second),
	}, nil)
	return c, ts
}

func TestCompleteText(t *testing.T) {
	var gotAuth, gotModel string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var req apiRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotModel = req.Model
		_, _ = w.Write([]byte(`{"model":"test-model","choices":[{"message":{"content":"你好"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	})
	resp, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "你好" || resp.Usage.TotalTokens != 5 {
		t.Fatalf("resp = %#v", resp)
	}
	if gotAuth != "Bearer key" || gotModel != "test-model" {
		t.Fatalf("auth=%q model=%q", gotAuth, gotModel)
	}
}

func TestCompleteToolCallsAndVisionParts(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		msgs := raw["messages"].([]any)
		content := msgs[0].(map[string]any)["content"].([]any)
		if len(content) != 2 || content[1].(map[string]any)["type"] != "image_url" {
			t.Errorf("vision content = %#v", content)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"do","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
	})
	resp, err := c.Complete(context.Background(), Request{Messages: []Message{
		UserWithImages("look", []string{"data:image/jpeg;base64,AA=="}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "do" || resp.Content != "" {
		t.Fatalf("resp = %#v", resp)
	}
}

func TestCompleteNormalizesNilMessageContent(t *testing.T) {
	var got []map[string]any
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		got = body.Messages
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	})
	_, err := c.Complete(context.Background(), Request{Messages: []Message{
		UserText("hi"),
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Type: "function"}}},
		ToolResult("c1", "done"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("messages = %#v", got)
	}
	for i, msg := range got {
		content, ok := msg["content"]
		if !ok {
			t.Fatalf("message %d content missing: %#v", i, msg)
		}
		if content == nil {
			t.Fatalf("message %d content is nil: %#v", i, msg)
		}
	}
	if got[1]["content"] != "" {
		t.Fatalf("assistant tool-call content = %#v", got[1]["content"])
	}
}

func TestRetryOnServerError(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, `{"error":{"message":"boom"}}`, http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	})
	resp, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "ok" || calls.Load() != 2 {
		t.Fatalf("resp=%#v calls=%d", resp, calls.Load())
	}
}

func TestNoRetryOnUnauthorized(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":{"message":"bad key"}}`, http.StatusUnauthorized)
	})
	_, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("hi")}})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}
}

func TestReasoningContentRoundTrip(t *testing.T) {
	var sawReasoning bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, m := range body.Messages {
			if m.Role == "assistant" && m.ReasoningContent != "" {
				sawReasoning = true
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok","reasoning_content":"先想一想"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	c := New(config.Endpoint{BaseURL: srv.URL, Model: "m", Timeout: config.Duration(5 * time.Second)}, nil)
	resp, err := c.Complete(context.Background(), Request{Messages: []Message{
		UserText("hi"),
		{Role: "assistant", ReasoningContent: "上一轮的思考", ToolCalls: []ToolCall{{ID: "c1"}}},
		ToolResult("c1", "done"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.ReasoningContent != "先想一想" {
		t.Fatalf("reasoning = %q", resp.ReasoningContent)
	}
	if !sawReasoning {
		t.Fatal("reasoning_content was not echoed to the provider")
	}
}

func TestRequestCarriesOnlyContext(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	c := New(config.Endpoint{BaseURL: srv.URL, Model: "m", Timeout: config.Duration(5 * time.Second)}, nil)
	if _, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("hi")}}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"max_tokens", "max_completion_tokens", "temperature", "top_p", "tool_choice"} {
		if _, ok := body[key]; ok {
			t.Fatalf("request must not carry %q: %#v", key, body)
		}
	}
	if body["model"] != "m" {
		t.Fatalf("model = %v", body["model"])
	}
	if _, ok := body["messages"]; !ok {
		t.Fatalf("messages missing: %#v", body)
	}
}
