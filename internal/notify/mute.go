package notify

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// Mute is a thread-safe, clock-injected alert mute switch. While muted,
// detection, snapshots and incident recording continue; only incident,
// recovery and warning sends are suppressed. Bot replies, AI edits of
// already-sent messages, reports and TerseWatch self-health notices
// (MsgSelf: alerts may be silently broken, which mute must not hide) are
// never suppressed.
//
// Besides the global switch, single targets can be muted (MuteTarget). A
// target mute suppresses the target-scoped kinds (incident, recovery,
// reminder, warning) of messages whose target is muted; for incidents that
// target is the ROOT CAUSE only (see SuppressesFor). Mutes live in memory
// (a restart clears them); expired target mutes are pruned lazily.
//
// A nil *Mute is valid and never muted: every method is safe on it, the
// mute setters do nothing and return a zero expiry / false.
type Mute struct {
	mu      sync.Mutex
	until   time.Time
	targets map[string]time.Time // target -> expiry
	now     func() time.Time
}

// MuteEntry is one active mute. Target "" is the global mute.
type MuteEntry struct {
	Target string
	Until  time.Time
}

// NewMute returns an unmuted Mute. now may be nil (time.Now).
func NewMute(now func() time.Time) *Mute {
	if now == nil {
		now = time.Now
	}
	return &Mute{now: now}
}

// MuteFor mutes for d from now and returns the expiry.
func (m *Mute) MuteFor(d time.Duration) time.Time {
	if m == nil {
		return time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.until = m.now().Add(d)
	return m.until
}

// Unmute clears the global mute and every target mute.
func (m *Mute) Unmute() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.until = time.Time{}
	m.targets = nil
}

// Muted reports whether alerts are muted and until when.
func (m *Mute) Muted() (bool, time.Time) {
	if m == nil {
		return false, time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.until.IsZero() || !m.now().Before(m.until) {
		return false, time.Time{}
	}
	return true, m.until
}

// Suppresses reports whether a message of the given kind must be dropped now.
func (m *Mute) Suppresses(kind domain.MessageKind) bool {
	switch kind {
	case domain.MsgIncident, domain.MsgEscalation, domain.MsgRecovery, domain.MsgWarning:
		muted, _ := m.Muted()
		return muted
	default:
		return false
	}
}

// MuteTarget mutes one target for d from now and returns the expiry. It
// replaces an earlier mute of the same target.
func (m *Mute) MuteTarget(target string, d time.Duration) time.Time {
	if m == nil {
		return time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.targets == nil {
		m.targets = map[string]time.Time{}
	}
	until := m.now().Add(d)
	m.targets[target] = until
	return until
}

// UnmuteTarget clears the mute of one target and reports whether it was
// muted (an expired mute counts as not muted). The global mute is kept.
func (m *Mute) UnmuteTarget(target string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.targets[target]
	delete(m.targets, target)
	return ok && m.now().Before(until)
}

// TargetMuted reports whether target itself is muted and until when. The
// global mute is not considered (see Muted).
func (m *Mute) TargetMuted(target string) (bool, time.Time) {
	if m == nil {
		return false, time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	until, ok := m.targets[target]
	if !ok {
		return false, time.Time{}
	}
	if !m.now().Before(until) {
		delete(m.targets, target) // lazy prune
		return false, time.Time{}
	}
	return true, until
}

// Active returns the active mutes: the global one first (Target ""), then
// target mutes by target name. Expired target mutes are pruned.
func (m *Mute) Active() []MuteEntry {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var out []MuteEntry
	if !m.until.IsZero() && now.Before(m.until) {
		out = append(out, MuteEntry{Until: m.until})
	}
	start := len(out)
	for t, until := range m.targets {
		if !now.Before(until) {
			delete(m.targets, t)
			continue
		}
		out = append(out, MuteEntry{Target: t, Until: until})
	}
	slices.SortFunc(out[start:], func(a, b MuteEntry) int { return strings.Compare(a.Target, b.Target) })
	return out
}

// SuppressesFor reports whether a message of the given kind about target
// must be dropped now: Suppresses(kind), or a target-scoped kind (incident,
// escalation, recovery, reminder, warning) while the global mute is on or target is
// muted. For an incident pass its ROOT CAUSE: a muted impact-only target
// does not suppress an incident whose root cause is unmuted.
func (m *Mute) SuppressesFor(kind domain.MessageKind, target string) bool {
	if m.Suppresses(kind) {
		return true
	}
	switch kind {
	case domain.MsgIncident, domain.MsgEscalation, domain.MsgRecovery, domain.MsgReminder, domain.MsgWarning:
	default:
		return false
	}
	if muted, _ := m.Muted(); muted {
		return true
	}
	muted, _ := m.TargetMuted(target)
	return muted
}
