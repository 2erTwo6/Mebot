package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
	"github.com/2erTwo6/mebot/internal/timeutil"
)

func openMuteTestApp(t *testing.T) (*App, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Groups: config.GroupsConfig{Allow: []int64{123}}}
	return New(cfg, nil, st, nil, nil, nil, nil), st
}

func stubMuteMembers(t *testing.T, app *App) {
	t.Helper()
	app.getGroupMemberInfo = func(ctx context.Context, groupID, userID int64) (*onebot.GroupMemberInfo, error) {
		switch userID {
		case 42:
			return &onebot.GroupMemberInfo{UserID: 42, Nickname: "小明", Card: "小明", Role: model.GroupRoleMember}, nil
		case 77:
			return &onebot.GroupMemberInfo{UserID: 77, Nickname: "管理员甲", Card: "甲", Role: model.GroupRoleAdmin}, nil
		case 99:
			return &onebot.GroupMemberInfo{UserID: 99, Nickname: "群主乙", Card: "乙", Role: model.GroupRoleOwner}, nil
		default:
			return nil, fmt.Errorf("unexpected member lookup group=%d user=%d", groupID, userID)
		}
	}
}

func waitForNotice(t *testing.T, st *store.Store, sessionID, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, msg := range sessionNotices(t, st, sessionID) {
			if strings.Contains(msg, want) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("notice %q not found in %#v", want, sessionNotices(t, st, sessionID))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForNoticeCount(t *testing.T, st *store.Store, sessionID string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for len(sessionNotices(t, st, sessionID)) < want {
		if time.Now().After(deadline) {
			t.Fatalf("notices = %#v, want at least %d", sessionNotices(t, st, sessionID), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func sessionNotices(t *testing.T, st *store.Store, sessionID string) []string {
	t.Helper()
	maxID, err := st.MaxMessageID(context.Background(), sessionID)
	if err != nil || maxID == 0 {
		return nil
	}
	msgs, err := st.ListMessagesUpTo(context.Background(), sessionID, maxID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, msg := range msgs {
		if msg.HasNotice() {
			out = append(out, msg.PlainText())
		}
	}
	return out
}

func TestGroupBanNoticeRecordsMute(t *testing.T) {
	app, st := openMuteTestApp(t)
	stubMuteMembers(t, app)
	eventAt := int64(1770000000)
	app.handleNotice(context.Background(), &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_ban",
		SubType:    "ban",
		GroupID:    123,
		UserID:     42,
		OperatorID: 77,
		Duration:   1800,
		Time:       eventAt,
		SelfID:     999,
	})
	waitForNotice(t, st, "qq:group:123", "小明(QQ:42)")
	notices := sessionNotices(t, st, "qq:group:123")
	if len(notices) != 1 {
		t.Fatalf("notices = %#v", notices)
	}
	got := notices[0]
	if !strings.HasPrefix(got, "[群禁言] ") || !strings.Contains(got, "管理员 甲(QQ:77)") {
		t.Fatalf("ban notice = %q", got)
	}
	if !strings.Contains(got, "30分钟") {
		t.Fatalf("ban notice missing duration: %q", got)
	}
	expiresAt := timeutil.FormatMS(eventAt*1000 + 1800*1000)
	if !strings.Contains(got, "预计 "+expiresAt) {
		t.Fatalf("ban notice missing expiry %q: %q", expiresAt, got)
	}
	if strings.Contains(got, "[QQ:0|") {
		t.Fatalf("notice must not carry sender metadata: %q", got)
	}
}

func TestGroupLiftNoticeReportsEarlyUnmute(t *testing.T) {
	app, st := openMuteTestApp(t)
	stubMuteMembers(t, app)
	eventAt := int64(1770000000)
	app.handleNotice(context.Background(), &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_ban",
		SubType:    "ban",
		GroupID:    123,
		UserID:     42,
		OperatorID: 77,
		Duration:   1800,
		Time:       eventAt,
		SelfID:     999,
	})
	waitForNotice(t, st, "qq:group:123", "小明(QQ:42)")
	app.handleNotice(context.Background(), &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_ban",
		SubType:    "lift_ban",
		GroupID:    123,
		UserID:     42,
		OperatorID: 99,
		Duration:   0,
		Time:       eventAt + 600,
		SelfID:     999,
	})
	waitForNotice(t, st, "qq:group:123", "群主 乙(QQ:99)")
	notices := sessionNotices(t, st, "qq:group:123")
	if len(notices) != 2 {
		t.Fatalf("notices = %#v", notices)
	}
	got := notices[1]
	expiresAt := timeutil.FormatMS(eventAt*1000 + 1800*1000)
	if !strings.HasPrefix(got, "[群解禁] ") || !strings.Contains(got, "提前解除了 小明(QQ:42)") {
		t.Fatalf("lift notice = %q", got)
	}
	if !strings.Contains(got, "原定 "+expiresAt+" 解禁") {
		t.Fatalf("lift notice missing original expiry %q: %q", expiresAt, got)
	}
	// The lift consumed the active mute record, so a second lift is generic.
	app.handleNotice(context.Background(), &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_ban",
		SubType:    "lift_ban",
		GroupID:    123,
		UserID:     42,
		OperatorID: 99,
		Time:       eventAt + 601,
		SelfID:     999,
	})
	waitForNoticeCount(t, st, "qq:group:123", 3)
	notices = sessionNotices(t, st, "qq:group:123")
	if len(notices) != 3 {
		t.Fatalf("notices after second lift = %#v", notices)
	}
	if strings.Contains(notices[2], "提前解除了") {
		t.Fatalf("second lift must not be early: %q", notices[2])
	}
}

func TestGroupBanNoticePermanentMute(t *testing.T) {
	app, st := openMuteTestApp(t)
	stubMuteMembers(t, app)
	app.handleNotice(context.Background(), &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_ban",
		SubType:    "ban",
		GroupID:    123,
		UserID:     42,
		OperatorID: 77,
		Duration:   permanentMuteSeconds,
		Time:       1770000000,
		SelfID:     999,
	})
	waitForNotice(t, st, "qq:group:123", "永久")
	got := sessionNotices(t, st, "qq:group:123")[0]
	if !strings.Contains(got, "时长 永久") || strings.Contains(got, "预计") {
		t.Fatalf("permanent mute notice = %q", got)
	}
	// Lifting a permanent mute has no expected expiry to report.
	app.handleNotice(context.Background(), &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_ban",
		SubType:    "lift_ban",
		GroupID:    123,
		UserID:     42,
		OperatorID: 77,
		Time:       1770000600,
		SelfID:     999,
	})
	waitForNoticeCount(t, st, "qq:group:123", 2)
	if lift := sessionNotices(t, st, "qq:group:123")[1]; strings.Contains(lift, "提前解除") {
		t.Fatalf("permanent mute lift = %q", lift)
	}
}

func TestGroupLiftNoticeLooksUpMemberWithoutBanRecord(t *testing.T) {
	app, st := openMuteTestApp(t)
	lookedUp := make(chan int64, 2)
	app.getGroupMemberInfo = func(ctx context.Context, groupID, userID int64) (*onebot.GroupMemberInfo, error) {
		lookedUp <- userID
		return &onebot.GroupMemberInfo{UserID: onebot.Int64(userID), Nickname: "小明", Role: model.GroupRoleMember}, nil
	}
	app.handleNotice(context.Background(), &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_ban",
		SubType:    "lift_ban",
		GroupID:    123,
		UserID:     42,
		OperatorID: 99,
		Time:       1770000000,
		SelfID:     999,
	})
	waitForNotice(t, st, "qq:group:123", "小明(QQ:42)")
	select {
	case userID := <-lookedUp:
		if userID != 42 {
			t.Fatalf("first lookup user = %d, want target 42", userID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("lift notice did not look up the target member")
	}
	got := sessionNotices(t, st, "qq:group:123")[0]
	if !strings.HasPrefix(got, "[群解禁] ") || strings.Contains(got, "原定") {
		t.Fatalf("lift without ban record = %q", got)
	}
}

func TestGroupBanNoticeIgnoresUnknownGroup(t *testing.T) {
	app, st := openMuteTestApp(t)
	app.handleNotice(context.Background(), &onebot.Event{
		PostType:   "notice",
		NoticeType: "group_ban",
		SubType:    "ban",
		GroupID:    456,
		UserID:     42,
		OperatorID: 77,
		Duration:   600,
		Time:       1770000000,
	})
	if notices := sessionNotices(t, st, "qq:group:456"); len(notices) != 0 {
		t.Fatalf("notice stored for unlisted group: %#v", notices)
	}
}
