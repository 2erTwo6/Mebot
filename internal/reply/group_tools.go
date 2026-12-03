package reply

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
)

const (
	// Group chat should stay snappy: a search plus an extract is already two
	// tool rounds, so four leaves room for a correction without looping.
	maxGroupToolSteps = 4
	// A tool-enabled group turn gets a hard budget so a slow search or a
	// tool-happy model cannot block the group queue for many minutes.
	groupToolTimeout = 3 * time.Minute
)

// completeGroup runs the group chat completion with optional web tools. After
// the tool budget is exhausted it asks for a final answer without tools, so a
// tool-happy model still produces a reply.
func (w *groupWorker) completeGroup(ctx context.Context, messages []llm.Message, tools []llm.Tool) (string, int, []llm.Message, error) {
	if len(tools) == 0 || w.engine.search == nil {
		resp, err := w.engine.llm.Complete(ctx, llm.Request{Messages: messages, Tools: tools})
		if err != nil {
			return "", 0, nil, err
		}
		return resp.Content, resp.Usage.PromptTokens, nil, nil
	}
	lastText := ""
	maxPromptTokens := 0
	var trace []llm.Message
	for step := 0; step < maxGroupToolSteps; step++ {
		resp, err := w.engine.llm.Complete(ctx, llm.Request{Messages: messages, Tools: tools})
		if err != nil {
			return "", maxPromptTokens, trace, err
		}
		if resp.Usage.PromptTokens > maxPromptTokens {
			maxPromptTokens = resp.Usage.PromptTokens
		}
		if strings.TrimSpace(resp.Content) != "" {
			lastText = resp.Content
		}
		if len(resp.ToolCalls) == 0 {
			return resp.Content, maxPromptTokens, trace, nil
		}
		assistant := llm.Message{
			Role:             "assistant",
			Content:          resp.Content,
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        resp.ToolCalls,
		}
		messages = append(messages, assistant)
		trace = append(trace, assistant)
		for _, call := range resp.ToolCalls {
			w.engine.log.Info("group tool call", "group_id", w.groupID,
				"tool", call.Function.Name, "args", truncateBytes(call.Function.Arguments, 300))
			result, err := w.engine.search.Execute(ctx, call.Function.Name,
				json.RawMessage(call.Function.Arguments))
			if err != nil {
				result = "工具执行失败: " + err.Error()
			}
			toolResult := llm.ToolResult(call.ID, result)
			messages = append(messages, toolResult)
			trace = append(trace, toolResult)
		}
	}
	messages = append(messages, llm.UserText("请基于以上工具结果直接回答群友，不要再调用工具。"))
	resp, err := w.engine.llm.Complete(ctx, llm.Request{Messages: messages})
	if err != nil {
		return "", maxPromptTokens, trace, err
	}
	if resp.Usage.PromptTokens > maxPromptTokens {
		maxPromptTokens = resp.Usage.PromptTokens
	}
	if strings.TrimSpace(resp.Content) == "" && strings.TrimSpace(lastText) != "" {
		return lastText, maxPromptTokens, trace, nil
	}
	return resp.Content, maxPromptTokens, trace, nil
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

func marshalGroupTrace(trace []llm.Message) string {
	if len(trace) == 0 {
		return ""
	}
	items := make([]model.ContextTraceMessage, 0, len(trace))
	for _, msg := range trace {
		item := model.ContextTraceMessage{
			Role:             msg.Role,
			Content:          traceContentText(msg.Content),
			ReasoningContent: msg.ReasoningContent,
			ToolCallID:       msg.ToolCallID,
		}
		for _, call := range msg.ToolCalls {
			item.ToolCalls = append(item.ToolCalls, model.ContextTraceToolCall{
				ID:        call.ID,
				Type:      call.Type,
				Name:      call.Function.Name,
				Arguments: call.Function.Arguments,
			})
		}
		items = append(items, item)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return ""
	}
	return string(raw)
}

func traceContentText(content any) string {
	switch v := content.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(raw)
	}
}

func summaryTraceText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var trace []model.ContextTraceMessage
	if err := json.Unmarshal([]byte(raw), &trace); err != nil {
		return ""
	}
	var b strings.Builder
	for _, item := range trace {
		switch {
		case len(item.ToolCalls) > 0:
			for _, call := range item.ToolCalls {
				fmt.Fprintf(&b, "调用工具 %s(%s)；", call.Name, call.Arguments)
			}
		case item.Role == "tool":
			fmt.Fprintf(&b, "工具结果：%s；", item.Content)
		case strings.TrimSpace(item.Content) != "":
			fmt.Fprintf(&b, "模型中间输出：%s；", item.Content)
		}
	}
	return strings.TrimSpace(b.String())
}
