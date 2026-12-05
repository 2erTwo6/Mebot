package reply

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestParseJudgeRating(t *testing.T) {
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"0", 0, true},
		{"2", 2, true},
		{" 3\n", 3, true},
		{"评级：2", 2, true},
		{"2级", 2, true},
		{"", 0, false},
		{"不知道", 0, false},
		{"4", 0, false},
		{"42", 0, false},
		{"10", 0, false},
	}
	for _, tc := range cases {
		got, err := parseJudgeRating(tc.in)
		if tc.ok != (err == nil) {
			t.Fatalf("parseJudgeRating(%q) err = %v", tc.in, err)
		}
		if tc.ok && got != tc.want {
			t.Fatalf("parseJudgeRating(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestScenarioJudgeGate(t *testing.T) {
	cases := []struct {
		name      string
		content   string
		status    int
		threshold int
		wantSend  bool
	}{
		{name: "rating below threshold", content: "1", threshold: 2, wantSend: false},
		{name: "rating at threshold", content: "2", threshold: 2, wantSend: true},
		{name: "rating above threshold", content: "3", threshold: 2, wantSend: true},
		{name: "custom higher threshold", content: "2", threshold: 3, wantSend: false},
		{name: "wrapped rating", content: "评级：3级", threshold: 2, wantSend: true},
		{name: "unparseable judge", content: "看不出来", threshold: 2, wantSend: false},
		{name: "judge http error stays silent", status: http.StatusBadRequest, threshold: 2, wantSend: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			judged := make(chan struct{}, 1)
			judgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				select {
				case judged <- struct{}{}:
				default:
				}
				if tc.status != 0 {
					http.Error(w, "judge unavailable", tc.status)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{
						"message":       map[string]any{"content": tc.content},
						"finish_reason": "stop",
					}},
				})
			}))
			defer judgeSrv.Close()

			groupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"接一句"},"finish_reason":"stop"}]}`))
			}))
			defer groupSrv.Close()

			engine, st, sender, sessionID, cancel := newJudgeTestEngine(t, groupSrv.URL, judgeSrv.URL, tc.threshold)
			defer cancel()
			insertJudgeMessage(t, st, sessionID, 100, 42, "小明", "在吗")
			engine.Submit(model.Trigger{
				SessionID: sessionID, Reason: model.TriggerScenario,
				TriggerMessageID: 100, SenderID: 42, SenderName: "小明",
				GroupName: "g", SelfID: 999,
			}, 1, "g")

			select {
			case <-judged:
			case <-time.After(3 * time.Second):
				t.Fatal("judge was not called")
			}
			if tc.wantSend {
				select {
				case <-sender.ch:
				case <-time.After(3 * time.Second):
					t.Fatal("group reply was not sent")
				}
				return
			}
			select {
			case text := <-sender.ch:
				t.Fatalf("group reply sent despite low rating: %v", text)
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
}

func TestScenarioJudgePromptAndTranscriptWindow(t *testing.T) {
	bodies := make(chan string, 1)
	judgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- string(body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"2"},"finish_reason":"stop"}]}`))
	}))
	defer judgeSrv.Close()
	groupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"接一句"},"finish_reason":"stop"}]}`))
	}))
	defer groupSrv.Close()

	engine, st, sender, sessionID, cancel := newJudgeTestEngine(t, groupSrv.URL, judgeSrv.URL, 2)
	defer cancel()
	insertJudgeMessage(t, st, sessionID, 1, 42, "小明", "最早的历史消息")
	for i := int64(2); i <= 7; i++ {
		insertJudgeMessage(t, st, sessionID, i, 42, "小明", "普通消息")
	}
	insertJudgeMessage(t, st, sessionID, 8, 0, "Mebot", "我之前说的话")
	for i := int64(9); i <= 36; i++ {
		insertJudgeMessage(t, st, sessionID, i, 42, "小明", "普通消息")
	}
	insertJudgeMessage(t, st, sessionID, 37, 42, "小明", "刚刚说的最新消息")

	engine.Submit(model.Trigger{
		SessionID: sessionID, Reason: model.TriggerScenario,
		TriggerMessageID: 37, SenderID: 42, SenderName: "小明",
		GroupName: "g", SelfID: 999,
	}, 1, "g")
	select {
	case <-sender.ch:
	case <-time.After(3 * time.Second):
		t.Fatal("group reply was not sent")
	}
	var body string
	select {
	case body = <-bodies:
	case <-time.After(3 * time.Second):
		t.Fatal("judge request not received")
	}
	for _, want := range []string{
		"群聊人格", "测试人格",
		"QQ 号 999", "Mebot",
		"2级：群里的人接了你之前说过的话",
		"[你|Mebot|QQ:999] 我之前说的话",
		"刚刚说的最新消息",
		"最近 30 条群聊记录",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("judge prompt missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "最早的历史消息") {
		t.Fatalf("judge prompt included messages outside the 30-message window: %s", body)
	}
}

func newJudgeTestEngine(t *testing.T, groupURL, judgeURL string, threshold int) (*Engine, *store.Store, *fakeSender, string, context.CancelFunc) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := &config.Config{
		BotName: "Mebot",
		Persona: "测试人格：说话简洁",
		Groups: config.GroupsConfig{
			Reply: config.ReplyConfig{Cooldown: 0},
			Proactive: config.ProactiveConfig{
				Scenario: config.ScenarioConfig{
					Enabled: true,
					Window:  config.Duration(3 * time.Minute),
					Judge: config.JudgeConfig{
						Threshold:   threshold,
						MaxMessages: 30,
						Criteria:    config.DefaultScenarioJudgeCriteria,
					},
				},
			},
		},
	}
	groupClient := llm.New(config.Endpoint{BaseURL: groupURL, Model: "g", Timeout: config.Duration(5 * time.Second)}, nil)
	judgeClient := llm.New(config.Endpoint{BaseURL: judgeURL, Model: "j", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, groupClient, sender, nil)
	engine.SetProactiveJudge(judgeClient)
	engine.Start(ctx)
	session, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		engine.Close()
		_ = st.Close()
	})
	return engine, st, sender, session.ID, cancel
}

func insertJudgeMessage(t *testing.T, st *store.Store, sessionID string, platformID, senderID int64, name, text string) {
	t.Helper()
	pm := platformID
	var sid *int64
	if senderID != 0 {
		sid = &senderID
	}
	role := "user"
	if senderID == 0 {
		role = "assistant"
	}
	_, _, err := st.InsertMessageWithImages(context.Background(), &model.Message{
		SessionID: sessionID, Role: role, SenderID: sid, SenderName: name,
		PlatformMessageID: &pm,
		Parts:             []model.Part{{Type: model.PartText, Text: text}},
		EventTime:         time.Now().UnixMilli(),
		CreatedAt:         time.Now().UnixMilli(),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
}
