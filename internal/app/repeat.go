package app

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/2erTwo6/mebot/internal/model"
	"github.com/2erTwo6/mebot/internal/onebot"
)

const groupRepeatDelay = time.Second

// repeatTracker remembers the last pure-text message in each group. A bot
// echo is emitted once per uninterrupted run of the same text when two
// different users participate.
type repeatTracker struct {
	mu     sync.Mutex
	groups map[int64]*repeatState
}

type repeatState struct {
	lastText     string
	lastSenderID int64
	echoed       bool
}

func newRepeatTracker() *repeatTracker {
	return &repeatTracker{groups: make(map[int64]*repeatState)}
}

// observe feeds one group message into the tracker. text must be empty for
// messages that are not pure text; those break the consecutive run.
func (r *repeatTracker) observe(groupID, senderID int64, text string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if groupID == 0 || senderID == 0 || text == "" {
		if groupID != 0 {
			delete(r.groups, groupID)
		}
		return "", false
	}

	st := r.groups[groupID]
	if st == nil {
		st = &repeatState{}
		r.groups[groupID] = st
	}

	if st.lastText != text {
		st.lastText = text
		st.lastSenderID = senderID
		st.echoed = false
		return "", false
	}

	differentUser := st.lastSenderID != senderID
	st.lastSenderID = senderID
	if differentUser && !st.echoed {
		st.echoed = true
		return text, true
	}
	return "", false
}

// observeGroupRepeat inspects a parsed group message and schedules the bot's
// echo when the current message and the immediately preceding group message
// are the same pure text from two different users.
func (a *App) observeGroupRepeat(ctx context.Context, p *onebot.Parsed, session *model.Session) {
	text, ok := pureText(p)
	if !ok {
		a.repeat.observe(p.PeerID, p.SenderID, "")
		return
	}
	echo, shouldEcho := a.repeat.observe(p.PeerID, p.SenderID, text)
	if !shouldEcho {
		return
	}
	// Keep shutdown deterministic without tying the delayed send to the
	// lifetime of the triggering event's context.
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	time.AfterFunc(groupRepeatDelay, func() {
		defer cancel()
		messageID, err := a.onebot.SendGroup(sendCtx, p.PeerID, []onebot.Segment{onebot.Text(echo)})
		if err != nil {
			a.log.Error("send group repeat", "group_id", p.PeerID, "err", err)
			return
		}
		a.persistGroupRepeat(sendCtx, session, echo, messageID)
		a.reply.MarkBotSpoke(p.PeerID)
	})
}

// persistGroupRepeat records the echoed message just like a normal assistant
// reply, so later group model turns see that the bot participated. During
// amnesia it belongs only to the ephemeral context.
func (a *App) persistGroupRepeat(ctx context.Context, session *model.Session, text string, platformMessageID int64) {
	var mid *int64
	if platformMessageID != 0 {
		v := platformMessageID
		mid = &v
	}
	if a.reply != nil && a.reply.AmnesiaActive(session.ID) {
		a.reply.AppendAmnesiaAssistant(session.ID, text, mid, "")
		return
	}
	now := time.Now().UnixMilli()
	msg := &model.Message{
		SessionID:         session.ID,
		Role:              "assistant",
		SenderName:        a.cfg.BotName,
		Parts:             []model.Part{{Type: model.PartText, Text: text}},
		PlatformMessageID: mid,
		EventTime:         now,
		CreatedAt:         now,
	}
	if _, _, err := a.store.InsertMessageWithImages(ctx, msg, nil); err != nil {
		a.log.Error("store group repeat", "group_id", session.PeerID, "err", err)
		return
	}
	_ = a.store.TouchSessionBotReply(ctx, session.ID, now)
}

// pureText returns the normalized text only when every segment is text.
// Images, forwards, mentions, replies, faces, files and other segment types
// make the message ineligible for repeating.
func pureText(p *onebot.Parsed) (string, bool) {
	if p == nil || p.ForwardExpanded || len(p.Parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, part := range p.Parts {
		if part.Type != model.PartText {
			return "", false
		}
		b.WriteString(part.Text)
	}
	text := strings.TrimSpace(b.String())
	if text == "" {
		return "", false
	}
	return text, true
}
