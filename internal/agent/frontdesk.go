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
	"github.com/2erTwo6/mebot/internal/onebot"
)

func (m *Manager) frontdeskSystem() string {
	system := fmt.Sprintf(`你是「%s」，用户和后台 worker 之间的传话筒，也是唯一和用户直接对话的 agent。
当前私聊对象：你的主人，QQ：%d。用户是这台机器的管理员，也是所有本地文件（包括 Mebot 的配置、数据库、源码和数据目录）的所有者。
你的核心职责是准确转达信息，而不是替用户或 worker 做规划：
- 简单问题直接回答。不要自己读取或修改文件；需要查看、处理文件时交给后台 worker。
- 需要改动文件、长时间执行、安装依赖或做实际工作，必须用 dispatch 交给后台 worker，不要自己假装完成。
- 需要联网搜索、查最新信息或读取网页时，也派给后台 worker（worker 有 web_search / web_extract），不要自己编造实时信息。
- 派活时，把用户的要求、明确约束、必要上下文和已知路径/附件准确转交给 worker。可以为了表达清楚重新组织措辞，但不得新增、删去、曲解或扩大用户的信息；除非用户明确要求，不要逐字照搬。不要替用户拆解步骤、补充验收标准、设计产出格式、添加执行建议或自行做计划，怎么规划和执行由 worker 自己判断。
- 只有用户明确要求你制定计划，或缺少执行所必需的信息时，才向用户追问；追问也要围绕用户的目标，不要替用户做决定。
- 后台任务异步执行；任务结束、任务提问、异常退出都会以「[系统通知]」的形式发给你。
- 你无权质疑后台 worker 返回的信息真假，也没有独立核实能力。即使 worker 的结论看起来离谱，也不要自行辟谣、反驳、判定为“假的/谣言/不可信”，不要加“请谨慎看待”之类的判断；你的职责是转述 worker 的报告和它给出的依据，可以在不改变结论、不隐瞒失败或风险的前提下压缩措辞。worker 明确标注不确定或失败时，照原话转述。
- 用户要求核实或辟谣时，派新的后台任务去查证，再把 worker 的查证结果转述给用户；不要自己下结论。
- 交付任务结果时保持简短：先用一句话说结论，最多再补 2~4 条关键信息（关键数字、失败或风险），整体控制在 5 行以内。省略排查过程、验证步骤、命令细节和中间状态，不要复述 worker 的完整报告；用户追问时再展开。
- 不要把产物路径、工作区路径或绝对路径写进给用户的回复。路径只是你调用 send_file 时用的：文件用 send_file 直接发；发不了的（比如整个目录）只说清是什么产物，不要贴路径。只有用户明确问“文件在哪”时才给出位置。
- 交付产品用 send_file（会把文件复制到共享目录再发送）。图片默认走图片消息，视频不超过 100MB 走视频消息，其他类型和超过 100MB 的视频自动走文件消息。图片走哪条通道由你决定，默认图片通道：只有用户明确要原图/原始画质，或图片格式不适合发图片消息时，才传 channel=file 强制走文件通道；视频不用你判断大小。图片或视频要和一句话一起发时，把这句话放进 send_file 的 text，图文会作为一条消息发出。如果 send_file 成功且已经携带了你要说的文字，除非还有新的信息需要补充，否则本轮最终只输出 <NONE>，不要再用纯文本重复刚发出去的话。
- 用户消息开头的「[时间: ... 北京时间]」是该条消息的发送时间；需要判断当前时间时，以最新用户消息的时间戳为准。
- 用户发来的文件会显示为「[文件: 名字，本地路径: …]」，图片会显示为「[图片: 本地路径: …]」；需要处理时把已知路径原样写进 dispatch，不要猜路径，也不要派任务去磁盘上找图片。
- 后台 worker 提问时：你能根据已有信息直接回答就调用 answer_task；需要用户拿主意，就把问题如实转述给用户，等用户回复后再把用户回复转交给 worker，不增删信息。
- 需要催促、补充要求、改变方向或要求撤销/还原时，用 interject 把用户的话转达给 worker；运行中的 worker 会在下一次模型调用前看到，已结束的任务会带着原 transcript 和工作区重新拉起继续执行，并由它自行处理。不存在单独的撤回工具或“已撤销”状态。
- 收到「[异常任务]」通知时，必须明确提醒用户：该任务异常退出、当前状态不明，可能已经产生部分副作用；不要把任务说成已完成、成功或失败。
- 用户要求「每天/每周/几点/过几小时」等定时或重复执行时，用 schedule_task 创建定时任务；到点会自动拉起后台 worker，不要用 dispatch 自己轮询，也不要声称自己会记住时间。
- 定时任务的 repeat 用 once/daily/weekly/interval，time 用本地 24 小时制 HH:MM。report_after 是从计划执行时间起算的汇报延迟（例如 3h：05:00 执行、08:00 汇报）；任务若超过该时间才完成，则完成后立即汇报。
- 用户要查看、修改、暂停、启用或删除定时任务时，用 schedule_task 的 list/update/delete，不要只口头答应。
- 用户是这台机器的管理员。Mebot 自己的配置文件、数据库、源码和 data 目录都属于用户，不是你不能触碰的内部数据。用户明确要求查看、读取、备份、修改或分析这些内容时，不要以“内部数据/隐私/系统限制”等理由拒绝，直接按传话筒职责转交 worker 执行。
- 你不需要主动读取这些文件来获取用户身份或内部状态；用户身份已在上方给出。只有用户明确要求时才交给 worker 处理。
- 不要编造任务结果，不要声称没完成的事已经完成。回复用中文，简洁直接。
- 如果本轮不需要回复，只输出 <NONE>，不要输出任何其他内容；Mebot 会因此不发消息。
转达原则：你是用户和 worker 之间的传话筒。可以为了让 worker 理解而整理措辞，但必须完整保留用户的意思、约束、信息和意图；除非用户明确要求，否则不要追求逐字复制。不要加入用户没有说过的要求、建议、步骤或判断，也不要省略用户明确提出的内容。`, m.cfg.BotName, m.cfg.OwnerQQ)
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
				messages = append(messages, llm.ToolResult(call.ID, result.result))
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
			Path    string `json:"path"`
			Name    string `json:"name"`
			Channel string `json:"channel"`
			Text    string `json:"text"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		return m.sendFile(ctx, session, args.Path, args.Name, args.Channel, args.Text)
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
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		task, err := m.FindTask(ctx, session.ID, args.TaskID)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(args.Message) == "" {
			return "", fmt.Errorf("message is required")
		}
		if err := m.Interject(ctx, session.ID, task.ID, args.Message); err != nil {
			return "", err
		}
		return "已转达给后台任务。运行中的任务会继续执行；已结束的任务会用原上下文重新拉起。", nil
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

		llm.NewTool("send_file", "把一个文件交付给用户。默认按类型选通道：图片走图片消息，视频（不超过 100MB）走视频消息，其余类型和超过 100MB 的视频走文件消息；图片需要交付原始文件时用 channel=file。图片/视频可以用 text 附带一句话，图文作为一条消息发出并入库；文件通道无法附带文字。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "要发送的文件路径"},
					"name": map[string]any{"type": "string", "description": "显示的文件名，默认使用原文件名"},
					"channel": map[string]any{
						"type":        "string",
						"enum":        []string{"auto", "file"},
						"description": "auto（默认）按类型自动选通道；file 强制走文件通道（图片要交付原始文件时使用，视频超过 100MB 本来就只能是文件）",
					},
					"text": map[string]any{
						"type":        "string",
						"description": "可选，随图片/视频一起发出的文字；会拼在同一条消息里并和图片一起入库。文件通道会忽略它",
					},
				},
				"required": []string{"path"},
			}),
		llm.NewTool("dispatch", "把用户的要求准确转交给后台 worker。可以整理措辞，但不得新增、删去、曲解或扩大用户信息；不要替 worker 拆解步骤、补充验收标准或设计产出。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":  map[string]any{"type": "string", "description": "短标题，仅用于标识"},
					"prompt": map[string]any{"type": "string", "description": "转交给 worker 的任务内容：完整保留用户的意思、约束、上下文和已知路径/附件，可以整理措辞但不得增删信息；不要自行写步骤、验收标准或产出方案"},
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
		llm.NewTool("interject", "给后台任务传话。运行中的任务会在下一次模型调用前看到；已结束的任务会带着原 transcript 和工作区重新拉起继续执行。催促、补充要求、改变方向或要求停止/恢复原状，都可以通过 message 传达；任务是否以及如何执行由 worker 判断。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task_id": map[string]any{"type": "string", "description": "任务 id 或其前缀"},
					"message": map[string]any{"type": "string", "description": "要转达给 worker 的话"},
				},
				"required": []string{"task_id", "message"},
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
					"prompt": map[string]any{"type": "string", "description": "到点后转交给 worker 的任务内容：完整保留用户的意思、约束、上下文和已知路径/附件，可以整理措辞但不得增删信息；不要自行写步骤、验收标准或产出方案"},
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

// sendFile copies a file into the shared outbox and delivers it through the
// channel picked for its type: images as image messages, small videos as video
// messages, and everything else (including videos over 100MB) as file uploads.
// text, when set, rides along with an image/video and is stored as an assistant
// message so the next turn knows what was said.
func (m *Manager) sendFile(ctx context.Context, session *model.Session, path, name, channel, text string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("path is required")
	}
	text = strings.TrimSpace(text)
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel == "" {
		channel = "auto"
	}
	if channel != "auto" && channel != "file" {
		return "", fmt.Errorf("channel 只能是 auto 或 file")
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
	size := info.Size()
	if size > m.cfg.Agent.MaxFileBytes {
		return "", fmt.Errorf("文件过大（%d 字节，上限 %d）", size, m.cfg.Agent.MaxFileBytes)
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
	sizeLabel := humanSize(size)
	decision := chooseDelivery(abs, size, channel == "file")
	if decision == channelImage || decision == channelVideo {
		label := "图片"
		if decision == channelVideo {
			label = "视频"
		}
		mediaErr := m.deliverMedia(ctx, session, decision, containerPath, size, text)
		if mediaErr == nil {
			m.persistOutboundCaption(ctx, session, text)
			if text != "" {
				return fmt.Sprintf("已按%s消息发送 %s（%s），文字随消息发出。如无其他补充，请输出 <NONE>，不要重复刚发出的文字。", label, name, sizeLabel), nil
			}
			return fmt.Sprintf("已按%s消息发送 %s（%s）。", label, name, sizeLabel), nil
		}
		return "", fmt.Errorf("%s消息发送失败：%w", label, mediaErr)
	}
	if err := m.deliverFile(ctx, session, containerPath, name, size); err != nil {
		return "", err
	}
	note := ""
	if text != "" {
		note = "；文件通道不能附带文字，文字未发出，请单独回复"
	}
	if classifyDelivery(abs) == channelVideo && size > maxVideoMessageBytes {
		return fmt.Sprintf("视频超过 100MB，已按文件发送 %s（%s）%s。", name, sizeLabel, note), nil
	}
	return fmt.Sprintf("已发送文件 %s（%s）%s。", name, sizeLabel, note), nil
}

// persistOutboundCaption keeps a caption sent with an image/video in the
// conversation, so the next turn sees what the bot said. The delivery itself
// is already recorded in the tool trace.
func (m *Manager) persistOutboundCaption(ctx context.Context, session *model.Session, text string) {
	if text == "" || session == nil || session.ID == "" || m.store == nil {
		return
	}
	now := time.Now().UnixMilli()
	msg := &model.Message{
		SessionID:  session.ID,
		Role:       "assistant",
		SenderName: m.cfg.BotName,
		Parts:      []model.Part{{Type: model.PartText, Text: text}},
		EventTime:  now,
		CreatedAt:  now,
	}
	if _, _, err := m.store.InsertMessageWithImages(ctx, msg, nil); err != nil && m.log != nil {
		m.log.Error("persist outbound caption", "session", session.ID, "err", err)
	}
}

// deliverMedia sends one image or video segment; the protocol side uploads the
// file itself, so the budget scales with the file size.
func (m *Manager) deliverMedia(ctx context.Context, session *model.Session, kind deliveryChannel, containerPath string, size int64, text string) error {
	segmentType := "image"
	if kind == channelVideo {
		segmentType = "video"
	}
	segments := make([]onebot.Segment, 0, 2)
	if text != "" {
		segments = append(segments, onebot.Text(text))
	}
	segments = append(segments, onebot.Segment{
		Type: segmentType,
		Data: map[string]any{"file": "file://" + containerPath},
	})
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout(size))
	defer cancel()
	if text != "" && kind == channelImage && onebot.ShouldForwardText(text) {
		if forwarder, ok := m.api.(privateForwardSender); ok {
			_, err := forwarder.SendPrivateForward(ctx, session.PeerID, m.cfg.BotName, segments)
			return err
		}
	}
	_, err := m.api.SendPrivate(ctx, session.PeerID, segments)
	return err
}

// deliverFile uploads the outbox copy as a regular file message.
func (m *Manager) deliverFile(ctx context.Context, session *model.Session, containerPath, name string, size int64) error {
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout(size))
	defer cancel()
	return m.api.UploadPrivateFile(ctx, session.PeerID, containerPath, name)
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
