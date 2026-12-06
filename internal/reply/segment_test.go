package reply

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestSplitParagraphs(t *testing.T) {
	got := splitParagraphs("第一段\n\n第二段\n \t\n第三段\n单行继续")
	want := []string{"第一段", "第二段", "第三段\n单行继续"}
	if len(got) != len(want) {
		t.Fatalf("splitParagraphs = %#v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("splitParagraphs[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSegmentPauseRange(t *testing.T) {
	engine := &Engine{randomFloat: func() float64 { return 0 }}
	w := &groupWorker{engine: engine}
	if got := w.segmentPause(); got != segmentMinPause {
		t.Fatalf("min pause = %v", got)
	}
	engine.randomFloat = func() float64 { return 1 }
	if got := w.segmentPause(); got != segmentMaxPause {
		t.Fatalf("max pause = %v", got)
	}
}

func TestGroupReplySegmentsAtBlankLines(t *testing.T) {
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
			Reply: config.ReplyConfig{Quote: true, AtSender: true, Segment: true},
		},
	}
	sender := &fakeSender{ch: make(chan []onebot.Segment, 4)}
	engine := New(st, cfg, nil, sender, nil)
	engine.Start(ctx)
	defer engine.Close()

	var pauses []time.Duration
	engine.sleep = func(_ context.Context, d time.Duration) bool {
		pauses = append(pauses, d)
		return true
	}
	engine.randomFloat = func() float64 { return 0.5 }

	s, err := st.EnsureSession(ctx, model.ChatGroup, 11, "g")
	if err != nil {
		t.Fatal(err)
	}
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 11, groupName: "g"}
	text := "**第一段**\n\n第二段\n \t\n第三段"
	if !w.send(text, &model.Trigger{TriggerMessageID: 100, SenderID: 42}, false, "") {
		t.Fatal("send failed")
	}

	sender.mu.Lock()
	msgs := append([][]onebot.Segment(nil), sender.msgs...)
	sender.mu.Unlock()
	if len(msgs) != 3 {
		t.Fatalf("sent %d messages: %#v", len(msgs), msgs)
	}
	if len(msgs[0]) != 4 || msgs[0][0].Type != "reply" || msgs[0][1].Type != "at" {
		t.Fatalf("first segment = %#v", msgs[0])
	}
	if got := msgs[0][3].Data["text"]; got != "第一段" {
		t.Fatalf("first segment text = %#v", got)
	}
	for i, want := range []string{"第二段", "第三段"} {
		got := msgs[i+1]
		if len(got) != 1 || got[0].Type != "text" || got[0].Data["text"] != want {
			t.Fatalf("segment %d = %#v", i+2, got)
		}
	}
	if len(pauses) != 2 || pauses[0] != 2500*time.Millisecond || pauses[1] != 2500*time.Millisecond {
		t.Fatalf("pauses = %v", pauses)
	}

	maxID, err := st.MaxMessageID(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := st.ListMessagesUpTo(ctx, s.ID, maxID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 {
		t.Fatalf("stored %d messages, want 1: %#v", len(stored), stored)
	}
	if stored[0].PlainText() != text {
		t.Fatalf("stored text = %q", stored[0].PlainText())
	}
	if stored[0].PlatformMessageID == nil || *stored[0].PlatformMessageID != 555 {
		t.Fatalf("stored platform id = %v", stored[0].PlatformMessageID)
	}
}

func TestGroupReplySegmentDisabledKeepsOneMessage(t *testing.T) {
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
			Reply: config.ReplyConfig{Quote: true, Segment: false},
		},
	}
	sender := &fakeSender{ch: make(chan []onebot.Segment, 2)}
	engine := New(st, cfg, nil, sender, nil)
	engine.Start(ctx)
	defer engine.Close()
	var paused bool
	engine.sleep = func(context.Context, time.Duration) bool {
		paused = true
		return true
	}

	s, err := st.EnsureSession(ctx, model.ChatGroup, 12, "g")
	if err != nil {
		t.Fatal(err)
	}
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 12, groupName: "g"}
	if !w.send("第一段\n\n第二段", &model.Trigger{TriggerMessageID: 100}, false, "") {
		t.Fatal("send failed")
	}
	sender.mu.Lock()
	msgs := append([][]onebot.Segment(nil), sender.msgs...)
	sender.mu.Unlock()
	if len(msgs) != 1 || len(msgs[0]) != 2 || msgs[0][1].Data["text"] != "第一段\n\n第二段" {
		t.Fatalf("sent messages = %#v", msgs)
	}
	if paused {
		t.Fatal("disabled segment mode must not pause")
	}
	if !strings.Contains(msgs[0][1].Data["text"].(string), "\n\n") {
		t.Fatal("blank line was not preserved")
	}
}
