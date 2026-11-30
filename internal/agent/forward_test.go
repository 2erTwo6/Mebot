package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/onebot"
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
