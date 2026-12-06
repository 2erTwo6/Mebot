package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

// pokeMemberLookupTimeout bounds the synchronous member lookups made for one
// poke. Pokes are rare, and knowing who poked the bot is worth a local OneBot
// round trip; the cap keeps a broken protocol adapter from stalling the event
// loop for the full action timeout.
const pokeMemberLookupTimeout = 3 * time.Second

// pokeNotice is one QQ poke (戳一戳) rendered as a user-role chat message.
type pokeNotice struct {
	GroupID    int64
	SelfID     int64
	SenderID   int64
	TargetID   int64
	SenderName string
	TargetName string
	SenderRole string
	Action     string
	Suffix     string
	EventAt    int64
}

// phrase renders the action sentence, for example "拍了拍你一下" or
// "拍了拍李四". SnowLuma reports the action verb and the target's custom
// suffix separately; concatenating them matches QQ's own gray-tip wording
// closely enough for chat context.
func (n pokeNotice) phrase() string {
	action := strings.TrimSpace(n.Action)
	if action == "" {
		action = "戳了戳"
	}
	target := "你"
	if n.TargetID != 0 && n.TargetID != n.SelfID {
		target = strings.TrimSpace(n.TargetName)
		if target == "" {
			target = fmt.Sprintf("QQ:%d", n.TargetID)
		}
	}
	suffix := strings.TrimSpace(n.Suffix)
	// QQ's custom suffix is written from the target's point of view ("我的
	// 小肚子"). The sentence already names the target, so turn it into the
	// possessive "的小肚子" instead of repeating "我的".
	if strings.HasPrefix(suffix, "我的") {
		suffix = "的" + strings.TrimPrefix(suffix, "我的")
	}
	return action + target + suffix
}

func (n pokeNotice) text() string {
	return "[戳一戳] " + n.phrase()
}

// handlePoke records one poke and wakes the group model only when the target is
// the bot. Group pokes between members are context; private pokes are only
// accepted from the owner.
func (a *App) handlePoke(ctx context.Context, ev *onebot.Event) {
	if ev == nil || ev.PostType != "notice" || ev.NoticeType != "notify" || ev.SubType != "poke" {
		return
	}
	selfID := a.noticeSelfID(ev)
	targetID := int64(ev.TargetID)
	if selfID == 0 || targetID == 0 {
		a.log.Debug("ignore incomplete poke notice", "self_id", selfID, "target_id", targetID)
		return
	}
	if int64(ev.GroupID) != 0 {
		a.handleGroupPoke(ctx, ev, selfID, targetID)
		return
	}
	a.handlePrivatePoke(ctx, ev, selfID, targetID)
}

func (a *App) handleGroupPoke(ctx context.Context, ev *onebot.Event, selfID, targetID int64) {
	groupID := int64(ev.GroupID)
	senderID := int64(ev.UserID)
	if senderID == 0 || senderID == selfID {
		return
	}
	if a.cfg == nil || !a.cfg.GroupAllowed(groupID) {
		return
	}
	session, err := a.store.EnsureSession(ctx, model.ChatGroup, groupID, ev.GroupName)
	if err != nil {
		a.log.Error("ensure group session for poke", "group_id", groupID, "err", err)
		return
	}
	notice := pokeNotice{
		GroupID:  groupID,
		SelfID:   selfID,
		SenderID: senderID,
		TargetID: targetID,
		Action:   ev.Action,
		Suffix:   ev.Suffix,
		EventAt:  pokeEventTime(ev),
	}
	if a.getGroupMemberInfo != nil {
		lookupCtx, cancel := context.WithTimeout(ctx, pokeMemberLookupTimeout)
		notice.SenderName, notice.SenderRole = a.lookupGroupMember(lookupCtx, groupID, senderID)
		if targetID != selfID && targetID != senderID {
			notice.TargetName, _ = a.lookupGroupMember(lookupCtx, groupID, targetID)
		}
		cancel()
	}
	msg := &model.Message{
		SessionID:  session.ID,
		Role:       "user",
		SenderID:   &senderID,
		SenderName: notice.SenderName,
		SenderRole: notice.SenderRole,
		Parts:      []model.Part{{Type: model.PartText, Text: notice.text()}},
		EventTime:  notice.EventAt,
		CreatedAt:  store.NowMS(),
		Raw:        string(ev.Raw),
	}
	stored := false
	if a.reply != nil && a.reply.AmnesiaActive(session.ID) {
		stored = a.reply.AppendAmnesiaMessage(session.ID, *msg)
	}
	if !stored {
		id, _, err := a.store.InsertMessageWithImages(ctx, msg, nil)
		if err != nil {
			a.log.Error("store group poke", "group_id", groupID, "err", err)
			return
		}
		msg.ID = id
	}
	a.log.Info("group poke notice", "group_id", groupID, "sender_id", senderID,
		"target_id", targetID, "action", notice.Action, "suffix", notice.Suffix)
	if targetID != selfID {
		// Pokes between other members are background context only. They never
		// submit a trigger, so the model stays asleep until a real message wakes
		// it.
		return
	}
	a.submitPokeTrigger(notice, session)
}

func (a *App) submitPokeTrigger(notice pokeNotice, session *model.Session) {
	if a.reply == nil {
		return
	}
	groupName := session.DisplayName
	a.reply.Submit(model.Trigger{
		SessionID:  session.ID,
		Reason:     model.TriggerPoke,
		Hint:       notice.phrase(),
		SenderID:   notice.SenderID,
		SenderName: notice.SenderName,
		GroupName:  groupName,
		SelfID:     notice.SelfID,
		At:         time.UnixMilli(notice.EventAt),
	}, notice.GroupID, groupName)
}

func (a *App) handlePrivatePoke(ctx context.Context, ev *onebot.Event, selfID, targetID int64) {
	if a.cfg == nil {
		return
	}
	senderID := int64(ev.SenderID)
	if senderID == 0 {
		senderID = int64(ev.UserID)
	}
	if senderID == 0 || senderID == selfID || senderID != a.cfg.OwnerQQ || targetID != selfID {
		return
	}
	session, err := a.store.EnsureSession(ctx, model.ChatPrivate, senderID, "主人")
	if err != nil {
		a.log.Error("ensure private session for poke", "user_id", senderID, "err", err)
		return
	}
	notice := pokeNotice{
		SelfID:     selfID,
		SenderID:   senderID,
		TargetID:   targetID,
		SenderName: "主人",
		Action:     ev.Action,
		Suffix:     ev.Suffix,
		EventAt:    pokeEventTime(ev),
	}
	reserved := false
	if a.agent != nil {
		reserved = a.agent.TryBeginUser(session.ID)
	}
	msg := &model.Message{
		SessionID:  session.ID,
		Role:       "user",
		SenderID:   &senderID,
		SenderName: notice.SenderName,
		Parts:      []model.Part{{Type: model.PartText, Text: notice.text()}},
		EventTime:  notice.EventAt,
		CreatedAt:  store.NowMS(),
		Raw:        string(ev.Raw),
	}
	id, _, err := a.store.InsertMessageWithImages(ctx, msg, nil)
	if err != nil {
		if reserved {
			a.agent.ReleaseUser(session.ID)
		}
		a.log.Error("store private poke", "user_id", senderID, "err", err)
		return
	}
	msg.ID = id
	a.log.Info("private poke notice", "user_id", senderID, "action", notice.Action, "suffix", notice.Suffix)
	if !reserved {
		if a.agent == nil {
			a.log.Debug("private poke recorded without an agent", "user_id", senderID)
		}
		return
	}
	if !a.agent.SubmitUser(session, msg) {
		a.agent.ReleaseUser(session.ID)
	}
}

func pokeEventTime(ev *onebot.Event) int64 {
	if ev != nil && ev.Time > 0 {
		return ev.Time * 1000
	}
	return store.NowMS()
}
