// Package agent implements Mebot's private frontdesk/worker split.
//
// The frontdesk is the only component that speaks to the user. It owns file
// reading, task dispatch, task inspection, delivery and answer tools. Each task gets a fresh worker with bash/read_image/ask tools and a
// private workspace; a worker never has access to the OneBot send API.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/format"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/prompt"
	"github.com/2erTwo6/mebot/internal/store"
	"github.com/2erTwo6/mebot/internal/timeutil"
	"github.com/2erTwo6/mebot/internal/websearch"
)

// Sender is the private-message surface: text and file uploads.
type Sender interface {
	SendPrivate(ctx context.Context, userID int64, message []onebot.Segment) (int64, error)
	UploadPrivateFile(ctx context.Context, userID int64, path, name string) error
}

// privateForwardSender is implemented by the production OneBot client.
type privateForwardSender interface {
	SendPrivateForward(ctx context.Context, userID int64, senderName string, content []onebot.Segment) (int64, error)
}

type turnKind int

const (
	turnUser turnKind = iota
	turnNotice
	turnControl
)

type turn struct {
	kind      turnKind
	messageID int64
	text      string
	control   func(context.Context) error
}

// Manager owns per-session frontdesk workers and the worker task slots.
type Manager struct {
	store     *store.Store
	cfg       *config.Config
	frontdesk *llm.Client
	worker    *llm.Client
	search    *websearch.Client
	skillsDir string
	api       Sender
	log       *slog.Logger
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	mu        sync.Mutex
	sessions  map[string]*sessionWorker
	runs      map[string]*taskRun
	asks      map[string]*pendingAsk
	closed    bool
	ready     func() bool

	// bashScope confines each worker command to its own systemd scope, and
	// bashMemMax is the memory cap applied to that scope (0 means uncapped).
	bashScope  *bashScope
	bashMemMax int64

	abnormalMu sync.Mutex
	schedMu    sync.Mutex
	schedFail  map[string]*scheduleFailure
}

// New creates the private agent manager.
func New(st *store.Store, cfg *config.Config, frontdesk, worker *llm.Client, api Sender, log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	m := &Manager{
		store:     st,
		cfg:       cfg,
		frontdesk: frontdesk,
		worker:    worker,
		api:       api,
		log:       log.With("component", "agent"),
		sessions:  make(map[string]*sessionWorker),
		runs:      make(map[string]*taskRun),
		asks:      make(map[string]*pendingAsk),
		schedFail: make(map[string]*scheduleFailure),
	}
	m.bashMemMax = resolveBashMemoryMax(cfg.Agent.BashMemoryMax)
	m.bashScope = newBashScopeFunc(m.log, m.bashMemMax)
	return m
}

// SetWebSearch enables the optional web_search/web_extract tools for backend
// workers. The frontdesk never receives them.
func (m *Manager) SetWebSearch(client *websearch.Client) {
	m.search = client
}

// SetSkillsDir points the manager at the on-disk skill library. The directory
// is rescanned before every task, so skills created during one task are visible
// to the next one without a restart.
func (m *Manager) SetSkillsDir(dir string) {
	m.skillsDir = dir
}

// Start prepares the manager context and starts the scheduled-task loop.
func (m *Manager) Start(parent context.Context) {
	m.ctx, m.cancel = context.WithCancel(parent)
	_ = os.MkdirAll(m.cfg.Agent.Workspace, 0o755)
	_ = os.MkdirAll(m.cfg.Agent.Outbox, 0o755)
	m.wg.Add(1)
	go m.scheduleLoop()
}

// Close cancels every running task and waits for goroutines.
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
	m.wg.Wait()
}

// SubmitUser enqueues a private user turn. The caller should have reserved the
// session with TryBeginUser, so a busy frontdesk never queues two generations.
func (m *Manager) SubmitUser(session *model.Session, msg *model.Message) bool {
	if msg == nil {
		return false
	}
	w := m.ensureWorker(session.ID)
	if w == nil {
		return false
	}
	return m.enqueue(w, turn{kind: turnUser, messageID: msg.ID})
}

// SubmitControl enqueues a conversation-mutating operation in turn order.
func (m *Manager) SubmitControl(sessionID string, fn func(context.Context) error) {
	w := m.ensureWorker(sessionID)
	if w == nil {
		return
	}
	m.enqueue(w, turn{kind: turnControl, control: fn})
}

// Dispatch starts a worker for the task and returns immediately. When all
// slots are busy it fails instead of queueing: task states stay exactly
// running / finished / abnormal.
func (m *Manager) Dispatch(ctx context.Context, session *model.Session, title, instructions string) (*model.Task, error) {
	return m.dispatch(ctx, session, title, instructions, dispatchOptions{})
}

type dispatchOptions struct {
	scheduleID   string
	scheduledFor int64
	reportAt     int64
}

func (m *Manager) dispatch(ctx context.Context, session *model.Session, title, instructions string, opts dispatchOptions) (*model.Task, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "未命名任务"
	}
	instructions = strings.TrimSpace(instructions)
	if instructions == "" {
		return nil, errors.New("任务提示词不能为空")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("mebot 正在关闭")
	}
	if len(m.runs) >= m.cfg.Agent.MaxParallelTasks {
		n := len(m.runs)
		m.mu.Unlock()
		return nil, fmt.Errorf("后台任务已满（%d 个在跑），等一个结束再派", n)
	}
	task := &model.Task{
		ID:           uuid.NewString(),
		SessionID:    session.ID,
		Title:        title,
		Instructions: instructions,
		Status:       model.TaskRunning,
		ScheduleID:   opts.scheduleID,
		ScheduledFor: opts.scheduledFor,
		ReportAt:     opts.reportAt,
		CreatedAt:    store.NowMS(),
		StartedAt:    store.NowMS(),
	}
	tr := m.newTaskRun(task, session.ID)
	m.runs[task.ID] = tr
	m.wg.Add(1)
	m.mu.Unlock()

	if err := m.store.CreateTask(ctx, task); err != nil {
		m.mu.Lock()
		delete(m.runs, task.ID)
		m.mu.Unlock()
		m.wg.Done()
		return nil, err
	}
	go m.execute(tr, nil)
	return task, nil
}

func (m *Manager) newTaskRun(task *model.Task, sessionID string) *taskRun {
	return &taskRun{
		task:               task,
		sessionID:          sessionID,
		workspace:          filepath.Join(m.cfg.Agent.Workspace, task.ID),
		interject:          make(chan string, 16),
		acceptingInterject: true,
		done:               make(chan struct{}),
	}
}

// execute drives one worker run. bootstrap is nil for a newly-dispatched task;
// when a finished task is resumed by an interjection, bootstrap carries the
// previous transcript so the same worker context continues.
func (m *Manager) execute(tr *taskRun, bootstrap []llm.Message) {
	defer m.wg.Done()
	defer m.finishRun(tr)
	defer tr.stopInterject()
	if err := os.MkdirAll(tr.workspace, 0o755); err != nil {
		m.log.Error("create task workspace", "task", tr.task.ID, "err", err)
		m.closeTask(tr, model.TaskAbnormal, "", "创建工作目录失败: "+err.Error())
		return
	}
	ctx, cancel := context.WithCancel(m.ctx)
	if d := m.cfg.Agent.TaskTimeout.D(); d > 0 {
		cancel()
		ctx, cancel = context.WithTimeout(m.ctx, d)
	}
	tr.setCtx(ctx)
	defer cancel()

	runID := uuid.NewString()
	if err := m.store.CreateAgentRun(ctx, runID, tr.sessionID, tr.task.ID, "worker", m.worker.Model(), store.NowMS()); err != nil {
		m.log.Error("create worker run", "task", tr.task.ID, "err", err)
		m.closeTask(tr, model.TaskAbnormal, "", "创建任务执行记录失败: "+err.Error())
		return
	}
	tr.runID = runID
	messages := bootstrap
	if messages == nil {
		messages = m.workerMessages(tr.workspace, tr.task.Title, tr.task.Instructions)
	}
	m.persistRunProgress(tr, messages, llm.Usage{})

	text, messages, usage, runErr := m.runWorker(ctx, tr, messages, m.cfg.Agent.MaxSteps)
	status := model.TaskFinished
	errText := ""
	if runErr != nil {
		status = model.TaskAbnormal
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
			errText = "Mebot 进程退出或任务被中断"
		} else {
			errText = runErr.Error()
		}
	}

	m.closeTaskWithRun(tr, runID, status, text, errText, usage, messages)
}

// closeTask finalizes a task that never reached the worker loop.
func (m *Manager) closeTask(tr *taskRun, status, text, errText string) {
	m.closeTaskWithRun(tr, "", status, text, errText, llm.Usage{}, nil)
}

func (m *Manager) closeTaskWithRun(tr *taskRun, runID, status, text, errText string, usage llm.Usage, transcript []llm.Message) {
	ctx := context.Background()
	if strings.TrimSpace(text) == "" && status == model.TaskFinished && errText == "" {
		text = "任务结束，但没有返回报告。"
	}
	if runID != "" {
		body, _ := json.Marshal(transcript)
		if err := m.store.FinishAgentRun(ctx, runID, status, string(body), errText, usage.PromptTokens, usage.CompletionTokens); err != nil {
			m.log.Error("finish worker run", "task", tr.task.ID, "err", err)
		}
	}
	// 产物清单由 worker 在最终报告里给出，不再扫描工作目录：一次 OTA
	// 解包任务的工作区有几十万个文件，把它当成“产物”会生成几十 MB 的
	// 系统通知，写进前台历史后每一轮 prompt 都会超限。
	if err := m.store.FinishTask(ctx, tr.task.ID, status, text, errText, nil); err != nil {
		m.log.Error("finish task", "task", tr.task.ID, "err", err)
	}
	tr.task.Status = status
	tr.task.Result = text
	tr.task.Error = errText
	tr.task.FinishedAt = store.NowMS()
	if status == model.TaskAbnormal {
		m.handleAbnormalTask(ctx, tr.task)
		return
	}
	m.deliverTaskNotice(tr, taskNotice(tr.task, status, text, errText))
}

// deliverTaskNotice hands a finished task to the frontdesk. Scheduled tasks
// with a report offset are held until that time; the scheduler loop delivers
// them later from the persisted task row, so a restart cannot lose the report.
func (m *Manager) deliverTaskNotice(tr *taskRun, text string) {
	if tr == nil || tr.task == nil {
		return
	}
	// Serialize with the scheduler so a report that becomes due at the same
	// moment as task completion is delivered exactly once.
	m.schedMu.Lock()
	defer m.schedMu.Unlock()
	now := store.NowMS()
	tr.task.FinishedAt = now
	if tr.task.ReportAt > now {
		m.log.Info("scheduled task report delayed", "task", tr.task.ID,
			"schedule", tr.task.ScheduleID, "report_at", tr.task.ReportAt)
		return
	}
	if tr.task.ScheduleID != "" && tr.task.ReportedAt == 0 {
		if fresh, err := m.store.GetTask(context.Background(), tr.task.ID); err == nil && fresh != nil && fresh.ReportedAt != 0 {
			return
		}
	}
	if !m.notify(tr.sessionID, text) {
		m.log.Warn("task notice not enqueued", "task", tr.task.ID, "session", tr.sessionID)
		return
	}
	if tr.task.ScheduleID != "" {
		if err := m.store.MarkTaskReported(context.Background(), tr.task.ID, now); err != nil {
			m.log.Error("mark task reported", "task", tr.task.ID, "err", err)
		} else {
			tr.task.ReportedAt = now
		}
	}
}

func (m *Manager) finishRun(tr *taskRun) {
	m.mu.Lock()
	delete(m.runs, tr.task.ID)
	m.mu.Unlock()
	tr.markDone()
}

// AnswerTask feeds an answer to a worker blocked in ask.
func (m *Manager) AnswerTask(sessionID, taskID, answer string) error {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return errors.New("答案不能为空")
	}
	m.mu.Lock()
	pa := m.asks[taskID]
	m.mu.Unlock()
	if pa == nil || pa.sessionID != sessionID {
		return errors.New("没有等待回答的询问")
	}
	pa.deliver(answer)
	return nil
}

// TryBeginUser reserves the frontdesk for one user turn. It returns false when
// the session is already generating, so the caller can answer with the fixed
// "busy" message without storing or queueing anything.
func (m *Manager) TryBeginUser(sessionID string) bool {
	w := m.ensureWorker(sessionID)
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy {
		return false
	}
	w.busy = true
	return true
}

// ReleaseUser clears a reservation when ingestion fails or the message is
// acknowledged without a model call.
func (m *Manager) ReleaseUser(sessionID string) {
	m.mu.Lock()
	w := m.sessions[sessionID]
	m.mu.Unlock()
	if w != nil {
		w.finishTurn()
	}
}

// Interject forwards a frontdesk message to a worker. A running worker sees it
// before its next model call; a finished worker is resumed with its previous
// transcript and workspace so the same task can continue.
func (m *Manager) Interject(ctx context.Context, sessionID, taskID, message string) error {
	message = strings.TrimSpace(message)
	if message == "" {
		return errors.New("插话不能为空")
	}
	t, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if t == nil || t.SessionID != sessionID {
		return errors.New("任务不存在")
	}

	// Prefer the live in-memory run. If the worker loop has already returned
	// but the task row is still being finalized, wait for that run to release
	// its slot and then resume from the persisted transcript.
	for {
		m.mu.Lock()
		tr := m.runs[taskID]
		m.mu.Unlock()
		if tr == nil {
			break
		}
		if err := tr.pushInterject(message); err == nil {
			return nil
		} else if !errors.Is(err, errInterjectInactive) {
			return err
		}
		select {
		case <-tr.done:
			continue
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	fresh, err := m.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if fresh == nil || fresh.SessionID != sessionID {
		return errors.New("任务不存在")
	}
	switch fresh.Status {
	case model.TaskFinished, model.TaskAbnormal:
		return m.resumeTask(ctx, fresh, message)
	case model.TaskRunning:
		return errors.New("任务正在收尾，请稍后再试")
	default:
		return fmt.Errorf("任务状态为 %s，无法插话", fresh.Status)
	}
}

// resumeTask reopens an ended task and starts a new worker run from the latest
// worker transcript. The task keeps the same id and workspace; only the run
// context is extended with the frontdesk interjection.
func (m *Manager) resumeTask(ctx context.Context, task *model.Task, message string) error {
	if task == nil {
		return errors.New("任务不存在")
	}
	if task.Status == model.TaskAbnormal {
		// Serialize with the abnormal-task recovery pass. Once the row is
		// running again it must not append a stale interruption reminder.
		m.abnormalMu.Lock()
		defer m.abnormalMu.Unlock()
		fresh, err := m.store.GetTask(ctx, task.ID)
		if err != nil {
			return err
		}
		if fresh == nil || fresh.SessionID != task.SessionID {
			return errors.New("任务不存在")
		}
		task = fresh
		if task.Status != model.TaskAbnormal && task.Status != model.TaskFinished {
			return errors.New("任务状态已变化，无法插话")
		}
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("mebot 正在关闭")
	}
	if existing := m.runs[task.ID]; existing != nil {
		m.mu.Unlock()
		if err := existing.pushInterject(message); err == nil {
			return nil
		}
		return errors.New("任务正在收尾，请稍后再试")
	}
	if len(m.runs) >= m.cfg.Agent.MaxParallelTasks {
		n := len(m.runs)
		m.mu.Unlock()
		return fmt.Errorf("后台任务已满（%d 个在跑），等一个结束再插话", n)
	}
	tr := m.newTaskRun(task, task.SessionID)
	m.runs[task.ID] = tr
	m.wg.Add(1)
	m.mu.Unlock()

	cleanup := func() {
		m.mu.Lock()
		delete(m.runs, task.ID)
		m.mu.Unlock()
		tr.stopInterject()
		tr.markDone()
		m.wg.Done()
	}

	messages, err := m.resumeMessages(ctx, task)
	if err != nil {
		cleanup()
		return err
	}
	// Put the triggering interjection directly into the resumed transcript.
	// Additional concurrent interjections stay queued on tr.interject.
	messages = append(messages, llm.UserText("[前台插话]\n"+message))
	if err := m.store.ResumeTask(ctx, task.ID); err != nil {
		cleanup()
		return err
	}
	task.Status = model.TaskRunning
	task.Result = ""
	task.Error = ""
	task.Artifacts = nil
	task.FinishedAt = 0
	task.ReportedAt = 0
	task.InterruptionNoticeAt = 0
	task.AbnormalNotifiedAt = 0
	go m.execute(tr, messages)
	return nil
}

// resumeMessages loads the latest persisted worker transcript. A missing or
// malformed transcript falls back to the task's original context rather than
// preventing the task from continuing.
func (m *Manager) resumeMessages(ctx context.Context, task *model.Task) ([]llm.Message, error) {
	_, transcript, err := m.store.LatestAgentRun(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(transcript) != "" {
		var messages []llm.Message
		if err := json.Unmarshal([]byte(transcript), &messages); err == nil && len(messages) > 0 {
			return messages, nil
		}
		m.log.Warn("decode resumed worker transcript; starting from original task context", "task", task.ID)
	}
	return m.workerMessages(m.taskWorkspace(task.ID), task.Title, task.Instructions), nil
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
	w := &sessionWorker{manager: m, sessionID: sessionID, ch: make(chan turn, 32)}
	m.sessions[sessionID] = w
	m.wg.Add(1)
	go w.run()
	return w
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

func (m *Manager) notify(sessionID, text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	w := m.ensureWorker(sessionID)
	if w == nil {
		return false
	}
	if !m.enqueue(w, turn{kind: turnNotice, text: text}) {
		m.log.Warn("task notice dropped", "session", sessionID)
		return false
	}
	return true
}

type sessionWorker struct {
	manager   *Manager
	sessionID string
	ch        chan turn
	mu        sync.Mutex
	busy      bool
}

func (w *sessionWorker) beginTurn() {
	w.mu.Lock()
	w.busy = true
	w.mu.Unlock()
}

func (w *sessionWorker) finishTurn() {
	w.mu.Lock()
	w.busy = false
	w.mu.Unlock()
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
			case turnNotice:
				w.handleNotice(t.text)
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

func (w *sessionWorker) handleUser(t turn) {
	m := w.manager
	ctx, cancel := context.WithCancel(m.ctx)
	w.beginTurn()
	defer func() {
		cancel()
		w.finishTurn()
	}()
	msg, err := m.store.GetMessage(ctx, t.messageID)
	if err != nil || msg == nil {
		m.log.Error("load private user message", "message", t.messageID, "err", err)
		return
	}
	session, err := m.store.GetSession(ctx, w.sessionID)
	if err != nil || session == nil {
		m.log.Error("load private session", "session", w.sessionID, "err", err)
		return
	}
	history, images, err := m.loadHistory(ctx, w.sessionID)
	if err != nil {
		m.log.Error("load private history", "err", err)
		return
	}
	images = m.waitForImageDownload(ctx, history, images)
	system := m.frontdeskSystem()
	messages := prompt.BuildPrivate(system, history, images, m.cfg.LLM.Private.Orchestrator.SupportsVision)
	baseLen := len(messages)
	text, reasoning, transcript, err := m.runFrontdesk(ctx, session, messages)
	if err != nil {
		m.log.Error("frontdesk turn failed", "session", w.sessionID, "message", t.messageID, "err", err)
		m.persistFrontdeskFailureTrace(w.sessionID, t.messageID, transcript[baseLen:], err)
		m.sendError(ctx, session.PeerID, err)
		return
	}
	m.persistFrontdeskToolTrace(w.sessionID, t.messageID, transcript[baseLen:])
	m.sendReply(ctx, w.sessionID, session.PeerID, text, reasoning)
}

func (w *sessionWorker) handleNotice(text string) {
	m := w.manager
	ctx, cancel := context.WithCancel(m.ctx)
	w.beginTurn()
	defer func() {
		cancel()
		w.finishTurn()
	}()
	var noticeMessageID int64
	session, err := m.store.GetSession(ctx, w.sessionID)
	if err != nil || session == nil {
		m.log.Error("load private session", "session", w.sessionID, "err", err)
		return
	}
	noticeMessageID = m.persistSystemNotice(session, text)
	history, images, err := m.loadHistory(ctx, w.sessionID)
	if err != nil {
		m.log.Error("load history for notice", "err", err)
	}
	images = m.waitForImageDownload(ctx, history, images)
	system := m.frontdeskSystem()
	messages := prompt.BuildPrivate(system, history, images, m.cfg.LLM.Private.Orchestrator.SupportsVision)
	if noticeMessageID == 0 {
		messages = append(messages, llm.UserText("[系统通知]\n"+text))
	}
	baseLen := len(messages)
	out, reasoning, transcript, err := m.runFrontdesk(ctx, session, messages)
	if err != nil {
		m.log.Error("frontdesk notice failed", "session", w.sessionID, "notice", truncate(text, 300), "err", err)
		m.persistFrontdeskFailureTrace(w.sessionID, noticeMessageID, transcript[baseLen:], err)
		m.sendError(ctx, session.PeerID, err)
		return
	}
	m.persistFrontdeskToolTrace(w.sessionID, noticeMessageID, transcript[baseLen:])
	m.sendReply(ctx, w.sessionID, session.PeerID, out, reasoning)
}

// sendReply sends the frontdesk's answer and records it as one assistant
// message so the next turn sees it.
// sendError surfaces provider or agent failures verbatim instead of hiding
// them behind a canned reply.
func (m *Manager) sendError(ctx context.Context, peerID int64, err error) {
	if peerID == 0 || err == nil {
		return
	}
	if serr := m.sendPrivateText(ctx, peerID, "出错了："+err.Error()); serr != nil {
		m.log.Error("send error message", "user_id", peerID, "err", serr)
	}
}

// sendPrivateText sends one private text reply. Long text becomes a
// merged-forward chat record.
func (m *Manager) sendPrivateText(ctx context.Context, peerID int64, text string) error {
	if onebot.ShouldForwardText(text) {
		forwarder, ok := m.api.(privateForwardSender)
		if !ok {
			return errors.New("当前 OneBot 客户端不支持合并转发")
		}
		_, err := forwarder.SendPrivateForward(ctx, peerID, m.cfg.BotName, []onebot.Segment{onebot.Text(text)})
		return err
	}
	_, err := m.api.SendPrivate(ctx, peerID, []onebot.Segment{onebot.Text(text)})
	return err
}

func (m *Manager) sendReply(ctx context.Context, sessionID string, peerID int64, text, reasoning string) {
	text = strings.TrimSpace(text)
	if text == "" || peerID == 0 {
		return
	}
	if !model.IsNoneReply(text) {
		display := format.StripMarkdown(text)
		if strings.TrimSpace(display) == "" {
			display = text
		}
		if err := m.sendPrivateText(ctx, peerID, display); err != nil {
			m.log.Error("send private reply", "user_id", peerID, "err", err)
			return
		}
	}
	msg := &model.Message{
		SessionID:  sessionID,
		Role:       "assistant",
		SenderName: m.cfg.BotName,
		Parts:      []model.Part{{Type: model.PartText, Text: text}},
		CreatedAt:  store.NowMS(),
		EventTime:  store.NowMS(),
		Reasoning:  reasoning,
	}
	if _, _, err := m.store.InsertMessageWithImages(ctx, msg, nil); err != nil {
		m.log.Error("store private reply", "err", err)
	}
}

// persistSystemNotice stores a task notification as a normal user-role
// conversation message so it remains visible in later model turns.
func (m *Manager) persistSystemNotice(session *model.Session, text string) int64 {
	if session == nil || strings.TrimSpace(text) == "" {
		return 0
	}
	now := store.NowMS()
	msg := &model.Message{
		SessionID:  session.ID,
		Role:       "user",
		SenderName: "system",
		Parts:      []model.Part{{Type: model.PartText, Text: "[系统通知]\n" + text}},
		EventTime:  now,
		CreatedAt:  now,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, _, err := m.store.InsertMessageWithImages(ctx, msg, nil)
	if err != nil {
		m.log.Error("persist system notice", "session", session.ID, "err", err)
		return 0
	}
	return id
}

// persistFrontdeskFailureTrace preserves the partial turn and the exact error
// text that was sent to the user, so a later turn can explain what happened.
func (m *Manager) persistFrontdeskFailureTrace(sessionID string, targetMessageID int64, transcript []llm.Message, runErr error) {
	if runErr == nil {
		return
	}
	trace := append([]llm.Message(nil), transcript...)
	trace = append(trace, llm.UserText("[系统错误]\n"+runErr.Error()))
	trace = append(trace, llm.Message{Role: "assistant", Content: "出错了：" + runErr.Error()})
	m.storeFrontdeskTrace(sessionID, targetMessageID, trace)
}

// persistFrontdeskToolTrace keeps successful frontdesk tool calls and their
// results in the next turn's model context. The final assistant answer is
// persisted separately as a normal chat message.
func (m *Manager) persistFrontdeskToolTrace(sessionID string, targetMessageID int64, transcript []llm.Message) {
	if len(transcript) > 0 {
		last := transcript[len(transcript)-1]
		if last.Role == "assistant" && len(last.ToolCalls) == 0 {
			transcript = transcript[:len(transcript)-1]
		}
	}
	hasToolActivity := false
	for _, msg := range transcript {
		if msg.Role == "tool" || len(msg.ToolCalls) > 0 {
			hasToolActivity = true
			break
		}
	}
	if !hasToolActivity {
		return
	}
	m.storeFrontdeskTrace(sessionID, targetMessageID, transcript)
}

func (m *Manager) storeFrontdeskTrace(sessionID string, targetMessageID int64, transcript []llm.Message) {
	raw, err := marshalContextTrace(transcript)
	if err != nil {
		m.log.Error("marshal frontdesk trace", "session", sessionID, "err", err)
		return
	}
	if raw == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if targetMessageID != 0 {
		if err := m.store.SetMessageContextTrace(ctx, targetMessageID, raw); err == nil {
			return
		} else {
			m.log.Error("store frontdesk trace", "session", sessionID, "message", targetMessageID, "err", err)
		}
	}
	msg := &model.Message{
		SessionID:    sessionID,
		Role:         "assistant",
		SenderName:   m.cfg.BotName,
		Parts:        []model.Part{},
		CreatedAt:    store.NowMS(),
		EventTime:    store.NowMS(),
		ContextTrace: raw,
	}
	if _, _, err := m.store.InsertMessageWithImages(ctx, msg, nil); err != nil {
		m.log.Error("insert frontdesk trace", "session", sessionID, "err", err)
	}
}

func marshalContextTrace(transcript []llm.Message) (string, error) {
	trace := make([]model.ContextTraceMessage, 0, len(transcript))
	for _, msg := range transcript {
		item := model.ContextTraceMessage{
			Role:             msg.Role,
			Content:          traceContentText(msg.Content),
			ReasoningContent: msg.ReasoningContent,
			ToolCallID:       msg.ToolCallID,
		}
		for _, call := range msg.ToolCalls {
			item.ToolCalls = append(item.ToolCalls, model.ContextTraceToolCall{
				ID:        call.ID,
				Type:      call.Type,
				Name:      call.Function.Name,
				Arguments: call.Function.Arguments,
			})
		}
		trace = append(trace, item)
	}
	raw, err := json.Marshal(trace)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func traceContentText(content any) string {
	switch v := content.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(raw)
	}
}

func (m *Manager) loadHistory(ctx context.Context, sessionID string) ([]model.Message, map[string]model.ImageAsset, error) {
	maxID, err := m.store.MaxMessageID(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	msgs, err := m.store.ListMessagesUpTo(ctx, sessionID, maxID, 0)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0)
	for _, msg := range msgs {
		for _, p := range msg.Parts {
			if p.Type == model.PartImage && p.ImageID != "" {
				ids = append(ids, p.ImageID)
			}
		}
	}
	images, err := m.store.ListImagesByIDs(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	extra := make([]string, 0)
	for _, a := range images {
		if a.CanonicalID != "" {
			extra = append(extra, a.CanonicalID)
		}
	}
	if len(extra) > 0 {
		canon, cerr := m.store.ListImagesByIDs(ctx, extra)
		if cerr != nil {
			return nil, nil, cerr
		}
		for id, a := range canon {
			images[id] = a
		}
	}
	return msgs, images, nil
}

// FindTask resolves a full id or id prefix owned by the session.
func (m *Manager) FindTask(ctx context.Context, sessionID, ref string) (*model.Task, error) {
	ref = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "#"))
	if ref == "" {
		return nil, errors.New("任务 id 为空")
	}
	if t, err := m.store.GetTask(ctx, ref); err == nil && t != nil && t.SessionID == sessionID {
		return t, nil
	}
	tasks, err := m.store.ListTasks(ctx, sessionID, 100)
	if err != nil {
		return nil, err
	}
	for i := range tasks {
		if strings.HasPrefix(tasks[i].ID, ref) {
			return &tasks[i], nil
		}
	}
	return nil, errors.New("任务不存在")
}

// waitForImageDownload gives the media pipeline a short grace period for the
// newest images, so an image and its question sent back-to-back still reach
// the model together. It never waits longer than eight seconds.
func (m *Manager) waitForImageDownload(ctx context.Context, msgs []model.Message, images map[string]model.ImageAsset) map[string]model.ImageAsset {
	ids := make([]string, 0, 4)
	for i := len(msgs) - 1; i >= 0 && i >= len(msgs)-3; i-- {
		for _, p := range msgs[i].Parts {
			if p.Type == model.PartImage && p.ImageID != "" {
				ids = append(ids, p.ImageID)
			}
		}
	}
	if len(ids) == 0 {
		return images
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		pending := false
		for _, id := range ids {
			a, ok := images[id]
			if ok && imageTerminal(a.Status) {
				continue
			}
			if fresh, err := m.store.GetImage(ctx, id); err == nil && fresh != nil {
				images[id] = *fresh
				a = *fresh
			}
			if !imageTerminal(a.Status) {
				pending = true
			}
		}
		if !pending {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return images
		case <-time.After(150 * time.Millisecond):
		}
	}
	// Dedup can resolve after loadHistory ran: a freshly downloaded image may
	// turn into a duplicate whose canonical asset was never in the map. Load
	// those now, otherwise BuildPrivate renders "[图片]" with no path and no
	// image for an image+text message.
	missing := make([]string, 0, 4)
	for _, a := range images {
		if a.CanonicalID == "" {
			continue
		}
		if _, ok := images[a.CanonicalID]; !ok {
			missing = append(missing, a.CanonicalID)
		}
	}
	if len(missing) > 0 {
		if canon, err := m.store.ListImagesByIDs(ctx, missing); err == nil {
			for id, a := range canon {
				images[id] = a
			}
		}
	}
	return images
}

func imageTerminal(status string) bool {
	return status == model.ImageDone || status == model.ImageDuplicate || status == model.ImageFailed
}

var errInterjectInactive = errors.New("任务当前不接受插话")

// taskRun is the in-memory handle for one executing task.
type taskRun struct {
	task      *model.Task
	sessionID string
	workspace string
	runID     string
	mu        sync.Mutex
	ctx       context.Context
	interject chan string
	// acceptingInterject is cleared atomically with the worker loop's final
	// interjection check. Senders that observe it closed wait for done, then
	// resume the task from its persisted transcript.
	acceptingInterject bool
	done               chan struct{}
	doneOnce           sync.Once
}

func (tr *taskRun) pushInterject(message string) error {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.interject == nil || !tr.acceptingInterject {
		return errInterjectInactive
	}
	select {
	case tr.interject <- message:
		return nil
	default:
		return errors.New("插话队列已满，稍后再试")
	}
}

func (tr *taskRun) drainInterjectLocked() []string {
	var out []string
	for {
		select {
		case m := <-tr.interject:
			out = append(out, m)
		default:
			return out
		}
	}
}

func (tr *taskRun) drainInterject() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.drainInterjectLocked()
}

// finishInterjectLoopEitherDrains checks the queue and atomically closes the
// acceptance gate when no message is pending. This prevents an interjection
// from being accepted after the final model response with nobody left to read
// it.
func (tr *taskRun) finishInterjectLoopEitherDrains() ([]string, bool) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if notes := tr.drainInterjectLocked(); len(notes) > 0 {
		return notes, false
	}
	tr.acceptingInterject = false
	return nil, true
}

func (tr *taskRun) stopInterject() {
	tr.mu.Lock()
	tr.acceptingInterject = false
	tr.mu.Unlock()
}

func (tr *taskRun) markDone() {
	tr.doneOnce.Do(func() {
		close(tr.done)
	})
}

func (tr *taskRun) setCtx(ctx context.Context) {
	tr.mu.Lock()
	tr.ctx = ctx
	tr.mu.Unlock()
}

// pendingAsk is one worker question waiting for the frontdesk.
type pendingAsk struct {
	taskID    string
	sessionID string
	title     string
	question  string
	ch        chan string
}

func (pa *pendingAsk) deliver(answer string) {
	select {
	case pa.ch <- answer:
	default:
	}
}

func taskNotice(t *model.Task, status, text, errText string) string {
	var b strings.Builder
	if t.ScheduleID != "" {
		fmt.Fprintf(&b, "[定时任务] #%s《%s》\n", shortID(t.ID), t.Title)
		if t.ScheduledFor > 0 {
			fmt.Fprintf(&b, "计划执行：%s\n", timeutil.FormatMS(t.ScheduledFor))
		}
		if t.FinishedAt > 0 {
			fmt.Fprintf(&b, "完成时间：%s\n", timeutil.FormatMS(t.FinishedAt))
		}
		b.WriteString("最终报告：\n")
	} else {
		fmt.Fprintf(&b, "[任务%s] #%s《%s》\n", statusWord(status), shortID(t.ID), t.Title)
		b.WriteString("最终报告：\n")
	}
	if strings.TrimSpace(text) != "" {
		b.WriteString(text + "\n")
	}
	if errText != "" {
		b.WriteString("错误：" + errText + "\n")
	}
	b.WriteString("你可以直接回复用户，或用 send_file 交付产物。")
	return b.String()
}

func statusWord(s string) string {
	switch s {
	case model.TaskRunning:
		return "进行中"
	case model.TaskAbnormal:
		return "异常退出"
	default:
		return "已结束"
	}
}

func addUsage(a, b llm.Usage) llm.Usage {
	return llm.Usage{
		PromptTokens:     a.PromptTokens + b.PromptTokens,
		CompletionTokens: a.CompletionTokens + b.CompletionTokens,
		TotalTokens:      a.TotalTokens + b.TotalTokens,
	}
}
