package reply

import (
	"context"
	"encoding/json"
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

type fakeSender struct {
	mu        sync.Mutex
	msgs      [][]onebot.Segment
	forwards  [][]onebot.Segment
	ch        chan []onebot.Segment
	forwardCh chan []onebot.Segment
}

func (f *fakeSender) SendGroup(_ context.Context, _ int64, msg []onebot.Segment) (int64, error) {
	f.mu.Lock()
	f.msgs = append(f.msgs, msg)
	f.mu.Unlock()
	select {
	case f.ch <- msg:
	default:
	}
	return 555, nil
}

func (f *fakeSender) SendGroupForward(_ context.Context, _ int64, _ string, content []onebot.Segment) (int64, error) {
	f.mu.Lock()
	f.forwards = append(f.forwards, content)
	f.mu.Unlock()
	if f.forwardCh != nil {
		select {
		case f.forwardCh <- content:
		default:
		}
	}
	return 777, nil
}

func TestGroupReplyUsesSnapshotAndStoresReply(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var promptSeen string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) > 1 {
			if s, ok := body.Messages[len(body.Messages)-1].Content.(string); ok {
				promptSeen = s
			}
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"收到啦"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()

	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			Reply: config.ReplyConfig{Quote: true, Cooldown: 0},
		},
		LLM:   config.LLMConfig{Group: config.Endpoint{SupportsVision: true}},
		Image: config.ImageConfig{Caption: config.CaptionConfig{}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "m", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	s, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	pm := int64(100)
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderName: "小明",
		PlatformMessageID: &pm,
		Parts:             []model.Part{{Type: model.PartAt, QQ: 999}, {Type: model.PartText, Text: " 你好"}}}
	_, _, err = st.InsertMessageWithImages(ctx, msg, nil)
	if err != nil {
		t.Fatal(err)
	}
	engine.Submit(model.Trigger{
		SessionID: s.ID, Reason: model.TriggerMention,
		TriggerMessageID: 100, SenderID: 42, SenderName: "小明", GroupName: "g", SelfID: 999,
		At: time.Now(),
	}, 1, "g")

	select {
	case msg := <-sender.ch:
		if len(msg) < 2 || msg[0].Type != "reply" {
			t.Fatalf("sent = %#v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reply was not sent")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		max, _ := st.MaxMessageID(ctx, s.ID)
		msgs, _ := st.ListMessagesUpTo(ctx, s.ID, max, 10)
		if len(msgs) == 2 && msgs[1].Role == "assistant" {
			if msgs[1].PlainText() != "收到啦" {
				t.Fatalf("assistant = %q", msgs[1].PlainText())
			}
			if promptSeen == "" {
				t.Fatal("prompt not captured")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("assistant reply not stored")
}

func TestStripWakePrefix(t *testing.T) {
	p := &onebot.Parsed{
		Parts: []model.Part{{Type: model.PartText, Text: "mebot: 在吗"}},
		Text:  "mebot: 在吗",
	}
	if !StripWakePrefix(p, []string{"mebot:"}) {
		t.Fatal("expected match")
	}
	if p.Text != "在吗" {
		t.Fatalf("text = %q", p.Text)
	}
}

func TestGroupTriggerReasons(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	pm := int64(777)
	assistant := &model.Message{SessionID: s.ID, Role: "assistant",
		PlatformMessageID: &pm, Parts: []model.Part{{Type: model.PartText, Text: "bot"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, assistant, nil); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Groups: config.GroupsConfig{
		Triggers: config.TriggerConfig{Mention: true, ReplyToBot: true, Keywords: []string{"关键词"}},
	}}

	makeParsed := func(parts []model.Part, text string, self int64) *onebot.Parsed {
		ev := &onebot.Event{SelfID: onebot.Int64(999), MessageID: 1}
		return &onebot.Parsed{Event: ev, SenderID: 42, Text: text, Parts: parts,
			Kind: model.ChatGroup, PeerID: 1, MessageID: 1}
	}
	// mention
	p := makeParsed([]model.Part{{Type: model.PartAt, QQ: 999}}, "", 999)
	if r, _ := GroupTriggerReason(ctx, st, cfg, s.ID, p, false); r != model.TriggerMention {
		t.Fatalf("mention reason = %q", r)
	}
	// reply to bot
	p = makeParsed([]model.Part{{Type: model.PartReply, MessageID: 777}}, "", 999)
	if r, _ := GroupTriggerReason(ctx, st, cfg, s.ID, p, false); r != model.TriggerReplyToBot {
		t.Fatalf("reply reason = %q", r)
	}
	// keyword
	p = makeParsed([]model.Part{{Type: model.PartText, Text: "这里有关键词"}}, "这里有关键词", 999)
	if r, _ := GroupTriggerReason(ctx, st, cfg, s.ID, p, false); r != model.TriggerKeyword {
		t.Fatalf("keyword reason = %q", r)
	}
	// wake prefix is decided by the caller
	p = makeParsed([]model.Part{{Type: model.PartText, Text: "在吗"}}, "在吗", 999)
	if r, _ := GroupTriggerReason(ctx, st, cfg, s.ID, p, true); r != model.TriggerWakePrefix {
		t.Fatalf("wake reason = %q", r)
	}
	// self messages never trigger
	p = makeParsed([]model.Part{{Type: model.PartAt, QQ: 999}}, "", 999)
	p.SenderID = 999
	if r, _ := GroupTriggerReason(ctx, st, cfg, s.ID, p, false); r != "" {
		t.Fatalf("self reason = %q", r)
	}
}

func TestSnapshotExcludesMessagesArrivingDuringGeneration(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var promptText string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		for _, m := range body.Messages {
			if s, ok := m.Content.(string); ok {
				promptText += s + "\n"
			}
		}
		mu.Unlock()
		close(entered)
		<-release
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer llmSrv.Close()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			Reply: config.ReplyConfig{Quote: true, Cooldown: 0},
		},
		LLM:   config.LLMConfig{Group: config.Endpoint{SupportsVision: false}},
		Image: config.ImageConfig{Caption: config.CaptionConfig{}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "m", Timeout: config.Duration(10 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()
	s, _ := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	first := &model.Message{SessionID: s.ID, Role: "user", SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "first message"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, first, nil); err != nil {
		t.Fatal(err)
	}
	engine.Submit(model.Trigger{SessionID: s.ID, Reason: model.TriggerMention,
		SenderName: "a", SelfID: 999}, 1, "g")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("llm not called")
	}
	late := &model.Message{SessionID: s.ID, Role: "user", SenderName: "b",
		Parts: []model.Part{{Type: model.PartText, Text: "late message"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, late, nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case <-sender.ch:
	case <-time.After(3 * time.Second):
		t.Fatal("reply not sent")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if max, _ := st.MaxMessageID(ctx, s.ID); max > 0 {
			msgs, _ := st.ListMessagesUpTo(ctx, s.ID, max, 10)
			if len(msgs) >= 2 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(promptText, "late message") {
		t.Fatalf("snapshot leaked a later message: %s", promptText)
	}
	if !strings.Contains(promptText, "first message") {
		t.Fatalf("prompt missing first message: %s", promptText)
	}
}

func TestGroupReplyStripsMarkdownForSendButKeepsHistory(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"content\":\"**你好**，这是 `code`\"},\"finish_reason\":\"stop\"}]}"))
	}))
	defer llmSrv.Close()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			Reply: config.ReplyConfig{Cooldown: 0},
		},
		LLM:   config.LLMConfig{Group: config.Endpoint{}},
		Image: config.ImageConfig{Caption: config.CaptionConfig{}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "m", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	s, _ := st.EnsureSession(ctx, model.ChatGroup, 2, "g")
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hi"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	engine.Submit(model.Trigger{SessionID: s.ID, Reason: model.TriggerMention, SenderName: "a", SelfID: 999}, 2, "g")

	var sent string
	select {
	case seg := <-sender.ch:
		for _, s := range seg {
			if s.Type == "text" {
				sent += s.Data["text"].(string)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reply not sent")
	}
	if sent != "你好，这是 code" {
		t.Fatalf("sent = %q", sent)
	}
	max, _ := st.MaxMessageID(ctx, s.ID)
	msgs, _ := st.ListMessagesUpTo(ctx, s.ID, max, 10)
	if len(msgs) < 2 || msgs[len(msgs)-1].PlainText() != "**你好**，这是 `code`" {
		t.Fatalf("stored = %#v", msgs)
	}
}

func TestGroupReplyConvertsMentionSyntaxToAtSegment(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"content\":\"@10001 你好\"},\"finish_reason\":\"stop\"}]}"))
	}))
	defer llmSrv.Close()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			Reply: config.ReplyConfig{Cooldown: 0},
		},
		LLM:   config.LLMConfig{Group: config.Endpoint{}},
		Image: config.ImageConfig{Caption: config.CaptionConfig{}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "m", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	s, _ := st.EnsureSession(ctx, model.ChatGroup, 3, "g")
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hi"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	engine.Submit(model.Trigger{SessionID: s.ID, Reason: model.TriggerMention, SenderName: "a", SelfID: 999}, 3, "g")

	select {
	case segments := <-sender.ch:
		if len(segments) != 2 || segments[0].Type != "at" || segments[0].Data["qq"] != "10001" {
			t.Fatalf("sent segments = %#v", segments)
		}
		if segments[1].Type != "text" || segments[1].Data["text"] != " 你好" {
			t.Fatalf("sent text segment = %#v", segments[1])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reply not sent")
	}
}

func TestGroupReplyConvertsQuoteSyntaxToReplySegment(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"content\":\"[引用:12345] 你说得对\"},\"finish_reason\":\"stop\"}]}"))
	}))
	defer llmSrv.Close()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups: config.GroupsConfig{
			// The model's explicit quote must work even when automatic
			// quoting of the trigger is disabled.
			Reply: config.ReplyConfig{Quote: false, Cooldown: 0},
		},
		LLM:   config.LLMConfig{Group: config.Endpoint{}},
		Image: config.ImageConfig{Caption: config.CaptionConfig{}},
	}
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "m", Timeout: config.Duration(5 * time.Second)}, nil)
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, client, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	s, _ := st.EnsureSession(ctx, model.ChatGroup, 4, "g")
	msg := &model.Message{SessionID: s.ID, Role: "user", SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hi"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	engine.Submit(model.Trigger{SessionID: s.ID, Reason: model.TriggerMention, SenderName: "a", SelfID: 999}, 4, "g")

	select {
	case segments := <-sender.ch:
		if len(segments) != 2 || segments[0].Type != "reply" || segments[0].Data["id"] != "12345" {
			t.Fatalf("sent segments = %#v", segments)
		}
		if segments[1].Type != "text" || segments[1].Data["text"] != "你说得对" {
			t.Fatalf("sent text segment = %#v", segments[1])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reply not sent")
	}
}

func TestLongGroupReplyUsesMergedForward(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups:  config.GroupsConfig{Reply: config.ReplyConfig{Quote: true}},
	}
	sender := &fakeSender{
		ch:        make(chan []onebot.Segment, 1),
		forwardCh: make(chan []onebot.Segment, 1),
	}
	engine := New(st, cfg, nil, sender, nil)
	engine.Start(ctx)
	defer engine.Close()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 1, groupName: "g"}
	text := strings.Repeat("长", onebot.ForwardTextThreshold+1)
	if !w.send(text, &model.Trigger{TriggerMessageID: 100, SenderID: 42}, false, "") {
		t.Fatal("send failed")
	}
	select {
	case content := <-sender.forwardCh:
		if len(content) != 1 || content[0].Type != "text" {
			t.Fatalf("forward content = %#v", content)
		}
		if got, _ := content[0].Data["text"].(string); got != text {
			t.Fatalf("forward text length = %d, want %d", len([]rune(got)), len([]rune(text)))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long reply was not forwarded")
	}
	sender.mu.Lock()
	normalSends := len(sender.msgs)
	sender.mu.Unlock()
	if normalSends != 0 {
		t.Fatalf("long reply used %d normal sends", normalSends)
	}
}

func TestGroupReplyStripsUnknownMessageIDMetadata(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{
		BotName: "Mebot",
		Groups:  config.GroupsConfig{Reply: config.ReplyConfig{Quote: true, Cooldown: 0}},
	}
	sender := &fakeSender{ch: make(chan []onebot.Segment, 2)}
	engine := New(st, cfg, nil, sender, nil)
	engine.Start(ctx)
	defer engine.Close()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 5, "g")
	if err != nil {
		t.Fatal(err)
	}
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 5, groupName: "g"}
	if !w.send("[消息ID:1512018442] 正文", &model.Trigger{}, false, "") {
		t.Fatal("send failed")
	}
	select {
	case segments := <-sender.ch:
		if len(segments) != 1 || segments[0].Type != "text" {
			t.Fatalf("segments = %#v", segments)
		}
		if got := segments[0].Data["text"]; got != "正文" {
			t.Fatalf("text = %#v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reply not sent")
	}
}

func TestNoneReplySuppressesGroupSendButPersistsContext(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sender := &fakeSender{ch: make(chan []onebot.Segment, 1)}
	engine := New(st, &config.Config{BotName: "Mebot"}, nil, sender, nil)
	engine.Start(ctx)
	defer engine.Close()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 6, "g")
	if err != nil {
		t.Fatal(err)
	}
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 6}
	if !w.send(model.NoneReply, &model.Trigger{}, false, "") {
		t.Fatal("send returned false")
	}
	sender.mu.Lock()
	sent, forwards := len(sender.msgs), len(sender.forwards)
	sender.mu.Unlock()
	if sent != 0 || forwards != 0 {
		t.Fatalf("none reply was sent: msgs=%d forwards=%d", sent, forwards)
	}
	maxID, err := st.MaxMessageID(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListMessagesUpTo(ctx, s.ID, maxID, 0)
	if err != nil || len(msgs) != 1 || msgs[0].Role != "assistant" || msgs[0].PlainText() != model.NoneReply {
		t.Fatalf("persisted none reply = %#v err=%v", msgs, err)
	}
}

func TestGroupToolTracePersistsWithFinalReply(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sender := &fakeSender{ch: make(chan []onebot.Segment, 1)}
	engine := New(st, &config.Config{BotName: "Mebot", Groups: config.GroupsConfig{Reply: config.ReplyConfig{Quote: false}}}, nil, sender, nil)
	engine.Start(ctx)
	defer engine.Close()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 7, "g")
	if err != nil {
		t.Fatal(err)
	}
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 7}
	trace := marshalGroupTrace([]llm.Message{
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c1", Type: "function", Function: llm.CallFunc{Name: "web_search", Arguments: `{"query":"x"}`}}}},
		llm.ToolResult("c1", "搜索结果"),
	})
	if trace == "" {
		t.Fatal("empty tool trace")
	}
	if !w.send("答复", &model.Trigger{}, false, trace) {
		t.Fatal("send failed")
	}
	maxID, err := st.MaxMessageID(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListMessagesUpTo(ctx, s.ID, maxID, 1)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("messages=%#v err=%v", msgs, err)
	}
	if msgs[0].ContextTrace != trace {
		t.Fatalf("context trace = %q", msgs[0].ContextTrace)
	}
}
