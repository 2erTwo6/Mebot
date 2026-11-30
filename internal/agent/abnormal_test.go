package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestWorkerPersistsProgressAfterEachStep(t *testing.T) {
	var workerCalls atomic.Int32
	secondCall := make(chan struct{})
	releaseSecond := make(chan struct{})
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
		if !strings.Contains(system.String(), workerSystemPrompt) {
			writeJSON(w, `{"choices":[{"message":{"content":"收到"},"finish_reason":"stop"}]}`)
			return
		}
		switch workerCalls.Add(1) {
		case 1:
			writeJSON(w, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf persisted\",\"timeout_seconds\":5,\"description\":\"写入进度测试\"}"}}]},"finish_reason":"tool_calls"}]}`)
		default:
			close(secondCall)
			<-releaseSecond
			writeJSON(w, `{"choices":[{"message":{"content":"最终报告"},"finish_reason":"stop"}]}`)
		}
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
	cfg := &config.Config{
		BotName: "Mebot",
		Agent: config.AgentConfig{
			Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, MaxSteps: 5, TaskTimeout: config.Duration(10 * time.Second),
			AskTimeout: config.Duration(5 * time.Second), MaxOutputBytes: 4096, MaxFileBytes: 1 << 20,
		},
	}
	endpoint := config.Endpoint{BaseURL: llmSrv.URL, Model: "fake", Timeout: config.Duration(5 * time.Second)}
	m := New(st, cfg, llm.New(endpoint, nil), llm.New(endpoint, nil), &fakeSender{ch: make(chan sentMsg, 8)}, nil)
	m.Start(ctx)
	defer m.Close()

	task, err := m.Dispatch(ctx, session, "进度测试", "执行一步后暂停")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-secondCall:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach second LLM call")
	}
	got, err := st.GetTask(ctx, task.ID)
	if err != nil || got == nil || got.Status != model.TaskRunning {
		t.Fatalf("task while paused = %#v err=%v", got, err)
	}
	_, transcript, err := st.LatestAgentRun(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var messages []llm.Message
	if err := json.Unmarshal([]byte(transcript), &messages); err != nil {
		t.Fatalf("decode transcript: %v", err)
	}
	hasToolCall, hasToolResult := false, false
	for _, msg := range messages {
		if len(msg.ToolCalls) > 0 && msg.ToolCalls[0].Function.Name == "bash" {
			hasToolCall = true
		}
		if msg.Role == "tool" && strings.Contains(contentString(msg.Content), "persisted") {
			hasToolResult = true
		}
	}
	if !hasToolCall || !hasToolResult {
		t.Fatalf("progress not persisted before completion: %#v", messages)
	}
	close(releaseSecond)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, _ = st.GetTask(ctx, task.ID)
		if got != nil && got.Status == model.TaskFinished {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task did not finish: %#v", got)
}

func TestLLMErrorMarksAbnormalAndAnnotatesOnce(t *testing.T) {
	var frontdeskCalls atomic.Int32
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
			http.Error(w, "synthetic provider failure", http.StatusBadRequest)
			return
		}
		frontdeskCalls.Add(1)
		writeJSON(w, `{"choices":[{"message":{"content":"已提醒用户任务异常退出"},"finish_reason":"stop"}]}`)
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
	cfg := &config.Config{
		BotName: "Mebot",
		Agent: config.AgentConfig{
			Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, MaxSteps: 5, TaskTimeout: config.Duration(10 * time.Second),
			AskTimeout: config.Duration(5 * time.Second), MaxOutputBytes: 4096, MaxFileBytes: 1 << 20,
		},
	}
	endpoint := config.Endpoint{BaseURL: llmSrv.URL, Model: "fake", Timeout: config.Duration(5 * time.Second)}
	sender := &fakeSender{ch: make(chan sentMsg, 8)}
	m := New(st, cfg, llm.New(endpoint, nil), llm.New(endpoint, nil), sender, nil)
	m.SetReadyCheck(func() bool { return true })
	m.Start(ctx)
	defer m.Close()

	task, err := m.Dispatch(ctx, session, "异常测试", "调用一个会报错的模型")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := st.GetTask(ctx, task.ID)
		if got != nil && got.Status == model.TaskAbnormal {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	got, err := st.GetTask(ctx, task.ID)
	if err != nil || got == nil || got.Status != model.TaskAbnormal {
		t.Fatalf("task status = %#v err=%v", got, err)
	}
	if got.AbnormalNotifiedAt == 0 {
		t.Fatal("abnormal task was not handed to the frontdesk")
	}
	_, transcript, err := st.LatestAgentRun(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var messages []llm.Message
	if err := json.Unmarshal([]byte(transcript), &messages); err != nil {
		t.Fatal(err)
	}
	if len(messages) == 0 || messages[len(messages)-1].Role != "user" ||
		contentString(messages[len(messages)-1].Content) != abnormalInterruptionMessage {
		t.Fatalf("interruption message missing: %#v", messages)
	}
	before := len(messages)
	m.ReconcileAbnormalTasks(ctx)
	m.ReconcileAbnormalTasks(ctx)
	_, transcript, _ = st.LatestAgentRun(ctx, task.ID)
	messages = nil
	_ = json.Unmarshal([]byte(transcript), &messages)
	if len(messages) != before {
		t.Fatalf("interruption message duplicated: before=%d after=%d", before, len(messages))
	}
}

func TestStartupReconcileMarksStaleTaskAndNotifiesFrontdeskOnce(t *testing.T) {
	var frontdeskCalls atomic.Int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		frontdeskCalls.Add(1)
		writeJSON(w, `{"choices":[{"message":{"content":"已提醒用户任务异常退出"},"finish_reason":"stop"}]}`)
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
	task := &model.Task{ID: "stale-task", SessionID: session.ID, Title: "被杀任务",
		Instructions: "执行到一半", Status: model.TaskRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	initial, _ := json.Marshal([]llm.Message{llm.SystemText("worker"), llm.UserText("执行到一半")})
	if err := st.CreateAgentRun(ctx, "stale-run", session.ID, task.ID, "worker", "fake", store.NowMS()); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveAgentRunTranscript(ctx, "stale-run", string(initial), 0, 0); err != nil {
		t.Fatal(err)
	}
	if n, err := st.MarkRunningTasksAbnormal(ctx); err != nil || n != 1 {
		t.Fatalf("mark stale task: n=%d err=%v", n, err)
	}

	cfg := &config.Config{BotName: "Mebot", Agent: config.AgentConfig{Workspace: t.TempDir()}}
	endpoint := config.Endpoint{BaseURL: llmSrv.URL, Model: "fake", Timeout: config.Duration(5 * time.Second)}
	sender := &fakeSender{ch: make(chan sentMsg, 8)}
	m := New(st, cfg, llm.New(endpoint, nil), llm.New(endpoint, nil), sender, nil)
	m.SetReadyCheck(func() bool { return true })
	m.Start(ctx)
	defer m.Close()

	m.ReconcileAbnormalTasks(ctx)
	m.ReconcileAbnormalTasks(ctx)
	got, err := st.GetTask(ctx, task.ID)
	if err != nil || got == nil || got.Status != model.TaskAbnormal || got.AbnormalNotifiedAt == 0 {
		t.Fatalf("reconciled task = %#v err=%v", got, err)
	}
	_, transcript, _ := st.LatestAgentRun(ctx, task.ID)
	var messages []llm.Message
	_ = json.Unmarshal([]byte(transcript), &messages)
	if len(messages) != 3 || contentString(messages[2].Content) != abnormalInterruptionMessage {
		t.Fatalf("unexpected transcript: %#v", messages)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		max, _ := st.MaxMessageID(ctx, session.ID)
		msgs, _ := st.ListMessagesUpTo(ctx, session.ID, max, 20)
		notices := 0
		for _, msg := range msgs {
			if msg.Role == "user" && strings.Contains(msg.PlainText(), "[异常任务]") {
				notices++
			}
		}
		if notices == 1 {
			m.ReconcileAbnormalTasks(ctx)
			time.Sleep(50 * time.Millisecond)
			max, _ = st.MaxMessageID(ctx, session.ID)
			msgs, _ = st.ListMessagesUpTo(ctx, session.ID, max, 20)
			notices = 0
			for _, msg := range msgs {
				if msg.Role == "user" && strings.Contains(msg.PlainText(), "[异常任务]") {
					notices++
				}
			}
			if notices != 1 {
				t.Fatalf("abnormal notice duplicated: %d", notices)
			}
			if frontdeskCalls.Load() == 0 {
				t.Fatal("frontdesk was not invoked")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("abnormal notice was not persisted exactly once")
}
