package agent

import (
	"strings"
	"testing"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/skills"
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
		t.Fatalf("reminder role = %q", msgs[2].Role)
	}
	body, _ := msgs[2].Content.(string)
	if !strings.HasPrefix(body, "<system-reminder>\n你是 Mebot 的执行 agent") {
		t.Fatalf("fixed briefing must open the reminder: %q", body)
	}
	if !strings.Contains(body, "<user-global-instructions>\n你好\n</user-global-instructions>") {
		t.Fatalf("user instructions missing or unwrapped: %q", body)
	}
	if !strings.HasSuffix(body, "</system-reminder>") {
		t.Fatalf("reminder not closed: %q", body)
	}
}

func TestWorkerBriefingCarriesTaskContext(t *testing.T) {
	m := New(nil, &config.Config{}, nil, nil, nil, nil)
	msgs := m.workerMessages("/tmp/ws/task-2", "整理日志", "把日志按天分组")
	body, _ := msgs[2].Content.(string)
	for _, want := range []string{
		"工作目录：/tmp/ws/task-2",
		"任务标题：整理日志",
		"- bash：一次性执行 bash 命令",
		"7890/7897",
		"最终产物",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("append prompt missing %q: %q", want, body)
		}
	}
	if strings.Contains(body, "%!") {
		t.Fatalf("append prompt kept unrendered format verbs: %q", body)
	}
	if strings.Contains(body, "web_search") {
		t.Fatalf("briefing should not offer web tools when unconfigured: %q", body)
	}
	// An empty append_prompt adds nothing: no empty envelope in the reminder.
	if strings.Contains(body, "user-global-instructions") {
		t.Fatalf("empty user instructions must not render an envelope: %q", body)
	}
}

// 任务结束时不再扫描工作目录：产物清单必须由 worker 在报告里自己给出，
// 否则一次解包几十万个文件的任务会把几十 MB 的目录树塞进前台历史。
func TestWorkerBriefingBoundsArtifactList(t *testing.T) {
	m := New(nil, &config.Config{}, nil, nil, nil, nil)
	msgs := m.workerMessages("/tmp/ws/task-3", "解包 OTA", "解包并分析")
	body, _ := msgs[2].Content.(string)
	for _, want := range []string{
		"最终产物只写用户真正可能要用到的文件或目录的绝对路径",
		"不要把整个工作目录",
		"没有可交付产物就写“无”",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("append prompt missing %q: %q", want, body)
		}
	}
	if strings.Contains(body, "产物绝对路径列表") {
		t.Fatalf("append prompt still asks for a full artifact listing: %q", body)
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

func TestWorkerMessagesIncludeSkillsBlock(t *testing.T) {
	dir, err := skills.Ensure(t.TempDir())
	if err != nil {
		t.Fatalf("skills.Ensure: %v", err)
	}
	m := New(nil, &config.Config{}, nil, nil, nil, nil)
	m.SetSkillsDir(dir)
	msgs := m.workerMessages("/tmp/ws/task-4", "整理技能", "看看有哪些技能")
	if len(msgs) != 3 {
		t.Fatalf("messages = %d, want 3", len(msgs))
	}
	body, _ := msgs[2].Content.(string)
	for _, want := range []string{
		"<skills>",
		"</skills>",
		"技能目录：" + dir,
		"`skills-help`",
		"`mebot-mods`",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("skills block missing %q: %q", want, body)
		}
	}
	// The framework-owned skill list stays outside the user-instructions
	// envelope, so overriding append_prompt cannot remove it.
	if strings.Index(body, "<skills>") < strings.Index(body, "</user-global-instructions>") {
		t.Fatalf("skills block must follow the user-global-instructions envelope: %q", body)
	}
}
