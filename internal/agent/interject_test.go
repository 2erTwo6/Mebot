package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/store"
)

func TestInterjectResumesFinishedTask(t *testing.T) {
	var workerCalls atomic.Int32
	var mu sync.Mutex
	var workerRequests []string

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var system, all strings.Builder
		for _, msg := range req.Messages {
			text := contentString(msg.Content)
			all.WriteString(text + "\n")
			if msg.Role == "system" {
				system.WriteString(text)
			}
		}
		if strings.Contains(system.String(), workerSystemPrompt) {
			n := workerCalls.Add(1)
			mu.Lock()
			workerRequests = append(workerRequests, all.String())
			mu.Unlock()
			if n == 1 {
				writeJSON(w, `{"choices":[{"message":{"content":"首次报告"},"finish_reason":"stop"}]}`)
				return
			}
			writeJSON(w, `{"choices":[{"message":{"content":"插话后的报告"},"finish_reason":"stop"}]}`)
			return
		}
		writeJSON(w, `{"choices":[{"message":{"content":"收到通知"},"finish_reason":"stop"}]}`)
	}))
	defer llmSrv.Close()

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session, err := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	if err != nil {
		t.Fatal(err)
	}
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

	task, err := m.Dispatch(ctx, session, "插话恢复测试", "先完成第一轮，然后等待插话")
	if err != nil {
		t.Fatal(err)
	}
	waitTaskResult(t, st, ctx, task.ID, "首次报告")

	if err := m.Interject(ctx, session.ID, task.ID, "请基于刚才的结果再补充一条"); err != nil {
		t.Fatalf("interject finished task: %v", err)
	}
	waitTaskResult(t, st, ctx, task.ID, "插话后的报告")

	if got := workerCalls.Load(); got != 2 {
		t.Fatalf("worker calls = %d, want 2", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(workerRequests) != 2 {
		t.Fatalf("worker requests = %d, want 2", len(workerRequests))
	}
	second := workerRequests[1]
	for _, want := range []string{"[前台插话]", "请基于刚才的结果再补充一条", "首次报告"} {
		if !strings.Contains(second, want) {
			t.Fatalf("resumed worker context missing %q: %s", want, second)
		}
	}
}

func waitTaskResult(t *testing.T, st *store.Store, ctx context.Context, taskID, want string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		task, err := st.GetTask(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		if task != nil && task.Status == model.TaskFinished && task.Result == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	task, _ := st.GetTask(ctx, taskID)
	t.Fatalf("task result did not become %q: %#v", want, task)
}
