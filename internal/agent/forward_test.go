package agent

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

func TestSendPrivateTextForwardsLongText(t *testing.T) {
	sender := &fakeSender{
		ch:        make(chan sentMsg, 1),
		forwardCh: make(chan []onebot.Segment, 1),
	}
	m := &Manager{cfg: &config.Config{BotName: "Mebot"}, api: sender}
	text := strings.Repeat("字", onebot.ForwardTextThreshold+1)
	if err := m.sendPrivateText(context.Background(), 42, text); err != nil {
		t.Fatal(err)
	}
	select {
	case content := <-sender.forwardCh:
		if len(content) != 1 || content[0].Type != "text" {
			t.Fatalf("forward content = %#v", content)
		}
		if got, _ := content[0].Data["text"].(string); got != text {
			t.Fatalf("forward text = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long private text was not forwarded")
	}
}

func TestNoneReplySuppressesPrivateSendButPersistsContext(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	s, err := st.EnsureSession(ctx, model.ChatPrivate, 42, "u")
	if err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{ch: make(chan sentMsg, 1)}
	m := &Manager{cfg: &config.Config{BotName: "Mebot"}, api: sender, store: st}
	m.sendReply(ctx, s.ID, 42, model.NoneReply, "")
	if got := sender.snapshot(); len(got) != 0 {
		t.Fatalf("none reply was sent: %#v", got)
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
