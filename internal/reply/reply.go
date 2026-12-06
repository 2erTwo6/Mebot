// Package reply implements group-chat triggering and the per-group serial
// reply worker.
package reply

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand"
	"regexp"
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
	judge  *llm.Client
	search *websearch.Client
	api    Sender
	log    *slog.Logger

	presence    *presenceTracker
	mute        *muteTracker
	nowTime     func() time.Time
	randomFloat func() float64
	// sleep pauses between split segments. It reports false when the engine
	// shuts down before the pause ends; tests replace it to stay fast.
	sleep func(context.Context, time.Duration) bool

	mu      sync.Mutex
	workers map[string]*groupWorker
	closed  bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	amnesiaMu sync.Mutex
	amnesia   map[string]*amnesiaState
}

type request struct {
	trigger *model.Trigger
	control func(context.Context) error
}

type amnesiaState struct {
	active   bool
	summary  string
	messages []model.Message
}

const (
	groupImageWaitTimeout  = 60 * time.Second
	groupImagePollInterval = 100 * time.Millisecond
)

// Segment replies are separated by a random pause in this range so a split
// answer reads like several natural chat lines rather than one burst.
const (
	segmentMinPause = 1500 * time.Millisecond
	segmentMaxPause = 3500 * time.Millisecond
)

var reParagraphBreak = regexp.MustCompile(`\n[ \t]*\n+`)

type groupWorker struct {
	engine    *Engine
	sessionID string
	groupID   int64
	groupName string

	queueMu sync.Mutex
	queue   []request
	wake    chan struct{}

	mu        sync.Mutex
	lastReply time.Time
}

// New creates a group reply engine.
func New(st *store.Store, cfg *config.Config, client *llm.Client, api Sender, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	return &Engine{
		store:       st,
		cfg:         cfg,
		llm:         client,
		api:         api,
		log:         log.With("component", "reply"),
		presence:    newPresenceTracker(),
		mute:        newMuteTracker(),
		nowTime:     time.Now,
		randomFloat: rand.Float64,
		sleep:       sleepCtx,
		workers:     make(map[string]*groupWorker),
		amnesia:     make(map[string]*amnesiaState),
	}
}

// sleepCtx waits for d unless ctx is cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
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
// goroutine; the queue never blocks and, while the engine is running, never
// drops a trigger.
func (e *Engine) Submit(t model.Trigger, groupID int64, groupName string) {
	w := e.worker(t.SessionID, groupID, groupName)
	if w == nil {
		return
	}
	w.enqueue(request{trigger: &t})
}

// SubmitControl enqueues a conversation-mutating control operation (such as
// /clear) behind any in-flight generation for this group.
func (e *Engine) SubmitControl(sessionID string, groupID int64, groupName string, fn func(context.Context) error) {
	w := e.worker(sessionID, groupID, groupName)
	if w == nil {
		return
	}
	w.enqueue(request{control: fn})
}

// ToggleAmnesia switches one group into or out of temporary amnesia. Every
// entry starts from a completely empty in-memory context. The normal persisted
// history is not modified.
func (e *Engine) ToggleAmnesia(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	e.amnesiaMu.Lock()
	defer e.amnesiaMu.Unlock()
	st := e.amnesia[sessionID]
	if st != nil && st.active {
		st.active = false
		st.summary = ""
		st.messages = nil
		return false
	}
	e.amnesia[sessionID] = &amnesiaState{active: true}
	return true
}

// AmnesiaActive reports whether the group is currently using its ephemeral
// context.
func (e *Engine) AmnesiaActive(sessionID string) bool {
	e.amnesiaMu.Lock()
	defer e.amnesiaMu.Unlock()
	st := e.amnesia[sessionID]
	return st != nil && st.active
}

// AppendAmnesiaMessage adds one user message to the ephemeral group context.
func (e *Engine) AppendAmnesiaMessage(sessionID string, msg model.Message) bool {
	e.amnesiaMu.Lock()
	defer e.amnesiaMu.Unlock()
	st := e.amnesia[sessionID]
	if st == nil || !st.active {
		return false
	}
	st.messages = append(st.messages, msg)
	return true
}

// AppendAmnesiaAssistant adds the bot reply to the ephemeral context.
func (e *Engine) AppendAmnesiaAssistant(sessionID, text string, platformMessageID *int64, contextTrace string) {
	e.amnesiaMu.Lock()
	defer e.amnesiaMu.Unlock()
	st := e.amnesia[sessionID]
	if st == nil || !st.active || strings.TrimSpace(text) == "" {
		return
	}
	now := time.Now().UnixMilli()
	st.messages = append(st.messages, model.Message{
		SessionID:         sessionID,
		Role:              "assistant",
		SenderName:        e.cfg.BotName,
		Parts:             []model.Part{{Type: model.PartText, Text: text}},
		PlatformMessageID: platformMessageID,
		EventTime:         now,
		CreatedAt:         now,
		ContextTrace:      contextTrace,
	})
}

// AmnesiaHasAssistantMessage reports whether a quoted message belongs to the
// current ephemeral assistant history.
func (e *Engine) AmnesiaHasAssistantMessage(sessionID string, platformMessageID int64) bool {
	e.amnesiaMu.Lock()
	defer e.amnesiaMu.Unlock()
	st := e.amnesia[sessionID]
	if st == nil || !st.active || platformMessageID == 0 {
		return false
	}
	for _, m := range st.messages {
		if m.Role == "assistant" && m.PlatformMessageID != nil && *m.PlatformMessageID == platformMessageID {
			return true
		}
	}
	return false
}

// AmnesiaSnapshot returns the ephemeral messages and summary for one group.
func (e *Engine) AmnesiaSnapshot(sessionID string) ([]model.Message, string, bool) {
	e.amnesiaMu.Lock()
	defer e.amnesiaMu.Unlock()
	st := e.amnesia[sessionID]
	if st == nil || !st.active {
		return nil, "", false
	}
	return append([]model.Message(nil), st.messages...), st.summary, true
}

// ClearAmnesiaMessages clears only the ephemeral context.
func (e *Engine) ClearAmnesiaMessages(sessionID string) {
	e.amnesiaMu.Lock()
	defer e.amnesiaMu.Unlock()
	st := e.amnesia[sessionID]
	if st != nil && st.active {
		st.summary = ""
		st.messages = nil
	}
}

// ApplyAmnesiaCompression replaces the first consumed ephemeral messages with
// the new rolling summary.
func (e *Engine) ApplyAmnesiaCompression(sessionID, summary string, consumed int) {
	e.amnesiaMu.Lock()
	defer e.amnesiaMu.Unlock()
	st := e.amnesia[sessionID]
	if st == nil || !st.active || consumed <= 0 {
		return
	}
	if consumed > len(st.messages) {
		consumed = len(st.messages)
	}
	st.messages = append([]model.Message(nil), st.messages[consumed:]...)
	st.summary = summary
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
		wake:      make(chan struct{}, 1),
	}
	e.workers[sessionID] = w
	e.wg.Add(1)
	go w.run()
	return w
}

// enqueue appends a request and wakes the worker. The queue is intentionally
// unbounded: scenario mode can enqueue one judge request per group message and
// no message may be dropped just because a reply is slow.
func (w *groupWorker) enqueue(req request) {
	w.queueMu.Lock()
	w.queue = append(w.queue, req)
	w.queueMu.Unlock()
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *groupWorker) takeAll() []request {
	w.queueMu.Lock()
	defer w.queueMu.Unlock()
	if len(w.queue) == 0 {
		return nil
	}
	reqs := w.queue
	w.queue = nil
	return reqs
}

func (w *groupWorker) run() {
	defer w.engine.wg.Done()
	for {
		select {
		case <-w.engine.ctx.Done():
			return
		case <-w.wake:
		}
		for {
			reqs := w.takeAll()
			if len(reqs) == 0 {
				break
			}
			w.process(reqs)
			select {
			case <-w.engine.ctx.Done():
				return
			default:
			}
		}
	}
}

// process applies requests in arrival order. Adjacent explicit triggers still
// coalesce as before, but proactive/scenario triggers never merge: every
// message inside the scenario window deserves its own judge decision. Controls
// run in place, so /clear never overtakes a generation that started before it.
func (w *groupWorker) process(reqs []request) {
	for i := 0; i < len(reqs); {
		if w.engine.ctx.Err() != nil {
			return
		}
		req := reqs[i]
		if req.control != nil {
			if err := req.control(w.engine.ctx); err != nil {
				w.engine.log.Error("group control failed", "session", w.sessionID, "err", err)
			}
			i++
			continue
		}
		if req.trigger == nil {
			i++
			continue
		}
		trigger := req.trigger
		j := i + 1
		for j < len(reqs) && reqs[j].trigger != nil && mergeableTriggers(trigger, reqs[j].trigger) {
			trigger = mergeTriggers(trigger, reqs[j].trigger)
			j++
		}
		w.reply(trigger)
		i = j
	}
}

func mergeableTriggers(a, b *model.Trigger) bool {
	return !model.IsProactiveReason(a.Reason) && !model.IsProactiveReason(b.Reason)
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
	// /bz suppresses only unprompted replies. Mentions and other direct
	// triggers still go through while the group is muted.
	if model.IsProactiveReason(t.Reason) && w.engine.GroupMuted(w.groupID) {
		return
	}
	// Scenario replies are gated by a dedicated judge model: only ratings at or
	// above the configured threshold wake the group model.
	if t.Reason == model.TriggerScenario && !w.scenarioJudgeAllows(w.engine.ctx, t) {
		return
	}
	// Respect cooldown for direct triggers by waiting instead of dropping; the
	// snapshot below will include messages that arrived while waiting.
	// Proactive/scenario triggers intentionally bypass pacing: the judge decides
	// each scenario message on its own, and an accepted one must not wait.
	if !model.IsProactiveReason(t.Reason) {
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
	}
	if !w.engine.AmnesiaActive(w.sessionID) {
		w.waitForTriggerImages(w.engine.ctx, t)
	}
	w.mu.Lock()
	groupName := w.groupName
	w.mu.Unlock()
	messages, summary, amnesia, err := w.loadGroupContext()
	if err != nil {
		w.engine.log.Error("load group context", "group_id", w.groupID, "err", err)
		return
	}
	if len(messages) == 0 {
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
		Summary:   summary,
		Trigger:   *t,
		Images:    images,
		Quotes:    quotes,
		WebSearch: w.engine.search != nil,
		Segment:   w.engine.cfg.Groups.Reply.Segment,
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
	text, promptTokens, toolTrace, err := w.completeGroup(genCtx, promptMessages, tools)
	if err != nil {
		w.engine.log.Error("group llm failed", "group_id", w.groupID, "reason", t.Reason, "err", err)
		if t.Reason == model.TriggerMention || t.Reason == model.TriggerReplyToBot || t.Reason == model.TriggerWakePrefix {
			if _, sendErr := w.engine.api.SendGroup(w.engine.ctx, w.groupID, []onebot.Segment{onebot.Text("模型调用失败，稍后再试。")}); sendErr == nil {
				w.engine.MarkBotSpoke(w.groupID)
			}
		}
		return
	}
	text = strings.TrimSpace(text)
	if text == "" || model.IsNoneReply(text) {
		return
	}
	// A /bz may have arrived while this proactive generation was running.
	// Drop the result instead of speaking after the group asked for quiet.
	if model.IsProactiveReason(t.Reason) && w.engine.GroupMuted(w.groupID) {
		return
	}
	if w.send(text, t, amnesia, marshalGroupTrace(toolTrace)) {
		// Proactive sends must not delay a later direct reply through the
		// cooldown gate.
		if !model.IsProactiveReason(t.Reason) {
			w.mu.Lock()
			w.lastReply = time.Now()
			w.mu.Unlock()
		}
	}
	w.maybeCompressContext(w.engine.ctx, messages, summary, images, amnesia, promptTokens)
}

// loadGroupContext loads either the persisted group history after the rolling
// summary boundary or the current ephemeral amnesia context.
func (w *groupWorker) loadGroupContext() ([]model.Message, string, bool, error) {
	if messages, summary, active := w.engine.AmnesiaSnapshot(w.sessionID); active {
		return messages, summary, true, nil
	}
	maxID, err := w.engine.store.MaxMessageID(w.engine.ctx, w.sessionID)
	if err != nil {
		return nil, "", false, err
	}
	if maxID == 0 {
		return nil, "", false, nil
	}
	summary, coveredUntil, err := w.engine.store.GetGroupContextSummary(w.engine.ctx, w.sessionID)
	if err != nil {
		return nil, "", false, err
	}
	messages, err := w.engine.store.ListMessagesAfterUpTo(w.engine.ctx, w.sessionID, coveredUntil, maxID, 0)
	return messages, summary, false, err
}

// maybeCompressContext implements the group-only token budget gate. The input
// token count comes directly from the provider response, never from local
// estimation.
func (w *groupWorker) maybeCompressContext(ctx context.Context, messages []model.Message, summary string, images map[string]model.ImageAsset, amnesia bool, promptTokens int) {
	budget := w.engine.cfg.LLM.Group.ContextBudget
	if budget <= 0 || promptTokens <= budget || len(messages) == 0 {
		return
	}
	count := len(messages) / 4
	if count < 1 {
		count = 1
	}
	chunk := messages[:count]
	newSummary, err := w.summarizeContext(ctx, summary, chunk, images)
	if err != nil {
		w.engine.log.Error("compress group context", "group_id", w.groupID, "err", err)
		return
	}
	if amnesia {
		w.engine.ApplyAmnesiaCompression(w.sessionID, newSummary, count)
		return
	}
	lastID := chunk[len(chunk)-1].ID
	if err := w.engine.store.SetGroupContextSummary(ctx, w.sessionID, newSummary, lastID); err != nil {
		w.engine.log.Error("store group context summary", "group_id", w.groupID, "err", err)
	}
}

func summaryMessageText(m model.Message, images map[string]model.ImageAsset) string {
	var b strings.Builder
	for _, p := range m.Parts {
		switch p.Type {
		case model.PartText:
			b.WriteString(p.Text)
		case model.PartAt:
			if p.Name != "" {
				b.WriteString("@" + p.Name)
			} else {
				fmt.Fprintf(&b, "@%d", p.QQ)
			}
		case model.PartReply:
			b.WriteString("[引用]")
		case model.PartFile:
			if p.FilePath != "" {
				fmt.Fprintf(&b, "[文件: %s %s]", p.FileName, p.FilePath)
			} else if p.FileName != "" {
				fmt.Fprintf(&b, "[文件: %s]", p.FileName)
			} else {
				b.WriteString("[文件]")
			}
		case model.PartImage:
			b.WriteString(prompt.GroupImageText(p.ImageID, images))
		default:
			b.WriteString(p.Text)
		}
	}
	if trace := summaryTraceText(m.ContextTrace); trace != "" {
		b.WriteString("\n[工具过程] " + trace)
	}
	return b.String()
}

func (w *groupWorker) summarizeContext(ctx context.Context, existing string, messages []model.Message, images map[string]model.ImageAsset) (string, error) {
	var history strings.Builder
	for _, m := range messages {
		who := m.SenderName
		if m.HasNotice() {
			who = "群管理"
		} else if m.Role == "assistant" {
			who = "Mebot"
		} else if who == "" {
			who = "群友"
		}
		text := strings.TrimSpace(summaryMessageText(m, images))
		if text == "" {
			text = model.UnavailablePlaceholder
		}
		fmt.Fprintf(&history, "%s：%s\n", who, text)
	}
	prompt := strings.Builder{}
	prompt.WriteString("请把下面的群聊记录压缩成简洁、客观的中文概要。保留参与者、关键事实、决定、偏好、未完成事项和后续需要知道的上下文；不要编造，不要输出分析过程。\n")
	if strings.TrimSpace(existing) != "" {
		prompt.WriteString("\n已有概要：\n")
		prompt.WriteString(existing)
	}
	prompt.WriteString("\n\n新增聊天记录：\n")
	prompt.WriteString(history.String())
	prompt.WriteString("\n请输出合并后的新概要。")
	cctx, cancel := context.WithTimeout(ctx, groupToolTimeout)
	defer cancel()
	resp, err := w.engine.llm.Complete(cctx, llm.Request{Messages: []llm.Message{
		llm.SystemText("你是一个群聊上下文压缩器，只输出概要正文。"),
		llm.UserText(prompt.String()),
	}})
	if err != nil {
		return "", err
	}
	summary := strings.TrimSpace(resp.Content)
	if summary == "" {
		return "", fmt.Errorf("summarizer returned empty content")
	}
	return summary, nil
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

func (w *groupWorker) groupMessageExists(platformMessageID int64) bool {
	if platformMessageID == 0 {
		return false
	}
	msg, err := w.engine.store.GetMessageByPlatformID(w.engine.ctx, w.sessionID, platformMessageID)
	return err == nil && msg != nil
}

func (w *groupWorker) send(text string, t *model.Trigger, amnesia bool, contextTrace string) bool {
	if model.IsNoneReply(text) {
		// <NONE> means "stay silent". It is deliberately never stored: keeping
		// it would teach the model that silent turns are part of the history
		// and bias later proactive judgments.
		return true
	}
	display := format.StripMarkdown(text)
	display, explicitQuoteID := parseQuotePrefix(display)
	display, metadataID := parseMetadataPrefix(display)
	if metadataID != 0 && explicitQuoteID == 0 && w.groupMessageExists(metadataID) {
		explicitQuoteID = metadataID
	}
	display = strings.TrimSpace(display)
	if display == "" {
		return true
	}

	// Segment mode sends every Markdown paragraph as its own QQ message. A
	// single paragraph keeps the original one-message behavior.
	segments := []string{display}
	if w.engine.cfg.Groups.Reply.Segment {
		if parts := splitParagraphs(display); len(parts) > 1 {
			segments = parts
		}
	}
	firstPlatformID, ok := w.sendSegments(segments, t, explicitQuoteID)
	if !ok {
		return false
	}
	// Store the original Markdown so the model's own history keeps the rich
	// form, while QQ only ever sees the cleaned text. A segmented reply stays
	// one assistant message and keeps the first platform message id.
	w.persistGroupAssistant(text, t, amnesia, contextTrace, firstPlatformID)
	return true
}

// splitParagraphs splits display text at blank lines (two or more newlines,
// optionally separated by spaces or tabs), trimming each paragraph.
func splitParagraphs(text string) []string {
	parts := reParagraphBreak.Split(text, -1)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// segmentPause returns the randomized pause between two split messages.
func (w *groupWorker) segmentPause() time.Duration {
	spread := segmentMaxPause - segmentMinPause
	return segmentMinPause + time.Duration(w.engine.randomFloat()*float64(spread))
}

// sendSegments delivers the paragraphs in order. Quote and @ decorations are
// attached to the first message only, and later messages wait for a random
// 1.5-3.5s pause. It returns the first platform message id and whether every
// segment was sent.
func (w *groupWorker) sendSegments(segments []string, t *model.Trigger, explicitQuoteID int64) (*int64, bool) {
	var firstPlatformID *int64
	for i, display := range segments {
		if i > 0 && !w.engine.sleep(w.engine.ctx, w.segmentPause()) {
			return firstPlatformID, false
		}
		msgID, err := w.sendSegment(display, t, explicitQuoteID, i == 0)
		if err != nil {
			w.engine.log.Error("send group reply failed", "group_id", w.groupID, "segment", i+1, "err", err)
			return firstPlatformID, false
		}
		if i == 0 && msgID != 0 {
			mid := msgID
			firstPlatformID = &mid
		}
		// Any successful bot message refreshes the scenario window, including
		// repeats, command output and proactive replies.
		w.engine.MarkBotSpoke(w.groupID)
	}
	return firstPlatformID, true
}

// sendSegment sends exactly one QQ message. Long paragraphs still use the
// merged-forward path; only the first paragraph carries the reply quote and
// the optional at-sender decoration.
func (w *groupWorker) sendSegment(display string, t *model.Trigger, explicitQuoteID int64, first bool) (int64, error) {
	if onebot.ShouldForwardText(display) {
		forwarder, ok := w.engine.api.(groupForwardSender)
		if !ok {
			return 0, fmt.Errorf("sender does not support merged forward")
		}
		content := parseMentionSegments(display)
		if len(content) == 0 {
			content = []onebot.Segment{onebot.Text(display)}
		}
		return forwarder.SendGroupForward(w.engine.ctx, w.groupID, w.engine.cfg.BotName, content)
	}
	segments := make([]onebot.Segment, 0, 3)
	if first {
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
	}
	segments = append(segments, parseMentionSegments(display)...)
	return w.engine.api.SendGroup(w.engine.ctx, w.groupID, segments)
}

func (w *groupWorker) persistGroupAssistant(text string, t *model.Trigger, amnesia bool, contextTrace string, platformMessageID *int64) {
	if amnesia {
		w.engine.AppendAmnesiaAssistant(w.sessionID, text, platformMessageID, contextTrace)
		return
	}
	now := time.Now().UnixMilli()
	msg := &model.Message{
		SessionID:         w.sessionID,
		Role:              "assistant",
		SenderName:        w.engine.cfg.BotName,
		Parts:             []model.Part{{Type: model.PartText, Text: text}},
		PlatformMessageID: platformMessageID,
		EventTime:         now,
		CreatedAt:         now,
		ContextTrace:      contextTrace,
	}
	if _, _, err := w.engine.store.InsertMessageWithImages(w.engine.ctx, msg, nil); err != nil {
		w.engine.log.Error("store group reply", "err", err)
	}
	_ = w.engine.store.TouchSessionBotReply(w.engine.ctx, w.sessionID, time.Now().UnixMilli())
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
