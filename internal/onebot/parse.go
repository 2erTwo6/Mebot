package onebot

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/2erTwo6/mebot/internal/model"
)

// Parsed is a normalized incoming message, ready for ingestion.
type Parsed struct {
	Event      *Event
	Kind       model.ChatKind
	PeerID     int64
	SenderID   int64
	SenderName string
	// SenderNickname is the sender's QQ account nickname. In groups it can
	// differ from SenderName, which prefers the group card.
	SenderNickname string
	SenderRole     string
	GroupName      string
	MessageID      int64
	TimeMS         int64
	Parts          []model.Part
	Images         []model.ImageRef
	Files          []FileRef
	Forwards       []ForwardRef
	Text           string
	IsSelfEcho     bool
	// ForwardExpanded is set by the app after it successfully fetches at least
	// one forwarded chat record.
	ForwardExpanded bool
}

// ForwardRef points at an incoming merged-forward segment that should be
// expanded through the OneBot get_forward_msg action.
type ForwardRef struct {
	PartIndex int
	ID        string
}

// FileRef points at an incoming file segment that should be downloaded
// before the message is handed to the agents.
type FileRef struct {
	PartIndex int
	Name      string
	URL       string
	Size      int64
}

// Parse normalizes a message event. Meta/notice/request events are rejected.
func Parse(ev *Event) (*Parsed, error) {
	if ev == nil {
		return nil, fmt.Errorf("nil event")
	}
	if ev.PostType != "message" && ev.PostType != "message_sent" {
		return nil, fmt.Errorf("unsupported post_type %q", ev.PostType)
	}
	p := &Parsed{Event: ev, MessageID: int64(ev.MessageID), TimeMS: ev.Time * 1000, IsSelfEcho: ev.PostType == "message_sent"}
	if p.TimeMS == 0 {
		p.TimeMS = time.Now().UnixMilli()
	}
	switch ev.MessageType {
	case "group":
		p.Kind = model.ChatGroup
		p.PeerID = int64(ev.GroupID)
		p.SenderID = int64(ev.UserID)
		p.GroupName = ev.GroupName
		p.SenderRole = model.NormalizeGroupRole(ev.Sender.Role)
		p.SenderNickname = strings.TrimSpace(ev.Sender.Nickname)
		p.SenderName = strings.TrimSpace(ev.Sender.Card)
		if p.SenderName == "" {
			p.SenderName = p.SenderNickname
		}
		if p.SenderID == 0 {
			p.SenderID = int64(ev.Sender.UserID)
		}
	case "private":
		p.Kind = model.ChatPrivate
		p.PeerID = int64(ev.UserID)
		p.SenderID = int64(ev.UserID)
		p.SenderNickname = strings.TrimSpace(ev.Sender.Nickname)
		p.SenderName = p.SenderNickname
		if p.SenderName == "" {
			p.SenderName = strings.TrimSpace(ev.Sender.Card)
		}
		if p.PeerID == 0 {
			p.PeerID = int64(ev.Sender.UserID)
		}
	default:
		return nil, fmt.Errorf("unsupported message_type %q", ev.MessageType)
	}
	if p.PeerID == 0 {
		return nil, fmt.Errorf("message has no peer id")
	}
	for _, seg := range ev.Message {
		switch seg.Type {
		case "text":
			text := dataString(seg.Data, "text")
			if text == "" {
				continue
			}
			p.Parts = append(p.Parts, model.Part{Type: model.PartText, Text: text})
		case "image":
			// SnowLuma surfaces stickers/custom emoji/market faces as image
			// segments with sub_type=1, summary "[动画表情]" or an emoji_id.
			// Group stickers become real images so the caption pipeline can
			// describe them; private stickers stay as decoration text.
			sticker := dataInt64(seg.Data, "sub_type") == 1 ||
				strings.Contains(dataString(seg.Data, "summary"), "动画表情") ||
				strings.TrimSpace(dataString(seg.Data, "emoji_id")) != ""
			if sticker && p.Kind != model.ChatGroup {
				p.Parts = append(p.Parts, model.Part{Type: model.PartFace, Text: "[表情包]"})
				continue
			}
			id := uuid.NewString()
			idx := len(p.Parts)
			p.Parts = append(p.Parts, model.Part{Type: model.PartImage, ImageID: id})
			p.Images = append(p.Images, model.ImageRef{
				PartIndex: idx,
				URL:       strings.TrimSpace(dataString(seg.Data, "url")),
				File:      strings.TrimSpace(dataString(seg.Data, "file")),
				Summary:   strings.TrimSpace(dataString(seg.Data, "summary")),
				IsSticker: sticker,
			})
		case "at":
			qq := dataInt64(seg.Data, "qq")
			name := strings.TrimSpace(dataString(seg.Data, "name"))
			rawQQ := strings.ToLower(strings.TrimSpace(dataString(seg.Data, "qq")))
			if qq == 0 && (rawQQ == "all" || rawQQ == "0") {
				name = "全体成员"
			}
			p.Parts = append(p.Parts, model.Part{Type: model.PartAt, QQ: qq, Name: name})
		case "reply":
			id := dataInt64(seg.Data, "id")
			if id == 0 {
				continue
			}
			p.Parts = append(p.Parts, model.Part{Type: model.PartReply, MessageID: id})
		case "face":
			p.Parts = append(p.Parts, model.Part{Type: model.PartFace, Text: "[表情]"})
		case "mface", "marketface":
			p.Parts = append(p.Parts, model.Part{Type: model.PartFace, Text: "[表情]"})
		case "record":
			p.Parts = append(p.Parts, model.Part{Type: model.PartRecord, Text: "[语音]"})
		case "video":
			p.Parts = append(p.Parts, model.Part{Type: model.PartVideo, Text: "[视频]"})
		case "file":
			name := strings.TrimSpace(dataString(seg.Data, "name"))
			if name == "" {
				name = strings.TrimSpace(dataString(seg.Data, "file"))
			}
			if name == "" {
				name = "file"
			}
			size := dataInt64(seg.Data, "file_size")
			if size == 0 {
				size = dataInt64(seg.Data, "size")
			}
			idx := len(p.Parts)
			p.Parts = append(p.Parts, model.Part{
				Type: model.PartFile, Text: "[文件: " + name + "]", FileName: name, FileSize: size,
			})
			p.Files = append(p.Files, FileRef{
				PartIndex: idx,
				Name:      name,
				URL:       strings.TrimSpace(dataString(seg.Data, "url")),
				Size:      size,
			})
		case "forward":
			id := strings.TrimSpace(dataString(seg.Data, "id"))
			if id == "" {
				id = strings.TrimSpace(dataString(seg.Data, "res_id"))
			}
			if id == "" {
				id = strings.TrimSpace(dataString(seg.Data, "forward_id"))
			}
			idx := len(p.Parts)
			p.Parts = append(p.Parts, model.Part{Type: model.PartForward, Text: "[合并转发]"})
			if id != "" {
				p.Forwards = append(p.Forwards, ForwardRef{PartIndex: idx, ID: id})
			}
		case "json":
			p.Parts = append(p.Parts, model.Part{Type: model.PartCard, Text: cardSummary(seg.Data)})
		case "xml":
			p.Parts = append(p.Parts, model.Part{Type: model.PartCard, Text: "[卡片消息]"})
		case "markdown":
			text := strings.TrimSpace(dataString(seg.Data, "content"))
			if text != "" {
				p.Parts = append(p.Parts, model.Part{Type: model.PartText, Text: text})
			}
		default:
			p.Parts = append(p.Parts, model.Part{Type: model.PartUnknown, Text: fmt.Sprintf("[消息类型: %s]", seg.Type)})
		}
	}
	var text strings.Builder
	for _, part := range p.Parts {
		if part.Type == model.PartText {
			text.WriteString(part.Text)
		}
	}
	p.Text = strings.TrimSpace(text.String())
	return p, nil
}

func cardSummary(data map[string]any) string {
	raw := dataString(data, "data")
	var root map[string]any
	if raw == "" || json.Unmarshal([]byte(raw), &root) != nil {
		return "[卡片消息]"
	}
	title := findCardString(root, "title", 0)
	desc := findCardString(root, "desc", 0)
	switch {
	case title != "" && desc != "":
		return "[卡片: " + title + " - " + desc + "]"
	case title != "":
		return "[卡片: " + title + "]"
	default:
		return "[卡片消息]"
	}
}

func findCardString(v any, key string, depth int) string {
	if depth > 4 {
		return ""
	}
	switch t := v.(type) {
	case map[string]any:
		if s, ok := t[key].(string); ok {
			return strings.TrimSpace(s)
		}
		for _, child := range t {
			if s := findCardString(child, key, depth+1); s != "" {
				return s
			}
		}
	case []any:
		for _, child := range t {
			if s := findCardString(child, key, depth+1); s != "" {
				return s
			}
		}
	}
	return ""
}

// HasAtSelf reports whether the message explicitly mentions the bot.
func (p *Parsed) HasAtSelf() bool {
	self := int64(p.Event.SelfID)
	for _, part := range p.Parts {
		if part.Type == model.PartAt && part.QQ == self && self != 0 {
			return true
		}
	}
	return false
}

// QuoteID returns the first quoted message id, or 0.
func (p *Parsed) QuoteID() int64 {
	for _, part := range p.Parts {
		if part.Type == model.PartReply && part.MessageID != 0 {
			return part.MessageID
		}
	}
	return 0
}
