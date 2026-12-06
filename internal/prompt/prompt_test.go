package prompt

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/2erTwo6/mebot/internal/llm"
	"github.com/2erTwo6/mebot/internal/model"
)

func strPtr(v int64) *int64 { return &v }

func TestBuildGroupUsesCaptionAndSenderMetadata(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明",
			Parts: []model.Part{{Type: model.PartText, Text: "看这张图"}, {Type: model.PartImage, ImageID: "img1"}}},
		{ID: 2, Role: "assistant", SenderName: "Mebot", Parts: []model.Part{{Type: model.PartText, Text: "看到了"}}},
		{ID: 3, Role: "user", SenderID: strPtr(43), SenderName: "小红",
			Parts: []model.Part{{Type: model.PartAt, QQ: 999, Name: "Mebot"}, {Type: model.PartText, Text: " 你好"}}},
	}
	images := map[string]model.ImageAsset{
		"img1": {ID: "img1", Status: model.ImageDone, Caption: "一只橘猫"},
	}
	msgsOut := BuildGroup(msgs, GroupOptions{
		BotName: "Mebot", GroupName: "群", GroupID: 1, SelfID: 999,
		Now:     time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		Images:  images,
		Trigger: model.Trigger{Reason: model.TriggerMention, SenderName: "小红"},
	})
	if len(msgsOut) < 3 {
		t.Fatalf("messages = %#v", msgsOut)
	}
	if msgsOut[0].Role != "system" {
		t.Fatal("first message must be system")
	}
	text, _ := msgsOut[1].Content.(string)
	if !strings.Contains(text, "[QQ:42|小明]") || !strings.Contains(text, "[图片: 一只橘猫]") {
		t.Fatalf("content = %q", text)
	}
	if !strings.Contains(msgsOut[0].Content.(string), "群") {
		t.Fatal("system prompt missing group context")
	}
	last := msgsOut[len(msgsOut)-1]
	lastText, _ := last.Content.(string)
	if !strings.Contains(lastText, "@你") || !strings.Contains(lastText, "系统提示") {
		t.Fatalf("last = %q", lastText)
	}
}

func TestGroupImageTextKeepsStickerLabel(t *testing.T) {
	images := map[string]model.ImageAsset{
		"img": {
			ID: "img", Status: model.ImageDone, Caption: "一只橘猫趴在窗台上",
		},
		"sticker": {
			ID: "sticker", Status: model.ImageDone, IsSticker: true,
			Caption: "定性：卖萌。\n标签：猫、无语、可爱。\n画面：一只橘猫盯着镜头。",
		},
		"dup": {
			ID: "dup", Status: model.ImageDuplicate, CanonicalID: "sticker",
		},
	}
	if got := GroupImageText("img", images); got != "[图片: 一只橘猫趴在窗台上]" {
		t.Fatalf("image text = %q", got)
	}
	want := "[表情包: 定性：卖萌。 标签：猫、无语、可爱。 画面：一只橘猫盯着镜头。]"
	if got := GroupImageText("sticker", images); got != want {
		t.Fatalf("sticker text = %q", got)
	}
	if got := GroupImageText("dup", images); got != want {
		t.Fatalf("duplicate sticker text = %q", got)
	}
}

func TestBuildGroupProactiveHintsUseSeparateUserTurns(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明",
			Parts: []model.Part{{Type: model.PartText, Text: "今天好热"}}},
	}
	base := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})

	probability := BuildGroup(msgs, GroupOptions{
		BotName: "B", GroupID: 1, Trigger: model.Trigger{Reason: model.TriggerProbability},
	})
	if len(probability) != len(base)+1 {
		t.Fatalf("probability messages = %d, want %d", len(probability), len(base)+1)
	}
	last := probability[len(probability)-1]
	if last.Role != "user" {
		t.Fatalf("probability hint role = %q", last.Role)
	}
	if text := messageText(last); !strings.Contains(text, "主动") || !strings.Contains(text, "不能输出 <NONE>") {
		t.Fatalf("probability hint = %q", text)
	}
	if text := messageText(probability[1]); strings.Contains(text, "系统提示") {
		t.Fatalf("probability hint leaked into history: %q", text)
	}

	scenario := BuildGroup(msgs, GroupOptions{
		BotName: "B", GroupID: 1, Trigger: model.Trigger{Reason: model.TriggerScenario},
	})
	if len(scenario) != len(base)+1 {
		t.Fatalf("scenario messages = %d, want %d", len(scenario), len(base)+1)
	}
	if text := messageText(scenario[len(scenario)-1]); !strings.Contains(text, "判断") || !strings.Contains(text, "<NONE>") {
		t.Fatalf("scenario hint = %q", text)
	}
}

func TestBuildProactiveJudgePrompt(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明", SenderRole: model.GroupRoleAdmin,
			Parts: []model.Part{{Type: model.PartText, Text: "你觉得呢"}}},
		{ID: 2, Role: "assistant", SenderName: "Mebot",
			Parts: []model.Part{{Type: model.PartText, Text: "我觉得挺好"}}},
		{ID: 3, Role: "user", SenderName: "",
			Parts: []model.Part{{Type: model.PartNotice, Text: "[群禁言] 群主禁言了小明 10 分钟"}}},
		{ID: 4, Role: "user", SenderID: strPtr(43), SenderName: "小红",
			Parts: []model.Part{{Type: model.PartReply, MessageID: 900}, {Type: model.PartAt, QQ: 999}, {Type: model.PartText, Text: " 我也觉得"}}},
		{ID: 5, Role: "user", SenderID: strPtr(44), SenderName: "小刚",
			Parts: []model.Part{{Type: model.PartReply, MessageID: 901}, {Type: model.PartText, Text: " 同意"}}},
	}
	out := BuildProactiveJudge(msgs, JudgeOptions{
		BotName: "Mebot", BotQQ: 999, Persona: "说话简洁，不说 emoji",
		Criteria:  "0级：闭嘴\n1级：各说各的\n2级：接话\n3级：叫你出来",
		GroupName: "测试群", GroupID: 123,
		Quotes: map[int64]model.Message{
			900: {ID: 900, Role: "assistant", SenderName: "Mebot",
				Parts: []model.Part{{Type: model.PartText, Text: "我觉得挺好"}}},
			901: {ID: 901, Role: "user", SenderID: strPtr(42), SenderName: "小明",
				Parts: []model.Part{{Type: model.PartText, Text: "今天好热"}}},
		},
	})
	if len(out) != 2 || out[0].Role != "system" || out[1].Role != "user" {
		t.Fatalf("judge messages = %#v", out)
	}
	system, _ := out[0].Content.(string)
	for _, want := range []string{
		"QQ 号 999", "Mebot", "说话简洁，不说 emoji", "3级：叫你出来", "测试群",
		"判断步骤", "最后一条以 [你] 开头", "更早有人回过 bot", "如果记录中没有 [你]",
	} {
		if !strings.Contains(system, want) {
			t.Fatalf("judge system prompt missing %q: %s", want, system)
		}
	}
	transcript, _ := out[1].Content.(string)
	for _, want := range []string{
		"[QQ:42|小明|管理员] 你觉得呢",
		"[你|Mebot|QQ:999] 我觉得挺好",
		"[群管理] [群禁言] 群主禁言了小明 10 分钟",
		"[QQ:43|小红] [引用你: 我觉得挺好]@你 我也觉得",
		"[QQ:44|小刚] [引用小明: 今天好热] 同意",
		"最近 5 条群聊记录",
		"最后一条 [你] 开头的消息是 bot 最近一次发言",
		"如果记录中没有 [你]",
	} {
		if !strings.Contains(transcript, want) {
			t.Fatalf("judge transcript missing %q: %s", want, transcript)
		}
	}
	if got := BuildProactiveJudge(nil, JudgeOptions{BotName: "Mebot"}); got != nil {
		t.Fatalf("empty transcript should build no messages: %#v", got)
	}
}

func TestBuildGroupUsesCaptionOnlyAndPlaceholder(t *testing.T) {
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "img"}}}}
	images := map[string]model.ImageAsset{
		"img": {ID: "img", Status: model.ImagePendingCaption, LocalPath: "/tmp/x.jpg", MIME: "image/jpeg"},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1, Images: images})
	if messageHasImage(out[len(out)-1]) {
		t.Fatal("group model must never receive raw image bytes")
	}
	if text := messageText(out[len(out)-1]); !strings.Contains(text, model.UnavailablePlaceholder) {
		t.Fatalf("expected unified placeholder, got %q", text)
	}
	out = BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	if text := messageText(out[len(out)-1]); !strings.Contains(text, model.UnavailablePlaceholder) {
		t.Fatalf("expected unified placeholder, got %q", text)
	}
}

func TestBuildGroupPersona(t *testing.T) {
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hi"}}}}
	out := BuildGroup(msgs, GroupOptions{
		BotName: "2erTwo7", Persona: "网感强，爱调侃，不要句号",
		GroupID: 1,
	})
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "人设与说话风格") || !strings.Contains(system, "不要句号") {
		t.Fatalf("system missing persona: %q", system)
	}
	plain := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	if strings.Contains(plain[0].Content.(string), "人设与说话风格") {
		t.Fatal("empty persona must not add a section")
	}
}

func TestBuildGroupSystemKeepsOnlyFrameworkRules(t *testing.T) {
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hi"}}}}
	system, _ := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})[0].Content.(string)
	for _, persona := range []string{"1-3 句", "只依据上下文回答", "不要冒充其他群成员", "Markdown 代码块"} {
		if strings.Contains(system, persona) {
			t.Fatalf("persona rule %q must come from persona, not the system prompt: %q", persona, system)
		}
	}
	for _, framework := range []string{"<NONE>", "@QQ号", "[引用:消息ID]", "群禁言"} {
		if !strings.Contains(system, framework) {
			t.Fatalf("framework rule %q missing from system prompt: %q", framework, system)
		}
	}
}

func TestBuildPrivateRendersFilePath(t *testing.T) {
	msgs := []model.Message{{
		Role: "user",
		Parts: []model.Part{{
			Type: model.PartFile, Text: "[文件: a.txt]", FileName: "a.txt",
			FilePath: "/data/files/x/a.txt", FileSize: 3,
		}},
	}}
	out := BuildPrivate("sys", msgs, nil, false)
	if len(out) < 2 {
		t.Fatalf("messages = %#v", out)
	}
	text, _ := out[1].Content.(string)
	if !strings.Contains(text, "/data/files/x/a.txt") || !strings.Contains(text, "a.txt") {
		t.Fatalf("file path not rendered: %q", text)
	}
}

func TestBuildPrivateKeepsAssistantReasoning(t *testing.T) {
	msgs := []model.Message{
		{Role: "user", Parts: []model.Part{{Type: model.PartText, Text: "问题"}}},
		{Role: "assistant", Reasoning: "之前的思考", Parts: []model.Part{{Type: model.PartText, Text: "答案"}}},
	}
	out := BuildPrivate("sys", msgs, nil, false)
	if len(out) != 3 {
		t.Fatalf("messages = %#v", out)
	}
	if out[2].ReasoningContent != "之前的思考" {
		t.Fatalf("reasoning = %q", out[2].ReasoningContent)
	}
}

func TestBuildPrivateReplaysInterruptedToolTrace(t *testing.T) {
	trace := []model.ContextTraceMessage{
		{Role: "assistant", ToolCalls: []model.ContextTraceToolCall{{
			ID: "call_1", Type: "function", Name: "bash", Arguments: `{"command":"sleep 10"}`,
		}}},
		{Role: "tool", ToolCallID: "call_1", Content: "部分输出\n\n工具调用被强行打断，当前状态未知"},
		{Role: "user", Content: "用户刚刚打断了你的操作。这通常说明用户已经对等待感到烦躁，无论进展如何，你都需要立刻回应用户，在得到许可前，不得继续调用任何工具"},
		{Role: "assistant", Content: "已停止"},
	}
	raw, err := json.Marshal(trace)
	if err != nil {
		t.Fatal(err)
	}
	msgs := []model.Message{{
		Role:         "user",
		Parts:        []model.Part{{Type: model.PartText, Text: "执行任务"}},
		ContextTrace: string(raw),
	}}
	out := BuildPrivate("sys", msgs, nil, false)
	if len(out) != 6 {
		t.Fatalf("messages = %#v", out)
	}
	if out[1].Role != "user" || out[2].Role != "assistant" || len(out[2].ToolCalls) != 1 {
		t.Fatalf("tool call trace missing: %#v", out)
	}
	if out[3].Role != "tool" || out[3].ToolCallID != "call_1" {
		t.Fatalf("tool response missing: %#v", out[3])
	}
	if text, _ := out[3].Content.(string); !strings.Contains(text, "工具调用被强行打断，当前状态未知") {
		t.Fatalf("tool response = %q", text)
	}
	if text, _ := out[4].Content.(string); text != "用户刚刚打断了你的操作。这通常说明用户已经对等待感到烦躁，无论进展如何，你都需要立刻回应用户，在得到许可前，不得继续调用任何工具" {
		t.Fatalf("interruption trace = %q", text)
	}
	if text, _ := out[5].Content.(string); text != "已停止" {
		t.Fatalf("stopped reply trace = %q", text)
	}
}

func TestBuildPrivateReplaysEmptyToolCallContentAsString(t *testing.T) {
	trace := []model.ContextTraceMessage{
		{Role: "assistant", ToolCalls: []model.ContextTraceToolCall{{
			ID: "call_1", Type: "function", Name: "bash", Arguments: `{"command":"true"}`,
		}}},
		{Role: "tool", ToolCallID: "call_1", Content: "执行完成"},
	}
	raw, err := json.Marshal(trace)
	if err != nil {
		t.Fatal(err)
	}
	msgs := []model.Message{{
		Role:         "user",
		Parts:        []model.Part{{Type: model.PartText, Text: "执行任务"}},
		ContextTrace: string(raw),
	}}
	out := BuildPrivate("sys", msgs, nil, false)
	if len(out) < 4 {
		t.Fatalf("messages = %#v", out)
	}
	assistant := out[2]
	if assistant.Role != "assistant" || len(assistant.ToolCalls) != 1 {
		t.Fatalf("assistant tool call = %#v", assistant)
	}
	if assistant.Content == nil {
		t.Fatal("assistant tool-call content is nil")
	}
	body, err := json.Marshal(assistant)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"content":""`) {
		t.Fatalf("message content must be serialized as an empty string: %s", body)
	}
}

func TestUserMessagesCarryBeijingTimestamps(t *testing.T) {
	ts := time.Date(2026, 11, 28, 12, 15, 42, 0, time.UTC).UnixMilli()
	expected := "时间: 2026-11-28 20:15:42 北京时间"

	private := BuildPrivate("sys", []model.Message{
		{Role: "user", EventTime: ts, Parts: []model.Part{{Type: model.PartText, Text: "你好"}}},
		{Role: "assistant", EventTime: ts, Parts: []model.Part{{Type: model.PartText, Text: "你好呀"}}},
	}, nil, false)
	userText, _ := private[1].Content.(string)
	if !strings.Contains(userText, "["+expected+"]") || !strings.Contains(userText, "你好") {
		t.Fatalf("private user message missing timestamp: %q", userText)
	}
	assistantText, _ := private[2].Content.(string)
	if strings.Contains(assistantText, "时间:") {
		t.Fatalf("assistant message should not be timestamped: %q", assistantText)
	}

	group := BuildGroup([]model.Message{
		{Role: "user", SenderID: strPtr(42), SenderName: "小明", EventTime: ts,
			Parts: []model.Part{{Type: model.PartText, Text: "群消息"}}},
	}, GroupOptions{
		BotName: "Mebot", GroupID: 1,
		Now: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
	})
	groupText, _ := group[1].Content.(string)
	if !strings.Contains(groupText, "["+expected+"]") || !strings.Contains(groupText, "[QQ:42|小明]") {
		t.Fatalf("group user message missing timestamp: %q", groupText)
	}
	systemText, _ := group[0].Content.(string)
	if strings.Contains(systemText, "当前时间（北京时间）") {
		t.Fatalf("group system prompt must stay static for prefix caching: %q", systemText)
	}
}

func TestBuildGroupWebSearchInstruction(t *testing.T) {
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "今天新闻"}}}}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1, WebSearch: true})
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "web_search") || !strings.Contains(system, "不要执行") {
		t.Fatalf("system missing web search instruction: %q", system)
	}
	without := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	if strings.Contains(without[0].Content.(string), "web_search") {
		t.Fatal("web search instruction leaked when disabled")
	}
}

func TestBuildGroupSegmentInstruction(t *testing.T) {
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "在吗"}}}}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1, Segment: true})
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "分段发送已开启") || !strings.Contains(system, "空行") {
		t.Fatalf("system missing segment instruction: %q", system)
	}
	without := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	if strings.Contains(without[0].Content.(string), "分段发送已开启") {
		t.Fatal("segment instruction leaked when disabled")
	}
}

func TestBuildPrivateNeverUsesCaptions(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "x.jpg")
	if err := os.WriteFile(imgPath, []byte("fake-jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "img"}}}}
	images := map[string]model.ImageAsset{
		"img": {ID: "img", Status: model.ImageDone, Caption: "不该出现在私聊的转述",
			LocalPath: imgPath, MIME: "image/jpeg"},
	}

	withVision := BuildPrivate("sys", msgs, images, true)
	last := withVision[len(withVision)-1]
	parts, ok := last.Content.([]llm.ContentPart)
	if !ok {
		t.Fatalf("content = %#v", last.Content)
	}
	hasImage := false
	for _, part := range parts {
		if part.Type == "text" && strings.Contains(part.Text, "不该出现在私聊的转述") {
			t.Fatalf("private prompt used caption: %#v", parts)
		}
		if part.Type == "image_url" {
			hasImage = true
		}
	}
	if !hasImage {
		t.Fatalf("private vision prompt missing image: %#v", parts)
	}

	withoutVision := BuildPrivate("sys", msgs, images, false)
	text, _ := withoutVision[len(withoutVision)-1].Content.(string)
	if strings.Contains(text, "不该出现在私聊的转述") {
		t.Fatalf("private non-vision prompt used caption: %q", text)
	}
	if !strings.Contains(text, "[图片: 本地路径: "+imgPath+"]") {
		t.Fatalf("private non-vision prompt missing image path: %q", text)
	}

	images["img"] = model.ImageAsset{ID: "img", Status: model.ImagePendingCaption, LocalPath: imgPath}
	pending := BuildPrivate("sys", msgs, images, false)
	pendingText, _ := pending[len(pending)-1].Content.(string)
	if strings.Contains(pendingText, "转述处理中") {
		t.Fatalf("private prompt should not wait for captions: %q", pendingText)
	}
}

func imageMessages(t *testing.T, count int) ([]model.Message, map[string]model.ImageAsset) {
	t.Helper()
	dir := t.TempDir()
	images := make(map[string]model.ImageAsset, count)
	msgs := make([]model.Message, 0, count)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("img%d", i)
		path := filepath.Join(dir, id+".jpg")
		if err := os.WriteFile(path, []byte("fake-jpeg"), 0o644); err != nil {
			t.Fatal(err)
		}
		images[id] = model.ImageAsset{ID: id, Status: model.ImageDone, LocalPath: path, MIME: "image/jpeg"}
		msgs = append(msgs, model.Message{ID: int64(i + 1), Role: "user", SenderID: strPtr(1), SenderName: "a",
			Parts: []model.Part{{Type: model.PartImage, ImageID: id}}})
	}
	return msgs, images
}

func messageHasImage(msg llm.Message) bool {
	parts, ok := msg.Content.([]llm.ContentPart)
	if !ok {
		return false
	}
	for _, part := range parts {
		if part.Type == "image_url" {
			return true
		}
	}
	return false
}

func messageText(msg llm.Message) string {
	switch c := msg.Content.(type) {
	case string:
		return c
	case []llm.ContentPart:
		var b strings.Builder
		for _, part := range c {
			if part.Type == "text" {
				b.WriteString(part.Text)
			}
		}
		return b.String()
	default:
		return fmt.Sprint(c)
	}
}

func TestBuildGroupNeverSendsRawImages(t *testing.T) {
	msgs, images := imageMessages(t, 8)
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1, Images: images})
	if len(out) != 9 {
		t.Fatalf("messages = %d", len(out))
	}
	for i := 1; i < len(out); i++ {
		if messageHasImage(out[i]) {
			t.Fatalf("message %d received raw image bytes", i)
		}
		if !strings.Contains(messageText(out[i]), model.UnavailablePlaceholder) {
			t.Fatalf("message %d missing unified placeholder: %q", i, messageText(out[i]))
		}
	}
}

func TestBuildPrivateSendsAllImages(t *testing.T) {
	msgs, images := imageMessages(t, 8)
	out := BuildPrivate("sys", msgs, images, true)
	if len(out) != 9 {
		t.Fatalf("messages = %d", len(out))
	}
	imageCount := 0
	for i := 1; i < len(out); i++ {
		if messageHasImage(out[i]) {
			imageCount++
		}
	}
	if imageCount != 8 {
		t.Fatalf("images sent = %d, want 8", imageCount)
	}
}

func TestBuildPrivateImageCarriesLocalPath(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "x.jpg")
	if err := os.WriteFile(imgPath, []byte("fake-jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	msgs := []model.Message{{Role: "user",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "img"}}}}
	images := map[string]model.ImageAsset{
		"img": {ID: "img", Status: model.ImageDone, LocalPath: imgPath, MIME: "image/jpeg"},
	}

	for _, vision := range []bool{false, true} {
		out := BuildPrivate("sys", msgs, images, vision)
		text := messageText(out[len(out)-1])
		if !strings.Contains(text, "[图片: 本地路径: "+imgPath+"]") {
			t.Fatalf("vision=%v prompt missing image path: %q", vision, text)
		}
		if vision != messageHasImage(out[len(out)-1]) {
			t.Fatalf("vision=%v image attachment mismatch", vision)
		}
	}
}

func TestBuildPrivateDuplicateImageUsesCanonicalPath(t *testing.T) {
	msgs := []model.Message{{Role: "user",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "dup"}}}}
	images := map[string]model.ImageAsset{
		"dup":  {ID: "dup", Status: model.ImageDuplicate, CanonicalID: "orig"},
		"orig": {ID: "orig", Status: model.ImageDone, LocalPath: "/data/media/orig.jpg"},
	}
	out := BuildPrivate("sys", msgs, images, false)
	text := messageText(out[len(out)-1])
	if !strings.Contains(text, "/data/media/orig.jpg") {
		t.Fatalf("duplicate image must resolve to canonical path: %q", text)
	}
}

func TestBuildPrivatePendingImageHasNoPath(t *testing.T) {
	msgs := []model.Message{{Role: "user",
		Parts: []model.Part{{Type: model.PartImage, ImageID: "img"}}}}
	images := map[string]model.ImageAsset{
		"img": {ID: "img", Status: model.ImagePendingDownload},
	}
	out := BuildPrivate("sys", msgs, images, false)
	text := messageText(out[len(out)-1])
	if strings.Contains(text, "本地路径") || !strings.Contains(text, model.UnavailablePlaceholder) {
		t.Fatalf("pending image prompt = %q", text)
	}
}

func TestBuildGroupMentionInstruction(t *testing.T) {
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "hi"}}}}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "@QQ号") || !strings.Contains(system, "真正的 @") {
		t.Fatalf("system missing mention instruction: %q", system)
	}
}

func TestBuildGroupQuoteInstructionAndMessageIDs(t *testing.T) {
	userID := int64(12345)
	assistantID := int64(67890)
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明",
			PlatformMessageID: &userID,
			Parts:             []model.Part{{Type: model.PartText, Text: "你好"}}},
		{ID: 2, Role: "assistant", SenderName: "Mebot",
			PlatformMessageID: &assistantID,
			Parts:             []model.Part{{Type: model.PartText, Text: "你好呀"}}},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "[引用:消息ID]") || !strings.Contains(system, "[消息ID:号码]") {
		t.Fatalf("system missing quote instruction: %q", system)
	}
	if !strings.Contains(system, model.NoneReply) {
		t.Fatalf("system missing none-reply instruction: %q", system)
	}
	userText, _ := out[1].Content.(string)
	if !strings.Contains(userText, "[消息ID:12345]") {
		t.Fatalf("user message missing message id: %q", userText)
	}
	assistantText, _ := out[2].Content.(string)
	if strings.Contains(assistantText, "[消息ID:67890]") {
		t.Fatalf("assistant message must not expose message-id metadata: %q", assistantText)
	}
	if !strings.Contains(system, "禁止在回复里输出 [消息ID:...]") {
		t.Fatalf("system missing metadata-output prohibition: %q", system)
	}
}

func TestBuildGroupMarksRecalledMessages(t *testing.T) {
	recalledID := int64(12345)
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明",
			PlatformMessageID: &recalledID, RecalledAt: 1,
			Parts: []model.Part{{Type: model.PartText, Text: "被撤回的话"}}},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "带有 [已撤回] 标记的消息") {
		t.Fatalf("system missing recall instruction: %q", system)
	}
	userText, _ := out[1].Content.(string)
	if !strings.HasPrefix(userText, "[已撤回] ") || !strings.Contains(userText, "被撤回的话") {
		t.Fatalf("recalled message not marked: %q", userText)
	}
}

func TestBuildGroupShowsSenderRole(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明", SenderRole: model.GroupRoleOwner,
			Parts: []model.Part{{Type: model.PartText, Text: "我是群主"}}},
		{ID: 2, Role: "user", SenderID: strPtr(43), SenderName: "小红", SenderRole: model.GroupRoleAdmin,
			Parts: []model.Part{{Type: model.PartText, Text: "我是管理员"}}},
		{ID: 3, Role: "user", SenderID: strPtr(44), SenderName: "小刚", SenderRole: model.GroupRoleMember,
			Parts: []model.Part{{Type: model.PartText, Text: "我是群友"}}},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	if got := messageText(out[1]); !strings.Contains(got, "[QQ:42|小明|群主]") {
		t.Fatalf("owner metadata = %q", got)
	}
	if got := messageText(out[2]); !strings.Contains(got, "[QQ:43|小红|管理员]") {
		t.Fatalf("admin metadata = %q", got)
	}
	if got := messageText(out[3]); !strings.Contains(got, "[QQ:44|小刚|群成员]") {
		t.Fatalf("member metadata = %q", got)
	}
}

func TestBuildGroupShowsQQNickname(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明同学", SenderNickname: "小明",
			SenderRole: model.GroupRoleAdmin,
			Parts:      []model.Part{{Type: model.PartText, Text: "名片不同"}}},
		{ID: 2, Role: "user", SenderID: strPtr(43), SenderName: "小红", SenderNickname: "小红",
			Parts: []model.Part{{Type: model.PartText, Text: "名片相同"}}},
		{ID: 3, Role: "user", SenderID: strPtr(44), SenderName: "小刚",
			Parts: []model.Part{{Type: model.PartText, Text: "旧消息"}}},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	if got := messageText(out[1]); !strings.Contains(got, "[QQ:42|小明同学|QQ昵称:小明|管理员]") {
		t.Fatalf("nickname metadata = %q", got)
	}
	if got := messageText(out[2]); strings.Contains(got, "QQ昵称:") {
		t.Fatalf("nickname equal to card should be omitted: %q", got)
	}
	if got := messageText(out[3]); strings.Contains(got, "QQ昵称:") {
		t.Fatalf("empty nickname should be omitted: %q", got)
	}
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "QQ昵称") {
		t.Fatalf("system prompt missing nickname explanation: %q", system)
	}
}

func TestBuildGroupAttributesRecallOperator(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(42), SenderName: "小明", RecalledAt: 1,
			RecallOperatorID: 77, RecallOperatorName: "甲", RecallOperatorRole: model.GroupRoleAdmin,
			Parts: []model.Part{{Type: model.PartText, Text: "被管理员撤回"}}},
		{ID: 2, Role: "user", SenderID: strPtr(42), SenderName: "小明", RecalledAt: 1,
			RecallOperatorID: 42,
			Parts:            []model.Part{{Type: model.PartText, Text: "自己撤回"}}},
		{ID: 3, Role: "user", SenderID: strPtr(42), SenderName: "小明", RecalledAt: 1,
			RecallOperatorID: 88,
			Parts:            []model.Part{{Type: model.PartText, Text: "身份未知"}}},
		{ID: 4, Role: "user", SenderID: strPtr(42), SenderName: "小明", RecalledAt: 1,
			RecallOperatorID: 99, RecallOperatorName: "群主乙", RecallOperatorRole: model.GroupRoleOwner,
			Parts: []model.Part{{Type: model.PartText, Text: "被群主撤回"}}},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	cases := []string{
		"[已撤回（操作者：管理员 甲(QQ:77)）] ",
		"[已撤回（发送者本人操作）] ",
		"[已撤回（操作者：QQ:88）] ",
		"[已撤回（操作者：群主 群主乙(QQ:99)）] ",
	}
	for i, want := range cases {
		got := messageText(out[i+1])
		if !strings.HasPrefix(got, want) {
			t.Fatalf("message %d prefix = %q, want %q", i+1, got, want)
		}
	}
}

func TestBuildGroupRendersMuteNoticeWithoutSenderMetadata(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderName: "群管理", EventTime: 1,
			Parts: []model.Part{{Type: model.PartNotice,
				Text: "[群禁言] 管理员 甲(QQ:77) 禁言了 小明(QQ:42)，时长 30分钟，预计 2026-12-04 14:40:00 解禁（北京时间）"}}},
		{ID: 2, Role: "user", SenderID: strPtr(42), SenderName: "小明",
			Parts: []model.Part{{Type: model.PartText, Text: "我怎么不能说话了"}}},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	system, _ := out[0].Content.(string)
	if !strings.Contains(system, "[群禁言]") || !strings.Contains(system, "[群解禁]") {
		t.Fatalf("system missing mute notice instruction: %q", system)
	}
	noticeText := messageText(out[1])
	if !strings.HasPrefix(noticeText, "[时间: ") || !strings.Contains(noticeText, "[群禁言] 管理员 甲(QQ:77)") {
		t.Fatalf("mute notice rendering = %q", noticeText)
	}
	if strings.Contains(noticeText, "[QQ:0|") || strings.Contains(noticeText, "[消息ID:") {
		t.Fatalf("mute notice must not carry sender metadata: %q", noticeText)
	}
	if got := messageText(out[2]); !strings.Contains(got, "[QQ:42|小明]") {
		t.Fatalf("regular message metadata changed: %q", got)
	}
}

func TestBuildGroupKeepsTriggerHintOffMuteNotice(t *testing.T) {
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderName: "群管理",
			Parts: []model.Part{{Type: model.PartNotice, Text: "[群禁言] 管理员 甲(QQ:77) 禁言了 小明(QQ:42)"}}},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1,
		Trigger: model.Trigger{Reason: model.TriggerMention, SenderName: "小明"}})
	noticeText := messageText(out[1])
	if strings.Contains(noticeText, "系统提示") {
		t.Fatalf("trigger hint leaked into the notice: %q", noticeText)
	}
	last := messageText(out[len(out)-1])
	if !strings.Contains(last, "系统提示") || !strings.Contains(last, "@") {
		t.Fatalf("trigger hint missing its own turn: %q", last)
	}
}

func TestBuildPrivateMarksRecalledMessages(t *testing.T) {
	out := BuildPrivate("sys", []model.Message{
		{Role: "user", RecalledAt: 1, Parts: []model.Part{{Type: model.PartText, Text: "撤回的话"}}},
	}, nil, false)
	if got := messageText(out[1]); !strings.HasPrefix(got, "[已撤回] ") || !strings.Contains(got, "撤回的话") {
		t.Fatalf("private recalled message = %q", got)
	}
}

func TestBuildGroupIncludesRollingSummary(t *testing.T) {
	msgs := []model.Message{{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a",
		Parts: []model.Part{{Type: model.PartText, Text: "新消息"}}}}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1, Summary: "之前发生过的事情"})
	if len(out) < 3 {
		t.Fatalf("messages = %d", len(out))
	}
	summaryText, _ := out[1].Content.(string)
	if !strings.Contains(summaryText, "[历史上下文概要]") || !strings.Contains(summaryText, "之前发生过的事情") {
		t.Fatalf("summary message = %q", summaryText)
	}
}

func TestBuildGroupReplaysToolTraceBeforeAssistantNone(t *testing.T) {
	trace := `[{"role":"assistant","content":"我查一下","tool_calls":[{"id":"c1","type":"function","name":"web_search","arguments":"{\"query\":\"x\"}"}]},{"role":"tool","tool_call_id":"c1","content":"搜索结果"}]`
	msgs := []model.Message{
		{ID: 1, Role: "user", SenderID: strPtr(1), SenderName: "a", Parts: []model.Part{{Type: model.PartText, Text: "查一下"}}},
		{ID: 2, Role: "assistant", SenderName: "B", ContextTrace: trace, Parts: []model.Part{{Type: model.PartText, Text: model.NoneReply}}},
	}
	out := BuildGroup(msgs, GroupOptions{BotName: "B", GroupID: 1})
	if len(out) != 5 {
		t.Fatalf("messages = %d: %#v", len(out), out)
	}
	if out[2].Role != "assistant" || out[2].ToolCalls[0].Function.Name != "web_search" {
		t.Fatalf("tool call placement = %#v", out[2])
	}
	if out[3].Role != "tool" || out[3].Content != "搜索结果" {
		t.Fatalf("tool result placement = %#v", out[3])
	}
	if out[4].Role != "assistant" || out[4].Content != model.NoneReply {
		t.Fatalf("none reply placement = %#v", out[4])
	}
}
