// Package model contains the domain types shared by Mebot's storage, chat,
// media, reply and agent packages. It deliberately has no dependency on
// SQLite, OneBot or any LLM client.
package model

import (
	"fmt"
	"strings"
	"time"
)

// ChatKind distinguishes a QQ group from a private conversation.
type ChatKind string

const (
	ChatGroup   ChatKind = "group"
	ChatPrivate ChatKind = "private"
)

// Group roles as reported by OneBot sender and member objects.
const (
	GroupRoleOwner  = "owner"
	GroupRoleAdmin  = "admin"
	GroupRoleMember = "member"
)

// NormalizeGroupRole keeps only the roles OneBot v11 defines, so unexpected
// protocol values never leak into prompts or storage.
func NormalizeGroupRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case GroupRoleOwner, GroupRoleAdmin, GroupRoleMember:
		return strings.ToLower(strings.TrimSpace(role))
	default:
		return ""
	}
}

// Session is one QQ chat window. A group session is exactly one group; the
// private session is the owner's single chat history. There is no separate
// conversation layer any more.
type Session struct {
	ID             string
	Platform       string
	Kind           ChatKind
	PeerID         int64
	DisplayName    string
	LastMessageAt  int64
	LastBotReplyAt int64
	CreatedAt      int64
	UpdatedAt      int64
}

// Part is one normalized message segment. Only text, image, at and reply are
// structurally meaningful; the rest are represented as text placeholders with
// Type kept for debugging.
type Part struct {
	Type       string `json:"type"`
	Text       string `json:"text,omitempty"`
	ImageID    string `json:"image_id,omitempty"`
	QQ         int64  `json:"qq,omitempty"`
	Name       string `json:"name,omitempty"`
	MessageID  int64  `json:"message_id,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
	// File parts keep the original name, local path and size of an incoming
	// QQ file so agents can actually open it.
	FileName string `json:"file_name,omitempty"`
	FilePath string `json:"file_path,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
}

// UnavailablePlaceholder is the single fallback used in model-facing context
// when content cannot be read or represented.
const UnavailablePlaceholder = "[内容不可用]"

// NoneReply is the model output that suppresses an otherwise empty/no-op
// reply. It is recognized by both group and private chat.
const NoneReply = "<NONE>"

// IsNoneReply reports whether text is the special no-reply marker.
func IsNoneReply(text string) bool {
	return strings.EqualFold(strings.TrimSpace(text), NoneReply)
}

const (
	PartText    = "text"
	PartImage   = "image"
	PartAt      = "at"
	PartReply   = "reply"
	PartFace    = "face"
	PartRecord  = "record"
	PartVideo   = "video"
	PartFile    = "file"
	PartForward = "forward"
	PartCard    = "card"
	// PartNotice marks a synthetic platform notice (for example a group mute
	// announcement) rather than something a chat participant said.
	PartNotice  = "notice"
	PartUnknown = "unknown"
)

// Message is a persisted chat message.
type Message struct {
	ID         int64
	SessionID  string
	Role       string // "user" or "assistant"
	SenderID   *int64
	SenderName string
	// SenderNickname is the sender's QQ account nickname at send time. In
	// group chats it can differ from SenderName, which prefers the group card.
	SenderNickname string
	// SenderRole is the platform-reported group role at send time: "owner",
	// "admin" or "member". It stays empty for private messages and old rows.
	SenderRole        string
	Parts             []Part
	PlatformMessageID *int64
	EventTime         int64
	CreatedAt         int64
	Raw               string
	// RecalledAt is the Unix-millisecond time when the platform reported this
	// message as recalled. It stays part of history but is marked in prompts.
	RecalledAt int64
	// RecallOperatorID is the QQ that performed the recall, when the platform
	// reports one. Zero means unknown or a self-recall without operator data.
	RecallOperatorID int64
	// RecallOperatorName and RecallOperatorRole are filled in asynchronously
	// from get_group_member_info for group recalls. They stay empty for private
	// recalls, whose notices never identify an operator.
	RecallOperatorName string
	RecallOperatorRole string
	// Reasoning is the assistant turn's chain of thought. It is persisted for
	// private chat only and echoed back to reasoning models on later requests.
	Reasoning string
	// ContextTrace carries extra model-context messages that must be replayed
	// around this stored message, such as the tool calls and tool results of a
	// canceled frontdesk turn. It is JSON encoded so the model
	// package stays independent of the LLM client package.
	ContextTrace string
}

// ContextTraceMessage is one serialized message inside Message.ContextTrace.
// Content is kept as a string because interrupted frontdesk turns only need
// text, tool calls and tool results.
type ContextTraceMessage struct {
	Role             string                 `json:"role"`
	Content          string                 `json:"content,omitempty"`
	ReasoningContent string                 `json:"reasoning_content,omitempty"`
	ToolCalls        []ContextTraceToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string                 `json:"tool_call_id,omitempty"`
}

// ContextTraceToolCall is the serialized form of an assistant tool call.
type ContextTraceToolCall struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// PlainText returns a compact text rendering used for keyword matching,
// titles and logging. Images become "[图片]", mentions "@name".
func (m Message) PlainText() string {
	var b strings.Builder
	for _, p := range m.Parts {
		switch p.Type {
		case PartText:
			b.WriteString(p.Text)
		case PartNotice:
			b.WriteString(p.Text)
		case PartImage:
			b.WriteString("[图片]")
		case PartAt:
			if p.Name != "" {
				b.WriteString("@" + p.Name)
			} else {
				fmt.Fprintf(&b, "@%d", p.QQ)
			}
		case PartReply:
			b.WriteString("[引用]")
		case PartFile:
			if p.FilePath != "" {
				b.WriteString("[文件: " + p.FileName + " " + p.FilePath + "]")
			} else if p.FileName != "" {
				b.WriteString("[文件: " + p.FileName + "]")
			} else {
				b.WriteString("[文件]")
			}
		default:
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// HasNotice reports whether the message is a synthetic platform notice such
// as a group mute announcement, kept in history as context only.
func (m Message) HasNotice() bool {
	for _, p := range m.Parts {
		if p.Type == PartNotice {
			return true
		}
	}
	return false
}

// Image processing states. A row starts as pending_download and ends in done,
// duplicate or failed. canonical_id is only set for duplicate rows.
const (
	ImagePendingDownload = "pending_download"
	ImageDownloading     = "downloading"
	ImagePendingCaption  = "pending_caption"
	ImageCaptioning      = "captioning"
	ImageDone            = "done"
	ImageDuplicate       = "duplicate"
	ImageFailed          = "failed"
)

// ImageAsset is a downloaded (or queued) image and its VLM description.
type ImageAsset struct {
	ID              string
	Sha256          string
	PHash           uint64
	DHash           uint64
	HasHashes       bool
	CanonicalID     string
	Status          string
	LocalPath       string
	VisionPath      string
	SourceURL       string
	SourceMessageID int64
	MIME            string
	Width           int
	Height          int
	SizeBytes       int64
	// IsSticker marks an image segment that QQ reported as a sticker
	// (sub_type=1, an "动画表情" summary or a non-empty emoji_id). Group
	// stickers are captioned and rendered as [表情包: ...]; ordinary images
	// stay [图片: ...].
	IsSticker    bool
	Caption      string
	CaptionModel string
	Attempts     int
	LastError    string
	CreatedAt    int64
	UpdatedAt    int64
}

// Task states for private worker tasks. A task is running while a worker holds
// it, finished once the worker produced its final report, and abnormal when an
// LLM/API failure or Mebot process exit interrupted it.
const (
	TaskRunning  = "running"
	TaskFinished = "finished"
	TaskAbnormal = "abnormal"
)

// Task is one unit of work dispatched by the frontdesk agent to a worker.
type Task struct {
	ID           string
	SessionID    string
	Title        string
	Instructions string
	Status       string
	Result       string
	Error        string
	Artifacts    []string
	// Scheduled tasks remember the schedule that fired them and when their
	// report is due. ReportAt is an absolute timestamp measured from the
	// planned start; zero means "report as soon as the worker finishes".
	ScheduleID   string
	ScheduledFor int64
	ReportAt     int64
	ReportedAt   int64
	CreatedAt    int64
	StartedAt    int64
	FinishedAt   int64
	// InterruptionNoticeAt is set once an abnormal task's transcript has been
	// annotated with the "interrupted, state unknown" context message.
	InterruptionNoticeAt int64
	// AbnormalNotifiedAt is set once the frontdesk has been handed the abnormal
	// task notice. Both flags make restart recovery idempotent.
	AbnormalNotifiedAt int64
}

// ScheduledTask is a recurring rule owned by one private session. When NextRunAt
// is due the manager dispatches a normal worker task and advances the rule.
type ScheduledTask struct {
	ID                 string
	SessionID          string
	Title              string
	Instructions       string
	Kind               string // once / daily / weekly / interval
	TimeOfDay          string // "HH:MM" for daily and weekly
	Weekdays           []int  // 1=Monday ... 7=Sunday, for weekly
	OnceAt             int64  // Unix ms, for once
	IntervalSeconds    int64  // for interval
	ReportDelaySeconds int64  // report this long after the planned start
	Enabled            bool
	NextRunAt          int64
	LastRunAt          int64
	LastTaskID         string
	LastError          string
	CreatedAt          int64
	UpdatedAt          int64
}

// BashCall is one bash invocation recorded for a running task, used to give
// the frontdesk a human-readable progress trail.
type BashCall struct {
	ID          int64
	TaskID      string
	Description string
	Command     string
	CreatedAt   int64
}

// TriggerReason explains why the group model was woken up.
type TriggerReason string

const (
	TriggerMention    TriggerReason = "mention"
	TriggerReplyToBot TriggerReason = "reply_to_bot"
	TriggerWakePrefix TriggerReason = "wake_prefix"
	TriggerKeyword    TriggerReason = "keyword"
	TriggerManual     TriggerReason = "manual"
	// TriggerPoke fires when someone pokes the bot. It is a direct trigger:
	// the group model is asked to respond, but the trigger itself never points
	// at a message id, so replies are not quoted.
	TriggerPoke TriggerReason = "poke"
	// TriggerProbability is the random per-message wake-up. The model is told
	// to say something and must not answer <NONE>.
	TriggerProbability TriggerReason = "probability"
	// TriggerScenario fires for every message shortly after the bot spoke. A
	// dedicated judge model rates the situation; only an accepted rating wakes
	// the group model.
	TriggerScenario TriggerReason = "scenario"
)

// IsProactiveReason reports whether a trigger came from an unprompted
// mechanism. Such triggers must never be merged into another reply and do not
// wait for the direct-reply cooldown.
func IsProactiveReason(r TriggerReason) bool {
	return r == TriggerProbability || r == TriggerScenario
}

// Trigger is a request to generate one group reply.
type Trigger struct {
	SessionID        string
	Reason           TriggerReason
	Hint             string
	TriggerMessageID int64
	SenderID         int64
	SenderName       string
	GroupName        string
	SelfID           int64
	At               time.Time
}

// ImageRef describes an image segment discovered while parsing an event.
// PartIndex points into ParsedEvent.Parts.
type ImageRef struct {
	PartIndex int
	URL       string
	File      string
	Summary   string
	IsSticker bool
}
