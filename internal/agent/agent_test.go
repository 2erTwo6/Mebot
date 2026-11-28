package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/store"
)

type sentMsg struct {
	userID int64
	text   string
}

type fakePrivateSender struct {
	mu   sync.Mutex
	msgs []sentMsg
	ch   chan sentMsg
}

func (f *fakePrivateSender) SendPrivate(_ context.Context, userID int64, message []onebot.Segment) (int64, error) {
	var b strings.Builder
	for _, s := range message {
		if s.Type == "text" {
			if v, ok := s.Data["text"].(string); ok {
				b.WriteString(v)
			}
		}
	}
	m := sentMsg{userID: userID, text: b.String()}
	f.mu.Lock()
	f.msgs = append(f.msgs, m)
	f.mu.Unlock()
	f.ch <- m
	return 1000 + int64(len(f.msgs)), nil
}

func TestFrontdeskDispatchesAndDelivers(t *testing.T) {
	var (
		mu             sync.Mutex
		workerRequests []string
	)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var system, allText strings.Builder
		hasToolResult := false
		for _, m := range req.Messages {
			text := contentString(m.Content)
			allText.WriteString(text + "\n")
			if m.Role == "system" {
				system.WriteString(text)
			}
			if m.Role == "tool" {
				hasToolResult = true
			}
		}
		sys := system.String()
		switch {
		case strings.Contains(sys, "执行 agent"):
			mu.Lock()
			workerRequests = append(workerRequests, allText.String())
			mu.Unlock()
			writeJSON(w, `{"choices":[{"message":{"content":"执行完成：查到三篇资料"},"finish_reason":"stop"}]}`)
		case strings.Contains(sys, "只需要把后台任务"):
			writeJSON(w, `{"choices":[{"message":{"content":"任务完成：查到三篇资料"},"finish_reason":"stop"}]}`)
		default:
			if !hasToolResult {
				writeJSON(w, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"dispatch_task","arguments":"{\"title\":\"查资料\",\"instructions\":\"查三篇关于 Go 的资料\"}"}}]},"finish_reason":"tool_calls"}]}`)
				return
			}
			writeJSON(w, `{"choices":[{"message":{"content":"已安排任务，完成后向你汇报。"},"finish_reason":"stop"}]}`)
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
	conv, _ := st.CreatePrivateConversation(ctx, session.ID, "默认")
	pm := int64(123)
	msg := &model.Message{SessionID: session.ID, ConversationID: conv.ID, Role: "user", SenderName: "owner",
		PlatformMessageID: &pm, Parts: []model.Part{{Type: model.PartText, Text: "帮我查三篇 Go 资料"}}}
	if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		BotName: "Mebot",
		Agent: config.AgentConfig{
			Workspace: t.TempDir(), MaxParallelTasks: 1, MaxSteps: 5,
			TaskTimeout: config.Duration(10 * time.Second), ShellTimeout: config.Duration(5 * time.Second),
			MaxOutputBytes: 4096, MaxTasksPerUser: 5,
		},
		LLM: config.LLMConfig{
			Private: config.PrivateLLM{
				Orchestrator: config.Endpoint{SupportsVision: false},
				Worker:       config.Endpoint{},
			},
		},
	}
	endpoint := config.Endpoint{BaseURL: llmSrv.URL, Model: "fake", Timeout: config.Duration(5 * time.Second)}
	orchestrator := llm.New(endpoint, nil)
	worker := llm.New(endpoint, nil)
	sender := &fakePrivateSender{ch: make(chan sentMsg, 8)}
	m := New(st, cfg, orchestrator, worker, sender, nil)
	m.Start(ctx)
	defer m.Close()

	msgID, _, err := st.InsertMessageWithImages(ctx, msg, nil)
	if err != nil {
		t.Fatal(err)
	}
	msg.ID = msgID
	m.SubmitUser(session, conv, msg)

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		tasks, _ := st.ListTasks(ctx, session.ID, 10)
		if len(tasks) == 1 && tasks[0].Status == model.TaskSucceeded && tasks[0].DeliveredAt > 0 {
			if len(sender.msgs) < 2 {
				t.Fatalf("sent = %#v", sender.msgs)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(workerRequests) != 1 {
				t.Fatalf("worker requests = %d", len(workerRequests))
			}
			if strings.Contains(workerRequests[0], "帮我查三篇 Go 资料") {
				t.Fatalf("worker saw chat history: %s", workerRequests[0])
			}
			if !strings.Contains(workerRequests[0], "查三篇关于 Go 的资料") {
				t.Fatalf("worker missing task: %s", workerRequests[0])
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	tasks, _ := st.ListTasks(ctx, session.ID, 10)
	t.Fatalf("timeout: tasks=%#v sent=%#v worker=%d", tasks, sender.msgs, len(workerRequests))
}

func contentString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var b strings.Builder
		for _, p := range t {
			if m, ok := p.(map[string]any); ok {
				if s, ok := m["text"].(string); ok {
					b.WriteString(s)
				}
			}
		}
		return b.String()
	default:
		return fmt.Sprint(v)
	}
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}
