package incident

import (
	"slices"
	"strings"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
)

// firingSeverityLocked returns the highest severity among st's firing alerts.
// Incident.Severity cannot be used for this: it is the highest severity the
// incident ever had. Caller holds m.mu.
func firingSeverityLocked(st *state) domain.Severity {
	for _, a := range st.active {
		if severityOf(a.ev) == domain.SeverityCritical {
			return domain.SeverityCritical
		}
	}
	return domain.SeverityWarning
}

// rearmEscalationLocked lowers the announced severity once no critical alert
// of st is firing any more, so the next critical one notifies again. Without
// it a warning that stays open for days (an expiring certificate) would hide
// every outage after the first. Caller holds m.mu.
func (st *state) rearmEscalationLocked() {
	if firingSeverityLocked(st) == domain.SeverityWarning {
		st.msgs.announced = domain.SeverityWarning
		st.msgs.escalationAttempts = 0
		st.msgs.escalationRetryAt = time.Time{}
	}
}

// criticalAlertsLocked returns st's confirmed critical alerts, root cause
// first. Caller holds m.mu.
func criticalAlertsLocked(st *state) []domain.AlertEvent {
	var out []domain.AlertEvent
	for _, a := range st.active {
		if a.confirmed && severityOf(a.ev) == domain.SeverityCritical {
			out = append(out, a.ev)
		}
	}
	root := st.inc.RootCause
	slices.SortFunc(out, func(x, y domain.AlertEvent) int {
		if xr, yr := x.Target == root, y.Target == root; xr != yr {
			if xr {
				return -1
			}
			return 1
		}
		return strings.Compare(x.Key(), y.Key())
	})
	return out
}

// escalationPendingLocked reports whether st's chats know it only as a
// warning while a critical alert is firing. An incident whose first alert is
// not delivered yet has none: that alert will show the critical one. Caller
// holds m.mu.
func escalationPendingLocked(st *state) bool {
	return st.msgs.first == firstDelivered && st.msgs.announced == domain.SeverityWarning &&
		len(criticalAlertsLocked(st)) > 0
}

// escalate sends the escalation of st if one is pending and reports whether
// it was delivered (ioWorker only, so it never follows the recovery
// message). While the CURRENT root cause is muted, or after a send that
// failed on every channel, it stays pending and the delivery loop tries
// again.
func (m *Manager) escalate(st *state) bool {
	m.mu.Lock()
	if !m.remindableLocked(st) || !escalationPendingLocked(st) {
		m.mu.Unlock()
		return false
	}
	if m.d.Mute.SuppressesFor(domain.MsgEscalation, st.inc.RootCause) || m.now().Before(st.msgs.escalationRetryAt) {
		m.startHeldLoopLocked()
		m.mu.Unlock()
		return false
	}
	// Claimed before the send: a critical alert that resolves meanwhile
	// arms it again.
	st.msgs.announced = domain.SeverityCritical
	st.msgs.escalating = true
	inc := cloneIncident(st.inc)
	alerts := criticalAlertsLocked(st)
	m.mu.Unlock()

	m.log.Info("warning incident became critical; sending a new message", "incident", inc.ID, "root_cause", inc.RootCause)
	delivered := m.sendReplies(inc, domain.MsgEscalation, notify.RenderEscalation(inc, alerts))

	m.mu.Lock()
	defer m.mu.Unlock()
	st.msgs.escalating = false
	if delivered || len(m.d.Notifiers) == 0 {
		st.msgs.escalationAttempts = 0
		return true
	}
	st.msgs.announced = domain.SeverityWarning
	st.msgs.escalationAttempts++
	wait := retryDelay(st.msgs.escalationAttempts)
	st.msgs.escalationRetryAt = m.now().Add(wait)
	m.startHeldLoopLocked()
	m.log.Warn("escalation not delivered to any channel; will retry", "incident", inc.ID,
		"attempt", st.msgs.escalationAttempts, "retry_in", wait)
	return false
}
