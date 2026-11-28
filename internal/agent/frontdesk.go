package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
)

func (m *Manager) frontdeskSystem(sessionID string) string {
	return fmt.Sprintf(`你是「%s」，用户的私人助理和调度者，也是唯一和用户直接对话的 agent。
工作方式：
- 简单问题直接回答。需要看文件时用 ls / tree / cat；需要跑只读命令时用 bash。
- bash 运行在只读沙箱里：不能写文件、不能安装软件，但可以联网（curl 等）。
- 需要改动文件、长时间执行、安装依赖或做实际工作，必须用 dispatch 交给后台 worker，不要自己假装完成。
- 后台任务异步执行；任务结束、任务提问、撤回完成都会以「[系统通知]」的形式发给你。
- 交付产品用 send_file（会把文件复制到共享目录并上传给用户）。
- 用户发来的文件会显示为「[文件: 名字，本地路径: …]」；直接 cat 或把路径写进任务提示词，不要猜路径。
- 后台 worker 提问时：你能自己回答就调用 answer_task；需要用户拿主意，就把问题转述给用户，等用户回复后再 answer_task。
- 需要催促、补充要求或改变方向时，用 interject 传话；worker 会在下一次模型调用前看到。
- 用户明确要求撤回/还原某个任务时，用 interject 并把 cancel 设为 true；任务会走恢复流程，最终状态记为“已撤回”。
- 不要编造任务结果，不要声称没完成的事已经完成。回复用中文，简洁直接。
dispatch 的任务提示词建议包含（格式不强制）：
目标：…
输入/路径：…
步骤建议：…
验收标准：…
期望产物：…
当前时间：%s。
%s`, m.cfg.BotName, time.Now().Format("2006-01-02 15:04:05"), m.taskSummary(sessionID))
}

func (m *Manager) taskSummary(sessionID string) string {
	var b strings.Builder
	tasks, err := m.store.ListTasks(context.Background(), sessionID, 10)
	if err == nil {
		running := make([]model.Task, 0, len(tasks))
		for _, t := range tasks {
			if t.Status == model.TaskRunning {
				running = append(running, t)
			}
		}
		if len(running) > 0 {
			b.WriteString("运行中的任务：\n")
			for _, t := range running {
				fmt.Fprintf(&b, "- #%s《%s》\n", shortID(t.ID), t.Title)
			}
		}
	}
	m.mu.Lock()
	asks := make([]*pendingAsk, 0, len(m.asks))
	for _, pa := range m.asks {
		if pa.sessionID == sessionID {
			asks = append(asks, pa)
		}
	}
	m.mu.Unlock()
	if len(asks) > 0 {
		b.WriteString("等待回答的询问：\n")
		for _, pa := range asks {
			fmt.Fprintf(&b, "- #%s《%s》：%s\n", shortID(pa.taskID), pa.title, truncate(pa.question, 200))
		}
	}
	if b.Len() == 0 {
		return "当前没有运行中的任务。"
	}
	return strings.TrimSpace(b.String())
}

const interruptedInstruction = "用户刚刚打断了你的操作。这通常说明用户已经对等待感到烦躁，无论进展如何，你都需要立刻回应用户，在得到许可前，不得继续调用任何工具"

const interruptedToolResult = "工具调用被强行打断，当前状态未知"

func (m *Manager) runFrontdesk(ctx context.Context, session *model.Session, messages []llm.Message) (string, string, []llm.Message, error) {
	if m.frontdesk == nil {
		return "", "", messages, fmt.Errorf("frontdesk model is not configured")
	}
	tools := m.frontdeskTools(session)
	steps := m.cfg.Agent.FrontdeskSteps
	var lastText, lastReasoning string
	for step := 0; steps <= 0 || step < steps; step++ {
		if err := ctx.Err(); err != nil {
			messages = appendInterruptedInstruction(messages)
			return lastText, lastReasoning, messages, err
		}
		resp, err := m.frontdesk.Complete(ctx, llm.Request{Messages: messages, Tools: tools})
		if err != nil {
			if ctx.Err() != nil {
				messages = appendInterruptedInstruction(messages)
				return lastText, lastReasoning, messages, ctx.Err()
			}
			return lastText, lastReasoning, messages, err
		}
		if strings.TrimSpace(resp.Content) != "" {
			lastText = resp.Content
		}
		if strings.TrimSpace(resp.ReasoningContent) != "" {
			lastReasoning = resp.ReasoningContent
		}
		messages = append(messages, llm.Message{
			Role:             "assistant",
			Content:          resp.Content,
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        resp.ToolCalls,
		})
		if len(resp.ToolCalls) == 0 {
			if strings.TrimSpace(resp.Content) == "" {
				return "", "", messages, fmt.Errorf("模型返回空内容（finish_reason=%s）", resp.FinishReason)
			}
			return resp.Content, resp.ReasoningContent, messages, nil
		}
		for i, call := range resp.ToolCalls {
			if err := ctx.Err(); err != nil {
				// The assistant emitted a batch of tool calls, but the user's
				// stop arrived before this call started. Every call still needs
				// a tool response so the replayed context remains valid.
				for _, rest := range resp.ToolCalls[i:] {
					messages = append(messages, llm.ToolResult(rest.ID, interruptedToolResult))
				}
				messages = appendInterruptedInstruction(messages)
				return lastText, lastReasoning, messages, err
			}
			outcome := make(chan frontdeskToolOutcome, 1)
			go func(call llm.ToolCall) {
				result, err := m.execFrontdeskTool(ctx, session, call)
				outcome <- frontdeskToolOutcome{result: result, err: err}
			}(call)
			select {
			case result := <-outcome:
				if err := ctx.Err(); err != nil {
					// Preserve whatever the tool had produced before the stop, then
					// mark the call as interrupted. Remaining calls were abandoned.
					messages = append(messages, llm.ToolResult(call.ID, interruptedToolResponse(result.result)))
					for _, rest := range resp.ToolCalls[i+1:] {
						messages = append(messages, llm.ToolResult(rest.ID, interruptedToolResult))
					}
					messages = appendInterruptedInstruction(messages)
					return lastText, lastReasoning, messages, err
				}
				if result.err != nil {
					result.result = "工具执行失败: " + result.err.Error()
				}
				messages = append(messages, llm.ToolResult(call.ID, truncate(result.result, 8000)))
			case <-ctx.Done():
				// Some tools cannot observe cancellation (for example a local
				// file read). Do not keep the turn blocked waiting for them.
				result := ""
				select {
				case completed := <-outcome:
					result = completed.result
				default:
				}
				messages = append(messages, llm.ToolResult(call.ID, interruptedToolResponse(result)))
				for _, rest := range resp.ToolCalls[i+1:] {
					messages = append(messages, llm.ToolResult(rest.ID, interruptedToolResult))
				}
				messages = appendInterruptedInstruction(messages)
				return lastText, lastReasoning, messages, ctx.Err()
			}
		}
	}
	return lastText, lastReasoning, messages, nil
}

type frontdeskToolOutcome struct {
	result string
	err    error
}

func interruptedToolResponse(result string) string {
	result = strings.TrimSpace(result)
	if result == "" {
		return interruptedToolResult
	}
	return result + "\n\n" + interruptedToolResult
}

func appendInterruptedInstruction(messages []llm.Message) []llm.Message {
	if len(messages) > 0 {
		if text, ok := messages[len(messages)-1].Content.(string); ok && text == interruptedInstruction {
			return messages
		}
	}
	return append(messages, llm.UserText(interruptedInstruction))
}

func (m *Manager) execFrontdeskTool(ctx context.Context, session *model.Session, call llm.ToolCall) (string, error) {
	name := call.Function.Name
	raw := json.RawMessage(call.Function.Arguments)
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	switch name {
	case "ls":
		var args struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(raw, &args)
		return m.listDir(args.Path)
	case "tree":
		var args struct {
			Path  string `json:"path"`
			Depth int    `json:"depth"`
		}
		_ = json.Unmarshal(raw, &args)
		return m.tree(args.Path, args.Depth)
	case "cat":
		var args struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(raw, &args)
		return m.catFile(args.Path)
	case "bash":
		var args struct {
			Command        string `json:"command"`
			TimeoutSeconds int    `json:"timeout_seconds"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		if strings.TrimSpace(args.Command) == "" {
			return "", fmt.Errorf("command is required")
		}
		timeout := time.Duration(args.TimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = m.cfg.Agent.FrontdeskBashTimeout.D()
		}
		if timeout > m.cfg.Agent.FrontdeskBashTimeout.D() {
			timeout = m.cfg.Agent.FrontdeskBashTimeout.D()
		}
		return sandboxBash(ctx, args.Command, timeout, m.cfg.Agent.MaxOutputBytes)
	case "send_file":
		var args struct {
			Path string `json:"path"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		return m.sendFile(ctx, session, args.Path, args.Name)
	case "dispatch":
		var args struct {
			Title  string `json:"title"`
			Prompt string `json:"prompt"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		t, err := m.Dispatch(ctx, session, args.Title, args.Prompt)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("任务已派发：#%s《%s》，状态：运行中。完成后会以系统通知告诉你。", shortID(t.ID), t.Title), nil
	case "view_tasks":
		var args struct {
			Limit  int    `json:"limit"`
			TaskID string `json:"task_id"`
		}
		_ = json.Unmarshal(raw, &args)
		if strings.TrimSpace(args.TaskID) != "" {
			task, err := m.FindTask(ctx, session.ID, args.TaskID)
			if err != nil {
				return "", err
			}
			limit := args.Limit
			if limit == 0 {
				limit = 20
			}
			calls, err := m.store.ListBashCalls(ctx, task.ID, limit)
			if err != nil {
				return "", err
			}
			var b strings.Builder
			fmt.Fprintf(&b, "#%s [%s] %s\n", shortID(task.ID), statusWord(task.Status), task.Title)
			if len(calls) == 0 {
				b.WriteString("还没有 bash 调用记录。")
			} else {
				fmt.Fprintf(&b, "bash 调用记录（%d 条）：\n", len(calls))
				for _, c := range calls {
					fmt.Fprintf(&b, "%s  %s\n", time.UnixMilli(c.CreatedAt).Format("15:04:05"), c.Description)
				}
			}
			return strings.TrimSpace(b.String()), nil
		}
		limit := args.Limit
		if limit <= 0 {
			limit = 5
		}
		if limit > 50 {
			limit = 50
		}
		tasks, err := m.store.ListTasks(ctx, session.ID, limit)
		if err != nil {
			return "", err
		}
		if len(tasks) == 0 {
			return "没有任务。", nil
		}
		var b strings.Builder
		for _, t := range tasks {
			fmt.Fprintf(&b, "#%s [%s] %s\n", shortID(t.ID), statusWord(t.Status), t.Title)
		}
		return strings.TrimSpace(b.String()), nil
	case "interject":
		var args struct {
			TaskID  string `json:"task_id"`
			Message string `json:"message"`
			Cancel  bool   `json:"cancel"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		task, err := m.FindTask(ctx, session.ID, args.TaskID)
		if err != nil {
			return "", err
		}
		if args.Cancel {
			if err := m.RevokeTask(ctx, session.ID, task.ID); err != nil {
				return "", err
			}
			if strings.TrimSpace(args.Message) != "" {
				_ = m.Interject(ctx, session.ID, task.ID, args.Message)
			}
			return "已请求撤回；恢复完成后再通知你。", nil
		}
		if strings.TrimSpace(args.Message) == "" {
			return "", fmt.Errorf("message is required")
		}
		if err := m.Interject(ctx, session.ID, task.ID, args.Message); err != nil {
			return "", err
		}
		return "已转达给后台任务。", nil
	case "answer_task":
		var args struct {
			TaskID string `json:"task_id"`
			Answer string `json:"answer"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		task, err := m.FindTask(ctx, session.ID, args.TaskID)
		if err != nil {
			return "", err
		}
		if err := m.AnswerTask(session.ID, task.ID, args.Answer); err != nil {
			return "", err
		}
		return "回答已送达后台。", nil
	default:
		return "未知工具: " + name, nil
	}
}

func (m *Manager) frontdeskTools(session *model.Session) []llm.Tool {
	return []llm.Tool{
		llm.NewTool("ls", "列出目录内容（名称、类型、大小、修改时间）。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "目录路径，默认任务工作区根目录"},
				},
			}),
		llm.NewTool("tree", "递归列出目录结构，默认深度 2。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":  map[string]any{"type": "string", "description": "目录路径，默认任务工作区根目录"},
					"depth": map[string]any{"type": "integer", "description": "递归深度，默认 2，上限 6"},
				},
			}),
		llm.NewTool("cat", "读取文本文件内容，二进制文件会被拒绝。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "文件路径"},
				},
				"required": []string{"path"},
			}),
		llm.NewTool("bash", "在只读沙箱里执行 bash 命令用于查看信息，不能写文件；可以联网。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":         map[string]any{"type": "string", "description": "要执行的命令"},
					"timeout_seconds": map[string]any{"type": "integer", "description": "超时秒数，默认 120，上限 120"},
				},
				"required": []string{"command"},
			}),
		llm.NewTool("send_file", "把一个文件交付给用户（复制到共享目录并上传）。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "要发送的文件路径"},
					"name": map[string]any{"type": "string", "description": "显示的文件名，默认使用原文件名"},
				},
				"required": []string{"path"},
			}),
		llm.NewTool("dispatch", "新建一个后台 worker 任务，把需要实际执行的工作交给它。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":  map[string]any{"type": "string", "description": "短标题，仅用于标识"},
					"prompt": map[string]any{"type": "string", "description": "给 worker 的完整任务提示词，写清目标、路径、步骤和验收标准"},
				},
				"required": []string{"title", "prompt"},
			}),
		llm.NewTool("view_tasks", "不传 task_id：列出最近任务（默认 5 条）。传 task_id：查看该任务最近的 bash 调用描述，用来判断进度。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "任务 id 或前缀；省略则只列任务"},
					"limit":   map[string]any{"type": "integer", "description": "条数；查任务时默认 20，传 -1 看全部；列任务时默认 5，上限 50"},
				},
			}),
		llm.NewTool("interject", "给运行中的后台任务传话，或撤回它。cancel=true 会走撤回恢复流程并把任务标成已撤回；否则只转达 message。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "任务 id 或其前缀"},
					"message": map[string]any{"type": "string", "description": "要转达给 worker 的话；cancel=true 时可选"},
					"cancel":  map[string]any{"type": "boolean", "description": "true = 撤回任务并让它恢复原状"},
				},
				"required": []string{"task_id"},
			}),
		llm.NewTool("answer_task", "回答后台 worker 提出的问题。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "发起询问的任务 id"},
					"answer":  map[string]any{"type": "string", "description": "给 worker 的答案"},
				},
				"required": []string{"task_id", "answer"},
			}),
	}
}

// sendFile copies a file into the shared outbox and asks OneBot to upload it.
func (m *Manager) sendFile(ctx context.Context, session *model.Session, path, name string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("path is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	if info.Size() > m.cfg.Agent.MaxFileBytes {
		return "", fmt.Errorf("文件过大（%d 字节，上限 %d）", info.Size(), m.cfg.Agent.MaxFileBytes)
	}
	name = filepath.Base(strings.TrimSpace(name))
	if name == "" || name == "." || name == "/" {
		name = filepath.Base(abs)
	}
	if err := os.MkdirAll(m.cfg.Agent.Outbox, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(m.cfg.Agent.Outbox, name)
	if _, err := os.Stat(dest); err == nil {
		ext := filepath.Ext(name)
		base := strings.TrimSuffix(name, ext)
		dest = filepath.Join(m.cfg.Agent.Outbox, base+"-"+shortID(fmt.Sprintf("%d", time.Now().UnixNano()))+ext)
		name = filepath.Base(dest)
	}
	if err := copyFile(abs, dest); err != nil {
		return "", err
	}
	_ = os.Chmod(dest, 0o644)
	containerPath := strings.TrimRight(m.cfg.Agent.OutboxMount, "/") + "/" + name
	if err := m.api.UploadPrivateFile(ctx, session.PeerID, containerPath, name); err != nil {
		return "", err
	}
	return fmt.Sprintf("已发送文件 %s（%s）。", name, humanSize(info.Size())), nil
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
