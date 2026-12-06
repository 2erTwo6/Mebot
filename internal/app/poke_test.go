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

	"github.com/2erTwo6/mebot/internal/agent"
	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/reply"
	"github.com/2erTwo6/mebot/internal/store"
)

type pokeSender struct {
	groupCh   chan []onebot.Segment
	privateCh chan []onebot.Segment

	mu      sync.Mutex
	group   [][]onebot.Segment
	private [][]onebot.Segment
}

func newPokeSender() *pokeSender {
	return &pokeSender{
		groupCh:   make(chan []onebot.Segment, 4),
		privateCh: make(chan []onebot.Segment, 4),
	}
}

func (s *pokeSender) SendGroup(_ context.Context, _ int64, message []onebot.Segment) (int64, error) {
	s.mu.Lock()
	s.group = append(s.group, message)
	s.mu.Unlock()
	select {
	case s.groupCh <- message:
	default:
	}
	return 1001, nil
}

func (s *pokeSender) SendPrivate(_ context.Context, _ int64, message []onebot.Segment) (int64, error) {
	s.mu.Lock()
	s.private = append(s.private, message)
	s.mu.Unlock()
	select {
	case s.privateCh <- message:
	default:
	}
	return 1002, nil
}

func (s *pokeSender) SendPrivateForward(_ context.Context, _ int64, _ string, _ []onebot.Segment) (int64, error) {
	return 1003, nil
}

func (s *pokeSender) UploadPrivateFile(_ context.Context, _ int64, _, _ string) error {
	return nil
}

func (s *pokeSender) groupCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.group)
}

// pokePromptLog collects every prompt sent to the fake LLM. The HTTP handler
// runs on server goroutines, so reads and writes must be synchronized.
type pokePromptLog struct {
	mu      sync.Mutex
	prompts []string
}

func (l *pokePromptLog) add(p string) {
	l.mu.Lock()
	l.prompts = append(l.prompts, p)
	l.mu.Unlock()
}

func (l *pokePromptLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.prompts...)
}

func capturePokeLLM(t *testing.T, text string, log *pokePromptLog, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var b strings.Builder
		for _, m := range body.Messages {
			if s, ok := m.Content.(string); ok {
				b.WriteString(s)
				b.WriteString("\n")
			}
		}
		log.add(b.String())
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + text + `"},"finish_reason":"stop"}]}`))
	}))
}

func openPokeStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func stubPokeMembers(t *testing.T, app *App) {
	t.Helper()
	app.getGroupMemberInfo = func(_ context.Context, _, userID int64) (*onebot.GroupMemberInfo, error) {
		switch userID {
		case 42:
			return &onebot.GroupMemberInfo{UserID: 42, Nickname: "小明", Card: "小明", Role: model.GroupRoleMember}, nil
		case 77:
			return &onebot.GroupMemberInfo{UserID: 77, Nickname: "李四", Card: "李四", Role: model.GroupRoleMember}, nil
		default:
			return nil, nil
		}
	}
}

func pokeEvent(groupID, senderID, targetID int64) *onebot.Event {
	return &onebot.Event{
		PostType:   "notice",
		NoticeType: "notify",
		SubType:    "poke",
		GroupID:    onebot.Int64(groupID),
		UserID:     onebot.Int64(senderID),
		TargetID:   onebot.Int64(targetID),
		SelfID:     999,
		Action:     "拍了拍",
		Suffix:     "一下",
		Time:       1770000000,
	}
}

func TestPokePhraseUsesCustomSuffix(t *testing.T) {
	bot := pokeNotice{SelfID: 999, TargetID: 999, Action: "拍了拍", Suffix: "我的小肚子"}
	if got := bot.phrase(); got != "拍了拍你的小肚子" {
		t.Fatalf("bot poke phrase = %q", got)
	}
	member := pokeNotice{SelfID: 999, TargetID: 77, TargetName: "李四", Action: "拍了拍", Suffix: "我的小肚子"}
	if got := member.phrase(); got != "拍了拍李四的小肚子" {
		t.Fatalf("member poke phrase = %q", got)
	}
	fallback := pokeNotice{SelfID: 999, TargetID: 999}
	if got := fallback.phrase(); got != "戳了戳你" {
		t.Fatalf("default poke phrase = %q", got)
	}
}

func storedMessages(t *testing.T, st *store.Store, sessionID string) []model.Message {
	t.Helper()
	maxID, err := st.MaxMessageID(context.Background(), sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if maxID == 0 {
		return nil
	}
	msgs, err := st.ListMessagesUpTo(context.Background(), sessionID, maxID, 0)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func TestGroupPokeBotRecordsAndTriggers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	prompts := &pokePromptLog{}
	srv := capturePokeLLM(t, "被戳到了", prompts, &calls)
	defer srv.Close()

	cfg := &config.Config{
		BotName: "Mebot", OwnerQQ: 42,
		Groups: config.GroupsConfig{
			Allow:    []int64{123},
			Triggers: config.TriggerConfig{Mention: true, ReplyToBot: true},
			Reply:    config.ReplyConfig{Cooldown: 0},
		},
		LLM:   config.LLMConfig{Group: config.Endpoint{BaseURL: srv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)}},
		Image: config.ImageConfig{Caption: config.CaptionConfig{}},
	}
	st := openPokeStore(t)
	sender := newPokeSender()
	engine := reply.New(st, cfg, llm.New(cfg.LLM.Group, nil), sender, nil)
	engine.Start(ctx)
	defer engine.Close()
	app := New(cfg, nil, st, nil, nil, engine, nil)
	stubPokeMembers(t, app)

	app.handleNotice(ctx, pokeEvent(123, 42, 999))

	select {
	case <-sender.groupCh:
	case <-time.After(3 * time.Second):
		t.Fatal("poke did not trigger a group reply")
	}
	if calls.Load() == 0 {
		t.Fatal("poke did not reach the group model")
	}
	prompt := ""
	for _, p := range prompts.all() {
		if strings.Contains(p, "[戳一戳]") {
			prompt = p
			break
		}
	}
	if !strings.Contains(prompt, "[戳一戳] 拍了拍你一下") {
		t.Fatalf("prompt missing poke record: %q", prompt)
	}
	if !strings.Contains(prompt, "[系统提示：小明 拍了拍你一下，请回应。]") {
		t.Fatalf("prompt missing poke trigger hint: %q", prompt)
	}

	msgs := storedMessages(t, st, "qq:group:123")
	if len(msgs) < 1 {
		t.Fatal("poke was not stored")
	}
	first := msgs[0]
	if first.Role != "user" || first.SenderName != "小明" || first.SenderID == nil || *first.SenderID != 42 {
		t.Fatalf("stored poke = %#v", first)
	}
	if got := first.PlainText(); got != "[戳一戳] 拍了拍你一下" {
		t.Fatalf("stored poke text = %q", got)
	}
}

func TestGroupPokeBetweenMembersOnlyRecords(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	prompts := &pokePromptLog{}
	srv := capturePokeLLM(t, "不该出现", prompts, &calls)
	defer srv.Close()

	cfg := &config.Config{
		BotName: "Mebot", OwnerQQ: 42,
		Groups: config.GroupsConfig{
			Allow: []int64{123},
			Reply: config.ReplyConfig{Cooldown: 0},
		},
		LLM:   config.LLMConfig{Group: config.Endpoint{BaseURL: srv.URL, Model: "g", Timeout: config.Duration(5 * time.Second)}},
		Image: config.ImageConfig{Caption: config.CaptionConfig{}},
	}
	st := openPokeStore(t)
	sender := newPokeSender()
	engine := reply.New(st, cfg, llm.New(cfg.LLM.Group, nil), sender, nil)
	engine.Start(ctx)
	defer engine.Close()
	app := New(cfg, nil, st, nil, nil, engine, nil)
	stubPokeMembers(t, app)

	app.handleNotice(ctx, pokeEvent(123, 42, 77))

	msgs := storedMessages(t, st, "qq:group:123")
	if len(msgs) != 1 {
		t.Fatalf("stored messages = %#v", msgs)
	}
	if got := msgs[0].PlainText(); got != "[戳一戳] 拍了拍李四一下" {
		t.Fatalf("stored poke text = %q", got)
	}
	if msgs[0].SenderName != "小明" {
		t.Fatalf("stored poke sender = %q", msgs[0].SenderName)
	}
	time.Sleep(300 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("a poke between members woke the model")
	}
	if sender.groupCount() != 0 {
		t.Fatal("a poke between members sent a reply")
	}
}

func TestPokeIgnoresSelfAndUnlistedGroup(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{Groups: config.GroupsConfig{Allow: []int64{123}}}
	st := openPokeStore(t)
	app := New(cfg, nil, st, nil, nil, nil, nil)

	app.handleNotice(ctx, pokeEvent(123, 999, 42))
	app.handleNotice(ctx, pokeEvent(456, 42, 999))
	if msgs := storedMessages(t, st, "qq:group:123"); len(msgs) != 0 {
		t.Fatalf("self poke stored: %#v", msgs)
	}
	if msgs := storedMessages(t, st, "qq:group:456"); len(msgs) != 0 {
		t.Fatalf("poke in unlisted group stored: %#v", msgs)
	}
}

func TestPrivatePokeTriggersFrontdesk(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	prompts := &pokePromptLog{}
	srv := capturePokeLLM(t, "在的", prompts, &calls)
	defer srv.Close()

	cfg := &config.Config{
		BotName: "Mebot", OwnerQQ: 42,
		LLM: config.LLMConfig{Private: config.PrivateLLM{
			Orchestrator: config.Endpoint{BaseURL: srv.URL, Model: "o", Timeout: config.Duration(5 * time.Second)},
			Worker:       config.Endpoint{BaseURL: srv.URL, Model: "w", Timeout: config.Duration(5 * time.Second)},
		}},
	}
	st := openPokeStore(t)
	sender := newPokeSender()
	manager := agent.New(st, cfg, llm.New(cfg.LLM.Private.Orchestrator, nil),
		llm.New(cfg.LLM.Private.Worker, nil), sender, nil)
	manager.Start(ctx)
	defer manager.Close()
	app := New(cfg, nil, st, nil, nil, nil, manager)

	event := pokeEvent(0, 42, 999)
	event.SenderID = 42
	app.handleNotice(ctx, event)

	select {
	case <-sender.privateCh:
	case <-time.After(3 * time.Second):
		t.Fatal("private poke did not trigger a frontdesk reply")
	}
	if calls.Load() == 0 {
		t.Fatal("private poke did not reach the frontdesk model")
	}
	msgs := storedMessages(t, st, "qq:private:42")
	if len(msgs) < 2 {
		t.Fatalf("private poke messages = %#v", msgs)
	}
	if got := msgs[0].PlainText(); got != "[戳一戳] 拍了拍你一下" {
		t.Fatalf("stored private poke = %q", got)
	}
	if msgs[1].Role != "assistant" || msgs[1].PlainText() != "在的" {
		t.Fatalf("private assistant reply = %#v", msgs[1])
	}
}

func TestPrivatePokeIgnoresNonOwner(t *testing.T) {
	ctx := context.Background()
	cfg := &config.Config{OwnerQQ: 42}
	st := openPokeStore(t)
	app := New(cfg, nil, st, nil, nil, nil, nil)

	event := pokeEvent(0, 43, 999)
	event.SenderID = 43
	app.handleNotice(ctx, event)
	if msgs := storedMessages(t, st, "qq:private:43"); len(msgs) != 0 {
		t.Fatalf("non-owner private poke stored: %#v", msgs)
	}
}
