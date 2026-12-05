package reply

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

func proactiveTestEngine(now *time.Time, random float64) *Engine {
	cfg := &config.Config{}
	engine := New(nil, cfg, nil, nil, nil)
	engine.nowTime = func() time.Time { return *now }
	engine.randomFloat = func() float64 { return random }
	return engine
}

func TestProactiveReasonScenarioWindow(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	engine := proactiveTestEngine(&now, 0.999)
	engine.cfg.Groups.Proactive = config.ProactiveConfig{
		Scenario: config.ScenarioConfig{Enabled: true, Window: config.Duration(3 * time.Minute)},
	}
	if reason := engine.ProactiveReason(7); reason != "" {
		t.Fatalf("reason before bot spoke = %q", reason)
	}
	engine.MarkBotSpoke(7)
	if reason := engine.ProactiveReason(7); reason != model.TriggerScenario {
		t.Fatalf("reason inside window = %q", reason)
	}
	// Another group is unaffected.
	if reason := engine.ProactiveReason(8); reason != "" {
		t.Fatalf("other group reason = %q", reason)
	}
	now = now.Add(3 * time.Minute)
	if reason := engine.ProactiveReason(7); reason != model.TriggerScenario {
		t.Fatalf("reason at window boundary = %q", reason)
	}
	now = now.Add(time.Second)
	if reason := engine.ProactiveReason(7); reason != "" {
		t.Fatalf("reason after window = %q", reason)
	}
}

func TestProactiveReasonProbability(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	engine := proactiveTestEngine(&now, 0)
	engine.cfg.Groups.Proactive = config.ProactiveConfig{
		Probability: config.ProbabilityConfig{Enabled: true, Threshold: 0.005},
	}
	if reason := engine.ProactiveReason(7); reason != model.TriggerProbability {
		t.Fatalf("low roll reason = %q", reason)
	}
	if reason := engine.ProactiveReason(0); reason != "" {
		t.Fatalf("zero group reason = %q", reason)
	}
	engine.randomFloat = func() float64 { return 0.5 }
	if reason := engine.ProactiveReason(7); reason != "" {
		t.Fatalf("high roll reason = %q", reason)
	}
	engine.cfg.Groups.Proactive.Probability.Enabled = false
	engine.randomFloat = func() float64 { return 0 }
	if reason := engine.ProactiveReason(7); reason != "" {
		t.Fatalf("disabled probability reason = %q", reason)
	}
}

func TestProactiveReasonScenarioWinsOverProbability(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	engine := proactiveTestEngine(&now, 0)
	engine.cfg.Groups.Proactive = config.ProactiveConfig{
		Probability: config.ProbabilityConfig{Enabled: true, Threshold: 100},
		Scenario:    config.ScenarioConfig{Enabled: true, Window: config.Duration(3 * time.Minute)},
	}
	engine.MarkBotSpoke(7)
	if reason := engine.ProactiveReason(7); reason != model.TriggerScenario {
		t.Fatalf("reason = %q, want scenario", reason)
	}
}

func TestGroupWorkerQueueDoesNotDropRequests(t *testing.T) {
	w := &groupWorker{wake: make(chan struct{}, 1)}
	const total = 5000
	for i := 0; i < total; i++ {
		w.enqueue(request{trigger: &model.Trigger{SessionID: "s"}})
	}
	reqs := w.takeAll()
	if len(reqs) != total {
		t.Fatalf("queued requests = %d, want %d", len(reqs), total)
	}
	if got := w.takeAll(); got != nil {
		t.Fatalf("queue not empty after drain: %d", len(got))
	}
}

func TestGroupSendRefreshesScenarioWindowButNoneDoesNot(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	engine := proactiveTestEngine(&now, 0.999)
	engine.cfg.BotName = "Mebot"
	engine.cfg.Groups.Proactive = config.ProactiveConfig{
		Scenario: config.ScenarioConfig{Enabled: true, Window: config.Duration(3 * time.Minute)},
	}
	engine.store = st
	sender := &fakeSender{ch: make(chan []onebot.Segment, 2)}
	engine.api = sender
	engine.Start(ctx)
	defer engine.Close()
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 1}

	engine.MarkBotSpoke(1)
	now = now.Add(4 * time.Minute)
	if reason := engine.ProactiveReason(1); reason != "" {
		t.Fatalf("expired window reason = %q", reason)
	}
	if !w.send("接一句", &model.Trigger{}, false, "") {
		t.Fatal("send failed")
	}
	if reason := engine.ProactiveReason(1); reason != model.TriggerScenario {
		t.Fatalf("window not refreshed by send: %q", reason)
	}

	now = now.Add(4 * time.Minute)
	if !w.send(model.NoneReply, &model.Trigger{}, false, "") {
		t.Fatal("none send failed")
	}
	if reason := engine.ProactiveReason(1); reason != "" {
		t.Fatalf("none reply refreshed window: %q", reason)
	}
}

func TestScenarioNoneReplyIsPersisted(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	bodies := make(chan string, 4)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- string(body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"<NONE>"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			Reply: config.ReplyConfig{Cooldown: 0},
			Proactive: config.ProactiveConfig{
				Scenario: config.ScenarioConfig{Enabled: true, Window: config.Duration(3 * time.Minute)},
			},
		},
		LLM: config.LLMConfig{Group: config.Endpoint{Timeout: config.Duration(5 * time.Second)}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	engine.MarkBotSpoke(1)
	if reason := engine.ProactiveReason(1); reason != model.TriggerScenario {
		t.Fatalf("reason = %q, want scenario", reason)
	}

	insert := func(id int64, text string) {
		pm := id
		_, _, err := st.InsertMessageWithImages(ctx, &model.Message{
			SessionID: s.ID, Role: "user", SenderID: int64Ptr(42), SenderName: "小明",
			PlatformMessageID: &pm,
			Parts:             []model.Part{{Type: model.PartText, Text: text}},
			EventTime:         time.Now().UnixMilli(),
			CreatedAt:         time.Now().UnixMilli(),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	submit := func(id int64) {
		engine.Submit(model.Trigger{
			SessionID: s.ID, Reason: model.TriggerScenario,
			TriggerMessageID: id, SenderID: 42, SenderName: "小明", GroupName: "g", SelfID: 999,
		}, 1, "g")
	}
	readBody := func() string {
		select {
		case body := <-bodies:
			return body
		case <-time.After(3 * time.Second):
			t.Fatal("llm request not received")
			return ""
		}
	}

	insert(100, "在吗")
	submit(100)
	body := readBody()
	if !strings.Contains(body, "你刚刚在这个群里说过话") {
		t.Fatalf("scenario hint missing from request: %s", body)
	}
	if strings.Contains(body, `"role":"assistant"`) {
		t.Fatalf("request must not contain an assistant turn before any silence: %s", body)
	}

	waitAssistant(t, st, s.ID, 1)
	insert(101, "怎么不说话")
	submit(101)
	body = readBody()
	if !hasAssistantSilence(body) {
		t.Fatalf("the stored <NONE> turn is missing from the next request: %s", body)
	}
	waitAssistant(t, st, s.ID, 2)

	msgs, err := st.ListMessagesUpTo(ctx, s.ID, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("stored messages = %d, want two user turns and two <NONE> records", len(msgs))
	}
	for _, msg := range msgs {
		if msg.Role != "user" && msg.PlainText() != model.NoneReply {
			t.Fatalf("unexpected persisted message %#v", msg)
		}
	}
}

// waitAssistant blocks until at least want assistant messages are stored.
func waitAssistant(t *testing.T, st *store.Store, sessionID string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		msgs, err := st.ListMessagesUpTo(context.Background(), sessionID, 1000, 0)
		if err == nil {
			assistants := 0
			for _, msg := range msgs {
				if msg.Role == "assistant" && msg.PlainText() == model.NoneReply {
					assistants++
				}
			}
			if assistants >= want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("stored <NONE> messages never reached %d", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hasAssistantSilence(body string) bool {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		return false
	}
	for _, msg := range req.Messages {
		if msg.Role != "assistant" {
			continue
		}
		var content string
		if err := json.Unmarshal(msg.Content, &content); err == nil && content == model.NoneReply {
			return true
		}
	}
	return false
}

func TestScenarioProcessesEveryQueuedMessage(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"嗯"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			Reply: config.ReplyConfig{Cooldown: 0},
			Proactive: config.ProactiveConfig{
				Scenario: config.ScenarioConfig{Enabled: true, Window: config.Duration(3 * time.Minute)},
			},
		},
		LLM: config.LLMConfig{Group: config.Endpoint{Timeout: config.Duration(5 * time.Second)}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &sequenceSender{ch: make(chan []onebot.Segment, 8)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	const total = 3
	for i := int64(1); i <= total; i++ {
		pm := 100 + i
		_, _, err := st.InsertMessageWithImages(ctx, &model.Message{
			SessionID: s.ID, Role: "user", SenderID: int64Ptr(42), SenderName: "小明",
			PlatformMessageID: &pm,
			Parts:             []model.Part{{Type: model.PartText, Text: "消息"}},
			EventTime:         time.Now().UnixMilli(),
			CreatedAt:         time.Now().UnixMilli(),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := int64(1); i <= total; i++ {
		engine.Submit(model.Trigger{
			SessionID: s.ID, Reason: model.TriggerScenario,
			TriggerMessageID: 100 + i, SenderID: 42, SenderName: "小明", GroupName: "g", SelfID: 999,
		}, 1, "g")
	}
	for i := 0; i < total; i++ {
		select {
		case <-sender.ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d scenario replies were sent", i, total)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		msgs, err := st.ListMessagesUpTo(ctx, s.ID, 1000, 0)
		if err != nil {
			t.Fatal(err)
		}
		assistants := 0
		for _, msg := range msgs {
			if msg.Role == "assistant" {
				assistants++
			}
		}
		if assistants == total {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("assistant messages = %d, want %d", assistants, total)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func int64Ptr(v int64) *int64 { return &v }

type sequenceSender struct {
	mu sync.Mutex
	n  int64
	ch chan []onebot.Segment
}

func (s *sequenceSender) SendGroup(_ context.Context, _ int64, message []onebot.Segment) (int64, error) {
	s.mu.Lock()
	s.n++
	id := s.n
	s.mu.Unlock()
	s.ch <- message
	return id, nil
}
