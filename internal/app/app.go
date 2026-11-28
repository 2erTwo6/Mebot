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
	"unicode/utf8"

	"github.com/2erTwo6/mebot/internal/agent"
	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/media"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/reply"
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

	started time.Time
}

// New constructs the application after all subsystems have been created.
func New(cfg *config.Config, log *slog.Logger, st *store.Store, ob *onebot.Server, mp *media.Pipeline, re *reply.Engine, am *agent.Manager) *App {
	if log == nil {
		log = slog.Default()
	}
	return &App{
		cfg:     cfg,
		log:     log.With("component", "app"),
		store:   st,
		onebot:  ob,
		media:   mp,
		reply:   re,
		agent:   am,
		started: time.Now(),
	}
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
	case "notice", "request":
		return
	default:
		return
	}
	p, err := onebot.Parse(ev)
	if err != nil {
		a.log.Debug("skip unsupported message", "err", err)
		return
	}
	switch p.Kind {
	case model.ChatGroup:
		a.handleGroup(ctx, p)
	case model.ChatPrivate:
		a.handlePrivate(ctx, p)
	}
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
	conv, err := a.store.EnsureGroupConversation(ctx, session.ID, p.GroupName)
	if err != nil {
		a.log.Error("ensure group conversation", "err", err)
		return
	}
	if name, args, ok := parseCommand(p.Text); ok && p.SenderID == a.cfg.OwnerQQ {
		if a.handleGroupCommand(ctx, p, session, conv, name, args) {
			return
		}
	}
	wake := reply.StripWakePrefix(p, a.cfg.Groups.Triggers.WakePrefix)
	_, inserted, err := a.ingestMessage(ctx, p, session, conv)
	if err != nil {
		a.log.Error("ingest group message", "err", err)
		return
	}
	if !inserted {
		return
	}
	reason, hint := reply.GroupTriggerReason(ctx, a.store, a.cfg, session.ID, p, wake)
	if reason == "" {
		return
	}
	selfID := int64(p.Event.SelfID)
	a.reply.Submit(model.Trigger{
		SessionID:        session.ID,
		ConversationID:   conv.ID,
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
	conv, err := a.store.GetActiveConversation(ctx, session.ID)
	if err != nil {
		a.log.Error("load private conversation", "err", err)
		return
	}
	if name, args, ok := parseCommand(p.Text); ok {
		if a.handlePrivateCommand(ctx, p, session, conv, name, args) {
			return
		}
	}
	if conv == nil {
		conv, err = a.store.CreatePrivateConversation(ctx, session.ID, titleFromText(p.Text))
		if err != nil {
			a.log.Error("create private conversation", "err", err)
			return
		}
	}
	msg, inserted, err := a.ingestMessage(ctx, p, session, conv)
	if err != nil {
		a.log.Error("ingest private message", "err", err)
		return
	}
	if inserted {
		a.agent.SubmitUser(session, conv, msg)
	}
}

func (a *App) ingestMessage(ctx context.Context, p *onebot.Parsed, session *model.Session, conv *model.Conversation) (*model.Message, bool, error) {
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
		ConversationID:    conv.ID,
		Role:              "user",
		SenderID:          &senderID,
		SenderName:        p.SenderName,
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
		for _, asset := range assets {
			a.media.EnqueueDownload(asset.ID)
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

func (a *App) handleGroupCommand(ctx context.Context, p *onebot.Parsed, session *model.Session, conv *model.Conversation, name, args string) bool {
	switch name {
	case "help":
		a.sendGroup(ctx, p.PeerID, groupHelp)
	case "sid":
		a.sendGroup(ctx, p.PeerID, fmt.Sprintf("群号：%d\n会话：%s\n对话：%s", p.PeerID, session.ID, conv.ID))
	case "status":
		a.sendGroup(ctx, p.PeerID, a.statusText())
	case "clear":
		a.reply.SubmitControl(session.ID, conv.ID, p.PeerID, p.GroupName, func(cctx context.Context) error {
			n, err := a.store.ClearConversation(cctx, conv.ID)
			if err != nil {
				return err
			}
			a.sendGroup(cctx, p.PeerID, fmt.Sprintf("已清空群对话（删除 %d 条消息）。", n))
			return nil
		})
	default:
		return false
	}
	return true
}

func (a *App) handlePrivateCommand(ctx context.Context, p *onebot.Parsed, session *model.Session, conv *model.Conversation, name, args string) bool {
	switch name {
	case "help":
		a.sendPrivate(ctx, session.PeerID, privateHelp)
	case "new":
		title := strings.TrimSpace(args)
		if title == "" {
			title = "新对话"
		}
		a.agent.SubmitControl(session.ID, "", func(cctx context.Context) error {
			c, err := a.store.CreatePrivateConversation(cctx, session.ID, title)
			if err != nil {
				a.sendPrivate(cctx, session.PeerID, "新建对话失败："+err.Error())
				return err
			}
			a.sendPrivate(cctx, session.PeerID, fmt.Sprintf("已新建并切换到对话「%s」(#%s)。", title, shortID(c.ID)))
			return nil
		})
	case "list":
		a.listConversations(ctx, session)
	case "switch":
		a.switchConversation(ctx, session, args)
	case "clear":
		if conv == nil {
			a.sendPrivate(ctx, session.PeerID, "当前没有对话。")
			return true
		}
		a.agent.SubmitControl(session.ID, conv.ID, func(cctx context.Context) error {
			n, err := a.store.ClearConversation(cctx, conv.ID)
			if err != nil {
				a.sendPrivate(cctx, session.PeerID, "清空失败："+err.Error())
				return err
			}
			a.sendPrivate(cctx, session.PeerID, fmt.Sprintf("已清空当前对话（删除 %d 条消息）。", n))
			return nil
		})
	case "del":
		if conv == nil || strings.TrimSpace(args) == "" {
			a.sendPrivate(ctx, session.PeerID, "用法：/del <序号|对话id前缀>")
			return true
		}
		target, err := a.findConversation(ctx, session.ID, args)
		if err != nil {
			a.sendPrivate(ctx, session.PeerID, err.Error())
			return true
		}
		a.agent.SubmitControl(session.ID, "", func(cctx context.Context) error {
			if err := a.store.DeleteConversation(cctx, session.ID, target.ID); err != nil {
				a.sendPrivate(cctx, session.PeerID, "删除失败："+err.Error())
				return err
			}
			a.sendPrivate(cctx, session.PeerID, fmt.Sprintf("已删除对话「%s」。", target.Title))
			return nil
		})
	case "cancel":
		taskID := strings.TrimSpace(args)
		if taskID == "" {
			n, err := a.agent.CancelAllActive(ctx, session.ID)
			if err != nil {
				a.sendPrivate(ctx, session.PeerID, "取消失败："+err.Error())
			} else {
				a.sendPrivate(ctx, session.PeerID, fmt.Sprintf("已取消 %d 个任务。", n))
			}
			return true
		}
		t, err := a.agent.FindTask(ctx, session.ID, taskID)
		if err != nil {
			a.sendPrivate(ctx, session.PeerID, "找不到任务。")
			return true
		}
		if err := a.agent.CancelTask(ctx, session.ID, t.ID); err != nil {
			a.sendPrivate(ctx, session.PeerID, "取消失败："+err.Error())
		} else {
			a.sendPrivate(ctx, session.PeerID, "已请求取消任务 #"+shortID(t.ID))
		}
	case "tasks":
		a.listTasks(ctx, session)
	case "status":
		a.sendPrivate(ctx, session.PeerID, a.statusText())
	default:
		return false
	}
	return true
}

func (a *App) listConversations(ctx context.Context, session *model.Session) {
	convs, err := a.store.ListConversations(ctx, session.ID)
	if err != nil {
		a.sendPrivate(ctx, session.PeerID, "读取对话失败："+err.Error())
		return
	}
	if len(convs) == 0 {
		a.sendPrivate(ctx, session.PeerID, "还没有对话。发送任意消息会自动新建。")
		return
	}
	active := ""
	if c, _ := a.store.GetActiveConversation(ctx, session.ID); c != nil {
		active = c.ID
	}
	var b strings.Builder
	for i, c := range convs {
		mark := " "
		if c.ID == active {
			mark = "*"
		}
		fmt.Fprintf(&b, "%s%d. %s (#%s)\n", mark, i+1, c.Title, shortID(c.ID))
	}
	a.sendPrivate(ctx, session.PeerID, strings.TrimSpace(b.String()))
}

func (a *App) switchConversation(ctx context.Context, session *model.Session, args string) {
	if strings.TrimSpace(args) == "" {
		a.sendPrivate(ctx, session.PeerID, "用法：/switch <序号|对话id前缀>")
		return
	}
	target, err := a.findConversation(ctx, session.ID, args)
	if err != nil {
		a.sendPrivate(ctx, session.PeerID, err.Error())
		return
	}
	a.agent.SubmitControl(session.ID, "", func(cctx context.Context) error {
		if err := a.store.SetActiveConversation(cctx, session.ID, target.ID); err != nil {
			a.sendPrivate(cctx, session.PeerID, "切换失败："+err.Error())
			return err
		}
		a.sendPrivate(cctx, session.PeerID, fmt.Sprintf("已切换到对话「%s」。", target.Title))
		return nil
	})
}

func (a *App) findConversation(ctx context.Context, sessionID, ref string) (*model.Conversation, error) {
	ref = strings.TrimSpace(strings.TrimPrefix(ref, "#"))
	convs, err := a.store.ListConversations(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if n, err := strconv.Atoi(ref); err == nil && n >= 1 && n <= len(convs) {
		return &convs[n-1], nil
	}
	for i := range convs {
		if convs[i].ID == ref || strings.HasPrefix(convs[i].ID, ref) {
			return &convs[i], nil
		}
	}
	return nil, fmt.Errorf("找不到对话 %q", ref)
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
		fmt.Fprintf(&b, "#%s [%s] %s\n", shortID(t.ID), t.Status, t.Title)
	}
	a.sendPrivate(ctx, session.PeerID, strings.TrimSpace(b.String()))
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
	for _, chunk := range splitText(text, 3500) {
		if _, err := a.onebot.SendGroup(ctx, groupID, []onebot.Segment{onebot.Text(chunk)}); err != nil {
			a.log.Error("send group text", "group_id", groupID, "err", err)
			return
		}
	}
}

func (a *App) sendPrivate(ctx context.Context, userID int64, text string) {
	for _, chunk := range splitText(text, 3500) {
		if _, err := a.onebot.SendPrivate(ctx, userID, []onebot.Segment{onebot.Text(chunk)}); err != nil {
			a.log.Error("send private text", "user_id", userID, "err", err)
			return
		}
	}
}

func splitText(s string, maxBytes int) []string {
	if maxBytes <= 0 {
		maxBytes = 3500
	}
	var out []string
	for len(s) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			cut = maxBytes
		}
		out = append(out, strings.TrimSpace(s[:cut]))
		s = s[cut:]
	}
	if strings.TrimSpace(s) != "" {
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

func titleFromText(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "新对话"
	}
	r := []rune(s)
	if len(r) > 20 {
		r = r[:20]
		return string(r) + "…"
	}
	return string(r)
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

const groupHelp = `群聊命令（仅主人）：
/clear  清空本群对话
/sid    查看群号与会话 id
/status 查看运行状态
/help   显示本帮助`

const privateHelp = `私聊命令：
/new [标题]       新建并切换对话
/list             列出对话
/switch <序号|id> 切换对话
/clear            清空当前对话
/del <序号|id>    删除对话
/cancel [任务id]  取消任务（省略则取消全部）
/tasks            查看任务
/status           运行状态
/help             本帮助`
