package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestRepeatTrackerRequiresTwoDifferentUsers(t *testing.T) {
	tr := newRepeatTracker()

	if _, ok := tr.observe(100, 1, "同一句话"); ok {
		t.Fatal("first message must not trigger")
	}
	if _, ok := tr.observe(100, 1, "同一句话"); ok {
		t.Fatal("same user repeating must not trigger")
	}
	text, ok := tr.observe(100, 2, "同一句话")
	if !ok || text != "同一句话" {
		t.Fatalf("different users should trigger, got %q, %v", text, ok)
	}
	if _, ok := tr.observe(100, 3, "同一句话"); ok {
		t.Fatal("one echo per uninterrupted run")
	}
	if _, ok := tr.observe(100, 1, "换一句"); ok {
		t.Fatal("new text must not trigger")
	}
	if _, ok := tr.observe(100, 2, "换一句"); !ok {
		t.Fatal("same text from a different user should trigger again")
	}
}

func TestRepeatTrackerNonTextBreaksRun(t *testing.T) {
	tr := newRepeatTracker()
	tr.observe(100, 1, "同一句话")
	tr.observe(100, 1, "")
	if _, ok := tr.observe(100, 2, "同一句话"); ok {
		t.Fatal("non-text message must break the consecutive run")
	}

	tr.observe(200, 1, "x")
	if _, ok := tr.observe(100, 2, "x"); ok {
		t.Fatal("groups must be tracked independently")
	}
}

func TestPureText(t *testing.T) {
	tests := []struct {
		name string
		p    *onebot.Parsed
		want string
		ok   bool
	}{
		{name: "single", p: &onebot.Parsed{Parts: []model.Part{{Type: model.PartText, Text: " hello "}}}, want: "hello", ok: true},
		{name: "multiple text segments", p: &onebot.Parsed{Parts: []model.Part{
			{Type: model.PartText, Text: "hello "}, {Type: model.PartText, Text: "world"},
		}}, want: "hello world", ok: true},
		{name: "image", p: &onebot.Parsed{Parts: []model.Part{
			{Type: model.PartText, Text: "hello"}, {Type: model.PartImage, ImageID: "img"},
		}}},
		{name: "at", p: &onebot.Parsed{Parts: []model.Part{
			{Type: model.PartText, Text: "hello"}, {Type: model.PartAt, QQ: 9},
		}}},
		{name: "reply", p: &onebot.Parsed{Parts: []model.Part{
			{Type: model.PartText, Text: "hello"}, {Type: model.PartReply, MessageID: 9},
		}}},
		{name: "forward", p: &onebot.Parsed{Parts: []model.Part{{Type: model.PartForward, Text: "[合并转发]"}}}},
		{name: "expanded forward", p: &onebot.Parsed{Parts: []model.Part{
			{Type: model.PartText, Text: "[合并转发]\nA: hello"},
		}, ForwardExpanded: true}},
		{name: "empty", p: &onebot.Parsed{Parts: []model.Part{{Type: model.PartText, Text: "  "}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := pureText(tt.p)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("pureText() = %q, %v; want %q, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestObserveGroupRepeatSendsAfterDelay(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	session, err := st.EnsureSession(context.Background(), model.ChatGroup, 123, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{BotName: "Mebot", OneBot: config.OneBotConfig{
		Path: "/onebot/v11/ws", AccessToken: "tok", ReadLimit: 1 << 20,
	}}
	ob := onebot.NewServer(cfg.OneBot, nil)
	defer ob.Close()
	application := &App{
		cfg:    cfg,
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:  st,
		onebot: ob,
		repeat: newRepeatTracker(),
	}
	ts := httptest.NewServer(ob.Handler())
	defer ts.Close()
	c := dialWS(t, ts, "tok", "999")
	defer c.Close()
	deadline := time.Now().Add(2 * time.Second)
	for !ob.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	first := &onebot.Parsed{
		PeerID: 123, SenderID: 1,
		Parts: []model.Part{{Type: model.PartText, Text: "复读一下"}},
	}
	second := &onebot.Parsed{
		PeerID: 123, SenderID: 2,
		Parts: []model.Part{{Type: model.PartText, Text: "复读一下"}},
	}
	start := time.Now()
	application.observeGroupRepeat(context.Background(), first, session)
	application.observeGroupRepeat(context.Background(), second, session)

	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, raw, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("repeat was sent too early: %s", elapsed)
	}
	var action struct {
		Action string `json:"action"`
		Echo   string `json:"echo"`
		Params struct {
			GroupID int64 `json:"group_id"`
			Message []struct {
				Type string         `json:"type"`
				Data map[string]any `json:"data"`
			} `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	if action.Action != "send_group_msg" || action.Params.GroupID != 123 {
		t.Fatalf("action = %#v", action)
	}
	if len(action.Params.Message) != 1 || action.Params.Message[0].Type != "text" ||
		!strings.Contains(action.Params.Message[0].Data["text"].(string), "复读一下") {
		t.Fatalf("message = %#v", action.Params.Message)
	}
	resp, _ := json.Marshal(map[string]any{
		"status": "ok", "retcode": 0, "data": map[string]any{"message_id": 1}, "echo": action.Echo,
	})
	if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		maxID, err := st.MaxMessageID(context.Background(), session.ID)
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := st.ListMessagesUpTo(context.Background(), session.ID, maxID, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, msg := range msgs {
			if msg.Role == "assistant" && msg.PlainText() == "复读一下" &&
				msg.PlatformMessageID != nil && *msg.PlatformMessageID == 1 {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("repeat message was not stored in assistant context")
}
