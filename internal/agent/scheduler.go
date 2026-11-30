package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/schedule"
)

const (
	scheduleTickInterval = 15 * time.Second
	// A due rule waits up to this long for a free worker slot before it is
	// skipped with a visible notice. Worker slots are shared with manual
	// dispatches and never preempted.
	scheduleRetryWindow = time.Hour
	scheduleBatch       = 20
	reportBatch         = 50
)

// scheduleFailure tracks a due rule that currently cannot start.
type scheduleFailure struct {
	first    time.Time
	attempts int
	last     string
}

// scheduleLoop drives scheduled dispatches and delayed reports. The tick is
// deliberately separate from schedulerTick so tests can drive it directly.
func (m *Manager) scheduleLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(scheduleTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-ticker.C:
			m.schedulerTick(now)
		}
	}
}

// schedulerTick fires due rules and releases reports whose time has come.
func (m *Manager) schedulerTick(now time.Time) {
	m.schedMu.Lock()
	defer m.schedMu.Unlock()
	if m.ctx != nil && m.ctx.Err() != nil {
		return
	}
	m.runDueSchedules(now)
	m.deliverDueReports(now)
	m.ReconcileAbnormalTasks(m.schedulerContext())
}

func (m *Manager) schedulerContext() context.Context {
	if m.ctx != nil {
		return m.ctx
	}
	return context.Background()
}

func (m *Manager) runDueSchedules(now time.Time) {
	ctx := m.schedulerContext()
	due, err := m.store.ListDueScheduledTasks(ctx, now.UnixMilli(), scheduleBatch)
	if err != nil {
		m.log.Error("list due scheduled tasks", "err", err)
		return
	}
	for i := range due {
		m.startScheduledTask(ctx, now, &due[i])
	}
}

func (m *Manager) startScheduledTask(ctx context.Context, now time.Time, s *model.ScheduledTask) {
	session, err := m.store.GetSession(ctx, s.SessionID)
	if err != nil {
		m.skipScheduledTask(now, s, "读取会话失败: "+err.Error(), 0)
		return
	}
	if session == nil {
		m.skipScheduledTask(now, s, "会话不存在", 0)
		return
	}
	reportAt := int64(0)
	if s.ReportDelaySeconds > 0 {
		reportAt = s.NextRunAt + s.ReportDelaySeconds*1000
	}
	task, err := m.dispatch(ctx, session, s.Title, s.Instructions, dispatchOptions{
		scheduleID:   s.ID,
		scheduledFor: s.NextRunAt,
		reportAt:     reportAt,
	})
	if err != nil {
		if strings.Contains(err.Error(), "后台任务已满") {
			m.failScheduledTask(now, s, err.Error())
		} else {
			m.skipScheduledTask(now, s, err.Error(), 0)
		}
		return
	}
	delete(m.schedFail, s.ID)
	next, enabled := m.nextScheduleRun(s, now)
	if err := m.store.AdvanceScheduledTask(ctx, s.ID, next, now.UnixMilli(), task.ID, enabled); err != nil {
		m.log.Error("advance scheduled task", "schedule", s.ID, "task", task.ID, "err", err)
	}
	m.log.Info("scheduled task dispatched", "schedule", s.ID, "task", task.ID,
		"title", s.Title, "next_run", next)
}

// failScheduledTask retries a due rule while worker slots are busy. After
// scheduleRetryWindow it advances the rule and tells the frontdesk, so a stuck
// schedule never spins forever.
func (m *Manager) failScheduledTask(now time.Time, s *model.ScheduledTask, reason string) {
	if m.schedFail == nil {
		m.schedFail = make(map[string]*scheduleFailure)
	}
	f := m.schedFail[s.ID]
	if f == nil {
		f = &scheduleFailure{first: now}
		m.schedFail[s.ID] = f
	}
	f.attempts++
	f.last = reason
	ctx := m.schedulerContext()
	if err := m.store.SetScheduledTaskError(ctx, s.ID, reason); err != nil {
		m.log.Error("record scheduled task error", "schedule", s.ID, "err", err)
	}
	m.log.Warn("scheduled task did not start", "schedule", s.ID,
		"title", s.Title, "attempts", f.attempts, "err", reason)
	if now.Sub(f.first) < scheduleRetryWindow {
		return
	}
	delete(m.schedFail, s.ID)
	m.skipScheduledTask(now, s, reason, f.attempts)
}

// skipScheduledTask advances a rule that could not start and tells the
// frontdesk why. attempts is 0 for permanent errors.
func (m *Manager) skipScheduledTask(now time.Time, s *model.ScheduledTask, reason string, attempts int) {
	ctx := m.schedulerContext()
	next, enabled := m.nextScheduleRun(s, now)
	if err := m.store.AdvanceScheduledTask(ctx, s.ID, next, 0, "", enabled); err != nil {
		m.log.Error("advance failed scheduled task", "schedule", s.ID, "err", err)
	}
	// Keep the skip reason visible in list results until the next successful
	// run clears it.
	_ = m.store.SetScheduledTaskError(ctx, s.ID, "本次未启动："+reason)
	text := fmt.Sprintf("[定时任务] #%s《%s》没有启动：%s\n本次跳过。", shortID(s.ID), s.Title, reason)
	if attempts > 0 {
		text = fmt.Sprintf("[定时任务] #%s《%s》没有启动：%s\n已重试 %d 次，本次跳过。",
			shortID(s.ID), s.Title, reason, attempts)
	}
	m.notify(s.SessionID, text)
}

func (m *Manager) nextScheduleRun(s *model.ScheduledTask, after time.Time) (int64, bool) {
	if s.Kind == schedule.KindOnce {
		return 0, false
	}
	rule, err := m.scheduleRule(s)
	if err != nil {
		m.log.Error("parse stored schedule rule", "schedule", s.ID, "kind", s.Kind, "err", err)
		return 0, false
	}
	// Anchor the calculation on the planned occurrence rather than the tick
	// time, so a late tick does not slowly drift a daily/interval schedule.
	start := after
	if s.NextRunAt > 0 {
		start = time.UnixMilli(s.NextRunAt)
	}
	next, err := rule.Next(start)
	if err != nil {
		m.log.Error("compute next scheduled run", "schedule", s.ID, "err", err)
		return 0, false
	}
	if rule.Kind == schedule.KindInterval && !next.After(after) {
		// Skip whole intervals in one step; otherwise a 1s interval combined
		// with a long downtime would need a huge loop.
		steps := after.Sub(next)/rule.Every + 1
		next = next.Add(steps * rule.Every)
	}
	for i := 0; !next.After(after); i++ {
		if i >= 10000 {
			m.log.Error("scheduled rule produced no future occurrence", "schedule", s.ID)
			return 0, false
		}
		next, err = rule.Next(next)
		if err != nil {
			m.log.Error("compute next scheduled run", "schedule", s.ID, "err", err)
			return 0, false
		}
	}
	return next.UnixMilli(), true
}

// deliverDueReports releases scheduled task notices whose report offset has
// elapsed. The notice is only marked sent after it enters the frontdesk queue,
// so a restart or a full queue retries on the next tick.
func (m *Manager) deliverDueReports(now time.Time) {
	ctx := m.schedulerContext()
	tasks, err := m.store.ListDueTaskReports(ctx, now.UnixMilli(), reportBatch)
	if err != nil {
		m.log.Error("list due task reports", "err", err)
		return
	}
	for i := range tasks {
		t := tasks[i]
		if t.FinishedAt == 0 {
			t.FinishedAt = now.UnixMilli()
		}
		text := taskNotice(&t, t.Status, t.Result, t.Error, t.Artifacts)
		if !m.notify(t.SessionID, text) {
			continue
		}
		if err := m.store.MarkTaskReported(ctx, t.ID, now.UnixMilli()); err != nil {
			m.log.Error("mark scheduled report sent", "task", t.ID, "err", err)
		}
		m.log.Info("scheduled report delivered", "task", t.ID,
			"schedule", t.ScheduleID, "title", t.Title)
	}
}

// scheduleRule reconstructs a recurrence from the stored row.
func (m *Manager) scheduleRule(t *model.ScheduledTask) (schedule.Rule, error) {
	loc := m.scheduleLocation()
	weekdays := make([]string, 0, len(t.Weekdays))
	for _, d := range t.Weekdays {
		weekdays = append(weekdays, strconv.Itoa(d))
	}
	at := ""
	if t.OnceAt > 0 {
		at = schedule.FormatMS(t.OnceAt, loc)
	}
	every := ""
	if t.IntervalSeconds > 0 {
		every = (time.Duration(t.IntervalSeconds) * time.Second).String()
	}
	return schedule.ParseRule(t.Kind, t.TimeOfDay, weekdays, at, every, loc)
}

func (m *Manager) scheduleLocation() *time.Location {
	if m.cfg != nil {
		return schedule.NormalizeLocation(m.cfg.Loc)
	}
	return schedule.NormalizeLocation(nil)
}
