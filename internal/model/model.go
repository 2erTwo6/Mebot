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

// Session is one QQ chat window ("会话" in AstrBot terms).
type Session struct {
	ID                   string
	Platform             string
	Kind                 ChatKind
	PeerID               int64
	DisplayName          string
	ActiveConversationID string
	LastMessageAt        int64
	LastBotReplyAt       int64
	CreatedAt            int64
	UpdatedAt            int64
}

// UMO returns the unified message origin used by Mebot, e.g.
// "qq:group:123456". It plays the same role as AstrBot's
// platform:message_type:session_id string.
func (s Session) UMO() string {
	return fmt.Sprintf("%s:%s:%d", s.Platform, s.Kind, s.PeerID)
}

// Conversation is a message history. Group sessions have exactly one;
// private sessions may have many.
type Conversation struct {
	ID        string
	SessionID string
	Kind      ChatKind
	Title     string
	CreatedAt int64
	UpdatedAt int64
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
	PartUnknown = "unknown"
)

// Message is a persisted chat message.
type Message struct {
	ID                int64
	SessionID         string
	ConversationID    string
	Role              string // "user" or "assistant"
	SenderID          *int64
	SenderName        string
	Parts             []Part
	PlatformMessageID *int64
	EventTime         int64
	CreatedAt         int64
	Raw               string
}

// PlainText returns a compact text rendering used for keyword matching,
// titles and logging. Images become "[图片]", mentions "@name".
func (m Message) PlainText() string {
	var b strings.Builder
	for _, p := range m.Parts {
		switch p.Type {
		case PartText:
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
		default:
			if p.Text != "" {
				b.WriteString(p.Text)
			}
		}
	}
	return strings.TrimSpace(b.String())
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
	Caption         string
	CaptionModel    string
	Attempts        int
	LastError       string
	CreatedAt       int64
	UpdatedAt       int64
}

// Task states for private worker tasks.
const (
	TaskQueued      = "queued"
	TaskRunning     = "running"
	TaskSucceeded   = "succeeded"
	TaskFailed      = "failed"
	TaskCancelled   = "cancelled"
	TaskInterrupted = "interrupted"
)

// Task is one unit of work dispatched by the frontdesk agent to a worker.
type Task struct {
	ID             string
	SessionID      string
	ConversationID string
	Title          string
	Instructions   string
	Status         string
	Result         string
	Error          string
	Artifacts      []string
	CreatedAt      int64
	StartedAt      int64
	FinishedAt     int64
	DeliveredAt    int64
	DeliveryError  string
}

// TriggerReason explains why the group model was woken up.
type TriggerReason string

const (
	TriggerMention    TriggerReason = "mention"
	TriggerReplyToBot TriggerReason = "reply_to_bot"
	TriggerWakePrefix TriggerReason = "wake_prefix"
	TriggerKeyword    TriggerReason = "keyword"
	TriggerSchedule   TriggerReason = "schedule"
	TriggerIdle       TriggerReason = "idle"
	TriggerManual     TriggerReason = "manual"
)

// Trigger is a request to generate one group reply.
type Trigger struct {
	SessionID        string
	ConversationID   string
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
}

// LLMMessage is a minimal, provider-neutral chat message used by the private
// agent's transcript. It is separate from Message because it may contain tool
// calls and tool results that never belong in the user-visible conversation.
type LLMMessage struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall is an OpenAI-compatible tool invocation.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction is the name/arguments half of a tool call.
type ToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
