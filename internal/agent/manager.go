// Package agent implements Mebot's private-chat frontdesk/worker split.
//
// The frontdesk agent is the only component that speaks to the user. It owns
// dispatch/list/get/cancel tools. A worker runs each task in a fresh context
// with shell/file/web tools and never has access to the OneBot send API.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

// Sender is the private-message send surface.
type Sender interface {
	SendPrivate(ctx context.Context, userID int64, message []onebot.Segment) (int64, error)
}

type turnKind int

const (
	turnUser turnKind = iota
	turnDelivery
	turnControl
)

type turn struct {
	kind           turnKind
	messageID      int64
	conversationID string
	control        func(context.Context) error
}

// Manager owns private session workers and the worker task pool.
type Manager struct {
	store        *store.Store
	cfg          *config.Config
	orchestrator *llm.Client
	worker       *llm.Client
	api          Sender
	log          *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	sessions map[string]*sessionWorker
	closed   bool

	taskCh  chan string
	taskMu  sync.Mutex
	cancels map[string]context.CancelFunc
}

// New creates the private agent manager.
func New(st *store.Store, cfg *config.Config, orchestrator, worker *llm.Client, api Sender, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{
		store:        st,
		cfg:          cfg,
		orchestrator: orchestrator,
		worker:       worker,
		api:          api,
		log:          log.With("component", "agent"),
		sessions:     make(map[string]*sessionWorker),
		taskCh:       make(chan string, 64),
		cancels:      make(map[string]context.CancelFunc),
	}
}

// Start launches the worker pool.
func (m *Manager) Start(parent context.Context) {
	m.ctx, m.cancel = context.WithCancel(parent)
	for i := 0; i < m.cfg.Agent.MaxParallelTasks; i++ {
		m.wg.Add(1)
		go m.taskLoop()
	}
}

// Close cancels running tasks and waits for all goroutines.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()
	if m.cancel != nil {
		m.cancel()
	}
	m.taskMu.Lock()
	for _, cancel := range m.cancels {
		cancel()
	}
	m.taskMu.Unlock()
	m.wg.Wait()
}

// SubmitUser enqueues a private user turn.
func (m *Manager) SubmitUser(session *model.Session, conversation *model.Conversation, msg *model.Message) {
	if msg == nil || conversation == nil {
		return
	}
	w := m.ensureWorker(session.ID)
	if w == nil {
		return
	}
	m.enqueue(w, turn{kind: turnUser, messageID: msg.ID, conversationID: conversation.ID})
}

// SubmitControl enqueues a control operation in the session's turn order.
func (m *Manager) SubmitControl(sessionID, conversationID string, fn func(context.Context) error) {
	w := m.ensureWorker(sessionID)
	if w == nil {
		return
	}
	m.enqueue(w, turn{kind: turnControl, conversationID: conversationID, control: fn})
}

// SubmitDelivery asks the frontdesk to report all pending task results for a
// session. Calls are coalesced while a delivery is already queued.
func (m *Manager) SubmitDelivery(sessionID string) {
	w := m.ensureWorker(sessionID)
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.deliveryPending {
		w.mu.Unlock()
		return
	}
	w.deliveryPending = true
	w.mu.Unlock()
	if !m.enqueue(w, turn{kind: turnDelivery}) {
		w.mu.Lock()
		w.deliveryPending = false
		w.mu.Unlock()
	}
}

func (m *Manager) enqueue(w *sessionWorker, t turn) bool {
	select {
	case w.ch <- t:
		return true
	default:
		m.log.Warn("private session queue full; dropping turn", "session", w.sessionID)
		return false
	}
}

// Dispatch creates a task and schedules it. The frontdesk is expected to tell
// the user that the task is running; the result arrives asynchronously.
func (m *Manager) Dispatch(ctx context.Context, sessionID, conversationID, title, instructions string) (*model.Task, error) {
	tasks, err := m.store.ListTasks(ctx, sessionID, 100)
	if err != nil {
		return nil, err
	}
	active := 0
	for _, t := range tasks {
		if t.Status == model.TaskQueued || t.Status == model.TaskRunning {
			active++
		}
	}
	if active >= m.cfg.Agent.MaxTasksPerUser {
		return nil, fmt.Errorf("too many active tasks (%d)", active)
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = "未命名任务"
	}
	t := &model.Task{
		ID:             uuid.NewString(),
		SessionID:      sessionID,
		ConversationID: conversationID,
		Title:          title,
		Instructions:   instructions,
		Status:         model.TaskQueued,
	}
	if err := m.store.CreateTask(ctx, t); err != nil {
		return nil, err
	}
	select {
	case m.taskCh <- t.ID:
	default:
		_ = m.store.FinishTask(ctx, t.ID, model.TaskFailed, "", "task queue full", nil)
		return nil, errors.New("task queue is full")
	}
	return t, nil
}

// CancelTask cancels a queued or running task owned by sessionID.
func (m *Manager) CancelTask(ctx context.Context, sessionID, taskID string) error {
	t, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if t == nil || t.SessionID != sessionID {
		return errors.New("task not found")
	}
	switch t.Status {
	case model.TaskQueued:
		if err := m.store.FinishTask(ctx, t.ID, model.TaskCancelled, "", "cancelled by user", t.Artifacts); err != nil {
			return err
		}
		m.SubmitDelivery(sessionID)
		return nil
	case model.TaskRunning:
		m.taskMu.Lock()
		cancel := m.cancels[taskID]
		m.taskMu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil
	default:
		return fmt.Errorf("task is already %s", t.Status)
	}
}

// CancelAllActive cancels every queued/running task in a session.
func (m *Manager) CancelAllActive(ctx context.Context, sessionID string) (int, error) {
	tasks, err := m.store.ListTasks(ctx, sessionID, 100)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, t := range tasks {
		if t.Status == model.TaskQueued || t.Status == model.TaskRunning {
			if err := m.CancelTask(ctx, sessionID, t.ID); err == nil {
				n++
			}
		}
	}
	return n, nil
}

// GetTask returns a task owned by the session.
func (m *Manager) GetTask(ctx context.Context, sessionID, taskID string) (*model.Task, error) {
	t, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if t == nil || t.SessionID != sessionID {
		return nil, errors.New("task not found")
	}
	return t, nil
}

// ListTasks returns recent tasks for the session.
func (m *Manager) ListTasks(ctx context.Context, sessionID string, limit int) ([]model.Task, error) {
	return m.store.ListTasks(ctx, sessionID, limit)
}

func (m *Manager) taskLoop() {
	defer m.wg.Done()
	for {
		select {
		case <-m.ctx.Done():
			return
		case id := <-m.taskCh:
			m.runTask(id)
		}
	}
}

func (m *Manager) runTask(id string) {
	ctx, cancel := context.WithTimeout(m.ctx, m.cfg.Agent.TaskTimeout.D())
	defer cancel()
	t, err := m.store.GetTask(ctx, id)
	if err != nil || t == nil {
		m.log.Error("load task", "task", id, "err", err)
		return
	}
	if t.Status != model.TaskQueued {
		return
	}
	m.taskMu.Lock()
	m.cancels[id] = cancel
	m.taskMu.Unlock()
	defer func() {
		m.taskMu.Lock()
		delete(m.cancels, id)
		m.taskMu.Unlock()
	}()

	if err := m.store.StartTask(ctx, id); err != nil {
		m.log.Error("start task", "task", id, "err", err)
		return
	}
	runID := uuid.NewString()
	_ = m.store.CreateAgentRun(ctx, runID, t.SessionID, t.ID, "worker", m.worker.Model(), store.NowMS())

	result, artifacts, transcript, usage, runErr := m.executeWorker(ctx, t)
	status := model.TaskSucceeded
	errText := ""
	if runErr != nil {
		errText = runErr.Error()
		switch {
		case errors.Is(runErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
			status = model.TaskCancelled
		default:
			status = model.TaskFailed
		}
	}
	if strings.TrimSpace(result) == "" {
		if status == model.TaskSucceeded {
			result = "任务完成，但执行 agent 没有返回报告。"
		}
	}
	transcriptJSON, _ := json.Marshal(transcript)
	_ = m.store.FinishAgentRun(ctx, runID, status, string(transcriptJSON), errText, usage.PromptTokens, usage.CompletionTokens)
	if err := m.store.FinishTask(ctx, id, status, result, errText, artifacts); err != nil {
		m.log.Error("finish task", "task", id, "err", err)
	}
	m.log.Info("task finished", "task", id, "status", status, "title", t.Title)
	m.SubmitDelivery(t.SessionID)
}

func (m *Manager) ensureWorker(sessionID string) *sessionWorker {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	if w, ok := m.sessions[sessionID]; ok {
		return w
	}
	w := &sessionWorker{
		manager:   m,
		sessionID: sessionID,
		ch:        make(chan turn, 32),
	}
	m.sessions[sessionID] = w
	m.wg.Add(1)
	go w.run()
	return w
}

type sessionWorker struct {
	manager   *Manager
	sessionID string
	ch        chan turn

	mu              sync.Mutex
	deliveryPending bool
}

func (w *sessionWorker) run() {
	defer w.manager.wg.Done()
	for {
		select {
		case <-w.manager.ctx.Done():
			return
		case t := <-w.ch:
			switch t.kind {
			case turnUser:
				w.handleUser(t)
			case turnDelivery:
				w.mu.Lock()
				w.deliveryPending = false
				w.mu.Unlock()
				w.handleDelivery(t)
			case turnControl:
				if t.control != nil {
					if err := t.control(w.manager.ctx); err != nil {
						w.manager.log.Error("private control failed", "session", w.sessionID, "err", err)
					}
				}
			}
		}
	}
}

func (m *Manager) taskSummary(ctx context.Context, sessionID string) string {
	tasks, err := m.store.ListTasks(ctx, sessionID, 10)
	if err != nil || len(tasks) == 0 {
		return "最近没有任务。"
	}
	var b strings.Builder
	b.WriteString("最近任务（# 后为任务 id 前缀）：\n")
	for _, t := range tasks {
		short := t.ID
		if len(short) > 8 {
			short = short[:8]
		}
		fmt.Fprintf(&b, "- #%s [%s] %s", short, t.Status, t.Title)
		if t.DeliveryError != "" {
			b.WriteString("（交付失败：" + t.DeliveryError + "）")
		}
		if t.Status == model.TaskSucceeded && t.Result != "" && t.DeliveredAt == 0 {
			b.WriteString("（结果待汇报）")
		}
		b.WriteString("\n")
	}
	return b.String()
}
