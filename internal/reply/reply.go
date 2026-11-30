// Package reply implements group-chat triggering and the per-group serial
// reply worker.
package reply

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/format"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/prompt"
	"github.com/2erTwo6/mebot/internal/store"
	"github.com/2erTwo6/mebot/internal/websearch"
)

// Sender is the OneBot send surface used by group replies.
type Sender interface {
	SendGroup(ctx context.Context, groupID int64, message []onebot.Segment) (int64, error)
}

// Engine owns one goroutine per active group.
type Engine struct {
	store  *store.Store
	cfg    *config.Config
	llm    *llm.Client
	search *websearch.Client
	api    Sender
	log    *slog.Logger

	mu      sync.Mutex
	workers map[string]*groupWorker
	closed  bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

type request struct {
	trigger *model.Trigger
	control func(context.Context) error
}

const (
	groupImageWaitTimeout  = 60 * time.Second
	groupImagePollInterval = 100 * time.Millisecond
)

type groupWorker struct {
	engine    *Engine
	sessionID string
	groupID   int64
	groupName string
	ch        chan request
	mu        sync.Mutex
	lastReply time.Time
}

// New creates a group reply engine.
func New(st *store.Store, cfg *config.Config, client *llm.Client, api Sender, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	return &Engine{
		store:   st,
		cfg:     cfg,
		llm:     client,
		api:     api,
		log:     log.With("component", "reply"),
		workers: make(map[string]*groupWorker),
	}
}

// SetWebSearch enables the optional web tools for group chat. The frontdesk
// never receives them; workers get the same tools through the agent manager.
func (e *Engine) SetWebSearch(client *websearch.Client) {
	e.search = client
}

// Start creates the engine context.
func (e *Engine) Start(parent context.Context) {
	e.ctx, e.cancel = context.WithCancel(parent)
}

// Close stops all per-group workers.
func (e *Engine) Close() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	if e.cancel != nil {
		e.cancel()
	}
	e.wg.Wait()
}

// Submit enqueues a group trigger. It is safe to call from the ingest
// goroutine and coalesces bursts in the group worker.
func (e *Engine) Submit(t model.Trigger, groupID int64, groupName string) {
	w := e.worker(t.SessionID, groupID, groupName)
	if w == nil {
		return
	}
	select {
	case w.ch <- request{trigger: &t}:
	default:
		e.log.Warn("group worker queue full; dropping trigger", "group_id", groupID, "reason", t.Reason)
	}
}

// SubmitControl enqueues a conversation-mutating control operation (such as
// /clear) behind any in-flight generation for this group.
func (e *Engine) SubmitControl(sessionID string, groupID int64, groupName string, fn func(context.Context) error) {
	w := e.worker(sessionID, groupID, groupName)
	if w == nil {
		return
	}
	select {
	case w.ch <- request{control: fn}:
	default:
		e.log.Warn("group worker queue full; dropping control", "group_id", groupID)
	}
}

func (e *Engine) worker(sessionID string, groupID int64, groupName string) *groupWorker {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	if w, ok := e.workers[sessionID]; ok {
		w.mu.Lock()
		if groupName != "" {
			w.groupName = groupName
		}
		w.mu.Unlock()
		return w
	}
	w := &groupWorker{
		engine:    e,
		sessionID: sessionID,
		groupID:   groupID,
		groupName: groupName,
		ch:        make(chan request, 32),
	}
	e.workers[sessionID] = w
	e.wg.Add(1)
	go w.run()
	return w
}

func (w *groupWorker) run() {
	defer w.engine.wg.Done()
	for {
		select {
		case <-w.engine.ctx.Done():
			return
		case req := <-w.ch:
			if req.control != nil {
				if err := req.control(w.engine.ctx); err != nil {
					w.engine.log.Error("group control failed", "session", w.sessionID, "err", err)
				}
				continue
			}
			if req.trigger == nil {
				continue
			}
			latest := req.trigger
			controls := make([]func(context.Context) error, 0, 2)
			// Drain bursts: merge consecutive triggers, keep controls for after
			// the reply so a /clear never overtakes a generation that started
			// before it.
		drain:
			for {
				select {
				case next := <-w.ch:
					if next.trigger != nil {
						latest = mergeTriggers(latest, next.trigger)
					} else if next.control != nil {
						controls = append(controls, next.control)
					}
				default:
					break drain
				}
			}
			w.reply(latest)
			for _, fn := range controls {
				if err := fn(w.engine.ctx); err != nil {
					w.engine.log.Error("group control failed", "session", w.sessionID, "err", err)
				}
			}
		}
	}
}

func mergeTriggers(a, b *model.Trigger) *model.Trigger {
	// Prefer the most direct reason and the newest message boundary.
	rank := func(r model.TriggerReason) int {
		switch r {
		case model.TriggerMention:
			return 4
		case model.TriggerReplyToBot:
			return 3
		case model.TriggerWakePrefix:
			return 2
		case model.TriggerKeyword:
			return 1
		default:
			return 0
		}
	}
	merged := *b
	if rank(a.Reason) > rank(b.Reason) {
		merged.Reason = a.Reason
		merged.Hint = a.Hint
	}
	if a.TriggerMessageID > merged.TriggerMessageID {
		merged.TriggerMessageID = a.TriggerMessageID
	}
	return &merged
}

func (w *groupWorker) reply(t *model.Trigger) {
	if w.engine.llm == nil {
		return
	}
	// Respect cooldown by waiting instead of dropping; the snapshot below will
	// include messages that arrived while waiting.
	if cd := w.engine.cfg.Groups.Reply.Cooldown.D(); cd > 0 {
		w.mu.Lock()
		last := w.lastReply
		w.mu.Unlock()
		if wait := cd - time.Since(last); wait > 0 {
			select {
			case <-w.engine.ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}
	w.waitForTriggerImages(w.engine.ctx, t)
	w.mu.Lock()
	groupName := w.groupName
	w.mu.Unlock()
	maxID, err := w.engine.store.MaxMessageID(w.engine.ctx, w.sessionID)
	if err != nil || maxID == 0 {
		if err != nil {
			w.engine.log.Error("snapshot max message id", "err", err)
		}
		return
	}
	messages, err := w.engine.store.ListMessagesUpTo(w.engine.ctx, w.sessionID, maxID, 0)
	if err != nil {
		w.engine.log.Error("load snapshot", "err", err)
		return
	}
	images, quotes, err := w.snapshotAssets(messages)
	if err != nil {
		w.engine.log.Error("load snapshot assets", "err", err)
		return
	}
	promptMessages := prompt.BuildGroup(messages, prompt.GroupOptions{
		BotName:   w.engine.cfg.BotName,
		Persona:   w.engine.cfg.Persona,
		GroupName: groupName,
		GroupID:   w.groupID,
		SelfID:    t.SelfID,
		Now:       time.Now(),
		Trigger:   *t,
		Images:    images,
		Quotes:    quotes,
		WebSearch: w.engine.search != nil,
	})
	var tools []llm.Tool
	if w.engine.search != nil {
		tools = websearch.Tools()
	}
	genCtx := w.engine.ctx
	if len(tools) > 0 {
		var cancel context.CancelFunc
		genCtx, cancel = context.WithTimeout(genCtx, groupToolTimeout)
		defer cancel()
	}
	text, err := w.completeGroup(genCtx, promptMessages, tools)
	if err != nil {
		w.engine.log.Error("group llm failed", "group_id", w.groupID, "reason", t.Reason, "err", err)
		if t.Reason == model.TriggerMention || t.Reason == model.TriggerReplyToBot || t.Reason == model.TriggerWakePrefix {
			_, _ = w.engine.api.SendGroup(w.engine.ctx, w.groupID, []onebot.Segment{onebot.Text("模型调用失败，稍后再试。")})
		}
		return
	}
	text = strings.TrimSpace(text)
	text = strings.TrimSpace(strings.ReplaceAll(text, "<silent/>", ""))
	if text == "" {
		return
	}
	if !w.send(text, t) {
		return
	}
	w.mu.Lock()
	w.lastReply = time.Now()
	w.mu.Unlock()
}

// waitForTriggerImages holds this group's LLM turn until every image attached
// to the triggering message has finished captioning or failed. Group models
// only receive captions, so generating earlier would force a placeholder.
func (w *groupWorker) waitForTriggerImages(ctx context.Context, t *model.Trigger) {
	if t == nil || t.TriggerMessageID == 0 || !w.groupCaptionEnabled() {
		return
	}
	msg, err := w.engine.store.GetMessageByPlatformID(ctx, w.sessionID, t.TriggerMessageID)
	if err != nil {
		w.engine.log.Warn("load trigger message for image wait", "group_id", w.groupID, "err", err)
		return
	}
	if msg == nil {
		return
	}
	ids := make([]string, 0, 4)
	seen := make(map[string]bool)
	for _, part := range msg.Parts {
		if part.Type != model.PartImage || part.ImageID == "" || seen[part.ImageID] {
			continue
		}
		seen[part.ImageID] = true
		ids = append(ids, part.ImageID)
	}
	if len(ids) == 0 {
		return
	}
	deadline := time.Now().Add(groupImageWaitTimeout)
	for {
		ready := true
		for _, id := range ids {
			if !w.groupImageReady(ctx, id) {
				ready = false
				break
			}
		}
		if ready {
			return
		}
		if time.Now().After(deadline) {
			w.engine.log.Warn("group image wait timed out", "group_id", w.groupID, "images", len(ids))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(groupImagePollInterval):
		}
	}
}

func (w *groupWorker) groupCaptionEnabled() bool {
	cfg := w.engine.cfg
	if cfg == nil || !cfg.Image.Caption.Enabled {
		return false
	}
	return cfg.LLM.VLM.BaseURL != "" && cfg.LLM.VLM.Model != ""
}

func (w *groupWorker) groupImageReady(ctx context.Context, id string) bool {
	a, err := w.engine.store.GetImage(ctx, id)
	if err != nil {
		return false
	}
	if a == nil {
		return true
	}
	if a.CanonicalID != "" {
		canonical, err := w.engine.store.GetImage(ctx, a.CanonicalID)
		if err != nil {
			return false
		}
		if canonical == nil {
			return true
		}
		a = canonical
	}
	return a.Status == model.ImageDone || a.Status == model.ImageFailed
}

func (w *groupWorker) send(text string, t *model.Trigger) bool {
	display := format.StripMarkdown(text)
	display, explicitQuoteID := parseQuotePrefix(display)
	if strings.TrimSpace(display) == "" {
		return true
	}

	var firstPlatformID *int64
	if onebot.ShouldForwardText(display) {
		forwarder, ok := w.engine.api.(groupForwardSender)
		if !ok {
			w.engine.log.Error("send group forward failed", "group_id", w.groupID, "err", "sender does not support merged forward")
			return false
		}
		content := parseMentionSegments(display)
		if len(content) == 0 {
			content = []onebot.Segment{onebot.Text(display)}
		}
		msgID, err := forwarder.SendGroupForward(w.engine.ctx, w.groupID, w.engine.cfg.BotName, content)
		if err != nil {
			w.engine.log.Error("send group forward failed", "group_id", w.groupID, "err", err)
			return false
		}
		if msgID != 0 {
			mid := msgID
			firstPlatformID = &mid
		}
	} else {
		segments := make([]onebot.Segment, 0, 3)
		// An explicit model-chosen quote takes precedence over the automatic
		// "reply to trigger" behavior.
		quoteID := int64(0)
		if explicitQuoteID != 0 {
			quoteID = explicitQuoteID
		} else if w.engine.cfg.Groups.Reply.Quote {
			quoteID = t.TriggerMessageID
		}
		if quoteID != 0 {
			segments = append(segments, onebot.Reply(quoteID))
		}
		if w.engine.cfg.Groups.Reply.AtSender && t.SenderID != 0 {
			segments = append(segments, onebot.At(t.SenderID), onebot.Text(" "))
		}
		segments = append(segments, parseMentionSegments(display)...)
		msgID, err := w.engine.api.SendGroup(w.engine.ctx, w.groupID, segments)
		if err != nil {
			w.engine.log.Error("send group reply failed", "group_id", w.groupID, "err", err)
			return false
		}
		if msgID != 0 {
			mid := msgID
			firstPlatformID = &mid
		}
	}
	// Store the original Markdown so the model's own history keeps the rich
	// form, while QQ only ever sees the cleaned text.
	now := time.Now().UnixMilli()
	msg := &model.Message{
		SessionID:         w.sessionID,
		Role:              "assistant",
		SenderName:        w.engine.cfg.BotName,
		Parts:             []model.Part{{Type: model.PartText, Text: text}},
		PlatformMessageID: firstPlatformID,
		EventTime:         now,
		CreatedAt:         now,
	}
	if _, _, err := w.engine.store.InsertMessageWithImages(w.engine.ctx, msg, nil); err != nil {
		w.engine.log.Error("store group reply", "err", err)
	}
	_ = w.engine.store.TouchSessionBotReply(w.engine.ctx, w.sessionID, time.Now().UnixMilli())
	return true
}

func (w *groupWorker) snapshotAssets(messages []model.Message) (map[string]model.ImageAsset, map[int64]model.Message, error) {
	imageIDs := make([]string, 0)
	quoteIDs := make([]int64, 0)
	for _, m := range messages {
		for _, p := range m.Parts {
			if p.Type == model.PartImage && p.ImageID != "" {
				imageIDs = append(imageIDs, p.ImageID)
			}
			if p.Type == model.PartReply && p.MessageID != 0 {
				quoteIDs = append(quoteIDs, p.MessageID)
			}
		}
	}
	images, err := w.engine.store.ListImagesByIDs(w.engine.ctx, imageIDs)
	if err != nil {
		return nil, nil, err
	}
	// Duplicates resolve through canonical assets; make sure those are in the
	// map too.
	extra := make([]string, 0)
	for _, a := range images {
		if a.CanonicalID != "" {
			extra = append(extra, a.CanonicalID)
		}
	}
	if len(extra) > 0 {
		canon, err := w.engine.store.ListImagesByIDs(w.engine.ctx, extra)
		if err != nil {
			return nil, nil, err
		}
		for id, a := range canon {
			images[id] = a
		}
	}
	quotes, err := w.engine.store.ListMessagesByPlatformIDs(w.engine.ctx, w.sessionID, quoteIDs)
	if err != nil {
		return nil, nil, err
	}
	return images, quotes, nil
}

// GroupTriggerReason inspects a parsed message and returns the strongest
// trigger reason, or "".
func GroupTriggerReason(ctx context.Context, st *store.Store, cfg *config.Config, sessionID string, p *onebot.Parsed, wakeMatched bool) (model.TriggerReason, string) {
	if p.IsSelfEcho {
		return "", ""
	}
	if p.SenderID != 0 && p.SenderID == int64(p.Event.SelfID) {
		return "", ""
	}
	if cfg.Groups.Triggers.Mention && p.HasAtSelf() {
		return model.TriggerMention, ""
	}
	if cfg.Groups.Triggers.ReplyToBot && p.QuoteID() != 0 {
		if m, err := st.GetMessageByPlatformID(ctx, sessionID, p.QuoteID()); err == nil && m != nil && m.Role == "assistant" {
			return model.TriggerReplyToBot, ""
		}
	}
	if wakeMatched {
		return model.TriggerWakePrefix, ""
	}
	for _, kw := range cfg.Groups.Triggers.Keywords {
		if kw == "" {
			continue
		}
		if strings.Contains(strings.ToLower(p.Text), strings.ToLower(kw)) {
			return model.TriggerKeyword, "消息命中了关键词「" + kw + "」"
		}
	}
	return "", ""
}

// StripWakePrefix removes a wake prefix from the first text parts and reports
// whether it matched.
func StripWakePrefix(p *onebot.Parsed, prefixes []string) bool {
	for _, prefix := range prefixes {
		if prefix == "" || !strings.HasPrefix(p.Text, prefix) {
			continue
		}
		remaining := len(prefix)
		for i := range p.Parts {
			if p.Parts[i].Type != model.PartText || remaining == 0 {
				continue
			}
			text := p.Parts[i].Text
			if remaining >= len(text) {
				remaining -= len(text)
				p.Parts[i].Text = ""
				continue
			}
			p.Parts[i].Text = text[remaining:]
			remaining = 0
		}
		p.Text = strings.TrimSpace(strings.TrimPrefix(p.Text, prefix))
		return true
	}
	return false
}

// groupForwardSender is implemented by the production OneBot client.
type groupForwardSender interface {
	SendGroupForward(ctx context.Context, groupID int64, senderName string, content []onebot.Segment) (int64, error)
}
