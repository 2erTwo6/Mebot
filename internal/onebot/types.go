// Package onebot implements the small OneBot v11 client Mebot needs: a reverse
// WebSocket server plus typed action calls. It intentionally supports only the
// subset of events and actions used by Mebot.
package onebot

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Int64 accepts both JSON numbers and numeric strings, which OneBot
// implementations use inconsistently for IDs.
type Int64 int64

func (n *Int64) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		str = strings.TrimSpace(str)
		if str == "" {
			*n = 0
			return nil
		}
		v, err := strconv.ParseInt(str, 10, 64)
		if err != nil {
			return fmt.Errorf("parse numeric string %q: %w", str, err)
		}
		*n = Int64(v)
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("parse number %q: %w", s, err)
	}
	*n = Int64(v)
	return nil
}

// Segment is one OneBot message segment.
type Segment struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data,omitempty"`
}

// Sender is the sender object of a message event.
type Sender struct {
	UserID   Int64  `json:"user_id"`
	Nickname string `json:"nickname"`
	Card     string `json:"card"`
	Role     string `json:"role"`
}

// GroupMemberInfo is the subset of get_group_member_info Mebot needs to
// attribute a recall to a concrete group member.
type GroupMemberInfo struct {
	UserID   Int64  `json:"user_id"`
	Nickname string `json:"nickname"`
	Card     string `json:"card"`
	Role     string `json:"role"`
}

// Event is the subset of OneBot events Mebot understands. Raw is the original
// JSON, retained for debugging and future re-parsing.
type Event struct {
	Time        int64  `json:"time"`
	SelfID      Int64  `json:"self_id"`
	PostType    string `json:"post_type"`
	MessageType string `json:"message_type"`
	NoticeType  string `json:"notice_type"`
	SubType     string `json:"sub_type"`
	GroupID     Int64  `json:"group_id"`
	GroupName   string `json:"group_name"`
	UserID      Int64  `json:"user_id"`
	// SenderID identifies the member who performed a notice action such as a
	// private poke. Group pokes use UserID for the actor instead.
	SenderID      Int64          `json:"sender_id"`
	TargetID      Int64          `json:"target_id"`
	OperatorID    Int64          `json:"operator_id"`
	MessageID     Int64          `json:"message_id"`
	Message       []Segment      `json:"message"`
	RawMessage    string         `json:"raw_message"`
	Sender        Sender         `json:"sender"`
	MetaEventType string         `json:"meta_event_type"`
	Status        map[string]any `json:"status"`
	// Action, Suffix and ActionImgURL are SnowLuma extensions carried by poke
	// notices: the action verb ("拍了拍"), the target's custom suffix text and
	// an optional image URL for the action.
	Action       string `json:"action"`
	Suffix       string `json:"suffix"`
	ActionImgURL string `json:"action_img_url"`
	// Duration is the group_ban length in seconds; 0 means lift_ban.
	Duration Int64 `json:"duration"`

	Raw []byte `json:"-"`
}

// ActionResponse is the shell of an OneBot action response.
type ActionResponse struct {
	Status  string          `json:"status"`
	Retcode int             `json:"retcode"`
	Data    json.RawMessage `json:"data"`
	Echo    string          `json:"echo"`
	Message string          `json:"message"`
	Wording string          `json:"wording"`
}

func textSegment(text string) Segment {
	return Segment{Type: "text", Data: map[string]any{"text": text}}
}

// Text builds a text segment.
func Text(text string) Segment { return textSegment(text) }

// At builds an at segment.
func At(qq int64) Segment {
	return Segment{Type: "at", Data: map[string]any{"qq": strconv.FormatInt(qq, 10)}}
}

// Reply builds a reply segment.
func Reply(messageID int64) Segment {
	return Segment{Type: "reply", Data: map[string]any{"id": strconv.FormatInt(messageID, 10)}}
}

func dataString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return fmt.Sprint(t)
	}
}

func dataInt64(m map[string]any, key string) int64 {
	s := strings.TrimSpace(dataString(m, key))
	if s == "" || s == "all" {
		return 0
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}
