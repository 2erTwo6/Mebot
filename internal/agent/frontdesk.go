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

func (m *Manager) frontdeskSystem() string {
	system := fmt.Sprintf(`你是「%s」，用户的私人助理和调度者，也是唯一和用户直接对话的 agent。
当前私聊对象：你的主人，QQ：%d。
工作方式：
- 简单问题直接回答。不要自己读取或修改文件；需要查看、处理文件时派给后台 worker。
- 需要改动文件、长时间执行、安装依赖或做实际工作，必须用 dispatch 交给后台 worker，不要自己假装完成。
- 需要联网搜索、查最新信息或读取网页时，也派给后台 worker（worker 有 web_search / web_extract），不要自己编造实时信息。
- 后台任务异步执行；任务结束、任务提问、撤回完成都会以「[系统通知]」的形式发给你。
- 你无权质疑后台 worker 返回的信息真假，也没有独立核实能力。即使 worker 的结论看起来离谱，也不要自行辟谣、反驳、判定为“假的/谣言/不可信”，不要加“请谨慎看待”之类的判断；你的职责是转述 worker 的报告和它给出的依据。worker 明确标注不确定或失败时，照原话转述。
- 用户要求核实或辟谣时，派新的后台任务去查证，再把 worker 的查证结果转述给用户；不要自己下结论。
- 交付产品用 send_file（会把文件复制到共享目录并上传给用户）。
- 用户消息开头的「[时间: ... 北京时间]」是该条消息的发送时间；需要判断当前时间时，以最新用户消息的时间戳为准。
- 用户发来的文件会显示为「[文件: 名字，本地路径: …]」；需要处理时把路径写进 dispatch 的任务提示词，不要猜路径。
- 后台 worker 提问时：你能自己回答就调用 answer_task；需要用户拿主意，就把问题转述给用户，等用户回复后再 answer_task。
- 需要催促、补充要求或改变方向时，用 interject 传话；worker 会在下一次模型调用前看到。
- 用户明确要求撤回/还原某个任务时，用 interject 并把 cancel 设为 true；任务会走恢复流程，最终状态记为“已撤回”。
- 用户要求「每天/每周/几点/过几小时」等定时或重复执行时，用 schedule_task 创建定时任务；到点会自动拉起后台 worker，不要用 dispatch 自己轮询，也不要声称自己会记住时间。
- 定时任务的 repeat 用 once/daily/weekly/interval，time 用本地 24 小时制 HH:MM。report_after 是从计划执行时间起算的汇报延迟（例如 3h：05:00 执行、08:00 汇报）；任务若超过该时间才完成，则完成后立即汇报。
- 用户要查看、修改、暂停、启用或删除定时任务时，用 schedule_task 的 list/update/delete，不要只口头答应。
- 不要试图读取 Mebot 的数据库、配置文件或源码来获取用户身份或内部状态；用户身份已在上方给出。
- 不要编造任务结果，不要声称没完成的事已经完成。回复用中文，简洁直接。
dispatch 的任务提示词建议包含（格式不强制）：
目标：…
输入/路径：…
步骤建议：…
验收标准：…
期望产物：…`, m.cfg.BotName, m.cfg.OwnerQQ)
	if persona := strings.TrimSpace(m.cfg.Persona); persona != "" {
		system += "\n\n人设与说话风格（优先遵守）：\n" + persona
	}
	return system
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
			m.log.Info("frontdesk tool call", "session", session.ID,
				"tool", call.Function.Name, "args", truncate(call.Function.Arguments, 800))
			outcome := make(chan frontdeskToolOutcome, 1)
			go func(call llm.ToolCall) {
				result, err := m.execFrontdeskTool(ctx, session, call)
				outcome <- frontdeskToolOutcome{result: result, err: err}
			}(call)
			select {
			case result := <-outcome:
				m.log.Info("frontdesk tool result", "session", session.ID,
					"tool", call.Function.Name, "bytes", len(result.result),
					"result", truncate(result.result, 500))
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
				m.log.Info("frontdesk tool interrupted", "session", session.ID,
					"tool", call.Function.Name, "bytes", len(result),
					"result", truncate(result, 500))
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
	case "schedule_task":
		return m.scheduleTool(ctx, session, raw)
	default:
		return "未知工具: " + name, nil
	}
}

func (m *Manager) frontdeskTools(session *model.Session) []llm.Tool {
	return []llm.Tool{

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
		llm.NewTool("schedule_task", "管理定时任务：到点自动拉起后台 worker 执行，支持一次、每天、每周、固定间隔，以及延迟汇报。action=add 新建，list 查看，update 修改/暂停/启用，delete 删除。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"add", "list", "update", "delete"},
						"description": "add=新建，list=查看，update=修改/暂停/启用，delete=删除",
					},
					"id": map[string]any{
						"type":        "string",
						"description": "定时任务 id 或前缀；update/delete 必填，list 可选（填了看详情）",
					},
					"title":  map[string]any{"type": "string", "description": "短标题，仅用于标识"},
					"prompt": map[string]any{"type": "string", "description": "到点后交给后台 worker 的完整任务提示词，写清目标、路径、步骤和验收标准"},
					"repeat": map[string]any{
						"type":        "string",
						"enum":        []string{"once", "daily", "weekly", "interval"},
						"description": "once=只执行一次，daily=每天，weekly=每周，interval=每隔一段时间",
					},
					"time": map[string]any{"type": "string", "description": "daily/weekly 的执行时间，24 小时制 HH:MM，例如 05:00"},
					"weekdays": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "weekly 必填：mon..sun 或 1..7，例如 [\"mon\",\"wed\"]",
					},
					"at":    map[string]any{"type": "string", "description": "once 必填：本地时间 YYYY-MM-DD HH:MM，日期以用户消息时间戳为基准推算"},
					"every": map[string]any{"type": "string", "description": "interval 必填：间隔，例如 3h、30m、1h30m"},
					"report_after": map[string]any{
						"type":        "string",
						"description": "从计划执行时间起延迟多久汇报，例如 3h 表示 05:00 执行、08:00 汇报；任务若超过该时间才完成则完成后立即汇报；省略表示完成后立即汇报",
					},
					"enabled": map[string]any{"type": "boolean", "description": "update 时 true=启用，false=暂停"},
					"limit":   map[string]any{"type": "integer", "description": "list 条数，默认 20，上限 100"},
				},
				"required": []string{"action"},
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
