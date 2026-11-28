package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
	"github.com/2erTwo6/mebot/internal/prompt"
)

func (w *sessionWorker) handleUser(t turn) {
	m := w.manager
	ctx := m.ctx
	msg, err := m.store.GetMessage(ctx, t.messageID)
	if err != nil || msg == nil {
		m.log.Error("load private user message", "message", t.messageID, "err", err)
		return
	}
	session, err := m.store.GetSession(ctx, w.sessionID)
	if err != nil || session == nil {
		m.log.Error("load private session", "session", w.sessionID, "err", err)
		return
	}
	conv, err := m.store.GetConversation(ctx, msg.ConversationID)
	if err != nil || conv == nil {
		m.log.Error("load private conversation", "conversation", msg.ConversationID, "err", err)
		return
	}
	history, images, err := m.loadHistory(ctx, conv.ID)
	if err != nil {
		m.log.Error("load private history", "err", err)
		return
	}
	images = m.waitForPrivateImages(ctx, history, images, m.cfg.LLM.Private.Orchestrator.SupportsVision)
	system := fmt.Sprintf(`你是「%s」，用户的私人助理和任务调度者。
你的职责只有四件事：理解用户需求、回答简单问题、通过 dispatch_task 把实际工作派给 worker、把 worker 的结果汇报给用户。
你不需要自己执行需要文件、命令、网页或外部信息的工作；这些必须派给 worker。
不要在 worker 完成前声称任务已经完成，也不要编造结果。
用户会用中文和你交流；回复简洁、直接、有礼貌。
当前时间：%s。
%s`, m.cfg.BotName, time.Now().Format("2006-01-02 15:04:05"), m.taskSummary(ctx, session.ID))
	messages := prompt.BuildPrivate(system, history, images, m.cfg.LLM.Private.Orchestrator.SupportsVision, 12000)
	text, err := m.runFrontdesk(ctx, session, conv, messages)
	if err != nil {
		m.log.Error("frontdesk turn failed", "session", session.ID, "err", err)
		_, _ = m.sendPrivateText(ctx, session, conv.ID, "处理失败："+shortErr(err), false)
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		text = "已收到，我正在处理。"
	}
	if ok, err := m.sendPrivateText(ctx, session, conv.ID, text, true); !ok || err != nil {
		m.log.Error("send frontdesk reply", "session", session.ID, "err", err, "sent", ok)
	}
}

func (w *sessionWorker) handleDelivery(_ turn) {
	m := w.manager
	ctx := m.ctx
	tasks, err := m.store.ListUndeliveredTasks(ctx, w.sessionID, 10)
	if err != nil || len(tasks) == 0 {
		return
	}
	session, err := m.store.GetSession(ctx, w.sessionID)
	if err != nil || session == nil {
		return
	}
	conv, err := m.store.GetActiveConversation(ctx, session.ID)
	if err != nil || conv == nil {
		if tasks[0].ConversationID != "" {
			conv, _ = m.store.GetConversation(ctx, tasks[0].ConversationID)
		}
	}
	if conv == nil || conv.ID == "" {
		m.log.Error("no conversation for task delivery", "session", session.ID)
		for _, t := range tasks {
			_ = m.store.SetTaskDeliveryError(ctx, t.ID, "no active conversation")
		}
		return
	}
	var notice strings.Builder
	notice.WriteString("后台任务有了新结果。请以你的身份向用户汇报；不要编造未完成的内容。\n")
	for _, t := range tasks {
		fmt.Fprintf(&notice, "\n任务 #%s《%s》状态：%s\n", shortID(t.ID), t.Title, t.Status)
		if strings.TrimSpace(t.Result) != "" {
			notice.WriteString("结果：\n" + truncate(t.Result, 4000) + "\n")
		}
		if t.Error != "" {
			notice.WriteString("错误：" + truncate(t.Error, 1000) + "\n")
		}
		if len(t.Artifacts) > 0 {
			notice.WriteString("产物：\n- " + strings.Join(t.Artifacts, "\n- ") + "\n")
		}
	}
	history, images, herr := m.loadHistory(ctx, conv.ID)
	if herr != nil {
		m.log.Warn("load history for delivery", "err", herr)
	}
	system := fmt.Sprintf(`你是「%s」，用户的私人助理。现在只需要把后台任务的结果汇报给用户。
用简洁自然的中文说明完成了什么、关键结果、产物路径和失败原因；不要重新执行任务，不要编造。

%s`, m.cfg.BotName, notice.String())
	messages := prompt.BuildPrivate(system, history, images, m.cfg.LLM.Private.Orchestrator.SupportsVision, 12000)
	text, err := m.runFrontdesk(ctx, session, conv, messages)
	if err != nil || strings.TrimSpace(text) == "" {
		if err != nil {
			m.log.Warn("delivery turn failed; falling back", "err", err)
		}
		text = fallbackDelivery(tasks)
	}
	if ok, err := m.sendPrivateText(ctx, session, conv.ID, text, true); !ok || err != nil {
		m.log.Error("send delivery", "session", session.ID, "err", err, "sent", ok)
		for _, t := range tasks {
			_ = m.store.SetTaskDeliveryError(ctx, t.ID, "send failed: "+shortErr(err))
		}
		return
	}
	for _, t := range tasks {
		_ = m.store.MarkTaskDelivered(ctx, t.ID)
	}
}

func fallbackDelivery(tasks []model.Task) string {
	var b strings.Builder
	for _, t := range tasks {
		fmt.Fprintf(&b, "任务《%s》%s。", t.Title, statusWord(t.Status))
		if t.Result != "" {
			b.WriteString("\n" + truncate(t.Result, 1500))
		}
		if t.Error != "" {
			b.WriteString("\n原因：" + truncate(t.Error, 300))
		}
		if len(t.Artifacts) > 0 {
			b.WriteString("\n产物：" + strings.Join(t.Artifacts, "，"))
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return "后台任务已结束。"
	}
	return strings.TrimSpace(b.String())
}

func statusWord(s string) string {
	switch s {
	case model.TaskSucceeded:
		return "已完成"
	case model.TaskFailed:
		return "失败"
	case model.TaskCancelled:
		return "已取消"
	case model.TaskInterrupted:
		return "被中断"
	default:
		return s
	}
}

func (m *Manager) runFrontdesk(ctx context.Context, session *model.Session, conv *model.Conversation, messages []llm.Message) (string, error) {
	if m.orchestrator == nil {
		return "", fmt.Errorf("orchestrator model is not configured")
	}
	tools, handlers := m.frontdeskTools(session, conv)
	var lastText string
	for step := 0; step < 8; step++ {
		resp, err := m.orchestrator.Complete(ctx, llm.Request{Messages: messages, Tools: tools})
		if err != nil {
			return "", err
		}
		if resp.Content != "" {
			lastText = resp.Content
		}
		messages = append(messages, llm.Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		if len(resp.ToolCalls) == 0 {
			return resp.Content, nil
		}
		for _, call := range resp.ToolCalls {
			handler, ok := handlers[call.Function.Name]
			if !ok {
				messages = append(messages, llm.ToolResult(call.ID, "未知工具: "+call.Function.Name))
				continue
			}
			result, err := handler(ctx, json.RawMessage(call.Function.Arguments))
			if err != nil {
				result = "工具执行失败: " + shortErr(err)
			}
			messages = append(messages, llm.ToolResult(call.ID, truncate(result, 8000)))
		}
	}
	return lastText, nil
}

type toolHandler func(context.Context, json.RawMessage) (string, error)

func (m *Manager) frontdeskTools(session *model.Session, conv *model.Conversation) ([]llm.Tool, map[string]toolHandler) {
	tools := []llm.Tool{
		llm.NewTool("dispatch_task", "把一个需要实际执行（文件、命令、网页、资料）的任务交给后台 worker。调用后立即告诉用户已经安排。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":        map[string]any{"type": "string", "description": "短标题，便于用户识别"},
					"instructions": map[string]any{"type": "string", "description": "给 worker 的完整任务说明、上下文和验收标准"},
				},
				"required": []string{"title", "instructions"},
			}),
		llm.NewTool("list_tasks", "列出本会话最近的任务及状态。",
			map[string]any{"type": "object", "properties": map[string]any{}}),
		llm.NewTool("get_task", "查看一个任务的详细状态和结果。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "任务 id 或前 8 位"},
				},
				"required": []string{"task_id"},
			}),
		llm.NewTool("cancel_task", "取消一个排队中或运行中的任务。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "任务 id 或前 8 位"},
				},
				"required": []string{"task_id"},
			}),
	}
	handlers := map[string]toolHandler{}
	handlers["dispatch_task"] = func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args struct {
			Title        string `json:"title"`
			Instructions string `json:"instructions"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		t, err := m.Dispatch(ctx, session.ID, conv.ID, args.Title, args.Instructions)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("任务已派发：#%s《%s》，状态 %s。完成后会自动通知用户。", shortID(t.ID), t.Title, t.Status), nil
	}
	handlers["list_tasks"] = func(ctx context.Context, _ json.RawMessage) (string, error) {
		tasks, err := m.ListTasks(ctx, session.ID, 20)
		if err != nil {
			return "", err
		}
		if len(tasks) == 0 {
			return "没有任务。", nil
		}
		var b strings.Builder
		for _, t := range tasks {
			fmt.Fprintf(&b, "#%s [%s] %s\n", shortID(t.ID), t.Status, t.Title)
		}
		return b.String(), nil
	}
	handlers["get_task"] = func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		t, err := m.resolveTask(ctx, session.ID, args.TaskID)
		if err != nil {
			return "", err
		}
		return formatTask(t), nil
	}
	handlers["cancel_task"] = func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		t, err := m.resolveTask(ctx, session.ID, args.TaskID)
		if err != nil {
			return "", err
		}
		if err := m.CancelTask(ctx, session.ID, t.ID); err != nil {
			return "", err
		}
		return "已取消任务 #" + shortID(t.ID), nil
	}
	return tools, handlers
}

// FindTask resolves a full id or id prefix owned by the session.
func (m *Manager) FindTask(ctx context.Context, sessionID, ref string) (*model.Task, error) {
	return m.resolveTask(ctx, sessionID, ref)
}

func (m *Manager) resolveTask(ctx context.Context, sessionID, ref string) (*model.Task, error) {
	ref = strings.TrimSpace(strings.TrimPrefix(ref, "#"))
	if ref == "" {
		return nil, fmt.Errorf("task_id is required")
	}
	if t, err := m.store.GetTask(ctx, ref); err == nil && t != nil && t.SessionID == sessionID {
		return t, nil
	}
	tasks, err := m.store.ListTasks(ctx, sessionID, 50)
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		if strings.HasPrefix(t.ID, ref) {
			return &t, nil
		}
	}
	return nil, fmt.Errorf("task %q not found", ref)
}

func formatTask(t *model.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#%s [%s] %s\n", shortID(t.ID), t.Status, t.Title)
	if t.Result != "" {
		b.WriteString("结果：\n" + truncate(t.Result, 4000) + "\n")
	}
	if t.Error != "" {
		b.WriteString("错误：" + truncate(t.Error, 1000) + "\n")
	}
	if len(t.Artifacts) > 0 {
		b.WriteString("产物：\n- " + strings.Join(t.Artifacts, "\n- ") + "\n")
	}
	return b.String()
}

func (m *Manager) loadHistory(ctx context.Context, conversationID string) ([]model.Message, map[string]model.ImageAsset, error) {
	maxID, err := m.store.MaxMessageID(ctx, conversationID)
	if err != nil {
		return nil, nil, err
	}
	msgs, err := m.store.ListMessagesUpTo(ctx, conversationID, maxID, 100)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0)
	for _, msg := range msgs {
		for _, p := range msg.Parts {
			if p.Type == model.PartImage && p.ImageID != "" {
				ids = append(ids, p.ImageID)
			}
		}
	}
	images, err := m.store.ListImagesByIDs(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	extra := make([]string, 0)
	for _, a := range images {
		if a.CanonicalID != "" {
			extra = append(extra, a.CanonicalID)
		}
	}
	if len(extra) > 0 {
		canon, err := m.store.ListImagesByIDs(ctx, extra)
		if err != nil {
			return nil, nil, err
		}
		for id, a := range canon {
			images[id] = a
		}
	}
	return msgs, images, nil
}

func (m *Manager) sendPrivateText(ctx context.Context, session *model.Session, conversationID, text string, storeIt bool) (bool, error) {
	if strings.TrimSpace(text) == "" {
		return false, nil
	}
	if storeIt && conversationID == "" {
		m.log.Error("refusing to store assistant message without conversation")
		storeIt = false
	}
	chunks := splitText(text, 3500)
	sentAny := false
	var lastErr error
	for _, chunk := range chunks {
		msgID, err := m.api.SendPrivate(ctx, session.PeerID, []onebot.Segment{onebot.Text(chunk)})
		if err != nil {
			lastErr = err
			m.log.Error("send private message", "session", session.ID, "err", err)
			break
		}
		sentAny = true
		if storeIt {
			now := time.Now().UnixMilli()
			var platformID *int64
			if msgID != 0 {
				mid := msgID
				platformID = &mid
			}
			msg := &model.Message{
				SessionID:         session.ID,
				ConversationID:    conversationID,
				Role:              "assistant",
				SenderName:        m.cfg.BotName,
				Parts:             []model.Part{{Type: model.PartText, Text: chunk}},
				PlatformMessageID: platformID,
				EventTime:         now,
				CreatedAt:         now,
			}
			if _, _, err := m.store.InsertMessageWithImages(ctx, msg, nil); err != nil {
				m.log.Error("store private reply", "err", err)
			}
		}
	}
	return sentAny, lastErr
}

func splitText(s string, maxBytes int) []string {
	if maxBytes <= 0 {
		maxBytes = 3500
	}
	var out []string
	for len(s) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			cut = maxBytes
		}
		out = append(out, strings.TrimSpace(s[:cut]))
		s = s[cut:]
	}
	if strings.TrimSpace(s) != "" {
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func shortErr(err error) string {
	if err == nil {
		return ""
	}
	return truncate(err.Error(), 300)
}

func truncate(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// waitForPrivateImages gives a just-sent image a short window to download (and
// to be captioned when the orchestrator is text-only). Group snapshots never
// wait: they explicitly fall back to the original image or a placeholder.
func (m *Manager) waitForPrivateImages(ctx context.Context, msgs []model.Message, images map[string]model.ImageAsset, supportsVision bool) map[string]model.ImageAsset {
	deadline := time.Now().Add(3 * time.Second)
	if !supportsVision {
		deadline = time.Now().Add(6 * time.Second)
	}
	for {
		pending := false
		for _, a := range images {
			switch a.Status {
			case model.ImagePendingDownload, model.ImageDownloading:
				pending = true
			case model.ImagePendingCaption, model.ImageCaptioning:
				if !supportsVision {
					pending = true
				}
			}
		}
		if !pending || time.Now().After(deadline) {
			return images
		}
		select {
		case <-ctx.Done():
			return images
		case <-time.After(100 * time.Millisecond):
		}
		ids := make([]string, 0)
		for _, msg := range msgs {
			for _, p := range msg.Parts {
				if p.Type == model.PartImage && p.ImageID != "" {
					ids = append(ids, p.ImageID)
				}
			}
		}
		fresh, err := m.store.ListImagesByIDs(ctx, ids)
		if err != nil {
			return images
		}
		extra := make([]string, 0)
		for _, a := range fresh {
			if a.CanonicalID != "" {
				extra = append(extra, a.CanonicalID)
			}
		}
		if len(extra) > 0 {
			canon, err := m.store.ListImagesByIDs(ctx, extra)
			if err == nil {
				for id, a := range canon {
					fresh[id] = a
				}
			}
		}
		images = fresh
	}
}
