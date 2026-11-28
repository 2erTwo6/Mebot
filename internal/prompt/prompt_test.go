package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
)

func strPtr(v int64) *int64 { return &v }

func TestBuildGroupUsesCaptionAndSenderMetadata(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明",
			Parts: []model.Part{{Type: model.PartText, Text: "看这张图"}, {Type: model.PartImage, ImageID: "img1"}}},
		{ID: 2, Role: "assistant", SenderName: "Mebot", Parts: []model.Part{{Type: model.PartText, Text: "看到了"}}},
		{ID: 3, Role: "user", SenderID: strPtr(43), SenderName: "小红",
			Parts: []model.Part{{Type: model.PartAt, QQ: 999, Name: "Mebot"}, {Type: model.PartText, Text: " 你好"}}},
	}
	images := map[string]model.ImageAsset{
		"img1": {ID: "img1", Status: model.ImageDone, Caption: "一只橘猫"},
	}
	msgsOut := BuildGroup(msgs, GroupOptions{
		BotName: "Mebot", GroupName: "群", GroupID: 1, SelfID: 999,
		Now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), MaxTokens: 5000,
		SupportsVision: true, Images: images,
		Trigger: model.Trigger{Reason: model.TriggerMention, SenderName: "小红"},
	})
	if len(msgsOut) < 3 {
		t.Fatalf("messages = %#v", msgsOut)
	}
	if msgsOut[0].Role != "system" {
		t.Fatal("first message must be system")
	}
	text, _ := msgsOut[1].Content.(string)
	if !strings.Contains(text, "[QQ:42|小明]") || !strings.Contains(text, "[图片: 一只橘猫]") {
		t.Fatalf("content = %q", text)
	}
	if !strings.Contains(msgsOut[0].Content.(string), "群") {
		t.Fatal("system prompt missing group context")
	}
	last := msgsOut[len(msgsOut)-1]
	lastText, _ := last.Content.(string)
	if !strings.Contains(lastText, "@你") || !strings.Contains(lastText, "系统提示") {
		t.Fatalf("last = %q", lastText)
	}
}

func TestBuildGroupPendingImageVisionAndFallback(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "x.jpg")
	if err := os.WriteFile(imgPath, []byte("fake-jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "img"}}}}
	images := map[string]model.ImageAsset{
		"img": {ID: "img", Status: model.ImagePendingCaption, LocalPath: imgPath, MIME: "image/jpeg"},
	}
	withVision := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1, MaxTokens: 5000, SupportsVision: true, Images: images})
	parts, ok := withVision[len(withVision)-1].Content.([]llm.ContentPart)
	if !ok || len(parts) < 2 || parts[1].ImageURL == nil {
		t.Fatalf("expected image part, got %#v", withVision[len(withVision)-1].Content)
	}
	without := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1, MaxTokens: 5000, SupportsVision: false, Images: images})
	text, _ := without[len(without)-1].Content.(string)
	if !strings.Contains(text, "转述处理中") {
		t.Fatalf("expected placeholder, got %q", text)
	}
}

func TestBuildGroupPersona(t *testing.T) {
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hi"}}}}
	out := BuildGroup(msgs, GroupOptions{
		BotName: "2erTwo7", Persona: "网感强，爱调侃，不要句号",
		GroupID: 1, MaxTokens: 5000,
	})
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "人设与说话风格") || !strings.Contains(system, "不要句号") {
		t.Fatalf("system missing persona: %q", system)
	}
	plain := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1, MaxTokens: 5000})
	if strings.Contains(plain[0].Content.(string), "人设与说话风格") {
		t.Fatal("empty persona must not add a section")
	}
}

func TestBuildPrivateRendersFilePath(t *testing.T) {
	msgs := []model.Message{{
		Role: "user",
		Parts: []model.Part{{
			Type: model.PartFile, Text: "[文件: a.txt]", FileName: "a.txt",
			FilePath: "/data/files/x/a.txt", FileSize: 3,
		}},
	}}
	out := BuildPrivate("sys", msgs, nil, false, 0)
	if len(out) < 2 {
		t.Fatalf("messages = %#v", out)
	}
	text, _ := out[1].Content.(string)
	if !strings.Contains(text, "/data/files/x/a.txt") || !strings.Contains(text, "a.txt") {
		t.Fatalf("file path not rendered: %q", text)
	}
}

func TestBuildPrivateKeepsAssistantReasoning(t *testing.T) {
	msgs := []model.Message{
		{Role: "user", Parts: []model.Part{{Type: model.PartText, Text: "问题"}}},
		{Role: "assistant", Reasoning: "之前的思考", Parts: []model.Part{{Type: model.PartText, Text: "答案"}}},
	}
	out := BuildPrivate("sys", msgs, nil, false, 0)
	if len(out) != 3 {
		t.Fatalf("messages = %#v", out)
	}
	if out[2].ReasoningContent != "之前的思考" {
		t.Fatalf("reasoning = %q", out[2].ReasoningContent)
	}
}
