package onebot

import (
	"encoding/json"
	"testing"
)

func TestEventDecodesPokeFields(t *testing.T) {
	raw := `{
		"time": 1770000000,
		"self_id": 999,
		"post_type": "notice",
		"notice_type": "notify",
		"sub_type": "poke",
		"group_id": 123,
		"user_id": 42,
		"target_id": "999",
		"action": "拍了拍",
		"suffix": "一下",
		"action_img_url": "https://example.com/poke.png"
	}`
	var ev Event
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.PostType != "notice" || ev.NoticeType != "notify" || ev.SubType != "poke" {
		t.Fatalf("event type = %#v", ev)
	}
	if int64(ev.GroupID) != 123 || int64(ev.UserID) != 42 || int64(ev.TargetID) != 999 {
		t.Fatalf("ids = group %d user %d target %d", ev.GroupID, ev.UserID, ev.TargetID)
	}
	if ev.Action != "拍了拍" || ev.Suffix != "一下" {
		t.Fatalf("poke text = action %q suffix %q", ev.Action, ev.Suffix)
	}
	if ev.ActionImgURL != "https://example.com/poke.png" {
		t.Fatalf("action image = %q", ev.ActionImgURL)
	}
}
