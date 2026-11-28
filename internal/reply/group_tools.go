package reply

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/llm"
)

const (
	// Group chat should stay snappy: a search plus an extract is already two
	// tool rounds, so four leaves room for a correction without looping.
	maxGroupToolSteps = 4
	maxGroupToolBytes = 12000
	// A tool-enabled group turn gets a hard budget so a slow search or a
	// tool-happy model cannot block the group queue for many minutes.
	groupToolTimeout = 3 * time.Minute
)

// completeGroup runs the group chat completion with optional web tools. After
// the tool budget is exhausted it asks for a final answer without tools, so a
// tool-happy model still produces a reply.
func (w *groupWorker) completeGroup(ctx context.Context, messages []llm.Message, tools []llm.Tool) (string, error) {
	if len(tools) == 0 || w.engine.search == nil {
		resp, err := w.engine.llm.Complete(ctx, llm.Request{Messages: messages, Tools: tools})
		if err != nil {
			return "", err
		}
		return resp.Content, nil
	}
	lastText := ""
	for step := 0; step < maxGroupToolSteps; step++ {
		resp, err := w.engine.llm.Complete(ctx, llm.Request{Messages: messages, Tools: tools})
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(resp.Content) != "" {
			lastText = resp.Content
		}
		if len(resp.ToolCalls) == 0 {
			return resp.Content, nil
		}
		messages = append(messages, llm.Message{
			Role:             "assistant",
			Content:          resp.Content,
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        resp.ToolCalls,
		})
		for _, call := range resp.ToolCalls {
			w.engine.log.Info("group tool call", "group_id", w.groupID,
				"tool", call.Function.Name, "args", truncateBytes(call.Function.Arguments, 300))
			result, err := w.engine.search.Execute(ctx, call.Function.Name,
				json.RawMessage(call.Function.Arguments))
			if err != nil {
				result = "工具执行失败: " + err.Error()
			}
			messages = append(messages, llm.ToolResult(call.ID, truncateBytes(result, maxGroupToolBytes)))
		}
	}
	messages = append(messages, llm.UserText("请基于以上工具结果直接回答群友，不要再调用工具。"))
	resp, err := w.engine.llm.Complete(ctx, llm.Request{Messages: messages})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(resp.Content) == "" && strings.TrimSpace(lastText) != "" {
		return lastText, nil
	}
	return resp.Content, nil
}

func truncateBytes(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	if cut == 0 {
		cut = n
	}
	return s[:cut] + "..."
}
