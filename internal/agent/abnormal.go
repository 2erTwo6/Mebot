package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/store"
)

// abnormalInterruptionMessage is inserted as the final user message of an
// abnormal task's worker transcript. It deliberately says the state is
// unknown: a killed worker may already have changed files or external state.
const abnormalInterruptionMessage = "任务被异常原因打断，当前状态不明"

// SetReadyCheck lets the manager defer frontdesk reminders until the chat
// transport is connected. The recovery pass retries until this returns true.
func (m *Manager) SetReadyCheck(fn func() bool) {
	m.ready = fn
}

// ReconcileAbnormalTasks is idempotent and is called at startup and from the
// scheduler loop. It annotates each abnormal task's transcript once and hands
// a reminder to its frontdesk session once.
func (m *Manager) ReconcileAbnormalTasks(ctx context.Context) {
	tasks, err := m.store.ListAbnormalTasks(ctx)
	if err != nil {
		m.log.Error("list abnormal tasks", "err", err)
		return
	}
	for i := range tasks {
		m.handleAbnormalTask(ctx, &tasks[i])
	}
}

func (m *Manager) handleAbnormalTask(ctx context.Context, task *model.Task) {
	if task == nil {
		return
	}
	m.abnormalMu.Lock()
	defer m.abnormalMu.Unlock()
	fresh, err := m.store.GetTask(ctx, task.ID)
	if err != nil {
		m.log.Error("load abnormal task", "task", task.ID, "err", err)
		return
	}
	if fresh == nil || fresh.Status != model.TaskAbnormal {
		return
	}
	if fresh.InterruptionNoticeAt == 0 {
		if err := m.appendInterruptionMessage(ctx, fresh); err != nil {
			m.log.Error("append abnormal task interruption", "task", fresh.ID, "err", err)
		}
	}
	if fresh.AbnormalNotifiedAt != 0 {
		return
	}
	if m.ready != nil && !m.ready() {
		return
	}
	if m.notify(fresh.SessionID, abnormalTaskNotice(fresh)) {
		if err := m.store.MarkTaskAbnormalNotified(ctx, fresh.ID, store.NowMS()); err != nil {
			m.log.Error("mark abnormal task notified", "task", fresh.ID, "err", err)
		}
	}
}

// appendInterruptionMessage writes the final user message to the latest worker
// transcript. Both the task flag and a last-message check guard against
// duplicate inserts if a previous process died between the transcript write
// and the flag write.
func (m *Manager) appendInterruptionMessage(ctx context.Context, task *model.Task) error {
	runID, transcript, err := m.store.LatestAgentRun(ctx, task.ID)
	if err != nil {
		return err
	}
	var messages []llm.Message
	if strings.TrimSpace(transcript) != "" {
		if err := json.Unmarshal([]byte(transcript), &messages); err != nil {
			m.log.Warn("decode abnormal task transcript", "task", task.ID, "run", runID, "err", err)
			messages = nil
		}
	}
	if len(messages) == 0 {
		messages = m.workerMessages(m.taskWorkspace(task.ID), task.Title, task.Instructions)
	}
	if runID == "" {
		runID = uuid.NewString()
		if err := m.store.CreateAgentRun(ctx, runID, task.SessionID, task.ID, "worker", m.worker.Model(), store.NowMS()); err != nil {
			return err
		}
	}
	if !lastMessageIsInterruption(messages) {
		messages = append(messages, llm.UserText(abnormalInterruptionMessage))
	}
	body, err := json.Marshal(messages)
	if err != nil {
		return err
	}
	if err := m.store.SaveAgentRunTranscript(ctx, runID, string(body), 0, 0); err != nil {
		return err
	}
	return m.store.MarkTaskInterruptionNotice(ctx, task.ID, store.NowMS())
}

func lastMessageIsInterruption(messages []llm.Message) bool {
	if len(messages) == 0 {
		return false
	}
	last := messages[len(messages)-1]
	if last.Role != "user" {
		return false
	}
	switch content := last.Content.(type) {
	case string:
		return strings.TrimSpace(content) == abnormalInterruptionMessage
	case []llm.ContentPart:
		var b strings.Builder
		for _, part := range content {
			if part.Type == "text" {
				b.WriteString(part.Text)
			}
		}
		return strings.TrimSpace(b.String()) == abnormalInterruptionMessage
	default:
		return false
	}
}

func (m *Manager) taskWorkspace(taskID string) string {
	if m.cfg == nil {
		return taskID
	}
	return filepath.Join(m.cfg.Agent.Workspace, taskID)
}

func abnormalTaskNotice(task *model.Task) string {
	reason := strings.TrimSpace(task.Error)
	if reason == "" {
		reason = "未知原因"
	}
	return "[异常任务] #" + shortID(task.ID) + "《" + task.Title + "》\n" +
		"任务异常退出，当前状态不明。\n" +
		"原因：" + reason + "\n" +
		"该任务可能已经产生了部分副作用。请提醒用户检查任务结果，不要把任务当成已完成或未执行。"
}
