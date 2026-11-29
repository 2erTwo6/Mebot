package agent

import (
	"strings"
	"testing"

	"github.com/2erTwo6/mebot/internal/config"
)

func TestWorkerMessagesUseFixedSystemAndAppendPrompt(t *testing.T) {
	m := New(nil, &config.Config{Agent: config.AgentConfig{AppendPrompt: "你好"}}, nil, nil, nil, nil)
	msgs := m.workerMessages("/tmp/ws/task-1", "查资料", "查三篇关于 Go 的资料并总结")
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3", len(msgs))
	}
	if msgs[0].Role != "system" || msgs[0].Content != workerSystemPrompt {
		t.Fatalf("system = %#v", msgs[0])
	}
	if msgs[1].Role != "user" || msgs[1].Content != "查三篇关于 Go 的资料并总结" {
		t.Fatalf("task prompt = %#v", msgs[1])
	}
	if msgs[2].Role != "user" {
		t.Fatalf("append prompt role = %q", msgs[2].Role)
	}
	want := "<system-reminder>\n<user-global-instructions>\n你好\n</user-global-instructions>\n</system-reminder>"
	if msgs[2].Content != want {
		t.Fatalf("append prompt = %q, want %q", msgs[2].Content, want)
	}
}

func TestWorkerDefaultAppendPromptCarriesTaskContext(t *testing.T) {
	m := New(nil, &config.Config{}, nil, nil, nil, nil)
	msgs := m.workerMessages("/tmp/ws/task-2", "整理日志", "把日志按天分组")
	body, _ := msgs[2].Content.(string)
	for _, want := range []string{
		"<user-global-instructions>",
		"工作目录：/tmp/ws/task-2",
		"任务标题：整理日志",
		"- bash：一次性执行 bash 命令",
		"7890/7897",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("append prompt missing %q: %q", want, body)
		}
	}
	if strings.Contains(body, "%!") {
		t.Fatalf("append prompt kept unrendered format verbs: %q", body)
	}
	if strings.Contains(body, "web_search") {
		t.Fatalf("append prompt should not offer web tools when unconfigured: %q", body)
	}
}

func TestFillPromptIgnoresExtraArgsAndSurplusPlaceholders(t *testing.T) {
	if got := fillPrompt("你好", "ws", "tools", "title"); got != "你好" {
		t.Fatalf("fillPrompt without verbs = %q", got)
	}
	if got := fillPrompt("a %s b", "X", "Y"); got != "a X b" {
		t.Fatalf("fillPrompt extra args = %q", got)
	}
	if got := fillPrompt("%s %s", "X"); got != "X %s" {
		t.Fatalf("fillPrompt missing args = %q", got)
	}
}
