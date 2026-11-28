package agent

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
)

type blockingUploadSender struct {
	started chan struct{}
}

func (s *blockingUploadSender) SendPrivate(context.Context, int64, []onebot.Segment) (int64, error) {
	return 0, nil
}

func (s *blockingUploadSender) UploadPrivateFile(ctx context.Context, _ int64, _, _ string) error {
	close(s.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestFrontdeskStopKeepsInterruptedToolContext(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "result.txt")
	if err := os.WriteFile(src, []byte("result"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) != 1 {
			t.Errorf("frontdesk must not issue another model call after /stop")
			return
		}
		writeJSON(w, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"send_file","arguments":"{\"path\":\"`+src+`\"}"}}]},"finish_reason":"tool_calls"}]}`)
	}))
	defer srv.Close()

	sender := &blockingUploadSender{started: make(chan struct{})}
	m := &Manager{
		log:       slog.Default(),
		api:       sender,
		frontdesk: llm.New(config.Endpoint{BaseURL: srv.URL, Model: "frontdesk", Timeout: config.Duration(5 * time.Second)}, nil),
		cfg: &config.Config{Agent: config.AgentConfig{
			Outbox:         dir,
			FrontdeskSteps: 5,
			MaxOutputBytes: 4096,
			MaxFileBytes:   1 << 20,
		}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		transcript []llm.Message
		err        error
	}
	done := make(chan result, 1)
	go func() {
		_, _, transcript, err := m.runFrontdesk(ctx, &model.Session{ID: "s"}, []llm.Message{
			llm.SystemText("system"),
			llm.UserText("run a tool"),
		})
		done <- result{transcript: transcript, err: err}
	}()

	select {
	case <-sender.started:
	case <-time.After(3 * time.Second):
		t.Fatal("send_file tool did not start")
	}
	cancel()
	select {
	case got := <-done:
		if got.err == nil {
			t.Fatal("expected cancellation error")
		}
		var toolResult string
		foundCall := false
		foundInstruction := false
		for _, msg := range got.transcript {
			if msg.Role == "assistant" && len(msg.ToolCalls) == 1 {
				foundCall = true
			}
			if msg.Role == "tool" {
				toolResult, _ = msg.Content.(string)
			}
			if msg.Role == "user" {
				text, _ := msg.Content.(string)
				if text == interruptedInstruction {
					foundInstruction = true
				}
			}
		}
		if !foundCall {
			t.Fatalf("assistant tool call missing: %#v", got.transcript)
		}
		if !strings.Contains(toolResult, interruptedToolResult) {
			t.Fatalf("tool result = %q", toolResult)
		}
		if !foundInstruction {
			t.Fatalf("interruption instruction missing: %#v", got.transcript)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runFrontdesk did not return promptly after cancellation")
	}
}
