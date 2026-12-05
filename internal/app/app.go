// Package app wires Mebot's components together and owns the OneBot event
// dispatch loop.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/agent"
	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/media"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/reply"
	"github.com/2erTwo6/mebot/internal/schedule"
	"github.com/2erTwo6/mebot/internal/store"
)

// App is the long-lived application object.
type App struct {
	cfg    *config.Config
	log    *slog.Logger
	store  *store.Store
	onebot *onebot.Server
	media  *media.Pipeline
	reply  *reply.Engine
	agent  *agent.Manager

	repeat  *repeatTracker
	started time.Time
	// getGroupMemberInfo resolves a recall operator's display name and role.
	// It is nil when Mebot runs without a OneBot connection (tests) and when
	// the member lookup is unavailable.
	getGroupMemberInfo func(ctx context.Context, groupID, userID int64) (*onebot.GroupMemberInfo, error)
}

// New constructs the application after all subsystems have been created.
func New(cfg *config.Config, log *slog.Logger, st *store.Store, ob *onebot.Server, mp *media.Pipeline, re *reply.Engine, am *agent.Manager) *App {
	if log == nil {
		log = slog.Default()
	}
	a := &App{
		cfg:     cfg,
		log:     log.With("component", "app"),
		store:   st,
		onebot:  ob,
		media:   mp,
		reply:   re,
		agent:   am,
		repeat:  newRepeatTracker(),
		started: time.Now(),
	}
	if ob != nil {
		a.getGroupMemberInfo = ob.GetGroupMemberInfo
	}
	return a
}

// Run processes events until ctx is cancelled.
func (a *App) Run(ctx context.Context) {
	a.log.Info("mebot started", "owner", a.cfg.OwnerQQ, "bot", a.cfg.BotName)
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-a.onebot.Events():
			if ev == nil {
				continue
			}
			a.handleEvent(ctx, ev)
		}
	}
}

func (a *App) handleEvent(ctx context.Context, ev *onebot.Event) {
	switch ev.PostType {
	case "meta_event":
		if ev.MetaEventType == "lifecycle" {
			a.log.Info("onebot lifecycle", "sub_type", ev.SubType, "self_id", ev.SelfID)
		}
		return
	case "message":
		// handled below
	case "message_sent":
		// Self echoes are ignored: Mebot records its own sends from action
		// responses, which avoids duplicate triggers.
		return
	case "notice":
		a.handleNotice(ctx, ev)
		return
	case "request":
		return
	default:
		return
	}
	p, err := onebot.Parse(ev)
	if err != nil {
		a.log.Debug("skip unsupported message", "err", err)
		return
	}
	a.expandForwards(ctx, p)
	switch p.Kind {
	case model.ChatGroup:
		a.handleGroup(ctx, p)
	case model.ChatPrivate:
		a.handlePrivate(ctx, p)
	}
}

// handleNotice applies state-changing platform notices. Recalls are kept in
// history and annotated rather than deleting the original message; group mutes
// become context-only notices that never wake the model.
func (a *App) handleNotice(ctx context.Context, ev *onebot.Event) {
	switch ev.NoticeType {
	case "group_recall":
		a.handleGroupRecall(ctx, ev)
	case "friend_recall":
		a.handleFriendRecall(ctx, ev)
	case "group_ban":
		a.handleGroupBan(ctx, ev)
	}
}

func (a *App) handleGroupRecall(ctx context.Context, ev *onebot.Event) {
	groupID := int64(ev.GroupID)
	messageID := int64(ev.MessageID)
	if groupID == 0 || messageID == 0 || !a.cfg.GroupAllowed(groupID) {
		return
	}
	sessionID := fmt.Sprintf("qq:group:%d", groupID)
	operatorID := int64(ev.OperatorID)
	authorID := int64(ev.UserID)
	marked, err := a.store.MarkMessageRecalled(ctx, sessionID, messageID, operatorID)
	if err != nil {
		a.log.Error("mark recalled message", "group_id", groupID, "message_id", messageID, "err", err)
		return
	}
	if marked {
		a.log.Info("group message recalled", "group_id", groupID, "message_id", messageID,
			"user_id", authorID, "operator_id", operatorID)
		// A self-recall needs no lookup: the prompt can compare the operator
		// with the sender. An admin/owner recall only carries a QQ, so resolve
		// the display name and role out of band to keep the event loop free.
		if operatorID != 0 && operatorID != authorID {
			a.resolveRecallOperator(ctx, sessionID, messageID, groupID, operatorID)
		}
	}
}

func (a *App) handleFriendRecall(ctx context.Context, ev *onebot.Event) {
	userID := int64(ev.UserID)
	messageID := int64(ev.MessageID)
	if userID == 0 || messageID == 0 || userID != a.cfg.OwnerQQ {
		return
	}
	sessionID := fmt.Sprintf("qq:private:%d", userID)
	marked, err := a.store.MarkMessageRecalled(ctx, sessionID, messageID, 0)
	if err != nil {
		a.log.Error("mark recalled private message", "user_id", userID, "message_id", messageID, "err", err)
		return
	}
	if marked {
		a.log.Info("private message recalled", "user_id", userID, "message_id", messageID)
	}
}

// resolveRecallOperator fetches the operator's group card and role in a
// goroutine: get_group_member_info is a network round trip and must not stall
// the single OneBot event loop. The message is already marked recalled with the
// operator QQ, so a prompt built before this completes still says who operated
// it, just without the nickname.
func (a *App) resolveRecallOperator(ctx context.Context, sessionID string, messageID, groupID, operatorID int64) {
	if a.getGroupMemberInfo == nil {
		return
	}
	go func() {
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		info, err := a.getGroupMemberInfo(callCtx, groupID, operatorID)
		if err != nil {
			a.log.Warn("resolve recall operator", "group_id", groupID, "operator_id", operatorID, "err", err)
			return
		}
		name := strings.TrimSpace(info.Card)
		if name == "" {
			name = strings.TrimSpace(info.Nickname)
		}
		if err := a.store.SetMessageRecallOperator(callCtx, sessionID, messageID, operatorID,
			name, model.NormalizeGroupRole(info.Role)); err != nil {
			a.log.Warn("store recall operator", "group_id", groupID, "operator_id", operatorID, "err", err)
		}
	}()
}

func (a *App) handleGroup(ctx context.Context, p *onebot.Parsed) {
	if !a.cfg.GroupAllowed(p.PeerID) {
		a.log.Debug("group not allowed", "group_id", p.PeerID, "group_name", p.GroupName)
		return
	}
	if p.Event.SelfID == 0 {
		p.Event.SelfID = onebot.Int64(a.onebot.SelfID())
	}
	if self := int64(p.Event.SelfID); self != 0 && p.SenderID == self {
		a.log.Debug("ignore self group message", "group_id", p.PeerID)
		return
	}
	session, err := a.store.EnsureSession(ctx, model.ChatGroup, p.PeerID, p.GroupName)
	if err != nil {
		a.log.Error("ensure group session", "err", err)
		return
	}
	if name, args, ok := parseCommand(p.Text); ok {
		if a.canHandleGroupCommand(p, name) {
			if a.handleGroupCommand(ctx, p, session, name, args) {
				return
			}
		} else if isQuietCommand(name) {
			// Quiet commands are privileged. Stay silent instead of letting an
			// unauthorized /bz fall through into the chat model.
			a.log.Debug("ignore quiet command from unauthorized sender",
				"group_id", p.PeerID, "sender_id", p.SenderID, "role", p.SenderRole)
			return
		}
	}
	// "@bot 闭嘴" is a member-level quiet request: any member may send it, so it
	// bypasses the privileged command gate and reuses /bz. The request is kept
	// in history so the model later knows why it went quiet.
	if isShutUpRequest(p) {
		if a.reply.AmnesiaActive(session.ID) {
			a.reply.AppendAmnesiaMessage(session.ID, amnesiaUserMessage(p, session))
		} else if _, _, err := a.ingestMessage(ctx, p, session); err != nil {
			a.log.Error("ingest shut up request", "group_id", p.PeerID, "err", err)
		}
		a.log.Info("group asked the bot to shut up", "group_id", p.PeerID,
			"sender_id", p.SenderID, "sender_role", p.SenderRole)
		a.handleGroupCommand(ctx, p, session, "bz", "")
		return
	}
	a.observeGroupRepeat(ctx, p, session)
	wake := reply.StripWakePrefix(p, a.cfg.Groups.Triggers.WakePrefix)
	if a.reply.AmnesiaActive(session.ID) {
		if a.reply.AppendAmnesiaMessage(session.ID, amnesiaUserMessage(p, session)) {
			a.submitGroupTrigger(ctx, p, session, wake)
			return
		}
	}
	_, inserted, err := a.ingestMessage(ctx, p, session)
	if err != nil {
		a.log.Error("ingest group message", "err", err)
		return
	}
	if !inserted {
		return
	}
	a.submitGroupTrigger(ctx, p, session, wake)
}

// shutUpKeyword quietens the bot for the default mute duration when a member
// mentions it and asks it to stop talking. Matching is intentionally literal:
// any message that mentions the bot and contains this word counts.
const shutUpKeyword = "闭嘴"

func isShutUpRequest(p *onebot.Parsed) bool {
	return p != nil && p.HasAtSelf() && strings.Contains(p.Text, shutUpKeyword)
}

func (a *App) submitGroupTrigger(ctx context.Context, p *onebot.Parsed, session *model.Session, wake bool) {
	reason, hint := reply.GroupTriggerReason(ctx, a.store, a.cfg, session.ID, p, wake)
	if reason == "" && a.cfg.Groups.Triggers.ReplyToBot && a.reply.AmnesiaActive(session.ID) &&
		a.reply.AmnesiaHasAssistantMessage(session.ID, p.QuoteID()) {
		reason = model.TriggerReplyToBot
	}
	if reason == "" {
		if proactive := a.reply.ProactiveReason(p.PeerID); proactive != "" {
			reason = proactive
			a.log.Debug("proactive group trigger", "group_id", p.PeerID, "reason", proactive)
		}
	}
	if reason == "" {
		return
	}
	selfID := int64(p.Event.SelfID)
	a.reply.Submit(model.Trigger{
		SessionID:        session.ID,
		Reason:           reason,
		Hint:             hint,
		TriggerMessageID: int64(p.MessageID),
		SenderID:         p.SenderID,
		SenderName:       p.SenderName,
		GroupName:        p.GroupName,
		SelfID:           selfID,
		At:               time.UnixMilli(p.TimeMS),
	}, p.PeerID, p.GroupName)
}

func amnesiaUserMessage(p *onebot.Parsed, session *model.Session) model.Message {
	senderID := p.SenderID
	var platformID *int64
	if p.MessageID != 0 {
		mid := p.MessageID
		platformID = &mid
	}
	return model.Message{
		SessionID:         session.ID,
		Role:              "user",
		SenderID:          &senderID,
		SenderName:        p.SenderName,
		SenderRole:        p.SenderRole,
		Parts:             append([]model.Part(nil), p.Parts...),
		PlatformMessageID: platformID,
		EventTime:         p.TimeMS,
		CreatedAt:         time.Now().UnixMilli(),
	}
}

func (a *App) handlePrivate(ctx context.Context, p *onebot.Parsed) {
	if p.PeerID != a.cfg.OwnerQQ || p.SenderID != a.cfg.OwnerQQ {
		a.log.Debug("ignore non-owner private message", "peer", p.PeerID, "sender", p.SenderID)
		return
	}
	if p.Event.SubType == "group" {
		// Group temp sessions need a different send path; keep them out of v1.
		a.log.Debug("ignore private temp message")
		return
	}
	session, err := a.store.EnsureSession(ctx, model.ChatPrivate, p.PeerID, p.SenderName)
	if err != nil {
		a.log.Error("ensure private session", "err", err)
		return
	}
	if name, args, ok := parseCommand(p.Text); ok {
		if a.handlePrivateCommand(ctx, p, session, name, args) {
			return
		}
	}
	if !a.agent.TryBeginUser(session.ID) {
		a.sendPrivate(ctx, session.PeerID, busyReply)
		return
	}
	a.downloadIncomingFiles(ctx, p)
	msg, inserted, err := a.ingestMessage(ctx, p, session)
	if err != nil {
		a.agent.ReleaseUser(session.ID)
		a.log.Error("ingest private message", "err", err)
		return
	}
	if !inserted {
		a.agent.ReleaseUser(session.ID)
		return
	}
	if !hasReplyText(p) {
		a.agent.ReleaseUser(session.ID)
		if ack := mediaAck(p.Parts); ack != "" {
			a.sendFixedReply(ctx, session, ack)
		}
		return
	}
	if !a.agent.SubmitUser(session, msg) {
		a.agent.ReleaseUser(session.ID)
		a.sendPrivate(ctx, session.PeerID, busyReply)
	}
}

const busyReply = "正在处理之前的任务，请等待，请在我处理完成后再次发送。"

// mediaAck describes a media-only message for the fixed acknowledgement. It
// returns "" for messages that are neither image nor file (stickers, faces).
func mediaAck(parts []model.Part) string {
	var image, file bool
	for _, part := range parts {
		switch part.Type {
		case model.PartImage:
			image = true
		case model.PartFile:
			file = true
		}
	}
	kind := ""
	switch {
	case image && file:
		kind = "图片/文件"
	case image:
		kind = "图片"
	case file:
		kind = "文件"
	default:
		return ""
	}
	return "我已收到你发送过来的" + kind + "，请问需要我做什么？"
}

// sendFixedReply sends a canned reply and records it so the next model turn
// sees the acknowledgement in history.
func (a *App) sendFixedReply(ctx context.Context, session *model.Session, text string) {
	if onebot.ShouldForwardText(text) {
		if _, err := a.onebot.SendPrivateForward(ctx, session.PeerID, a.cfg.BotName, []onebot.Segment{onebot.Text(text)}); err != nil {
			a.log.Error("send private ack forward", "user_id", session.PeerID, "err", err)
			return
		}
	} else if _, err := a.onebot.SendPrivate(ctx, session.PeerID, []onebot.Segment{onebot.Text(text)}); err != nil {
		a.log.Error("send private ack", "user_id", session.PeerID, "err", err)
		return
	}
	now := time.Now().UnixMilli()
	msg := &model.Message{
		SessionID:  session.ID,
		Role:       "assistant",
		SenderName: a.cfg.BotName,
		Parts:      []model.Part{{Type: model.PartText, Text: text}},
		EventTime:  now,
		CreatedAt:  now,
	}
	if _, _, err := a.store.InsertMessageWithImages(ctx, msg, nil); err != nil {
		a.log.Error("store private ack", "err", err)
	}
}

// hasReplyText reports whether a message carries visible text worth waking the
// model for. Pure images and pure files are stored as context only.
func (a *App) groupImageCaptionEnabled() bool {
	return a.cfg != nil && a.cfg.Image.Caption.Enabled &&
		a.cfg.LLM.VLM.BaseURL != "" && a.cfg.LLM.VLM.Model != ""
}

func hasReplyText(p *onebot.Parsed) bool {
	if p.ForwardExpanded {
		return true
	}
	for _, part := range p.Parts {
		if part.Type == model.PartText && strings.TrimSpace(part.Text) != "" {
			return true
		}
	}
	return false
}

func (a *App) ingestMessage(ctx context.Context, p *onebot.Parsed, session *model.Session) (*model.Message, bool, error) {
	assets := make([]model.ImageAsset, 0, len(p.Images))
	for _, ref := range p.Images {
		if ref.PartIndex < 0 || ref.PartIndex >= len(p.Parts) {
			continue
		}
		part := p.Parts[ref.PartIndex]
		if part.Type != model.PartImage || part.ImageID == "" {
			continue
		}
		assets = append(assets, model.ImageAsset{ID: part.ImageID, SourceURL: ref.URL})
	}
	senderID := p.SenderID
	var platformID *int64
	if p.MessageID != 0 {
		mid := p.MessageID
		platformID = &mid
	}
	msg := &model.Message{
		SessionID:         session.ID,
		Role:              "user",
		SenderID:          &senderID,
		SenderName:        p.SenderName,
		SenderRole:        p.SenderRole,
		Parts:             append([]model.Part(nil), p.Parts...),
		PlatformMessageID: platformID,
		EventTime:         p.TimeMS,
		CreatedAt:         time.Now().UnixMilli(),
	}
	if len(p.Event.Raw) > 0 {
		msg.Raw = string(p.Event.Raw)
	}
	id, inserted, err := a.store.InsertMessageWithImages(ctx, msg, assets)
	if err != nil {
		return nil, false, err
	}
	msg.ID = id
	if inserted {
		// Group models only consume captions. If captioning is not configured,
		// there is no reason to download group images; leaving the asset pending
		// renders as a placeholder in the prompt.
		enqueue := session.Kind != model.ChatGroup || a.groupImageCaptionEnabled()
		if enqueue {
			for _, asset := range assets {
				a.media.EnqueueDownload(asset.ID)
			}
		}
	}
	return msg, inserted, nil
}

// ---------------------------------------------------------------------------
// Commands
// ---------------------------------------------------------------------------

func parseCommand(text string) (name, args string, ok bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	body := strings.TrimPrefix(text, "/")
	if i := strings.IndexAny(body, " \t\n"); i >= 0 {
		args = strings.TrimSpace(body[i+1:])
		body = body[:i]
	}
	if i := strings.IndexByte(body, '@'); i >= 0 {
		body = body[:i]
	}
	name = strings.ToLower(strings.TrimSpace(body))
	return name, args, name != ""
}

// canHandleGroupCommand reports whether this sender may run a group command.
// /bz and /debz also accept the group owner and admins; every other command
// remains restricted to the bot owner.
func (a *App) canHandleGroupCommand(p *onebot.Parsed, name string) bool {
	if p.SenderID == a.cfg.OwnerQQ {
		return true
	}
	if isQuietCommand(name) {
		return isGroupModerator(p.SenderRole)
	}
	return false
}

func isQuietCommand(name string) bool {
	return name == "bz" || name == "debz"
}

func isGroupModerator(role string) bool {
	return role == model.GroupRoleOwner || role == model.GroupRoleAdmin
}

// parseMuteDuration accepts "30m", "1h30m" or an integer number of seconds.
// An empty argument defaults to 30 minutes.
func parseMuteDuration(raw string) (time.Duration, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return 30 * time.Minute, nil
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("duration must be positive")
		}
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration")
	}
	return d, nil
}

func formatMuteDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d <= 0 {
		return "0秒"
	}
	var b strings.Builder
	if days := int(d / (24 * time.Hour)); days > 0 {
		fmt.Fprintf(&b, "%d天", days)
		d -= time.Duration(days) * 24 * time.Hour
	}
	if hours := int(d / time.Hour); hours > 0 {
		fmt.Fprintf(&b, "%d小时", hours)
		d -= time.Duration(hours) * time.Hour
	}
	if minutes := int(d / time.Minute); minutes > 0 {
		fmt.Fprintf(&b, "%d分钟", minutes)
		d -= time.Duration(minutes) * time.Minute
	}
	if seconds := int(d / time.Second); seconds > 0 {
		fmt.Fprintf(&b, "%d秒", seconds)
	}
	return b.String()
}

func (a *App) handleGroupCommand(ctx context.Context, p *onebot.Parsed, session *model.Session, name, args string) bool {
	switch name {
	case "help":
		a.sendGroup(ctx, p.PeerID, groupHelp)
	case "sid":
		a.sendGroup(ctx, p.PeerID, fmt.Sprintf("群号：%d\n会话：%s", p.PeerID, session.ID))
	case "status":
		a.sendGroup(ctx, p.PeerID, a.statusText())
	case "clear":
		if a.reply.AmnesiaActive(session.ID) {
			a.reply.ClearAmnesiaMessages(session.ID)
			a.sendGroup(ctx, p.PeerID, "已清空临时失忆上下文。")
			return true
		}
		boundary, _ := a.store.MaxMessageID(ctx, session.ID)
		a.reply.SubmitControl(session.ID, p.PeerID, p.GroupName, func(cctx context.Context) error {
			n, err := a.store.ClearSessionUpTo(cctx, session.ID, boundary)
			if err != nil {
				return err
			}
			a.sendGroup(cctx, p.PeerID, fmt.Sprintf("已清空本群历史（删除 %d 条消息）。", n))
			return nil
		})
	case "lssy":
		if a.reply.ToggleAmnesia(session.ID) {
			a.sendGroup(ctx, p.PeerID, "已进入临时失忆状态。当前上下文全新，发送 /lssy 恢复原来的上下文。")
		} else {
			a.sendGroup(ctx, p.PeerID, "已退出临时失忆状态，恢复之前的群聊上下文。")
		}
	case "bz":
		d, err := parseMuteDuration(args)
		if err != nil {
			a.sendGroup(ctx, p.PeerID, "用法：/bz 30m（也可以写 1800 表示秒）；/debz 解除。")
			break
		}
		a.reply.MuteGroup(p.PeerID, d)
		a.sendGroup(ctx, p.PeerID,
			fmt.Sprintf("好，接下来 %s内不主动说话；有人 @ 我仍会回复。", formatMuteDuration(d)))
	case "debz":
		if a.reply.UnmuteGroup(p.PeerID) {
			a.sendGroup(ctx, p.PeerID, "已解除闭嘴状态，恢复主动回复。")
		} else {
			a.sendGroup(ctx, p.PeerID, "当前没有处于闭嘴状态。")
		}
	default:
		a.sendGroup(ctx, p.PeerID, "指令不存在：/"+name)
	}
	return true
}

func (a *App) handlePrivateCommand(ctx context.Context, p *onebot.Parsed, session *model.Session, name, args string) bool {
	switch name {
	case "help":
		a.sendPrivate(ctx, session.PeerID, privateHelp)
	case "clear":
		boundary, _ := a.store.MaxMessageID(ctx, session.ID)
		a.agent.SubmitControl(session.ID, func(cctx context.Context) error {
			n, err := a.store.ClearSessionUpTo(cctx, session.ID, boundary)
			if err != nil {
				a.sendPrivate(cctx, session.PeerID, "清空失败："+err.Error())
				return err
			}
			a.sendPrivate(cctx, session.PeerID, fmt.Sprintf("已清空私聊历史（删除 %d 条消息）。", n))
			return nil
		})
	case "tasks":
		a.listTasks(ctx, session)
	case "schedules":
		a.listSchedules(ctx, session)
	case "status":
		a.sendPrivate(ctx, session.PeerID, a.statusText())
	default:
		a.sendPrivate(ctx, session.PeerID, "指令不存在：/"+name)
	}
	return true
}

func (a *App) listTasks(ctx context.Context, session *model.Session) {
	tasks, err := a.store.ListTasks(ctx, session.ID, 20)
	if err != nil {
		a.sendPrivate(ctx, session.PeerID, "读取任务失败："+err.Error())
		return
	}
	if len(tasks) == 0 {
		a.sendPrivate(ctx, session.PeerID, "没有任务。")
		return
	}
	var b strings.Builder
	for _, t := range tasks {
		fmt.Fprintf(&b, "#%s [%s] %s\n", shortID(t.ID), taskStatusWord(t.Status), t.Title)
	}
	a.sendPrivate(ctx, session.PeerID, strings.TrimSpace(b.String()))
}

func (a *App) listSchedules(ctx context.Context, session *model.Session) {
	schedules, err := a.store.ListScheduledTasks(ctx, session.ID, 50)
	if err != nil {
		a.sendPrivate(ctx, session.PeerID, "读取定时任务失败："+err.Error())
		return
	}
	if len(schedules) == 0 {
		a.sendPrivate(ctx, session.PeerID, "没有定时任务。")
		return
	}
	var b strings.Builder
	for i := range schedules {
		s := &schedules[i]
		fmt.Fprintf(&b, "#%s %s — %s\n", shortID(s.ID),
			schedule.DescribeTask(s, a.cfg.Loc), s.Title)
	}
	a.sendPrivate(ctx, session.PeerID, strings.TrimSpace(b.String()))
}

func taskStatusWord(s string) string {
	switch s {
	case model.TaskRunning:
		return "进行中"
	case model.TaskAbnormal:
		return "异常退出"
	default:
		return "已结束"
	}
}

func (a *App) statusText() string {
	up := time.Since(a.started).Round(time.Second)
	conn := "未连接"
	if a.onebot.Connected() {
		conn = "已连接"
	}
	return fmt.Sprintf("Mebot 运行中 %s\nOneBot：%s\n模型：%s", up, conn, a.cfg.LLM.Group.Model)
}

// ---------------------------------------------------------------------------
// Sending helpers
// ---------------------------------------------------------------------------

func (a *App) sendGroup(ctx context.Context, groupID int64, text string) {
	if onebot.ShouldForwardText(text) {
		if _, err := a.onebot.SendGroupForward(ctx, groupID, a.cfg.BotName, []onebot.Segment{onebot.Text(text)}); err != nil {
			a.log.Error("send group forward", "group_id", groupID, "err", err)
			return
		}
		a.reply.MarkBotSpoke(groupID)
		return
	}
	if _, err := a.onebot.SendGroup(ctx, groupID, []onebot.Segment{onebot.Text(text)}); err != nil {
		a.log.Error("send group text", "group_id", groupID, "err", err)
		return
	}
	a.reply.MarkBotSpoke(groupID)
}

func (a *App) sendPrivate(ctx context.Context, userID int64, text string) {
	if onebot.ShouldForwardText(text) {
		if _, err := a.onebot.SendPrivateForward(ctx, userID, a.cfg.BotName, []onebot.Segment{onebot.Text(text)}); err != nil {
			a.log.Error("send private forward", "user_id", userID, "err", err)
		}
		return
	}
	if _, err := a.onebot.SendPrivate(ctx, userID, []onebot.Segment{onebot.Text(text)}); err != nil {
		a.log.Error("send private text", "user_id", userID, "err", err)
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// Health serves a small liveness/status endpoint.
func (a *App) Health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":               true,
		"uptime_seconds":   int(time.Since(a.started).Seconds()),
		"onebot_connected": a.onebot.Connected(),
		"self_id":          a.onebot.SelfID(),
	})
}

// Close shuts down subsystems owned by the app.
func (a *App) Close() {
	if a.reply != nil {
		a.reply.Close()
	}
	if a.agent != nil {
		a.agent.Close()
	}
	if a.media != nil {
		a.media.Close()
	}
}

const groupHelp = `群聊命令（/bz、/debz 群主/管理员可用，其余仅主人）：
/clear   清空本群对话
/lssy    切换临时失忆状态
/bz 30m  关闭主动回复（到时自动恢复；有人 @ 仍会回复）
/debz    解除关闭主动回复
/sid     查看群号与会话 id
/status  查看运行状态
/help    显示本帮助

任何成员在消息里 @ 我 并带上“闭嘴”，等同于 /bz 30m`

const privateHelp = `私聊命令：
/clear            清空私聊历史
/tasks            查看任务
/schedules        查看定时任务
/status           查看运行状态
/help             帮助`
