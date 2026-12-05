package app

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
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/reply"
	"github.com/2erTwo6/mebot/internal/store"
)

func newProactiveTestApp(t *testing.T, proactive config.ProactiveConfig) (*App, *store.Store, *webhookSender, *reply.Engine) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	llmSrv := httptest.NewServer(http.HandlerFunc(fakeLLM(t, "我在呢")))
	t.Cleanup(llmSrv.Close)

	cfg := &config.Config{
		OwnerQQ: 42, BotName: "Mebot",
		OneBot: config.OneBotConfig{Path: "/onebot/v11/ws", AccessToken: "tok", ReadLimit: 1 << 20},
		Groups: config.GroupsConfig{
			Allow:     []int64{123},
			Reply:     config.ReplyConfig{Cooldown: 0},
			Proactive: proactive,
		},
		LLM: config.LLMConfig{
			Group: config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)},
		},
		Image: config.ImageConfig{Caption: config.CaptionConfig{Enabled: false}, MaxBytes: 1 << 20},
	}
	ctx, cancel := context.WithCancel(context.Background())
	ob := onebot.NewServer(cfg.OneBot, nil)
	sender := &webhookSender{
		private: make(chan string, 4),
		group:   make(chan string, 4),
	}
	engine := reply.New(st, cfg, llm.New(cfg.LLM.Group, nil), sender, nil)
	engine.Start(ctx)
	application := New(cfg, nil, st, ob, nil, engine, nil)
	t.Cleanup(func() {
		cancel()
		application.Close()
		_ = ob.Close()
		_ = st.Close()
	})
	return application, st, sender, engine
}

func submitPlainGroupMessage(t *testing.T, application *App, st *store.Store, id int64) {
	t.Helper()
	ctx := context.Background()
	session, err := st.EnsureSession(ctx, model.ChatGroup, 123, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	pm := id
	_, _, err = st.InsertMessageWithImages(ctx, &model.Message{
		SessionID: session.ID, Role: "user", SenderID: int64Ptr(42), SenderName: "小明",
		PlatformMessageID: &pm,
		Parts:             []model.Part{{Type: model.PartText, Text: "在吗"}},
		EventTime:         time.Now().UnixMilli(),
		CreatedAt:         time.Now().UnixMilli(),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &onebot.Parsed{
		Event:      &onebot.Event{SelfID: onebot.Int64(999)},
		Kind:       model.ChatGroup,
		PeerID:     123,
		SenderID:   42,
		SenderName: "小明",
		GroupName:  "测试群",
		MessageID:  id,
		TimeMS:     time.Now().UnixMilli(),
		Parts:      []model.Part{{Type: model.PartText, Text: "在吗"}},
		Text:       "在吗",
	}
	application.submitGroupTrigger(ctx, p, session, false)
}

func waitStoredAssistant(t *testing.T, st *store.Store, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, err := st.ListMessagesUpTo(context.Background(), sessionID, 1000, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, msg := range msgs {
			if msg.Role == "assistant" && msg.PlainText() == "我在呢" {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("assistant reply was not stored")
}

func TestGroupScenarioTriggerEndToEnd(t *testing.T) {
	application, st, sender, engine := newProactiveTestApp(t, config.ProactiveConfig{
		Scenario: config.ScenarioConfig{Enabled: true, Window: config.Duration(3 * time.Minute)},
	})
	engine.MarkBotSpoke(123)
	submitPlainGroupMessage(t, application, st, 100)

	select {
	case text := <-sender.group:
		if !strings.Contains(text, "我在呢") {
			t.Fatalf("sent = %q", text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scenario reply was not sent")
	}
	waitStoredAssistant(t, st, "qq:group:123")
}

func TestGroupProbabilityTriggerEndToEnd(t *testing.T) {
	application, st, sender, _ := newProactiveTestApp(t, config.ProactiveConfig{
		Probability: config.ProbabilityConfig{Enabled: true, Threshold: 100},
	})
	submitPlainGroupMessage(t, application, st, 101)

	select {
	case text := <-sender.group:
		if !strings.Contains(text, "我在呢") {
			t.Fatalf("sent = %q", text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("probability reply was not sent")
	}
	waitStoredAssistant(t, st, "qq:group:123")
}

func TestGroupScenarioJudgeSuppressesLowRating(t *testing.T) {
	application, st, sender, engine := newProactiveTestApp(t, config.ProactiveConfig{
		Scenario: config.ScenarioConfig{
			Enabled: true, Window: config.Duration(3 * time.Minute),
			Judge: config.JudgeConfig{Threshold: 2, MaxMessages: 30},
		},
	})
	judged := make(chan struct{}, 1)
	judgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		judged <- struct{}{}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"1"},"finish_reason":"stop"}]}`))
	}))
	defer judgeSrv.Close()
	engine.SetProactiveJudge(llm.New(config.Endpoint{
		BaseURL: judgeSrv.URL, Model: "judge", Timeout: config.Duration(5 * time.Second),
	}, nil))

	engine.MarkBotSpoke(123)
	submitPlainGroupMessage(t, application, st, 103)
	select {
	case <-judged:
	case <-time.After(3 * time.Second):
		t.Fatal("judge was not called")
	}
	select {
	case text := <-sender.group:
		t.Fatalf("low rating still produced a group reply: %q", text)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestSelfGroupMessageDoesNotTriggerProactive(t *testing.T) {
	application, st, sender, _ := newProactiveTestApp(t, config.ProactiveConfig{
		Probability: config.ProbabilityConfig{Enabled: true, Threshold: 100},
	})
	application.handleGroup(context.Background(), &onebot.Parsed{
		Event:      &onebot.Event{SelfID: onebot.Int64(999)},
		Kind:       model.ChatGroup,
		PeerID:     123,
		SenderID:   999,
		SenderName: "Mebot",
		GroupName:  "测试群",
		MessageID:  102,
		TimeMS:     time.Now().UnixMilli(),
		Parts:      []model.Part{{Type: model.PartText, Text: "我自己说的话"}},
		Text:       "我自己说的话",
	})
	select {
	case text := <-sender.group:
		t.Fatalf("self message triggered a reply: %q", text)
	case <-time.After(200 * time.Millisecond):
	}
	if session, err := st.GetSession(context.Background(), "qq:group:123"); err != nil || session != nil {
		t.Fatalf("self message was ingested: %#v err=%v", session, err)
	}
}

func int64Ptr(v int64) *int64 { return &v }
