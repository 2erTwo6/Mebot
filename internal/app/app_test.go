package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/2erTwo6/mebot/internal/agent"
	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/media"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/reply"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestGroupMentionEndToEnd(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(fakeLLM(t, "你好呀")))
	defer llmSrv.Close()

	cfg := &config.Config{
		OwnerQQ: 42, BotName: "Mebot",
		OneBot: config.OneBotConfig{Path: "/onebot/v11/ws", AccessToken: "tok", ReadLimit: 1 << 20},
		Groups: config.GroupsConfig{
			Allow:    []int64{123},
			Triggers: config.TriggerConfig{Mention: true, ReplyToBot: true, IgnoreAtAll: true},
			Reply:    config.ReplyConfig{Quote: true, Cooldown: 0},
		},
		LLM: config.LLMConfig{
			Group: config.Endpoint{BaseURL: llmSrv.URL, Model: "g", SupportsVision: false,
				Timeout: config.Duration(5 * time.Second)},
			Private: config.PrivateLLM{
				Orchestrator: config.Endpoint{BaseURL: llmSrv.URL, Model: "o", Timeout: config.Duration(5 * time.Second)},
				Worker:       config.Endpoint{BaseURL: llmSrv.URL, Model: "w", Timeout: config.Duration(5 * time.Second)},
			},
		},
		Image: config.ImageConfig{Caption: config.CaptionConfig{Enabled: false}, MaxBytes: 1 << 20},
		Agent: config.AgentConfig{Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, MaxSteps: 2,
			TaskTimeout: config.Duration(5 * time.Second), AskTimeout: config.Duration(5 * time.Second),
			MaxOutputBytes: 4096,
			MaxFileBytes:   1 << 20, MaxDownloadBytes: 1 << 20},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ob := onebot.NewServer(cfg.OneBot, nil)
	groupLLM := llm.New(cfg.LLM.Group, nil)
	orch := llm.New(cfg.LLM.Private.Orchestrator, nil)
	worker := llm.New(cfg.LLM.Private.Worker, nil)
	mp := media.New(st, cfg.Image, t.TempDir(), nil, nil)
	re := reply.New(st, cfg, groupLLM, ob, nil)
	am := agent.New(st, cfg, orch, worker, ob, nil)
	application := New(cfg, nil, st, ob, mp, re, am)
	mp.Start(ctx)
	re.Start(ctx)
	am.Start(ctx)
	go application.Run(ctx)
	defer application.Close()
	defer ob.Close()

	ts := httptest.NewServer(ob.Handler())
	defer ts.Close()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/onebot/v11/ws"
	c, _, err := websocket.DefaultDialer.Dial(url, map[string][]string{
		"Authorization": {"Bearer tok"},
		"X-Self-ID":     {"999"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	deadline := time.Now().Add(2 * time.Second)
	for !ob.Connected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	event := map[string]any{
		"time": time.Now().Unix(), "self_id": 999, "post_type": "message",
		"message_type": "group", "sub_type": "normal",
		"group_id": 123, "group_name": "测试群", "user_id": 42, "message_id": 1001,
		"sender": map[string]any{"user_id": 42, "nickname": "owner", "card": "群主小明"},
		"message": []any{
			map[string]any{"type": "at", "data": map[string]any{"qq": "999", "name": "Mebot"}},
			map[string]any{"type": "text", "data": map[string]any{"text": " 你好"}},
		},
	}
	body, _ := json.Marshal(event)
	if err := c.WriteMessage(websocket.TextMessage, body); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, data, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Action string `json:"action"`
		Echo   string `json:"echo"`
	}
	if err := json.Unmarshal(data, &action); err != nil {
		t.Fatal(err)
	}
	if action.Action != "send_group_msg" {
		t.Fatalf("action = %#v (%s)", action, data)
	}
	resp, _ := json.Marshal(map[string]any{
		"status": "ok", "retcode": 0, "data": map[string]any{"message_id": 2002}, "echo": action.Echo,
	})
	if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s, _ := st.GetSession(ctx, "qq:group:123")
		if s == nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		max, _ := st.MaxMessageID(ctx, s.ID)
		msgs, _ := st.ListMessagesUpTo(ctx, s.ID, max, 20)
		var hasUser, hasAssistant bool
		var userMsg *model.Message
		for i := range msgs {
			m := msgs[i]
			if m.Role == "user" && strings.Contains(m.PlainText(), "你好") {
				hasUser = true
				userMsg = &msgs[i]
			}
			if m.Role == "assistant" && m.PlainText() == "你好呀" {
				hasAssistant = true
			}
		}
		if hasUser && hasAssistant {
			if userMsg == nil || userMsg.SenderName != "群主小明" || userMsg.SenderNickname != "owner" {
				t.Fatalf("stored sender = %#v", userMsg)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected stored user and assistant messages")
}

func fakeLLM(t *testing.T, text string) func(w http.ResponseWriter, r *http.Request) {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + text + `"},"finish_reason":"stop"}]}`))
	}
}

func TestPrivateReplyAndHistory(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	llmSrv := httptest.NewServer(http.HandlerFunc(fakeLLM(t, "好的，收到")))
	defer llmSrv.Close()

	cfg := &config.Config{
		OwnerQQ: 42, BotName: "Mebot",
		OneBot: config.OneBotConfig{Path: "/onebot/v11/ws", AccessToken: "tok", ReadLimit: 1 << 20},
		Groups: config.GroupsConfig{Reply: config.ReplyConfig{Cooldown: 0}},
		LLM: config.LLMConfig{
			Group: config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)},
			Private: config.PrivateLLM{
				Orchestrator: config.Endpoint{BaseURL: llmSrv.URL, Model: "o", Timeout: config.Duration(5 * time.Second)},
				Worker:       config.Endpoint{BaseURL: llmSrv.URL, Model: "w", Timeout: config.Duration(5 * time.Second)},
			},
		},
		Image: config.ImageConfig{Caption: config.CaptionConfig{Enabled: false}, MaxBytes: 1 << 20},
		Agent: config.AgentConfig{Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, MaxSteps: 2,
			TaskTimeout: config.Duration(5 * time.Second), AskTimeout: config.Duration(5 * time.Second),
			MaxOutputBytes: 4096,
			MaxFileBytes:   1 << 20, MaxDownloadBytes: 1 << 20},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ob := onebot.NewServer(cfg.OneBot, nil)
	mp := media.New(st, cfg.Image, t.TempDir(), nil, nil)
	re := reply.New(st, cfg, llm.New(cfg.LLM.Group, nil), ob, nil)
	am := agent.New(st, cfg, llm.New(cfg.LLM.Private.Orchestrator, nil), llm.New(cfg.LLM.Private.Worker, nil), ob, nil)
	application := New(cfg, nil, st, ob, mp, re, am)
	mp.Start(ctx)
	re.Start(ctx)
	am.Start(ctx)
	go application.Run(ctx)
	defer application.Close()
	defer ob.Close()
	ts := httptest.NewServer(ob.Handler())
	defer ts.Close()
	c := dialWS(t, ts, "tok", "999")
	defer c.Close()

	sendEvent := func(ev map[string]any) {
		body, _ := json.Marshal(ev)
		if err := c.WriteMessage(websocket.TextMessage, body); err != nil {
			t.Fatal(err)
		}
	}
	readAction := func() string {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, data, err := c.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var action struct {
			Action string `json:"action"`
			Echo   string `json:"echo"`
		}
		if err := json.Unmarshal(data, &action); err != nil {
			t.Fatal(err)
		}
		resp, _ := json.Marshal(map[string]any{
			"status": "ok", "retcode": 0, "data": map[string]any{"message_id": 3001}, "echo": action.Echo,
		})
		if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
			t.Fatal(err)
		}
		return action.Action
	}

	sendEvent(map[string]any{
		"time": time.Now().Unix(), "self_id": 999, "post_type": "message",
		"message_type": "private", "sub_type": "friend", "user_id": 42, "message_id": 11,
		"sender":  map[string]any{"user_id": 42, "nickname": "owner"},
		"message": []any{map[string]any{"type": "text", "data": map[string]any{"text": "你好"}}},
	})
	if action := readAction(); action != "send_private_msg" {
		t.Fatalf("action = %s", action)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		sess, _ := st.GetSession(ctx, "qq:private:42")
		if sess != nil {
			max, _ := st.MaxMessageID(ctx, sess.ID)
			msgs, _ := st.ListMessagesUpTo(ctx, sess.ID, max, 10)
			var user, assistant bool
			for _, m := range msgs {
				if m.Role == "user" && m.PlainText() == "你好" {
					user = true
				}
				if m.Role == "assistant" && m.PlainText() == "好的，收到" {
					assistant = true
				}
			}
			if user && assistant {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("private history was not stored correctly")
}

func dialWS(t *testing.T, ts *httptest.Server, token, selfID string) *websocket.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/onebot/v11/ws"
	c, _, err := websocket.DefaultDialer.Dial(url, map[string][]string{
		"Authorization": {"Bearer " + token},
		"X-Self-ID":     {selfID},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPrivateImageOnlyDoesNotTriggerReply(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var calls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"不该出现"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()
	cfg := &config.Config{
		OwnerQQ: 42, BotName: "Mebot",
		OneBot: config.OneBotConfig{Path: "/onebot/v11/ws", AccessToken: "tok", ReadLimit: 1 << 20},
		Groups: config.GroupsConfig{Reply: config.ReplyConfig{Cooldown: 0}},
		LLM: config.LLMConfig{
			Group: config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)},
			Private: config.PrivateLLM{
				Orchestrator: config.Endpoint{BaseURL: llmSrv.URL, Model: "o", Timeout: config.Duration(5 * time.Second)},
				Worker:       config.Endpoint{BaseURL: llmSrv.URL, Model: "w", Timeout: config.Duration(5 * time.Second)},
			},
		},
		Image: config.ImageConfig{Caption: config.CaptionConfig{Enabled: false}, MaxBytes: 1 << 20},
		Agent: config.AgentConfig{Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, MaxSteps: 2, TaskTimeout: config.Duration(5 * time.Second),
			AskTimeout:     config.Duration(5 * time.Second),
			MaxOutputBytes: 4096, MaxFileBytes: 1 << 20, MaxDownloadBytes: 1 << 20},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ob := onebot.NewServer(cfg.OneBot, nil)
	mp := media.New(st, cfg.Image, t.TempDir(), nil, nil)
	re := reply.New(st, cfg, llm.New(cfg.LLM.Group, nil), ob, nil)
	am := agent.New(st, cfg, llm.New(cfg.LLM.Private.Orchestrator, nil), llm.New(cfg.LLM.Private.Worker, nil), ob, nil)
	application := New(cfg, nil, st, ob, mp, re, am)
	mp.Start(ctx)
	re.Start(ctx)
	am.Start(ctx)
	go application.Run(ctx)
	defer application.Close()
	defer ob.Close()
	ts := httptest.NewServer(ob.Handler())
	defer ts.Close()
	c := dialWS(t, ts, "tok", "999")
	defer c.Close()

	event := map[string]any{
		"time": time.Now().Unix(), "self_id": 999, "post_type": "message",
		"message_type": "private", "sub_type": "friend", "user_id": 42, "message_id": 12,
		"sender":  map[string]any{"user_id": 42, "nickname": "owner"},
		"message": []any{map[string]any{"type": "image", "data": map[string]any{"url": "http://127.0.0.1:1/x.jpg", "file": "x.jpg"}}},
	}
	body, _ := json.Marshal(event)
	if err := c.WriteMessage(websocket.TextMessage, body); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, raw, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("expected acknowledgement action: %v", err)
	}
	var action struct {
		Action string `json:"action"`
		Echo   string `json:"echo"`
		Params struct {
			Message []struct {
				Type string         `json:"type"`
				Data map[string]any `json:"data"`
			} `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	if action.Action != "send_private_msg" {
		t.Fatalf("action = %s", action.Action)
	}
	var ack string
	for _, seg := range action.Params.Message {
		if seg.Type == "text" {
			if v, ok := seg.Data["text"].(string); ok {
				ack += v
			}
		}
	}
	if !strings.Contains(ack, "我已收到你发送过来的图片") {
		t.Fatalf("ack = %q", ack)
	}
	resp, _ := json.Marshal(map[string]any{
		"status": "ok", "retcode": 0, "data": map[string]any{"message_id": 9001}, "echo": action.Echo,
	})
	if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatalf("llm calls = %d", calls.Load())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sess, _ := st.GetSession(ctx, "qq:private:42")
		if sess != nil {
			max, _ := st.MaxMessageID(ctx, sess.ID)
			msgs, _ := st.ListMessagesUpTo(ctx, sess.ID, max, 10)
			if len(msgs) == 2 && msgs[0].Role == "user" && msgs[1].Role == "assistant" &&
				strings.Contains(msgs[1].PlainText(), "我已收到你发送过来的图片") {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("image message and acknowledgement were not stored")
}

func TestPrivateUnknownCommandDoesNotReachModel(t *testing.T) {
	st, _ := store.Open(t.TempDir() + "/test.db")
	defer st.Close()
	var calls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"不该出现"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()
	cfg := &config.Config{
		OwnerQQ: 42, BotName: "Mebot",
		OneBot: config.OneBotConfig{Path: "/onebot/v11/ws", AccessToken: "tok", ReadLimit: 1 << 20},
		Groups: config.GroupsConfig{},
		LLM: config.LLMConfig{
			Group: config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)},
			Private: config.PrivateLLM{
				Orchestrator: config.Endpoint{BaseURL: llmSrv.URL, Model: "o", Timeout: config.Duration(5 * time.Second)},
				Worker:       config.Endpoint{BaseURL: llmSrv.URL, Model: "w", Timeout: config.Duration(5 * time.Second)},
			},
		},
		Image: config.ImageConfig{Caption: config.CaptionConfig{Enabled: false}, MaxBytes: 1 << 20},
		Agent: config.AgentConfig{Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, FrontdeskSteps: 5, MaxSteps: 2, AskTimeout: config.Duration(5 * time.Second),
			MaxOutputBytes: 4096, MaxFileBytes: 1 << 20, MaxDownloadBytes: 1 << 20},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ob := onebot.NewServer(cfg.OneBot, nil)
	mp := media.New(st, cfg.Image, t.TempDir(), nil, nil)
	re := reply.New(st, cfg, llm.New(cfg.LLM.Group, nil), ob, nil)
	am := agent.New(st, cfg, llm.New(cfg.LLM.Private.Orchestrator, nil), llm.New(cfg.LLM.Private.Worker, nil), ob, nil)
	application := New(cfg, nil, st, ob, mp, re, am)
	mp.Start(ctx)
	re.Start(ctx)
	am.Start(ctx)
	go application.Run(ctx)
	defer application.Close()
	defer ob.Close()
	ts := httptest.NewServer(ob.Handler())
	defer ts.Close()
	c := dialWS(t, ts, "tok", "999")
	defer c.Close()

	event := map[string]any{
		"time": time.Now().Unix(), "self_id": 999, "post_type": "message",
		"message_type": "private", "sub_type": "friend", "user_id": 42, "message_id": 31,
		"sender":  map[string]any{"user_id": 42, "nickname": "owner"},
		"message": []any{map[string]any{"type": "text", "data": map[string]any{"text": "/foo"}}},
	}
	body, _ := json.Marshal(event)
	if err := c.WriteMessage(websocket.TextMessage, body); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, raw, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var action struct {
		Action string `json:"action"`
		Echo   string `json:"echo"`
		Params struct {
			Message []struct {
				Type string         `json:"type"`
				Data map[string]any `json:"data"`
			} `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(raw, &action); err != nil {
		t.Fatal(err)
	}
	var text string
	for _, seg := range action.Params.Message {
		if seg.Type == "text" {
			text += seg.Data["text"].(string)
		}
	}
	if !strings.Contains(text, "指令不存在：/foo") {
		t.Fatalf("reply = %q", text)
	}
	if calls.Load() != 0 {
		t.Fatalf("llm calls = %d", calls.Load())
	}
	sess, _ := st.GetSession(ctx, "qq:private:42")
	if sess != nil {
		if msgs, _ := st.ListMessagesUpTo(ctx, sess.ID, 1<<62, 10); len(msgs) != 0 {
			t.Fatalf("messages = %d, slash command must not enter context", len(msgs))
		}
	}
}

func TestPrivateBusyGuard(t *testing.T) {
	st, _ := store.Open(t.TempDir() + "/test.db")
	defer st.Close()
	var gateMu sync.Mutex
	gate := make(chan struct{})
	getGate := func() chan struct{} { gateMu.Lock(); defer gateMu.Unlock(); return gate }
	openGate := func() {
		gateMu.Lock()
		old := gate
		gate = make(chan struct{})
		gateMu.Unlock()
		close(old)
	}
	entered := make(chan struct{}, 8)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-getGate():
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"回答"},"finish_reason":"stop"}]}`))
		case <-r.Context().Done():
			return
		}
	}))
	defer llmSrv.Close()
	defer openGate()
	defer openGate()
	cfg := &config.Config{
		OwnerQQ: 42, BotName: "Mebot",
		OneBot: config.OneBotConfig{Path: "/onebot/v11/ws", AccessToken: "tok", ReadLimit: 1 << 20},
		Groups: config.GroupsConfig{},
		LLM: config.LLMConfig{
			Group: config.Endpoint{BaseURL: llmSrv.URL, Model: "g", Timeout: config.Duration(30 * time.Second)},
			Private: config.PrivateLLM{
				Orchestrator: config.Endpoint{BaseURL: llmSrv.URL, Model: "o", Timeout: config.Duration(30 * time.Second)},
				Worker:       config.Endpoint{BaseURL: llmSrv.URL, Model: "w", Timeout: config.Duration(30 * time.Second)},
			},
		},
		Image: config.ImageConfig{Caption: config.CaptionConfig{Enabled: false}, MaxBytes: 1 << 20},
		Agent: config.AgentConfig{Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, FrontdeskSteps: 5, MaxSteps: 2, AskTimeout: config.Duration(5 * time.Second),
			MaxOutputBytes: 4096, MaxFileBytes: 1 << 20, MaxDownloadBytes: 1 << 20},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ob := onebot.NewServer(cfg.OneBot, nil)
	mp := media.New(st, cfg.Image, t.TempDir(), nil, nil)
	re := reply.New(st, cfg, llm.New(cfg.LLM.Group, nil), ob, nil)
	am := agent.New(st, cfg, llm.New(cfg.LLM.Private.Orchestrator, nil), llm.New(cfg.LLM.Private.Worker, nil), ob, nil)
	application := New(cfg, nil, st, ob, mp, re, am)
	mp.Start(ctx)
	re.Start(ctx)
	am.Start(ctx)
	go application.Run(ctx)
	defer application.Close()
	defer ob.Close()
	ts := httptest.NewServer(ob.Handler())
	defer ts.Close()
	c := dialWS(t, ts, "tok", "999")
	defer c.Close()

	send := func(id int, text string) {
		event := map[string]any{
			"time": time.Now().Unix(), "self_id": 999, "post_type": "message",
			"message_type": "private", "sub_type": "friend", "user_id": 42, "message_id": id,
			"sender":  map[string]any{"user_id": 42, "nickname": "owner"},
			"message": []any{map[string]any{"type": "text", "data": map[string]any{"text": text}}},
		}
		body, _ := json.Marshal(event)
		if err := c.WriteMessage(websocket.TextMessage, body); err != nil {
			t.Fatal(err)
		}
	}
	readText := func() string {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, raw, err := c.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		var action struct {
			Action string `json:"action"`
			Echo   string `json:"echo"`
			Params struct {
				Message []struct {
					Type string         `json:"type"`
					Data map[string]any `json:"data"`
				} `json:"message"`
			} `json:"params"`
		}
		if err := json.Unmarshal(raw, &action); err != nil {
			t.Fatal(err)
		}
		resp, _ := json.Marshal(map[string]any{"status": "ok", "retcode": 0, "data": map[string]any{"message_id": 7777}, "echo": action.Echo})
		if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
			t.Fatal(err)
		}
		var text string
		for _, seg := range action.Params.Message {
			if seg.Type == "text" {
				text += seg.Data["text"].(string)
			}
		}
		return text
	}

	send(41, "第一条")
	<-entered
	send(42, "第二条")
	if got := readText(); !strings.Contains(got, "正在处理之前的任务") {
		t.Fatalf("busy reply = %q", got)
	}
	openGate()
	if got := readText(); got != "回答" {
		t.Fatalf("first reply = %q", got)
	}
	// SendPrivate returns after the reply is stored, but the session worker
	// clears its busy flag immediately after that. Give that bookkeeping a
	// moment before sending the next user turn.
	time.Sleep(50 * time.Millisecond)

	send(43, "第三条")
	<-entered
	openGate()
	if got := readText(); got != "回答" {
		t.Fatalf("third reply = %q", got)
	}

	time.Sleep(100 * time.Millisecond)
	sess, _ := st.GetSession(ctx, "qq:private:42")
	if sess == nil {
		t.Fatal("session missing")
	}
	max, _ := st.MaxMessageID(ctx, sess.ID)
	msgs, _ := st.ListMessagesUpTo(ctx, sess.ID, max, 50)
	var users, assistants int
	for _, m := range msgs {
		if m.Role == "user" {
			users++
			if m.PlainText() == "第二条" {
				t.Fatal("busy message must not enter context")
			}
		} else {
			assistants++
		}
	}
	if users != 2 || assistants != 2 {
		t.Fatalf("users=%d assistants=%d msgs=%#v", users, assistants, msgs)
	}
}

func TestGroupRecallMarksStoredMessage(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg := &config.Config{Groups: config.GroupsConfig{Allow: []int64{123}}}
	application := New(cfg, nil, st, nil, nil, nil, nil)

	s, err := st.EnsureSession(ctx, model.ChatGroup, 123, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	pm := int64(777)
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderName: "a",
		PlatformMessageID: &pm, Parts: []model.Part{{Type: model.PartText, Text: "hello"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	application.handleNotice(ctx, &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_recall",
		GroupID:    123,
		UserID:     42,
		OperatorID: 42,
		MessageID:  777,
	})
	got, err := st.GetMessageByPlatformID(ctx, s.ID, pm)
	if err != nil || got == nil || got.RecalledAt == 0 {
		t.Fatalf("message after recall = %#v, err=%v", got, err)
	}
	if got.RecallOperatorID != 42 || got.RecallOperatorName != "" {
		t.Fatalf("self recall must record the operator QQ only: %#v", got)
	}
}

func TestGroupRecallResolvesAdminIdentity(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg := &config.Config{Groups: config.GroupsConfig{Allow: []int64{123}}}
	application := New(cfg, nil, st, nil, nil, nil, nil)
	called := make(chan struct{}, 1)
	application.getGroupMemberInfo = func(ctx context.Context, groupID, userID int64) (*onebot.GroupMemberInfo, error) {
		if groupID != 123 || userID != 77 {
			t.Errorf("lookup group=%d user=%d", groupID, userID)
		}
		called <- struct{}{}
		return &onebot.GroupMemberInfo{Nickname: "管理员甲", Card: "甲", Role: model.GroupRoleAdmin}, nil
	}

	s, err := st.EnsureSession(ctx, model.ChatGroup, 123, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	pm := int64(778)
	sender := int64(42)
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderID: &sender, SenderName: "a",
		SenderRole: model.GroupRoleMember, PlatformMessageID: &pm,
		Parts: []model.Part{{Type: model.PartText, Text: "hello"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	application.handleNotice(ctx, &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_recall",
		GroupID:    123,
		UserID:     42,
		OperatorID: 77,
		MessageID:  778,
	})
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("member lookup was not called")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		got, err := st.GetMessageByPlatformID(ctx, s.ID, pm)
		if err != nil {
			t.Fatal(err)
		}
		if got != nil && got.RecallOperatorName == "甲" {
			if got.RecallOperatorID != 77 || got.RecallOperatorRole != model.GroupRoleAdmin {
				t.Fatalf("recall operator = %#v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recall operator not enriched: %#v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFriendRecallMarksStoredMessage(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	cfg := &config.Config{OwnerQQ: 42}
	application := New(cfg, nil, st, nil, nil, nil, nil)
	s, err := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	if err != nil {
		t.Fatal(err)
	}
	pm := int64(901)
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderName: "owner",
		PlatformMessageID: &pm, Parts: []model.Part{{Type: model.PartText, Text: "hello"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	application.handleNotice(ctx, &onebot.Event{
		PostType:   "notice",
		NoticeType: "friend_recall",
		UserID:     42,
		MessageID:  901,
	})
	got, err := st.GetMessageByPlatformID(ctx, s.ID, pm)
	if err != nil || got == nil || got.RecalledAt == 0 || got.RecallOperatorID != 0 {
		t.Fatalf("message after friend recall = %#v, err=%v", got, err)
	}
}
