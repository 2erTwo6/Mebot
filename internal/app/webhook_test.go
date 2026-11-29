package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/agent"
	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/media"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/reply"
	"github.com/2erTwo6/mebot/internal/store"
)

type webhookSender struct {
	mu      sync.Mutex
	private chan string
	group   chan string
}

func (s *webhookSender) SendPrivate(_ context.Context, _ int64, message []onebot.Segment) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.private <- plainSegments(message)
	return 1001, nil
}

func (s *webhookSender) SendGroup(_ context.Context, _ int64, message []onebot.Segment) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.group <- plainSegments(message)
	return 1002, nil
}

func (s *webhookSender) UploadPrivateFile(context.Context, int64, string, string) error {
	return nil
}

func plainSegments(segments []onebot.Segment) string {
	var b strings.Builder
	for _, seg := range segments {
		if seg.Type == "text" {
			if text, ok := seg.Data["text"].(string); ok {
				b.WriteString(text)
			}
		}
	}
	return b.String()
}

func newWebhookTestApp(t *testing.T) (*App, *store.Store, *webhookSender, context.CancelFunc) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	llmSrv := httptest.NewServer(http.HandlerFunc(fakeLLM(t, "webhook 回复")))
	t.Cleanup(llmSrv.Close)

	cfg := &config.Config{
		OwnerQQ: 42, BotName: "Mebot",
		OneBot: config.OneBotConfig{Path: "/onebot/v11/ws", AccessToken: "tok", ReadLimit: 1 << 20},
		Webhook: config.WebhookConfig{
			Listen: "127.0.0.1:6285", Path: "/webhook", Token: "webhook-test-token",
		},
		Groups: config.GroupsConfig{
			Allow:    []int64{123},
			Triggers: config.TriggerConfig{Mention: true, ReplyToBot: true},
			Reply:    config.ReplyConfig{Cooldown: 0},
			Context:  config.ContextConfig{MaxMessages: 100},
		},
		LLM: config.LLMConfig{
			Group: config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)},
			Private: config.PrivateLLM{
				Orchestrator: config.Endpoint{BaseURL: llmSrv.URL, Model: "o", Timeout: config.Duration(5 * time.Second)},
				Worker:       config.Endpoint{BaseURL: llmSrv.URL, Model: "w", Timeout: config.Duration(5 * time.Second)},
			},
		},
		Image: config.ImageConfig{Caption: config.CaptionConfig{Enabled: false}, MaxBytes: 1 << 20},
		Agent: config.AgentConfig{
			Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, MaxSteps: 2,
			TaskTimeout: config.Duration(5 * time.Second), AskTimeout: config.Duration(5 * time.Second),
			MaxOutputBytes: 4096, MaxFileBytes: 1 << 20, MaxDownloadBytes: 1 << 20,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	ob := onebot.NewServer(cfg.OneBot, nil)
	sender := &webhookSender{
		private: make(chan string, 8),
		group:   make(chan string, 8),
	}
	mp := media.New(st, cfg.Image, t.TempDir(), nil, nil)
	re := reply.New(st, cfg, llm.New(cfg.LLM.Group, nil), sender, nil)
	am := agent.New(st, cfg, llm.New(cfg.LLM.Private.Orchestrator, nil),
		llm.New(cfg.LLM.Private.Worker, nil), sender, nil)
	application := New(cfg, nil, st, ob, mp, re, am)
	re.Start(ctx)
	am.Start(ctx)
	t.Cleanup(func() {
		cancel()
		application.Close()
		_ = ob.Close()
		_ = st.Close()
	})
	return application, st, sender, cancel
}

func TestIncomingWebhookAppendsAndTriggersPrivateReply(t *testing.T) {
	application, st, sender, _ := newWebhookTestApp(t)
	ctx := context.Background()
	session, err := st.EnsureSession(ctx, "private", 42, "owner")
	if err != nil {
		t.Fatal(err)
	}

	body := `{"session_id":"` + session.ID + `","prompt":"提醒我明早开会","token":"webhook-test-token"}`
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	rec := httptest.NewRecorder()
	application.WebhookHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	select {
	case text := <-sender.private:
		if text != "webhook 回复" {
			t.Fatalf("reply = %q", text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("webhook did not trigger a private LLM reply")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		maxID, _ := st.MaxMessageID(ctx, session.ID)
		messages, _ := st.ListMessagesUpTo(ctx, session.ID, maxID, 20)
		var userOK, assistantOK bool
		for _, msg := range messages {
			if msg.Role == "user" && msg.PlainText() == "[webhook触发] 提醒我明早开会" {
				userOK = true
			}
			if msg.Role == "assistant" && msg.PlainText() == "webhook 回复" {
				assistantOK = true
			}
		}
		if userOK && assistantOK {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("webhook user and assistant messages were not stored")
}

func TestIncomingWebhookGroupAndAuthentication(t *testing.T) {
	application, st, sender, _ := newWebhookTestApp(t)
	ctx := context.Background()
	session, err := st.EnsureSession(ctx, "group", 123, "测试群")
	if err != nil {
		t.Fatal(err)
	}

	badBody := `{"session_id":"` + session.ID + `","prompt":"hi","token":"wrong"}`
	badReq := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(badBody))
	badRec := httptest.NewRecorder()
	application.WebhookHandler().ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d", badRec.Code)
	}

	body := `{"session_id":"` + session.ID + `","prompt":"群里的 webhook","token":"webhook-test-token"}`
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	rec := httptest.NewRecorder()
	application.WebhookHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var result webhookResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if !result.OK || result.SessionID != session.ID {
		t.Fatalf("response = %#v", result)
	}

	select {
	case text := <-sender.group:
		if text != "webhook 回复" {
			t.Fatalf("reply = %q", text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("webhook did not trigger a group LLM reply")
	}
}
