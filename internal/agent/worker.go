package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
)

type workerRun struct {
	manager   *Manager
	task      *model.Task
	workspace string
	mu        sync.Mutex
	artifacts []string
}

func (r *workerRun) addArtifact(path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.artifacts {
		if p == path {
			return
		}
	}
	r.artifacts = append(r.artifacts, path)
}

func (r *workerRun) artifactList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.artifacts...)
}

func (m *Manager) executeWorker(ctx context.Context, task *model.Task) (string, []string, []llm.Message, llm.Usage, error) {
	workspace := filepath.Join(m.cfg.Agent.Workspace, task.ID)
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return "", nil, nil, llm.Usage{}, fmt.Errorf("create workspace: %w", err)
	}
	system := fmt.Sprintf(`你是 Mebot 的执行 agent。你只负责完成下面的任务，不直接和用户聊天。
工作目录：%s
可用工具：run_shell、read_file、write_file、list_dir、web_fetch。
规则：
- 只在工作目录内读写文件（run_shell 的当前目录也是这里）。
- 先检查再动手；修改文件后要验证结果。
- 不要询问用户，不要输出与任务无关的闲聊。
- 完成后用简洁的中文给出最终报告：做了什么、关键结果、产物路径、失败或未完成的部分。
- 如果无法完成，明确说明原因，不要编造成功。
任务标题：%s`, workspace, task.Title)

	instructions := strings.TrimSpace(task.Instructions)
	if instructions == "" {
		instructions = task.Title
	}
	rc := &workerRun{manager: m, task: task, workspace: workspace}
	tools, handlers := m.workerTools(rc)
	messages := []llm.Message{llm.SystemText(system), llm.UserText(instructions)}
	usage := llm.Usage{}
	var lastText string
	var runErr error

	for step := 0; step < m.cfg.Agent.MaxSteps; step++ {
		if ctx.Err() != nil {
			runErr = ctx.Err()
			break
		}
		resp, err := m.worker.Complete(ctx, llm.Request{Messages: messages, Tools: tools})
		if err != nil {
			runErr = err
			break
		}
		usage.PromptTokens += resp.Usage.PromptTokens
		usage.CompletionTokens += resp.Usage.CompletionTokens
		usage.TotalTokens += resp.Usage.TotalTokens
		if strings.TrimSpace(resp.Content) != "" {
			lastText = resp.Content
		}
		messages = append(messages, llm.Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		if len(resp.ToolCalls) == 0 {
			return resp.Content, rc.artifactList(), messages, usage, nil
		}
		for _, call := range resp.ToolCalls {
			handler, ok := handlers[call.Function.Name]
			if !ok {
				messages = append(messages, llm.ToolResult(call.ID, "未知工具: "+call.Function.Name))
				continue
			}
			result, err := handler(ctx, json.RawMessage(call.Function.Arguments))
			if err != nil {
				result = "工具执行失败: " + err.Error()
			}
			messages = append(messages, llm.ToolResult(call.ID, truncate(result, m.cfg.Agent.MaxOutputBytes)))
		}
	}
	if runErr == nil {
		runErr = fmt.Errorf("worker exceeded %d steps without a final report", m.cfg.Agent.MaxSteps)
	}
	return lastText, rc.artifactList(), messages, usage, runErr
}

func (m *Manager) workerTools(rc *workerRun) ([]llm.Tool, map[string]toolHandler) {
	tools := []llm.Tool{
		llm.NewTool("run_shell", "在任务工作目录内执行 bash 命令。输出超过上限会被截断。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":         map[string]any{"type": "string", "description": "要执行的命令"},
					"timeout_seconds": map[string]any{"type": "integer", "description": "超时秒数，默认 120"},
				},
				"required": []string{"command"},
			}),
		llm.NewTool("read_file", "读取工作目录内的文本文件。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "相对工作目录的路径"},
				},
				"required": []string{"path"},
			}),
		llm.NewTool("write_file", "写入工作目录内的文件（自动创建父目录）。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "description": "相对工作目录的路径"},
					"content": map[string]any{"type": "string", "description": "完整文件内容"},
				},
				"required": []string{"path", "content"},
			}),
		llm.NewTool("list_dir", "列出工作目录内某个目录的条目。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "相对工作目录的路径，默认 ."},
				},
			}),
		llm.NewTool("web_fetch", "抓取一个公网 HTTP(S) 页面并转为可读文本。",
			map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{"type": "string", "description": "完整的 http(s) URL"},
				},
				"required": []string{"url"},
			}),
	}
	handlers := map[string]toolHandler{}
	handlers["run_shell"] = rc.runShell
	handlers["read_file"] = rc.readFile
	handlers["write_file"] = rc.writeFile
	handlers["list_dir"] = rc.listDir
	handlers["web_fetch"] = rc.webFetch
	return tools, handlers
}

func (rc *workerRun) resolve(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		path = "."
	}
	if filepath.IsAbs(path) {
		path = filepath.Clean(path)
	} else {
		path = filepath.Join(rc.workspace, path)
	}
	rel, err := filepath.Rel(rc.workspace, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the task workspace", path)
	}
	return path, nil
}

func (rc *workerRun) listDir(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	dir, err := rc.resolve(args.Path)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		if e.IsDir() {
			fmt.Fprintf(&b, "d %s/\n", e.Name())
		} else {
			fmt.Fprintf(&b, "f %s (%d bytes)\n", e.Name(), info.Size())
		}
	}
	if b.Len() == 0 {
		return "（空目录）", nil
	}
	return b.String(), nil
}

func (rc *workerRun) readFile(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	path, err := rc.resolve(args.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory", args.Path)
	}
	const max = 128 << 10
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, max+1)
	n, _ := f.Read(buf)
	if n > max {
		return string(buf[:max]) + "\n[文件已截断]", nil
	}
	return string(buf[:n]), nil
}

func (rc *workerRun) writeFile(_ context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	if len(args.Content) > 4<<20 {
		return "", fmt.Errorf("content exceeds 4 MiB")
	}
	path, err := rc.resolve(args.Path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(args.Content), 0o644); err != nil {
		return "", err
	}
	rc.addArtifact(path)
	return fmt.Sprintf("已写入 %s（%d bytes）", path, len(args.Content)), nil
}

func (rc *workerRun) runShell(ctx context.Context, raw json.RawMessage) (string, error) {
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
	timeout := rc.manager.cfg.Agent.ShellTimeout.D()
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	if args.TimeoutSeconds > 0 {
		t := time.Duration(args.TimeoutSeconds) * time.Second
		if t < timeout {
			timeout = t
		}
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := runBash(cctx, rc.workspace, args.Command, rc.manager.cfg.Agent.MaxOutputBytes)
	if err != nil {
		return out + "\n[命令失败: " + err.Error() + "]", nil
	}
	if strings.TrimSpace(out) == "" {
		out = "（命令执行成功，无输出）"
	}
	return out, nil
}
