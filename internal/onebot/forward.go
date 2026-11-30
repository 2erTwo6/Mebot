package onebot

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ForwardTextThreshold is the character count above which outgoing text is
// sent as a merged-forward chat record instead of one ordinary message. It
// follows AstrBot's aiocqhttp policy (1500 characters, not bytes).
const ForwardTextThreshold = 1500

// ShouldForwardText reports whether text should use a merged forward.
func ShouldForwardText(text string) bool {
	return utf8.RuneCountInString(text) > ForwardTextThreshold
}

// ForwardNode builds one OneBot v11 node segment for a merged forward.
func ForwardNode(senderName string, senderID int64, content []Segment) Segment {
	return Segment{
		Type: "node",
		Data: map[string]any{
			"user_id":  strconv.FormatInt(senderID, 10),
			"nickname": senderName,
			"content":  content,
		},
	}
}

// SendGroupForward sends content as one merged-forward chat record.
func (s *Server) SendGroupForward(ctx context.Context, groupID int64, senderName string, content []Segment) (int64, error) {
	ctx, cancel := withDefaultTimeout(ctx, 30*time.Second)
	defer cancel()
	node := ForwardNode(senderName, s.SelfID(), content)
	data, err := s.Call(ctx, "send_group_forward_msg", map[string]any{
		"group_id": groupID,
		"messages": []Segment{node},
	})
	if err != nil {
		return 0, err
	}
	return parseMessageID(data)
}

// SendPrivateForward sends content as one merged-forward chat record.
func (s *Server) SendPrivateForward(ctx context.Context, userID int64, senderName string, content []Segment) (int64, error) {
	ctx, cancel := withDefaultTimeout(ctx, 30*time.Second)
	defer cancel()
	node := ForwardNode(senderName, s.SelfID(), content)
	data, err := s.Call(ctx, "send_private_forward_msg", map[string]any{
		"user_id":  userID,
		"messages": []Segment{node},
	})
	if err != nil {
		return 0, err
	}
	return parseMessageID(data)
}

// ForwardNode is one message inside a merged-forward chat record returned by
// get_forward_msg.
type ForwardMessage struct {
	MessageID Int64     `json:"message_id"`
	UserID    Int64     `json:"user_id"`
	Time      int64     `json:"time"`
	Sender    Sender    `json:"sender"`
	Message   []Segment `json:"message"`
}

// GetForwardMessages fetches and decodes a merged-forward chat record. SnowLuma
// accepts the forward resource id under `id`.
func (s *Server) GetForwardMessages(ctx context.Context, id string) ([]ForwardMessage, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, fmt.Errorf("forward id is empty")
	}
	ctx, cancel := withDefaultTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := s.Call(ctx, "get_forward_msg", map[string]any{"id": id})
	if err != nil {
		return nil, err
	}
	var result struct {
		Messages []ForwardMessage `json:"messages"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decode forward messages: %w", err)
	}
	return result.Messages, nil
}
