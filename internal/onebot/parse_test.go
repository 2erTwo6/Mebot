package onebot

import (
	"encoding/json"
	"testing"

	"github.com/2erTwo6/mebot/internal/model"
)

func TestParseGroupEvent(t *testing.T) {
	raw := []byte(`{
		"time": 1700000000,
		"self_id": 999,
		"post_type": "message",
		"message_type": "group",
		"sub_type": "normal",
		"group_id": 123456,
		"group_name": "测试群",
		"user_id": 42,
		"message_id": -12345,
		"sender": {"user_id": 42, "nickname": "小明", "card": "小明同学", "role": "member"},
		"message": [
			{"type": "at", "data": {"qq": "999", "name": "Mebot"}},
			{"type": "text", "data": {"text": " 你好"}},
			{"type": "image", "data": {"url": "https://example.com/a.jpg", "file": "a.jpg"}},
			{"type": "reply", "data": {"id": "888"}},
			{"type": "face", "data": {"id": "14"}}
		],
		"raw_message": "[CQ:at,qq=999] 你好"
	}`)
	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	ev.Raw = raw
	p, err := Parse(&ev)
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != model.ChatGroup || p.PeerID != 123456 || p.SenderID != 42 {
		t.Fatalf("parsed = %#v", p)
	}
	if p.SenderName != "小明同学" || p.GroupName != "测试群" || p.MessageID != -12345 {
		t.Fatalf("metadata = %#v", p)
	}
	if !p.HasAtSelf() {
		t.Fatal("expected at-self")
	}
	if p.QuoteID() != 888 {
		t.Fatalf("quote = %d", p.QuoteID())
	}
	if len(p.Images) != 1 || p.Images[0].URL != "https://example.com/a.jpg" {
		t.Fatalf("images = %#v", p.Images)
	}
	if len(p.Parts) != 5 || p.Parts[1].Type != model.PartText {
		t.Fatalf("parts = %#v", p.Parts)
	}
	if p.Text != "你好" {
		t.Fatalf("text = %q", p.Text)
	}
}

func TestParseRejectsCQStringMessage(t *testing.T) {
	raw := []byte(`{"post_type":"message","message_type":"group","group_id":1,"user_id":2,"self_id":3,"message":"hello"}`)
	var ev Event
	if err := json.Unmarshal(raw, &ev); err == nil {
		t.Fatal("expected array message requirement to reject a string")
	}
}

func TestParsePrivateFile(t *testing.T) {
	raw := []byte(`{
		"time": 1700000000, "self_id": 999, "post_type": "message",
		"message_type": "private", "sub_type": "friend", "user_id": 42, "message_id": 7,
		"sender": {"user_id": 42, "nickname": "owner"},
		"message": [{"type": "file", "data": {"name": "README.md", "file": "README.md", "url": "https://example.com/a?x=1&y=2", "file_size": 15269}}]
	}`)
	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	ev.Raw = raw
	p, err := Parse(&ev)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Files) != 1 {
		t.Fatalf("files = %#v", p.Files)
	}
	f := p.Files[0]
	if f.Name != "README.md" || f.Size != 15269 || f.URL != "https://example.com/a?x=1&y=2" {
		t.Fatalf("file ref = %#v", f)
	}
	part := p.Parts[f.PartIndex]
	if part.Type != model.PartFile || part.FileName != "README.md" || part.FileSize != 15269 {
		t.Fatalf("part = %#v", part)
	}
}

func TestParseImageStickerIsNotDownloaded(t *testing.T) {
	mk := func(data string) *Parsed {
		raw := []byte(`{"time":1,"self_id":999,"post_type":"message","message_type":"private","sub_type":"friend","user_id":42,"message_id":9,"sender":{"user_id":42,"nickname":"owner"},"message":` + data + `}`)
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		ev.Raw = raw
		p, err := Parse(&ev)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	sticker := mk(`[{"type":"image","data":{"url":"http://x/a.gif","file":"a.gif","sub_type":1,"summary":"[动画表情]"}}]`)
	if len(sticker.Images) != 0 {
		t.Fatalf("sticker must not be queued for download: %#v", sticker.Images)
	}
	if len(sticker.Parts) != 1 || sticker.Parts[0].Type != model.PartFace {
		t.Fatalf("sticker parts = %#v", sticker.Parts)
	}
	market := mk(`[{"type":"image","data":{"url":"http://x/b.gif","file":"b.gif","emoji_id":"abc"}}]`)
	if len(market.Images) != 0 || market.Parts[0].Type != model.PartFace {
		t.Fatalf("market face parts = %#v images=%#v", market.Parts, market.Images)
	}
	normal := mk(`[{"type":"image","data":{"url":"http://x/c.jpg","file":"c.jpg","sub_type":0}}]`)
	if len(normal.Images) != 1 || normal.Parts[0].Type != model.PartImage {
		t.Fatalf("normal image parts = %#v images=%#v", normal.Parts, normal.Images)
	}
}
