package reply

import (
	"sync"
	"time"

	"github.com/2erTwo6/mebot/internal/model"
)

// presenceTracker remembers when the bot last spoke in each group. The
// scenario mechanism is driven by actual outgoing bot messages, not by
// OneBot's self echoes, so every send path calls MarkBotSpoke.
type presenceTracker struct {
	mu   sync.Mutex
	last map[int64]time.Time
}

func newPresenceTracker() *presenceTracker {
	return &presenceTracker{last: make(map[int64]time.Time)}
}

func (p *presenceTracker) mark(groupID int64, at time.Time) {
	if p == nil || groupID == 0 {
		return
	}
	p.mu.Lock()
	p.last[groupID] = at
	p.mu.Unlock()
}

func (p *presenceTracker) within(groupID int64, window time.Duration, now time.Time) bool {
	if p == nil || groupID == 0 || window <= 0 {
		return false
	}
	p.mu.Lock()
	at, ok := p.last[groupID]
	p.mu.Unlock()
	if !ok {
		return false
	}
	return !at.Add(window).Before(now)
}

// MarkBotSpoke refreshes the scenario window for one group. It must be called
// after any successful bot message, including normal replies, repeats,
// proactive replies and command output.
func (e *Engine) MarkBotSpoke(groupID int64) {
	if e == nil {
		return
	}
	e.presence.mark(groupID, e.nowTime())
}

// ProactiveReason decides whether a group message that matched no explicit
// trigger enters a proactive path. The scenario window wins over the random
// roll: when the bot has just spoken, every message is rated by the judge
// model, so there is no reason to spend a probability roll on it.
func (e *Engine) ProactiveReason(groupID int64) model.TriggerReason {
	if e == nil || e.cfg == nil || groupID == 0 {
		return ""
	}
	if e.GroupMuted(groupID) {
		return ""
	}
	cfg := e.cfg.Groups.Proactive
	if cfg.Scenario.Enabled {
		window := cfg.Scenario.Window.D()
		if window > 0 && e.presence.within(groupID, window, e.nowTime()) {
			return model.TriggerScenario
		}
	}
	if cfg.Probability.Enabled && cfg.Probability.Threshold > 0 {
		if e.randomFloat()*100 < cfg.Probability.Threshold {
			return model.TriggerProbability
		}
	}
	return ""
}
