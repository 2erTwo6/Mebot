package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
	"github.com/2erTwo6/mebot/internal/timeutil"
)

// permanentMuteSeconds is how OneBot implementations surface QQ's permanent
// group mute: the protocol's 0xffffffff is normalized to math.MaxInt32.
const permanentMuteSeconds = 1<<31 - 1

// muteNotice is one rendered group_ban event. Names start empty so the event
// loop never waits on member lookups; enrichMuteNotice fills them in later.
type muteNotice struct {
	Lift         bool
	SelfID       int64
	TargetID     int64
	OperatorID   int64
	TargetName   string
	OperatorName string
	OperatorRole string
	Duration     time.Duration
	Permanent    bool
	ExpiresAt    int64
	EventAt      int64
	// HadBan reports whether Mebot knew about the mute when the lift arrived;
	// ExpiresAt then carries the original expected unmute time.
	HadBan bool
}

// text renders one context-only chat notice. The bot reads it like history,
// but it never wakes the model on its own.
func (n muteNotice) text() string {
	var b strings.Builder
	if n.Lift {
		b.WriteString("[群解禁] ")
	} else {
		b.WriteString("[群禁言] ")
	}
	b.WriteString(noticeOperatorLabel(n.OperatorID, n.OperatorName, n.OperatorRole, n.SelfID))
	b.WriteString(" ")
	target := noticeTargetLabel(n.TargetID, n.TargetName, n.SelfID)
	if n.Lift {
		early := n.HadBan && n.ExpiresAt > n.EventAt
		if early {
			b.WriteString("提前解除了 ")
		} else {
			b.WriteString("解除了 ")
		}
		b.WriteString(target)
		b.WriteString(" 的禁言")
		if early {
			fmt.Fprintf(&b, "（原定 %s 解禁）", timeutil.FormatMS(n.ExpiresAt))
		}
		return b.String()
	}
	b.WriteString("禁言了 ")
	b.WriteString(target)
	if n.Permanent {
		b.WriteString("，时长 永久（不会自动解禁）")
		return b.String()
	}
	fmt.Fprintf(&b, "，时长 %s，预计 %s 解禁（北京时间）",
		formatMuteDuration(n.Duration), timeutil.FormatMS(n.ExpiresAt))
	return b.String()
}

// handleGroupBan records a group_ban notice in the group's conversation.
// Mutes are platform facts, so they go into history as context only; nothing
// here submits a trigger, which keeps the model asleep until the next real
// message wakes it.
func (a *App) handleGroupBan(ctx context.Context, ev *onebot.Event) {
	groupID := int64(ev.GroupID)
	targetID := int64(ev.UserID)
	operatorID := int64(ev.OperatorID)
	if groupID == 0 || targetID == 0 || !a.cfg.GroupAllowed(groupID) {
		return
	}
	session, err := a.store.EnsureSession(ctx, model.ChatGroup, groupID, ev.GroupName)
	if err != nil {
		a.log.Error("ensure group session for mute notice", "group_id", groupID, "err", err)
		return
	}
	eventAt := ev.Time * 1000
	if eventAt <= 0 {
		eventAt = store.NowMS()
	}
	notice := muteNotice{
		Lift:       ev.SubType == "lift_ban" || int64(ev.Duration) == 0,
		SelfID:     a.noticeSelfID(ev),
		TargetID:   targetID,
		OperatorID: operatorID,
		EventAt:    eventAt,
	}
	if notice.Lift {
		expiresAt, known, err := a.store.TakeGroupMute(ctx, session.ID, targetID)
		if err != nil {
			a.log.Error("take group mute", "group_id", groupID, "target_id", targetID, "err", err)
		}
		notice.ExpiresAt, notice.HadBan = expiresAt, known
	} else {
		notice.Duration = time.Duration(int64(ev.Duration)) * time.Second
		notice.Permanent = int64(ev.Duration) >= permanentMuteSeconds
		if !notice.Permanent {
			notice.ExpiresAt = eventAt + int64(ev.Duration)*1000
		}
		if err := a.store.PutGroupMute(ctx, session.ID, targetID, int64(ev.Duration), notice.ExpiresAt); err != nil {
			a.log.Error("store group mute", "group_id", groupID, "target_id", targetID, "err", err)
		}
	}
	messageID := a.storeMuteNotice(ctx, session, eventAt, notice.text(), ev.Raw)
	a.enrichMuteNotice(ctx, session.ID, messageID, groupID, notice)
	a.log.Info("group mute notice", "group_id", groupID, "target_id", targetID,
		"operator_id", operatorID, "lift", notice.Lift, "duration_seconds", int64(ev.Duration))
}

// storeMuteNotice persists the notice as a history message. It is written
// immediately with QQ-only labels so a slow member lookup cannot delay the
// event loop or lose the fact.
func (a *App) storeMuteNotice(ctx context.Context, session *model.Session, eventAt int64, text string, raw []byte) int64 {
	msg := &model.Message{
		SessionID:  session.ID,
		Role:       "user",
		SenderName: "群管理",
		Parts:      []model.Part{{Type: model.PartNotice, Text: text}},
		EventTime:  eventAt,
		CreatedAt:  store.NowMS(),
		Raw:        string(raw),
	}
	id, _, err := a.store.InsertMessageWithImages(ctx, msg, nil)
	if err != nil {
		a.log.Error("store group mute notice", "session", session.ID, "err", err)
		return 0
	}
	// Persist the notice even during /lssy so the group state survives the
	// amnesia session, and mirror it into the ephemeral context so a mention
	// during amnesia still sees what happened.
	if a.reply != nil && a.reply.AmnesiaActive(session.ID) {
		a.reply.AppendAmnesiaMessage(session.ID, *msg)
	}
	return id
}

// enrichMuteNotice resolves display names and the operator's role in the
// background. The stored notice already names both QQs, so a failed or slow
// lookup only costs the nicknames.
func (a *App) enrichMuteNotice(ctx context.Context, sessionID string, messageID, groupID int64, notice muteNotice) {
	if messageID == 0 || a.getGroupMemberInfo == nil {
		return
	}
	go func() {
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		notice.TargetName, _ = a.lookupGroupMember(callCtx, groupID, notice.TargetID)
		if notice.OperatorID != 0 && notice.OperatorID != notice.TargetID {
			notice.OperatorName, notice.OperatorRole = a.lookupGroupMember(callCtx, groupID, notice.OperatorID)
		}
		if err := a.store.SetMessageParts(callCtx, messageID,
			[]model.Part{{Type: model.PartNotice, Text: notice.text()}}); err != nil {
			a.log.Warn("store enriched group mute notice", "group_id", groupID,
				"message_id", messageID, "err", err)
		}
	}()
}

func (a *App) lookupGroupMember(ctx context.Context, groupID, userID int64) (name, role string) {
	info, err := a.getGroupMemberInfo(ctx, groupID, userID)
	if err != nil {
		a.log.Warn("resolve group mute member", "group_id", groupID, "user_id", userID, "err", err)
		return "", ""
	}
	if info == nil {
		return "", ""
	}
	name = strings.TrimSpace(info.Card)
	if name == "" {
		name = strings.TrimSpace(info.Nickname)
	}
	return name, model.NormalizeGroupRole(info.Role)
}

func (a *App) noticeSelfID(ev *onebot.Event) int64 {
	if ev != nil && ev.SelfID != 0 {
		return int64(ev.SelfID)
	}
	if a.onebot != nil {
		return a.onebot.SelfID()
	}
	return 0
}

func noticeOperatorLabel(id int64, name, role string, selfID int64) string {
	if id == 0 {
		return "未知操作者"
	}
	if selfID != 0 && id == selfID {
		return fmt.Sprintf("你(QQ:%d)", id)
	}
	name = strings.TrimSpace(name)
	roleLabel := noticeRoleLabel(role)
	switch {
	case name != "" && roleLabel != "":
		return fmt.Sprintf("%s %s(QQ:%d)", roleLabel, name, id)
	case name != "":
		return fmt.Sprintf("%s(QQ:%d)", name, id)
	case roleLabel != "":
		return fmt.Sprintf("%s(QQ:%d)", roleLabel, id)
	default:
		return fmt.Sprintf("QQ:%d", id)
	}
}

func noticeTargetLabel(id int64, name string, selfID int64) string {
	if selfID != 0 && id == selfID {
		return fmt.Sprintf("你(QQ:%d)", id)
	}
	if name = strings.TrimSpace(name); name != "" {
		return fmt.Sprintf("%s(QQ:%d)", name, id)
	}
	return fmt.Sprintf("QQ:%d", id)
}

func noticeRoleLabel(role string) string {
	switch model.NormalizeGroupRole(role) {
	case model.GroupRoleOwner:
		return "群主"
	case model.GroupRoleAdmin:
		return "管理员"
	default:
		return ""
	}
}
