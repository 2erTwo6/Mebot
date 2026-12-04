package reply

import (
	"sync"
	"time"
)

// muteTracker stores the per-group quiet deadline set by /bz. It is
// intentionally in-memory: a Mebot restart clears active mutes.
type muteTracker struct {
	mu    sync.Mutex
	until map[int64]time.Time
}

func newMuteTracker() *muteTracker {
	return &muteTracker{until: make(map[int64]time.Time)}
}

func (m *muteTracker) set(groupID int64, until time.Time) {
	if m == nil || groupID == 0 {
		return
	}
	m.mu.Lock()
	m.until[groupID] = until
	m.mu.Unlock()
}

func (m *muteTracker) clear(groupID int64) bool {
	if m == nil || groupID == 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, existed := m.until[groupID]
	delete(m.until, groupID)
	return existed
}

func (m *muteTracker) active(groupID int64, now time.Time) bool {
	if m == nil || groupID == 0 {
		return false
	}
	m.mu.Lock()
	until, ok := m.until[groupID]
	if ok && !now.Before(until) {
		delete(m.until, groupID)
		ok = false
	}
	m.mu.Unlock()
	return ok
}

// MuteGroup suppresses the proactive reply mechanisms in one group for d.
// Direct triggers such as @ mentions are not affected.
func (e *Engine) MuteGroup(groupID int64, d time.Duration) {
	if e == nil || groupID == 0 || d <= 0 {
		return
	}
	e.mute.set(groupID, e.nowTime().Add(d))
}

// UnmuteGroup clears a mute and reports whether one was active.
func (e *Engine) UnmuteGroup(groupID int64) bool {
	if e == nil {
		return false
	}
	active := e.mute.active(groupID, e.nowTime())
	e.mute.clear(groupID)
	return active
}

// GroupMuted reports whether proactive replies are currently suppressed.
func (e *Engine) GroupMuted(groupID int64) bool {
	if e == nil {
		return false
	}
	return e.mute.active(groupID, e.nowTime())
}
