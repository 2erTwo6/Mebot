package reply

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
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
	"github.com/2erTwo6/mebot/internal/websearch"
)

func TestGroupWebSearchToolLoop(t *testing.T) {
	var calls int32
	var tavilyCalls int32
	tavily := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&tavilyCalls, 1)
		var body struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"results":[{"title":"今日新闻","url":"https://news.test/1","content":"最新资料内容"}]}`))
	}))
	defer tavily.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools    []struct{ Function struct{ Name string } } `json:"tools"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			hasSearch := false
			for _, tool := range body.Tools {
				if tool.Function.Name == "web_search" {
					hasSearch = true
				}
			}
			if !hasSearch {
				t.Errorf("first request missing web_search tool: %#v", body.Tools)
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"今日新闻\"}"}}]},"finish_reason":"tool_calls"}]}`))
			return
		}
		var sawToolResult bool
		for _, m := range body.Messages {
			if m.Role == "tool" {
				if s, ok := m.Content.(string); ok && strings.Contains(s, "最新资料内容") {
					sawToolResult = true
				}
			}
		}
		if !sawToolResult {
			t.Errorf("second request missing tool result: %#v", body.Messages)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"查到一条：最新资料"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			Reply:   config.ReplyConfig{Cooldown: 0},
			Context: config.ContextConfig{MaxMessages: 100},
		},
		LLM:   config.LLMConfig{Group: config.Endpoint{SupportsVision: false}},
		Image: config.ImageConfig{Caption: config.CaptionConfig{MaxImagesPerRequest: 6}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "m", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, client, sender, nil)
	defer engine.Close()
	engine.SetWebSearch(websearch.New(config.WebSearchConfig{
		Enabled: true, Provider: "tavily", APIKey: "k", BaseURL: tavily.URL,
		Timeout: config.Duration(5 * time.Second), MaxResults: 3, SearchDepth: "basic",
	}, nil))
	engine.Start(ctx)

	s, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	pm := int64(100)
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderName: "小明",
		PlatformMessageID: &pm,
		Parts:             []model.Part{{Type: model.PartAt, QQ: 999}, {Type: model.PartText, Text: " 今天有什么新闻"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	engine.Submit(model.Trigger{
		SessionID: s.ID, Reason: model.TriggerMention, TriggerMessageID: 100,
		SenderID: 42, SenderName: "小明", GroupName: "g", SelfID: 999, At: time.Now(),
	}, 1, "g")

	select {
	case segments := <-sender.ch:
		var text strings.Builder
		for _, segment := range segments {
			if segment.Type == "text" {
				if v, ok := segment.Data["text"].(string); ok {
					text.WriteString(v)
				}
			}
		}
		if !strings.Contains(text.String(), "最新资料") {
			t.Fatalf("reply = %q", text.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("group reply was not sent")
	}
	if got := atomic.LoadInt32(&tavilyCalls); got == 0 {
		t.Fatal("Tavily was not called")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		max, _ := st.MaxMessageID(ctx, s.ID)
		msgs, _ := st.ListMessagesUpTo(ctx, s.ID, max, 10)
		for _, m := range msgs {
			if m.Role == "assistant" && strings.Contains(m.PlainText(), "最新资料") {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("group reply was not stored")
}
