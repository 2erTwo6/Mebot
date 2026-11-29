package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/store"
)

func testLocation(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestScheduleToolAddListUpdateDelete(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	session, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	loc := testLocation(t)
	cfg := &config.Config{BotName: "Mebot", Loc: loc}
	m := New(st, cfg, nil, nil, nil, nil)

	call := func(args map[string]any) (string, error) {
		raw, _ := json.Marshal(args)
		return m.execFrontdeskTool(ctx, session, llm.ToolCall{
			ID: "call", Type: "function",
			Function: llm.CallFunc{Name: "schedule_task", Arguments: string(raw)},
		})
	}

	out, err := call(map[string]any{
		"action": "add", "title": "早报", "prompt": "汇总昨晚群消息",
		"repeat": "daily", "time": "05:00", "report_after": "3h",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "已创建") || !strings.Contains(out, "每天 05:00") {
		t.Fatalf("add result = %q", out)
	}
	list, err := st.ListScheduledTasks(ctx, session.ID, 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("schedules = %#v err=%v", list, err)
	}
	stored := &list[0]
	if stored.Title != "早报" || stored.Kind != "daily" || stored.ReportDelaySeconds != 3*3600 || !stored.Enabled {
		t.Fatalf("stored = %#v", stored)
	}
	next := time.UnixMilli(stored.NextRunAt).In(loc)
	if next.Hour() != 5 || next.Minute() != 0 || !next.After(time.Now()) {
		t.Fatalf("next run = %s", next)
	}
	ref := shortID(stored.ID)

	out, err = call(map[string]any{"action": "list"})
	if err != nil || !strings.Contains(out, "早报") || !strings.Contains(out, "每天 05:00") {
		t.Fatalf("list result = %q err=%v", out, err)
	}
	out, err = call(map[string]any{"action": "list", "id": ref})
	if err != nil || !strings.Contains(out, "汇总昨晚群消息") {
		t.Fatalf("detail result = %q err=%v", out, err)
	}

	out, err = call(map[string]any{
		"action": "update", "id": ref, "title": "更新后的早报",
		"report_after": "0", "enabled": false,
	})
	if err != nil || !strings.Contains(out, "已更新") {
		t.Fatalf("update result = %q err=%v", out, err)
	}
	stored, _ = m.FindScheduledTask(ctx, session.ID, ref)
	if stored.Title != "更新后的早报" || stored.ReportDelaySeconds != 0 || stored.Enabled || stored.NextRunAt != 0 {
		t.Fatalf("updated = %#v", stored)
	}

	if _, err := call(map[string]any{"action": "update", "id": ref, "enabled": true}); err != nil {
		t.Fatal(err)
	}
	stored, _ = m.FindScheduledTask(ctx, session.ID, ref)
	if !stored.Enabled || stored.NextRunAt == 0 {
		t.Fatalf("re-enabled = %#v", stored)
	}

	out, err = call(map[string]any{"action": "delete", "id": ref})
	if err != nil || !strings.Contains(out, "已删除") {
		t.Fatalf("delete result = %q err=%v", out, err)
	}
	if stored, _ := st.GetScheduledTask(ctx, stored.ID); stored != nil {
		t.Fatalf("schedule still exists: %#v", stored)
	}
}

func TestSchedulerDispatchesAndDelaysReport(t *testing.T) {
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var system strings.Builder
		for _, m := range req.Messages {
			if m.Role == "system" {
				system.WriteString(contentString(m.Content))
			}
		}
		if strings.Contains(system.String(), workerSystemPrompt) {
			writeJSON(w, `{"choices":[{"message":{"content":"定时任务执行完毕"},"finish_reason":"stop"}]}`)
			return
		}
		writeJSON(w, `{"choices":[{"message":{"content":"早上好，定时报告：任务已执行完毕"},"finish_reason":"stop"}]}`)
	}))
	defer llmSrv.Close()

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	loc := testLocation(t)
	cfg := &config.Config{
		BotName: "Mebot",
		Loc:     loc,
		Agent: config.AgentConfig{
			Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 2, MaxSteps: 3,
			TaskTimeout: config.Duration(10 * time.Second), AskTimeout: config.Duration(5 * time.Second),
			MaxOutputBytes: 4096, MaxFileBytes: 1 << 20,
		},
		LLM: config.LLMConfig{Private: config.PrivateLLM{
			Orchestrator: config.Endpoint{SupportsVision: false},
		}},
	}
	endpoint := config.Endpoint{BaseURL: llmSrv.URL, Model: "fake", Timeout: config.Duration(5 * time.Second)}
	sender := &fakeSender{ch: make(chan sentMsg, 8)}
	m := New(st, cfg, llm.New(endpoint, nil), llm.New(endpoint, nil), sender, nil)
	m.Start(ctx)
	defer m.Close()

	planned := time.Now().Add(-time.Second).Truncate(time.Millisecond)
	scheduled := &model.ScheduledTask{
		ID: "sched-test", SessionID: session.ID, Title: "早报",
		Instructions: "汇总昨晚的群消息", Kind: "daily", TimeOfDay: "05:00",
		ReportDelaySeconds: 3, Enabled: true, NextRunAt: planned.UnixMilli(),
	}
	if err := st.CreateScheduledTask(ctx, scheduled); err != nil {
		t.Fatal(err)
	}

	m.schedulerTick(time.Now())

	var task model.Task
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tasks, _ := st.ListTasks(ctx, session.ID, 10)
		if len(tasks) == 1 && tasks[0].Status == model.TaskFinished {
			task = tasks[0]
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if task.ID == "" {
		t.Fatalf("scheduled task did not finish")
	}
	if task.ScheduleID != scheduled.ID || task.ScheduledFor != planned.UnixMilli() {
		t.Fatalf("task schedule fields = %#v", task)
	}
	if task.ReportAt != planned.Add(3*time.Second).UnixMilli() {
		t.Fatalf("report_at = %d, want %d", task.ReportAt, planned.Add(3*time.Second).UnixMilli())
	}
	if task.ReportedAt != 0 {
		t.Fatalf("report should still be pending: %#v", task)
	}
	if got := sender.snapshot(); len(got) != 0 {
		t.Fatalf("report sent before its offset: %#v", got)
	}

	for time.Now().Before(time.UnixMilli(task.ReportAt)) {
		time.Sleep(50 * time.Millisecond)
	}
	m.schedulerTick(time.Now())

	select {
	case msg := <-sender.ch:
		if !strings.Contains(msg.text, "定时报告") {
			t.Fatalf("report text = %q", msg.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delayed report was not delivered")
	}
	finished, _ := st.GetTask(ctx, task.ID)
	if finished == nil || finished.ReportedAt == 0 {
		t.Fatalf("task was not marked reported: %#v", finished)
	}

	sched, _ := st.GetScheduledTask(ctx, scheduled.ID)
	if sched == nil || sched.LastTaskID != task.ID || sched.LastRunAt == 0 {
		t.Fatalf("schedule run not recorded: %#v", sched)
	}
	if sched.NextRunAt <= time.Now().UnixMilli() {
		t.Fatalf("schedule did not advance: %#v", sched)
	}
}
