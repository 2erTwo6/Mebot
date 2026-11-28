package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/schedule"
	"github.com/2erTwo6/mebot/internal/store"
)

// scheduleToolArgs is the action-oriented schema exposed to the frontdesk.
type scheduleToolArgs struct {
	Action      string   `json:"action"`
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Prompt      string   `json:"prompt"`
	Repeat      string   `json:"repeat"`
	Time        string   `json:"time"`
	Weekdays    []string `json:"weekdays"`
	At          string   `json:"at"`
	Every       string   `json:"every"`
	ReportAfter *string  `json:"report_after"`
	Enabled     *bool    `json:"enabled"`
	Limit       int      `json:"limit"`
}

func (m *Manager) scheduleTool(ctx context.Context, session *model.Session, raw json.RawMessage) (string, error) {
	var args scheduleToolArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "add":
		return m.addScheduledTask(ctx, session, args)
	case "list":
		return m.listScheduledTasks(ctx, session, args)
	case "update":
		return m.updateScheduledTask(ctx, session, args)
	case "delete":
		return m.deleteScheduledTask(ctx, session, args)
	default:
		return "", fmt.Errorf("action 必须是 add、list、update 或 delete")
	}
}

func (m *Manager) addScheduledTask(ctx context.Context, session *model.Session, args scheduleToolArgs) (string, error) {
	title := strings.TrimSpace(args.Title)
	if title == "" {
		return "", errors.New("title 不能为空")
	}
	prompt := strings.TrimSpace(args.Prompt)
	if prompt == "" {
		return "", errors.New("prompt 不能为空")
	}
	loc := m.scheduleLocation()
	rule, err := schedule.ParseRule(args.Repeat, args.Time, args.Weekdays, args.At, args.Every, loc)
	if err != nil {
		return "", err
	}
	now := time.Now()
	next, err := rule.Next(now)
	if err != nil {
		return "", err
	}
	if rule.Kind == schedule.KindOnce && !next.After(now) {
		return "", errors.New("一次性任务的 at 必须晚于当前时间")
	}
	delay, err := parseReportAfter(args.ReportAfter)
	if err != nil {
		return "", err
	}
	st := &model.ScheduledTask{
		ID:                 uuid.NewString(),
		SessionID:          session.ID,
		Title:              title,
		Instructions:       prompt,
		Kind:               rule.Kind,
		TimeOfDay:          rule.TimeOfDay,
		Weekdays:           rule.Weekdays,
		ReportDelaySeconds: int64(delay / time.Second),
		Enabled:            true,
		NextRunAt:          next.UnixMilli(),
		CreatedAt:          store.NowMS(),
		UpdatedAt:          store.NowMS(),
	}
	if !rule.OnceAt.IsZero() {
		st.OnceAt = rule.OnceAt.UnixMilli()
	}
	if rule.Every > 0 {
		st.IntervalSeconds = int64(rule.Every / time.Second)
	}
	if err := m.store.CreateScheduledTask(ctx, st); err != nil {
		return "", err
	}
	return fmt.Sprintf("已创建定时任务 #%s《%s》。\n%s",
		shortID(st.ID), st.Title, schedule.DescribeTask(st, loc)), nil
}

func (m *Manager) listScheduledTasks(ctx context.Context, session *model.Session, args scheduleToolArgs) (string, error) {
	loc := m.scheduleLocation()
	if ref := strings.TrimSpace(args.ID); ref != "" {
		st, err := m.FindScheduledTask(ctx, session.ID, ref)
		if err != nil {
			return "", err
		}
		return scheduledTaskDetail(st, loc), nil
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	list, err := m.store.ListScheduledTasks(ctx, session.ID, limit)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "没有定时任务。", nil
	}
	var b strings.Builder
	for i := range list {
		st := &list[i]
		fmt.Fprintf(&b, "#%s %s — %s\n", shortID(st.ID), schedule.DescribeTask(st, loc), st.Title)
	}
	return strings.TrimSpace(b.String()), nil
}

func (m *Manager) updateScheduledTask(ctx context.Context, session *model.Session, args scheduleToolArgs) (string, error) {
	ref := strings.TrimSpace(args.ID)
	if ref == "" {
		return "", errors.New("update 时必须提供 id")
	}
	st, err := m.FindScheduledTask(ctx, session.ID, ref)
	if err != nil {
		return "", err
	}
	loc := m.scheduleLocation()
	if title := strings.TrimSpace(args.Title); title != "" {
		st.Title = title
	}
	if prompt := strings.TrimSpace(args.Prompt); prompt != "" {
		st.Instructions = prompt
	}
	if args.ReportAfter != nil {
		delay, err := parseReportAfter(args.ReportAfter)
		if err != nil {
			return "", err
		}
		st.ReportDelaySeconds = int64(delay / time.Second)
	}
	ruleTouched := args.Repeat != "" || strings.TrimSpace(args.Time) != "" ||
		args.Weekdays != nil || strings.TrimSpace(args.At) != "" || strings.TrimSpace(args.Every) != ""
	if ruleTouched {
		rule, err := m.mergedRule(st, args, loc)
		if err != nil {
			return "", err
		}
		st.Kind = rule.Kind
		st.TimeOfDay = rule.TimeOfDay
		st.Weekdays = rule.Weekdays
		st.OnceAt = 0
		st.IntervalSeconds = 0
		if !rule.OnceAt.IsZero() {
			st.OnceAt = rule.OnceAt.UnixMilli()
		}
		if rule.Every > 0 {
			st.IntervalSeconds = int64(rule.Every / time.Second)
		}
	}
	if args.Enabled != nil {
		if *args.Enabled {
			if !st.Enabled {
				st.Enabled = true
				if err := m.recomputeNextRun(st, time.Now(), loc); err != nil {
					return "", err
				}
			}
		} else {
			st.Enabled = false
			st.NextRunAt = 0
		}
	}
	if ruleTouched && st.Enabled {
		if err := m.recomputeNextRun(st, time.Now(), loc); err != nil {
			return "", err
		}
	}
	if err := m.store.UpdateScheduledTask(ctx, st); err != nil {
		return "", err
	}
	reloaded, err := m.store.GetScheduledTask(ctx, st.ID)
	if err != nil || reloaded == nil {
		return fmt.Sprintf("已更新定时任务 #%s。", shortID(st.ID)), nil
	}
	return fmt.Sprintf("已更新定时任务 #%s《%s》。\n%s",
		shortID(reloaded.ID), reloaded.Title, schedule.DescribeTask(reloaded, loc)), nil
}

func (m *Manager) deleteScheduledTask(ctx context.Context, session *model.Session, args scheduleToolArgs) (string, error) {
	ref := strings.TrimSpace(args.ID)
	if ref == "" {
		return "", errors.New("delete 时必须提供 id")
	}
	st, err := m.FindScheduledTask(ctx, session.ID, ref)
	if err != nil {
		return "", err
	}
	if err := m.store.DeleteScheduledTask(ctx, st.ID); err != nil {
		return "", err
	}
	return fmt.Sprintf("已删除定时任务 #%s《%s》。正在运行的那次任务不受影响。",
		shortID(st.ID), st.Title), nil
}

// mergedRule applies the rule fields provided by an update on top of the
// stored rule. Fields for the selected kind must be present after merging.
func (m *Manager) mergedRule(st *model.ScheduledTask, args scheduleToolArgs, loc *time.Location) (schedule.Rule, error) {
	kind := st.Kind
	if args.Repeat != "" {
		kind = args.Repeat
	}
	timeOfDay := st.TimeOfDay
	if strings.TrimSpace(args.Time) != "" {
		timeOfDay = args.Time
	}
	weekdays := weekdaysToStrings(st.Weekdays)
	if args.Weekdays != nil {
		weekdays = args.Weekdays
	}
	at := ""
	if st.OnceAt > 0 {
		at = schedule.FormatMS(st.OnceAt, loc)
	}
	if strings.TrimSpace(args.At) != "" {
		at = args.At
	}
	every := ""
	if st.IntervalSeconds > 0 {
		every = (time.Duration(st.IntervalSeconds) * time.Second).String()
	}
	if strings.TrimSpace(args.Every) != "" {
		every = args.Every
	}
	return schedule.ParseRule(kind, timeOfDay, weekdays, at, every, loc)
}

func (m *Manager) recomputeNextRun(st *model.ScheduledTask, now time.Time, loc *time.Location) error {
	if st.Kind == schedule.KindOnce && st.OnceAt <= now.UnixMilli() {
		return errors.New("一次性任务的 at 已经过去，请用 update 提供新的 at")
	}
	rule, err := m.scheduleRule(st)
	if err != nil {
		return err
	}
	next, err := rule.Next(now)
	if err != nil {
		return err
	}
	if rule.Kind == schedule.KindOnce && !next.After(now) {
		return errors.New("一次性任务的 at 必须晚于当前时间")
	}
	st.NextRunAt = next.UnixMilli()
	return nil
}

func scheduledTaskDetail(st *model.ScheduledTask, loc *time.Location) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%s《%s》\n", shortID(st.ID), st.Title)
	b.WriteString(schedule.DescribeTask(st, loc) + "\n")
	if st.LastRunAt > 0 {
		fmt.Fprintf(&b, "上次执行：%s", schedule.FormatMS(st.LastRunAt, loc))
		if st.LastTaskID != "" {
			fmt.Fprintf(&b, "（任务 #%s）", shortID(st.LastTaskID))
		}
		b.WriteString("\n")
	}
	if st.LastError != "" {
		b.WriteString("最近错误：" + st.LastError + "\n")
	}
	b.WriteString("提示词：\n" + truncate(st.Instructions, 2000))
	return b.String()
}

func parseReportAfter(raw *string) (time.Duration, error) {
	if raw == nil {
		return 0, nil
	}
	return schedule.ParseDelay(*raw)
}

func weekdaysToStrings(days []int) []string {
	out := make([]string, 0, len(days))
	for _, d := range days {
		out = append(out, strconv.Itoa(d))
	}
	return out
}

// FindScheduledTask resolves a full id or id prefix owned by the session.
func (m *Manager) FindScheduledTask(ctx context.Context, sessionID, ref string) (*model.ScheduledTask, error) {
	ref = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "#"))
	if ref == "" {
		return nil, errors.New("定时任务 id 为空")
	}
	if st, err := m.store.GetScheduledTask(ctx, ref); err == nil && st != nil && st.SessionID == sessionID {
		return st, nil
	}
	list, err := m.store.ListScheduledTasks(ctx, sessionID, 200)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if strings.HasPrefix(list[i].ID, ref) {
			return &list[i], nil
		}
	}
	return nil, errors.New("定时任务不存在")
}
