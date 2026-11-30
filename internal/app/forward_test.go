package app

import (
	"context"
	"strings"
	"testing"

	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
)

func TestRenderForwardMessagesAddsSenderAndText(t *testing.T) {
	a := &App{}
	nodes := []onebot.ForwardMessage{
		{
			UserID: 10001,
			Sender: onebot.Sender{UserID: 10001, Nickname: "小明"},
			Message: []onebot.Segment{
				onebot.Text("第一句话"),
				{Type: "image", Data: map[string]any{"file": "a.jpg", "url": "https://example.com/a.jpg"}},
				onebot.Text("第二句话"),
			},
		},
	}
	parsed := &onebot.Parsed{}
	budget := &forwardBudget{seen: make(map[string]bool)}
	got := a.renderForwardMessages(context.Background(), parsed, nodes, 1, budget)
	for _, want := range []string{"小明: 第一句话", "[图片]", "第二句话"} {
		if !strings.Contains(got, want) {
			t.Fatalf("rendered forward missing %q: %s", want, got)
		}
	}
	if len(parsed.Parts) != 1 || parsed.Parts[0].Type != model.PartImage {
		t.Fatalf("forward image parts = %#v", parsed.Parts)
	}
	if len(parsed.Images) != 1 || parsed.Images[0].URL != "https://example.com/a.jpg" {
		t.Fatalf("forward image refs = %#v", parsed.Images)
	}
}

func TestHasReplyTextAcceptsExpandedForward(t *testing.T) {
	p := &onebot.Parsed{
		Parts:           []model.Part{{Type: model.PartForward, Text: "[合并转发]\n小明: 你好"}},
		ForwardExpanded: true,
	}
	if !hasReplyText(p) {
		t.Fatal("expanded forward should wake the private model")
	}
}
