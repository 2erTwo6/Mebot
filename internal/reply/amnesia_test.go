package reply

import (
	"testing"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/model"
)

func TestTemporaryAmnesiaContextLifecycle(t *testing.T) {
	engine := New(nil, &config.Config{BotName: "Mebot"}, nil, nil, nil)
	engine.ToggleAmnesia("group")
	if !engine.AmnesiaActive("group") {
		t.Fatal("amnesia should be active")
	}
	engine.AppendAmnesiaMessage("group", model.Message{Role: "user", Parts: []model.Part{{Type: model.PartText, Text: "第一句"}}})
	mid := int64(99)
	engine.AppendAmnesiaAssistant("group", "回复", &mid, "")
	messages, summary, active := engine.AmnesiaSnapshot("group")
	if !active || len(messages) != 2 || summary != "" {
		t.Fatalf("snapshot messages=%d summary=%q active=%v", len(messages), summary, active)
	}
	engine.ApplyAmnesiaCompression("group", "临时概要", 1)
	messages, summary, _ = engine.AmnesiaSnapshot("group")
	if len(messages) != 1 || summary != "临时概要" || messages[0].Role != "assistant" {
		t.Fatalf("compressed snapshot messages=%#v summary=%q", messages, summary)
	}
	engine.ToggleAmnesia("group")
	if engine.AmnesiaActive("group") {
		t.Fatal("amnesia should be inactive")
	}
	if messages, _, active := engine.AmnesiaSnapshot("group"); active || len(messages) != 0 {
		t.Fatal("old amnesia context survived toggle")
	}
	engine.ToggleAmnesia("group")
	if messages, summary, active := engine.AmnesiaSnapshot("group"); !active || len(messages) != 0 || summary != "" {
		t.Fatal("new amnesia session must start empty")
	}
}
