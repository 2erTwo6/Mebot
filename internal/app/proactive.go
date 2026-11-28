package app

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/2erTwo6/mebot/internal/config"
	"github.com/2erTwo6/mebot/internal/model"
)

type proactiveState struct {
	day         string
	count       int
	last        time.Time
	scheduleDay map[string]string
}

// RunProactive periodically considers a low-frequency idle group message. It
// is opt-in (groups.proactive.enabled) and deliberately conservative: the
// trigger is only submitted when the group was recently active, the bot has
// been quiet, the local time is inside the active window, and the per-day cap
// has not been reached. The group model can still answer <silent/>.
func (a *App) RunProactive(ctx context.Context) {
	pc := a.cfg.Groups.Proactive
	if !pc.Enabled {
		return
	}
	interval := pc.CheckInterval.D()
	if interval <= 0 {
		interval = time.Minute
	}
	start, end, err := config.ParseActiveWindow(pc.ActiveWindow)
	if err != nil {
		a.log.Error("invalid proactive active window", "err", err)
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	states := make(map[string]*proactiveState)
	var mu sync.Mutex

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			loc := a.cfg.Loc
			if loc == nil {
				loc = time.Local
			}
			now = now.In(loc)
			minute := now.Hour()*60 + now.Minute()
			within := false
			if start <= end {
				within = minute >= start && minute < end
			} else {
				within = minute >= start || minute < end
			}
			if !within {
				continue
			}
			var sessions []model.Session
			if a.cfg.Groups.AllowAll {
				sessions, err = a.store.ListSessions(ctx, model.ChatGroup)
				if err != nil {
					a.log.Warn("list groups for proactive", "err", err)
					continue
				}
			} else {
				for _, groupID := range a.cfg.Groups.Allow {
					session, err := a.store.GetSession(ctx, fmt.Sprintf("qq:group:%d", groupID))
					if err != nil || session == nil {
						continue
					}
					sessions = append(sessions, *session)
				}
			}
			for i := range sessions {
				session := &sessions[i]
				groupID := session.PeerID
				if session.LastMessageAt == 0 {
					continue
				}
				day := now.Format("2006-01-02")
				clock := now.Format("15:04")
				scheduled := false
				for _, sc := range pc.Schedules {
					if sc.At != clock {
						continue
					}
					mu.Lock()
					st := states[session.ID]
					if st == nil {
						st = &proactiveState{}
						states[session.ID] = st
					}
					if st.scheduleDay == nil {
						st.scheduleDay = make(map[string]string)
					}
					if st.scheduleDay[sc.At] == day {
						mu.Unlock()
						continue
					}
					st.scheduleDay[sc.At] = day
					mu.Unlock()
					scheduled = true
					conv, err := a.store.GetActiveConversation(ctx, session.ID)
					if err != nil || conv == nil {
						break
					}
					a.reply.Submit(model.Trigger{
						SessionID:        session.ID,
						ConversationID:   conv.ID,
						Reason:           model.TriggerSchedule,
						Hint:             sc.Hint,
						GroupName:        session.DisplayName,
						SelfID:           a.onebot.SelfID(),
						At:               now,
						TriggerMessageID: 0,
					}, groupID, session.DisplayName)
					a.log.Info("scheduled group trigger submitted", "group_id", groupID, "at", sc.At)
					break
				}
				if scheduled {
					continue
				}
				nowMS := now.UnixMilli()
				if pc.MinRecent > 0 && nowMS-session.LastMessageAt > pc.MinRecent.D().Milliseconds() {
					continue
				}
				if pc.Cooldown > 0 && session.LastBotReplyAt > 0 &&
					nowMS-session.LastBotReplyAt < pc.Cooldown.D().Milliseconds() {
					continue
				}
				mu.Lock()
				st := states[session.ID]
				if st == nil {
					st = &proactiveState{}
					states[session.ID] = st
				}
				if st.day != day {
					st.day = day
					st.count = 0
				}
				skip := st.count >= pc.DailyCap ||
					(!st.last.IsZero() && now.Sub(st.last) < pc.Cooldown.D())
				if !skip {
					skip = rand.Float64() >= pc.Probability
				}
				if !skip {
					st.count++
					st.last = now
				}
				mu.Unlock()
				if skip {
					continue
				}
				conv, err := a.store.GetActiveConversation(ctx, session.ID)
				if err != nil || conv == nil {
					continue
				}
				a.reply.Submit(model.Trigger{
					SessionID:        session.ID,
					ConversationID:   conv.ID,
					Reason:           model.TriggerIdle,
					GroupName:        session.DisplayName,
					SelfID:           a.onebot.SelfID(),
					At:               now,
					SenderName:       "",
					TriggerMessageID: 0,
				}, groupID, session.DisplayName)
				a.log.Info("proactive group trigger submitted", "group_id", groupID)
			}
		}
	}
}
