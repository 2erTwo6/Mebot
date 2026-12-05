package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
)

func TestGroupQuietCommandPermissions(t *testing.T) {
	application, _, _, _ := newProactiveTestApp(t, config.ProactiveConfig{})
	cases := []struct {
		name    string
		sender  int64
		role    string
		command string
		want    bool
	}{
		{name: "bot owner can clear", sender: 42, role: model.GroupRoleMember, command: "clear", want: true},
		{name: "group owner can bz", sender: 99, role: model.GroupRoleOwner, command: "bz", want: true},
		{name: "group admin can debz", sender: 99, role: model.GroupRoleAdmin, command: "debz", want: true},
		{name: "member cannot bz", sender: 99, role: model.GroupRoleMember, command: "bz", want: false},
		{name: "admin cannot use owner command", sender: 99, role: model.GroupRoleAdmin, command: "clear", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &onebot.Parsed{SenderID: tc.sender, SenderRole: tc.role}
			if got := application.canHandleGroupCommand(p, tc.command); got != tc.want {
				t.Fatalf("canHandleGroupCommand = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseMuteDuration(t *testing.T) {
	cases := []struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{raw: "", want: 30 * time.Minute},
		{raw: "30m", want: 30 * time.Minute},
		{raw: "30M", want: 30 * time.Minute},
		{raw: "1h30m", want: 90 * time.Minute},
		{raw: "1800", want: 30 * time.Minute},
		{raw: "0", wantErr: true},
		{raw: "-5", wantErr: true},
		{raw: "abc", wantErr: true},
	}
	for _, tc := range cases {
		got, err := parseMuteDuration(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("parseMuteDuration(%q) = %v, want error", tc.raw, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("parseMuteDuration(%q) = %v, %v; want %v", tc.raw, got, err, tc.want)
		}
	}
	if got := formatMuteDuration(90 * time.Minute); got != "1小时30分钟" {
		t.Fatalf("formatMuteDuration(90m) = %q", got)
	}
	if got := formatMuteDuration(90 * time.Second); got != "1分钟30秒" {
		t.Fatalf("formatMuteDuration(90s) = %q", got)
	}
}

func TestQuietCommandsThroughGroupHandler(t *testing.T) {
	application, st, _, engine := newProactiveTestApp(t, config.ProactiveConfig{})
	ctx := context.Background()
	if _, err := st.EnsureSession(ctx, model.ChatGroup, 123, "测试群"); err != nil {
		t.Fatal(err)
	}
	messageID := int64(200)
	run := func(sender int64, role, text string) {
		messageID++
		application.handleGroup(ctx, &onebot.Parsed{
			Event:      &onebot.Event{SelfID: onebot.Int64(999)},
			Kind:       model.ChatGroup,
			PeerID:     123,
			SenderID:   sender,
			SenderName: "用户",
			SenderRole: role,
			GroupName:  "测试群",
			MessageID:  messageID,
			TimeMS:     time.Now().UnixMilli(),
			Parts:      []model.Part{{Type: model.PartText, Text: text}},
			Text:       text,
		})
	}

	run(99, model.GroupRoleAdmin, "/bz 30m")
	if !engine.GroupMuted(123) {
		t.Fatal("admin /bz did not mute the group")
	}
	run(99, model.GroupRoleAdmin, "/debz")
	if engine.GroupMuted(123) {
		t.Fatal("admin /debz did not clear the mute")
	}

	run(99, model.GroupRoleMember, "/bz 30m")
	if engine.GroupMuted(123) {
		t.Fatal("member /bz must be ignored")
	}

	run(42, model.GroupRoleMember, "/bz 30m")
	if !engine.GroupMuted(123) {
		t.Fatal("bot owner /bz did not mute the group")
	}
	run(42, model.GroupRoleMember, "/debz")
	if engine.GroupMuted(123) {
		t.Fatal("bot owner /debz did not clear the mute")
	}
}

func TestMutedGroupSuppressesProactiveButNotMention(t *testing.T) {
	application, st, sender, engine := newProactiveTestApp(t, config.ProactiveConfig{
		Probability: config.ProbabilityConfig{Enabled: true, Threshold: 100},
	})
	engine.MuteGroup(123, 30*time.Minute)
	submitPlainGroupMessage(t, application, st, 300)
	select {
	case text := <-sender.group:
		t.Fatalf("muted group sent a proactive reply: %q", text)
	case <-time.After(200 * time.Millisecond):
	}

	engine.Submit(model.Trigger{
		SessionID: "qq:group:123", Reason: model.TriggerMention,
		TriggerMessageID: 300, SenderID: 42, SenderName: "小明", GroupName: "测试群", SelfID: 999,
	}, 123, "测试群")
	select {
	case text := <-sender.group:
		if !strings.Contains(text, "我在呢") {
			t.Fatalf("mention reply = %q", text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mention was suppressed by mute")
	}
}

func TestMentionShutUpMutesGroupForAnyMember(t *testing.T) {
	application, st, _, engine := newProactiveTestApp(t, config.ProactiveConfig{})
	ctx := context.Background()
	session, err := st.EnsureSession(ctx, model.ChatGroup, 123, "测试群")
	if err != nil {
		t.Fatal(err)
	}
	send := func(messageID, senderID int64, parts []model.Part, text string) {
		application.handleGroup(ctx, &onebot.Parsed{
			Event:      &onebot.Event{SelfID: onebot.Int64(999)},
			Kind:       model.ChatGroup,
			PeerID:     123,
			SenderID:   senderID,
			SenderName: "群友",
			SenderRole: model.GroupRoleMember,
			GroupName:  "测试群",
			MessageID:  messageID,
			TimeMS:     time.Now().UnixMilli(),
			Parts:      parts,
			Text:       text,
		})
	}

	send(700, 77, []model.Part{
		{Type: model.PartAt, QQ: 999},
		{Type: model.PartText, Text: " 闭嘴"},
	}, "闭嘴")
	if !engine.GroupMuted(123) {
		t.Fatal("member @ 闭嘴 did not mute the group")
	}

	msgs, err := st.ListMessagesUpTo(ctx, session.ID, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	stored := false
	for _, msg := range msgs {
		if msg.Role == "user" && strings.Contains(msg.PlainText(), shutUpKeyword) {
			stored = true
		}
	}
	if !stored {
		t.Fatal("shut up request was not stored in the group history")
	}

	engine.UnmuteGroup(123)
	send(701, 78, []model.Part{{Type: model.PartText, Text: "闭嘴"}}, "闭嘴")
	if engine.GroupMuted(123) {
		t.Fatal("plain 闭嘴 without a mention muted the group")
	}
	send(702, 79, []model.Part{
		{Type: model.PartAt, QQ: 0},
		{Type: model.PartText, Text: " 闭嘴"},
	}, "闭嘴")
	if engine.GroupMuted(123) {
		t.Fatal("@全体成员 闭嘴 muted the group")
	}
}
