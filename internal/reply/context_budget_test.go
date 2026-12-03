package reply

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

func TestMaybeCompressContextStoresQuarterSummary(t *testing.T) {
	var summaryPrompt string
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for _, m := range req.Messages {
			summaryPrompt += contentString(m.Content)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "压缩后的概要"}}},
		})
	}))
	defer llmSrv.Close()

	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	s, err := st.EnsureSession(ctx, model.ChatGroup, 1, "g")
	if err != nil {
		t.Fatal(err)
	}
	var messages []model.Message
	for i := 0; i < 8; i++ {
		pm := int64(100 + i)
		msg := &model.Message{SessionID: s.ID, Role: "user", SenderName: "a",
			PlatformMessageID: &pm,
			Parts:             []model.Part{{Type: model.PartText, Text: "消息" + string(rune('A'+i))}}}
		if _, _, err := st.InsertMessageWithImages(ctx, msg, nil); err != nil {
			t.Fatal(err)
		}
		messages = append(messages, *msg)
		// Fill the generated database id.
		got, err := st.GetMessageByPlatformID(ctx, s.ID, pm)
		if err != nil || got == nil {
			t.Fatalf("load message: %v", err)
		}
		messages[len(messages)-1].ID = got.ID
	}
	cfg := &config.Config{}
	cfg.LLM.Group.ContextBudget = 100
	cfg.LLM.Group.BaseURL = llmSrv.URL
	cfg.LLM.Group.Model = "m"
	client := llm.New(config.Endpoint{BaseURL: llmSrv.URL, Model: "m", Timeout: config.Duration(5 * time.Second)}, nil)
	engine := New(st, cfg, client, nil, nil)
	w := &groupWorker{engine: engine, sessionID: s.ID, groupID: 1}

	w.maybeCompressContext(ctx, messages, "", nil, false, 200)
	summary, covered, err := st.GetGroupContextSummary(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if summary != "压缩后的概要" || covered != messages[1].ID {
		t.Fatalf("summary=%q covered=%d want covered=%d", summary, covered, messages[1].ID)
	}
	if !strings.Contains(summaryPrompt, "消息A") || !strings.Contains(summaryPrompt, "消息B") || strings.Contains(summaryPrompt, "消息C") {
		t.Fatalf("summarizer prompt contains wrong quarter: %s", summaryPrompt)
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
		return ""
	}
}
