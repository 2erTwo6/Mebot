package reply

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestMuteSuppressesProactiveReasons(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	engine := proactiveTestEngine(&now, 0)
	engine.cfg.Groups.Proactive = config.ProactiveConfig{
		Scenario:    config.ScenarioConfig{Enabled: true, Window: config.Duration(3 * time.Minute)},
		Probability: config.ProbabilityConfig{Enabled: true, Threshold: 100},
	}
	engine.MarkBotSpoke(7)
	if reason := engine.ProactiveReason(7); reason != model.TriggerScenario {
		t.Fatalf("reason before mute = %q", reason)
	}

	engine.MuteGroup(7, 30*time.Minute)
	if !engine.GroupMuted(7) {
		t.Fatal("group should be muted")
	}
	if reason := engine.ProactiveReason(7); reason != "" {
		t.Fatalf("reason while muted = %q", reason)
	}

	now = now.Add(31 * time.Minute)
	if engine.GroupMuted(7) {
		t.Fatal("mute should have expired")
	}
	engine.MarkBotSpoke(7)
	if reason := engine.ProactiveReason(7); reason != model.TriggerScenario {
		t.Fatalf("reason after mute expiry = %q", reason)
	}

	engine.cfg.Groups.Proactive.Scenario.Enabled = false
	if reason := engine.ProactiveReason(7); reason != model.TriggerProbability {
		t.Fatalf("probability reason before mute = %q", reason)
	}
	engine.MuteGroup(7, time.Minute)
	if reason := engine.ProactiveReason(7); reason != "" {
		t.Fatalf("probability reason while muted = %q", reason)
	}
	if !engine.UnmuteGroup(7) {
		t.Fatal("unmute should report an active mute")
	}
	if engine.UnmuteGroup(7) {
		t.Fatal("second unmute should report no active mute")
	}
	engine.MuteGroup(7, time.Minute)
	now = now.Add(2 * time.Minute)
	if engine.UnmuteGroup(7) {
		t.Fatal("expired mute should not report as active")
	}
}

func TestMuteDropsInFlightProactiveReply(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	started := make(chan struct{}, 1)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"好"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			Reply: config.ReplyConfig{Cooldown: 0},
		},
		LLM: config.LLMConfig{Group: config.Endpoint{Timeout: config.Duration(5 * time.Second)}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 2)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	pm := int64(100)
	if _, _, err := st.InsertMessageWithImages(ctx, &model.Message{
		SessionID: s.ID, Role: "user", SenderID: int64Ptr(42), SenderName: "小明",
		PlatformMessageID: &pm,
		Parts:             []model.Part{{Type: model.PartText, Text: "在吗"}},
		EventTime:         time.Now().UnixMilli(),
		CreatedAt:         time.Now().UnixMilli(),
	}, nil); err != nil {
		t.Fatal(err)
	}

	engine.Submit(model.Trigger{
		SessionID: s.ID, Reason: model.TriggerScenario,
		TriggerMessageID: 100, SenderID: 42, SenderName: "小明", GroupName: "g", SelfID: 999,
	}, 1, "g")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("llm request did not start")
	}

	engine.MuteGroup(1, 30*time.Minute)
	unblock()
	select {
	case segments := <-sender.ch:
		t.Fatalf("proactive reply was sent after mute: %#v", segments)
	case <-time.After(500 * time.Millisecond):
	}

	msgs, err := st.ListMessagesUpTo(ctx, s.ID, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Role != "user" {
		t.Fatalf("assistant reply was persisted after mute: %#v", msgs)
	}
}

func TestMuteDoesNotSuppressMention(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"在"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups:  config.GroupsConfig{Reply: config.ReplyConfig{Cooldown: 0}},
		LLM:     config.LLMConfig{Group: config.Endpoint{Timeout: config.Duration(5 * time.Second)}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 2)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	pm := int64(101)
	if _, _, err := st.InsertMessageWithImages(ctx, &model.Message{
		SessionID: s.ID, Role: "user", SenderID: int64Ptr(42), SenderName: "小明",
		PlatformMessageID: &pm,
		Parts:             []model.Part{{Type: model.PartAt, QQ: 999}, {Type: model.PartText, Text: " 在吗"}},
		EventTime:         time.Now().UnixMilli(),
		CreatedAt:         time.Now().UnixMilli(),
	}, nil); err != nil {
		t.Fatal(err)
	}
	engine.MuteGroup(1, 30*time.Minute)
	engine.Submit(model.Trigger{
		SessionID: s.ID, Reason: model.TriggerMention,
		TriggerMessageID: 101, SenderID: 42, SenderName: "小明", GroupName: "g", SelfID: 999,
	}, 1, "g")
	select {
	case segments := <-sender.ch:
		if plainSegments(segments) != "在" {
			t.Fatalf("sent = %#v", segments)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mention reply was suppressed by mute")
	}
}

func plainSegments(segments []onebot.Segment) string {
	var out string
	for _, seg := range segments {
		if text, ok := seg.Data["text"].(string); ok {
			out += text
		}
	}
	return out
}
