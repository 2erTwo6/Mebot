package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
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

type fakeSender struct {
	mu        sync.Mutex
	msgs      []sentMsg
	files     []string
	media     []onebot.Segment
	sent      [][]onebot.Segment
	forwards  [][]onebot.Segment
	mediaErr  error
	ch        chan sentMsg
	forwardCh chan []onebot.Segment
}

func (f *fakeSender) SendPrivate(_ context.Context, userID int64, message []onebot.Segment) (int64, error) {
	var b strings.Builder
	hasMedia := false
	for _, s := range message {
		if s.Type == "text" {
			if v, ok := s.Data["text"].(string); ok {
				b.WriteString(v)
			}
			continue
		}
		hasMedia = true
	}
	m := sentMsg{userID: userID, text: b.String()}
	f.mu.Lock()
	f.msgs = append(f.msgs, m)
	f.sent = append(f.sent, append([]onebot.Segment(nil), message...))
	if hasMedia {
		f.media = append(f.media, message...)
	}
	mediaErr := f.mediaErr
	f.mu.Unlock()
	f.ch <- m
	if hasMedia && mediaErr != nil {
		return 0, mediaErr
	}
	return 1000 + int64(len(f.msgs)), nil
}

func (f *fakeSender) UploadPrivateFile(_ context.Context, _ int64, path, _ string) error {
	f.mu.Lock()
	f.files = append(f.files, path)
	f.mu.Unlock()
	return nil
}

func (f *fakeSender) SendPrivateForward(_ context.Context, _ int64, _ string, content []onebot.Segment) (int64, error) {
	f.mu.Lock()
	f.forwards = append(f.forwards, content)
	f.mu.Unlock()
	if f.forwardCh != nil {
		select {
		case f.forwardCh <- content:
		default:
		}
	}
	return 888, nil
}

func (f *fakeSender) snapshot() []sentMsg {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMsg(nil), f.msgs...)
}

func TestFrontdeskDispatchAndDelivery(t *testing.T) {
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
		var system, all strings.Builder
		hasToolResult := false
		hasNotice := false
		for _, m := range req.Messages {
			text := contentString(m.Content)
			all.WriteString(text + "\n")
			if m.Role == "system" {
				system.WriteString(text)
			}
			if m.Role == "tool" {
				hasToolResult = true
			}
			if m.Role == "user" && strings.Contains(text, "[系统通知]") {
				hasNotice = true
			}
		}
		sys := system.String()
		switch {
		case strings.Contains(sys, workerSystemPrompt):
			mu.Lock()
			workerRequests = append(workerRequests, all.String())
			mu.Unlock()
			writeJSON(w, `{"choices":[{"message":{"content":"执行完成：查到三篇资料"},"finish_reason":"stop"}]}`)
		case hasNotice:
			writeJSON(w, `{"choices":[{"message":{"content":"任务完成：查到三篇资料"},"finish_reason":"stop"}]}`)
		default:
			if !hasToolResult {
				writeJSON(w, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"dispatch","arguments":"{\"title\":\"查资料\",\"prompt\":\"查三篇关于 Go 的资料并总结\"}"}}]},"finish_reason":"tool_calls"}]}`)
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
	pm := int64(123)
	msg := &model.Message{SessionID: session.ID, Role: "user", SenderName: "owner",
		PlatformMessageID: &pm, Parts: []model.Part{{Type: model.PartText, Text: "帮我查三篇 Go 资料"}}}
	id, _, err := st.InsertMessageWithImages(ctx, msg, nil)
	if err != nil {
		t.Fatal(err)
	}
	msg.ID = id

	cfg := &config.Config{
		BotName: "Mebot",
		Agent: config.AgentConfig{
			Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, MaxSteps: 5,
			TaskTimeout: config.Duration(10 * time.Second), AskTimeout: config.Duration(5 * time.Second),
			MaxOutputBytes: 4096, MaxFileBytes: 1 << 20,
		},
		LLM: config.LLMConfig{
			Private: config.PrivateLLM{
				Orchestrator: config.Endpoint{SupportsVision: false},
				Worker:       config.Endpoint{},
			},
		},
	}
	endpoint := config.Endpoint{BaseURL: llmSrv.URL, Model: "fake", Timeout: config.Duration(5 * time.Second)}
	m := New(st, cfg, llm.New(endpoint, nil), llm.New(endpoint, nil), &fakeSender{ch: make(chan sentMsg, 8)}, nil)
	m.Start(ctx)
	defer m.Close()

	m.SubmitUser(session, msg)

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		tasks, _ := st.ListTasks(ctx, session.ID, 10)
		if len(tasks) == 1 && tasks[0].Status == model.TaskFinished {
			mu.Lock()
			requestCount := len(workerRequests)
			var workerRequest string
			if requestCount > 0 {
				workerRequest = workerRequests[0]
			}
			mu.Unlock()
			if requestCount != 1 {
				t.Fatalf("worker requests = %d", requestCount)
			}
			if strings.Contains(workerRequest, "帮我查三篇 Go 资料") {
				t.Fatalf("worker saw chat history: %s", workerRequest)
			}
			if !strings.Contains(workerRequest, "查三篇关于 Go 的资料并总结") {
				t.Fatalf("worker missing task prompt: %s", workerRequest)
			}
			if tasks[0].Result == "" {
				t.Fatalf("task result is empty")
			}
			max, _ := st.MaxMessageID(ctx, session.ID)
			msgs, _ := st.ListMessagesUpTo(ctx, session.ID, max, 50)
			var trace string
			noticePersisted := false
			finalPersisted := false
			for _, msg := range msgs {
				text := msg.PlainText()
				if msg.Role == "user" && strings.Contains(text, "帮我查三篇 Go 资料") {
					trace = msg.ContextTrace
				}
				if msg.Role == "user" && strings.Contains(text, "[系统通知]") && strings.Contains(text, "[任务已结束]") {
					noticePersisted = true
				}
				if msg.Role == "assistant" && strings.Contains(text, "任务完成：查到三篇资料") {
					finalPersisted = true
				}
			}
			if trace != "" && noticePersisted && finalPersisted {
				if !strings.Contains(trace, `"name":"dispatch"`) ||
					!strings.Contains(trace, "任务已派发") {
					t.Fatalf("frontdesk tool trace = %s", trace)
				}
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	tasks, _ := st.ListTasks(ctx, session.ID, 10)
	t.Fatalf("timeout: tasks=%#v", tasks)
}

// 任务通知只带报告正文，不再附带工作区文件清单。
func TestTaskNoticeHasNoWorkspaceListing(t *testing.T) {
	task := &model.Task{ID: "43997d6d-417c-4217-ade7-68c5165f47e4", Title: "下载并解包 OTA"}
	text := taskNotice(task, model.TaskFinished, "已完成，报告见 /tmp/REPORT.md", "")
	if !strings.Contains(text, "已完成，报告见 /tmp/REPORT.md") {
		t.Fatalf("notice missing report: %q", text)
	}
	if strings.Contains(text, "\n- ") {
		t.Fatalf("notice contains an artifact listing: %q", text)
	}
	if !strings.Contains(text, "send_file") {
		t.Fatalf("notice lost delivery hint: %q", text)
	}
}

func TestBusyDispatchFails(t *testing.T) {
	block := make(chan struct{})
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		writeJSON(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}]}`)
	}))
	defer llmSrv.Close()
	defer close(block)

	st, _ := store.Open(t.TempDir() + "/test.db")
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	cfg := &config.Config{
		BotName: "Mebot",
		Agent: config.AgentConfig{
			Workspace: t.TempDir(), Outbox: t.TempDir(), OutboxMount: "/outbox",
			MaxParallelTasks: 1, MaxSteps: 2, TaskTimeout: config.Duration(10 * time.Second),
			AskTimeout:     config.Duration(5 * time.Second),
			MaxOutputBytes: 1024, MaxFileBytes: 1 << 20,
		},
	}
	endpoint := config.Endpoint{BaseURL: llmSrv.URL, Model: "fake", Timeout: config.Duration(5 * time.Second)}
	m := New(st, cfg, llm.New(endpoint, nil), llm.New(endpoint, nil), &fakeSender{ch: make(chan sentMsg, 4)}, nil)
	m.Start(ctx)
	defer m.Close()
	if _, err := m.Dispatch(ctx, session, "t1", "p1"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Dispatch(ctx, session, "t2", "p2"); err == nil {
		t.Fatal("expected busy error for second dispatch")
	}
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

func TestFrontdeskSystemIsStaticExceptConfiguredPersona(t *testing.T) {
	m := &Manager{
		cfg: &config.Config{
			BotName: "Mebot",
			OwnerQQ: 42,
			Persona: "你的名字是 Mebot，主人是 owner",
		},
	}
	system := m.frontdeskSystem()
	if !strings.Contains(system, "QQ：42") {
		t.Fatalf("owner QQ missing from frontdesk system: %q", system)
	}
	if !strings.Contains(system, "人设与说话风格") || !strings.Contains(system, "主人是 owner") {
		t.Fatalf("persona missing from frontdesk system: %q", system)
	}
	for _, want := range []string{
		"传话筒",
		"用户是这台机器的管理员",
		"Mebot 自己的配置文件、数据库、源码和 data 目录都属于用户",
		"不要以“内部数据/隐私/系统限制”等理由拒绝",
		"可以为了表达清楚重新组织措辞",
		"不得新增、删去、曲解或扩大用户的信息",
		"除非用户明确要求，不要逐字照搬",
		"不要替用户拆解步骤",
		"无权质疑后台 worker",
		"不要自行辟谣",
		"派新的后台任务去查证",
		"收到「[异常任务]」通知",
		"异常退出、当前状态不明",
		"<NONE>",
		"send_file 成功且已经携带了你要说的文字",
		"控制在 5 行以内",
		"省略排查过程、验证步骤、命令细节",
		"不要把产物路径、工作区路径或绝对路径写进给用户的回复",
		"文件用 send_file 直接发",
	} {
		if !strings.Contains(system, want) {
			t.Fatalf("frontdesk system missing %q: %q", want, system)
		}
	}
	for _, unwanted := range []string{"dispatch 的任务提示词建议包含", "验收标准：…", "步骤建议：…", "不要试图读取 Mebot 的数据库", "/root/mebot/skills/mebot-mods/SKILL.md"} {
		if strings.Contains(system, unwanted) {
			t.Fatalf("frontdesk system should not contain planning template %q: %q", unwanted, system)
		}
	}
	for _, dynamic := range []string{"昵称：", "运行中的任务", "等待回答的询问", "当前时间：", "当前时间（北京时间）", "当前没有运行中的任务"} {
		if strings.Contains(system, dynamic) {
			t.Fatalf("dynamic value %q leaked into frontdesk system: %q", dynamic, system)
		}
	}
}

func TestFrontdeskToolsDoNotExposeShellOrFileReads(t *testing.T) {
	m := &Manager{}
	hasSchedule := false
	for _, tool := range m.frontdeskTools(nil) {
		switch tool.Function.Name {
		case "bash", "ls", "tree", "cat":
			t.Fatalf("frontdesk must not expose %s", tool.Function.Name)
		case "schedule_task":
			hasSchedule = true
		}
	}
	if !hasSchedule {
		t.Fatal("frontdesk must expose schedule_task")
	}
	for _, tool := range m.frontdeskTools(nil) {
		switch tool.Function.Name {
		case "dispatch":
			if !strings.Contains(tool.Function.Description, "不得新增、删去、曲解或扩大用户信息") {
				t.Fatalf("dispatch should describe relay semantics: %q", tool.Function.Description)
			}
		case "schedule_task":
			if !strings.Contains(tool.Function.Description, "到点自动拉起后台 worker") {
				t.Fatalf("schedule_task description changed unexpectedly: %q", tool.Function.Description)
			}
		case "interject":
			schema := string(tool.Function.Parameters)
			if strings.Contains(schema, "cancel") || !strings.Contains(schema, `"message"`) {
				t.Fatalf("interject must only carry task_id/message: %s", schema)
			}
		}
	}
}

func TestFrontdeskFailurePersistsToolTraceAndError(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	src := dir + "/result.txt"
	if err := os.WriteFile(src, []byte("result"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls int32
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			writeJSON(w, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"send_file","arguments":"{\"path\":\"`+src+`\"}"}}]},"finish_reason":"tool_calls"}]}`)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"synthetic provider failure"}}`))
	}))
	defer llmSrv.Close()

	session, _ := st.EnsureSession(ctx, model.ChatPrivate, 42, "owner")
	pm := int64(124)
	msg := &model.Message{SessionID: session.ID, Role: "user", SenderName: "owner",
		PlatformMessageID: &pm, Parts: []model.Part{{Type: model.PartText, Text: "请发文件"}}}
	id, _, err := st.InsertMessageWithImages(ctx, msg, nil)
	if err != nil {
		t.Fatal(err)
	}
	msg.ID = id

	cfg := &config.Config{
		BotName: "Mebot",
		Agent: config.AgentConfig{
			Outbox: t.TempDir(), MaxFileBytes: 1 << 20, MaxOutputBytes: 4096,
			FrontdeskSteps: 5,
		},
		LLM: config.LLMConfig{Private: config.PrivateLLM{
			Orchestrator: config.Endpoint{SupportsVision: false},
		}},
	}
	endpoint := config.Endpoint{BaseURL: llmSrv.URL, Model: "fake", Timeout: config.Duration(5 * time.Second)}
	m := New(st, cfg, llm.New(endpoint, nil), llm.New(endpoint, nil), &fakeSender{ch: make(chan sentMsg, 8)}, nil)
	m.Start(ctx)
	defer m.Close()
	m.SubmitUser(session, msg)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		max, _ := st.MaxMessageID(ctx, session.ID)
		msgs, _ := st.ListMessagesUpTo(ctx, session.ID, max, 50)
		for _, got := range msgs {
			if got.Role != "user" || !strings.Contains(got.PlainText(), "请发文件") {
				continue
			}
			trace := got.ContextTrace
			if strings.Contains(trace, `"name":"send_file"`) &&
				strings.Contains(trace, "已发送文件") &&
				strings.Contains(trace, "[系统错误]") &&
				strings.Contains(trace, "synthetic provider failure") &&
				strings.Contains(trace, "出错了：") {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("failure trace was not persisted")
}
