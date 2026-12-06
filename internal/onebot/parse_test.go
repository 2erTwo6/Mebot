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
	if p.SenderName != "小明同学" || p.SenderNickname != "小明" ||
		p.GroupName != "测试群" || p.MessageID != -12345 {
		t.Fatalf("metadata = %#v", p)
	}
	if p.SenderRole != model.GroupRoleMember {
		t.Fatalf("sender role = %q", p.SenderRole)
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

func TestParseGroupSenderRole(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`"owner"`, model.GroupRoleOwner},
		{`"admin"`, model.GroupRoleAdmin},
		{`"member"`, model.GroupRoleMember},
		{`"OWNER"`, model.GroupRoleOwner},
		{`"strange"`, ""},
	} {
		raw := []byte(`{"post_type":"message","message_type":"group","group_id":1,"user_id":2,"message_id":3,"sender":{"user_id":2,"role":` + tc.raw + `},"message":[{"type":"text","data":{"text":"hi"}}]}`)
		var ev Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		p, err := Parse(&ev)
		if err != nil {
			t.Fatal(err)
		}
		if p.SenderRole != tc.want {
			t.Fatalf("role %s = %q, want %q", tc.raw, p.SenderRole, tc.want)
		}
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

func TestParseStickerIsImageInGroupAndFaceInPrivate(t *testing.T) {
	mk := func(messageType, data string) *Parsed {
		raw := []byte(`{"time":1,"self_id":999,"post_type":"message","message_type":"` + messageType + `","sub_type":"friend","group_id":7,"user_id":42,"message_id":9,"sender":{"user_id":42,"nickname":"owner"},"message":` + data + `}`)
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
	stickerJSON := `[{"type":"image","data":{"url":"http://x/a.gif","file":"a.gif","sub_type":1,"summary":"[动画表情]"}}]`
	marketJSON := `[{"type":"image","data":{"url":"http://x/b.gif","file":"b.gif","emoji_id":"abc"}}]`
	normalJSON := `[{"type":"image","data":{"url":"http://x/c.jpg","file":"c.jpg","sub_type":0}}]`

	groupSticker := mk("group", stickerJSON)
	if len(groupSticker.Images) != 1 || groupSticker.Parts[0].Type != model.PartImage {
		t.Fatalf("group sticker parts = %#v images=%#v", groupSticker.Parts, groupSticker.Images)
	}
	if !groupSticker.Images[0].IsSticker {
		t.Fatalf("group sticker image not marked: %#v", groupSticker.Images[0])
	}
	groupMarket := mk("group", marketJSON)
	if len(groupMarket.Images) != 1 || groupMarket.Parts[0].Type != model.PartImage {
		t.Fatalf("group market face parts = %#v images=%#v", groupMarket.Parts, groupMarket.Images)
	}
	if !groupMarket.Images[0].IsSticker {
		t.Fatalf("group market face not marked: %#v", groupMarket.Images[0])
	}
	groupNormal := mk("group", normalJSON)
	if len(groupNormal.Images) != 1 || groupNormal.Parts[0].Type != model.PartImage {
		t.Fatalf("group normal image parts = %#v images=%#v", groupNormal.Parts, groupNormal.Images)
	}
	if groupNormal.Images[0].IsSticker {
		t.Fatalf("normal image marked as sticker: %#v", groupNormal.Images[0])
	}

	privateSticker := mk("private", stickerJSON)
	if len(privateSticker.Images) != 0 || privateSticker.Parts[0].Type != model.PartFace {
		t.Fatalf("private sticker parts = %#v images=%#v", privateSticker.Parts, privateSticker.Images)
	}
	privateMarket := mk("private", marketJSON)
	if len(privateMarket.Images) != 0 || privateMarket.Parts[0].Type != model.PartFace {
		t.Fatalf("private market face parts = %#v images=%#v", privateMarket.Parts, privateMarket.Images)
	}
	privateNormal := mk("private", normalJSON)
	if len(privateNormal.Images) != 1 || privateNormal.Parts[0].Type != model.PartImage {
		t.Fatalf("private normal image parts = %#v images=%#v", privateNormal.Parts, privateNormal.Images)
	}
	if privateNormal.Images[0].IsSticker {
		t.Fatalf("private normal image marked as sticker: %#v", privateNormal.Images[0])
	}
}

func TestParseForwardSegmentKeepsResourceID(t *testing.T) {
	raw := []byte(`{
"time": 1700000000, "self_id": 999, "post_type": "message",
"message_type": "private", "sub_type": "friend", "user_id": 42, "message_id": 7,
"sender": {"user_id": 42, "nickname": "owner"},
"message": [{"type": "forward", "data": {"id": "forward-res-id"}}]
}`)
	var ev Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		t.Fatal(err)
	}
	p, err := Parse(&ev)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Forwards) != 1 || p.Forwards[0].ID != "forward-res-id" || p.Forwards[0].PartIndex != 0 {
		t.Fatalf("forwards = %#v", p.Forwards)
	}
	if len(p.Parts) != 1 || p.Parts[0].Type != model.PartForward {
		t.Fatalf("parts = %#v", p.Parts)
	}
}
