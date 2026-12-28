package incident

import (
	"context"
	"fmt"
	"time"

	"github.com/Devterse/TerseWatch/internal/config"
	"github.com/Devterse/TerseWatch/internal/domain"
)

// Restore reloads open incidents from the store. Their firing alerts are
// unconfirmed until the rule engine fires them again; after RestoreGrace the
// unconfirmed ones are dropped (see ReconcileRestored). An incident without
// message refs while every notifier is editable never had its first alert
// delivered: it is restored as held (sent once re-confirmed, no recovery
// otherwise).
func (m *Manager) Restore(ctx context.Context) error {
	incs, err := m.d.Store.OpenIncidents(ctx)
	if err != nil {
		return fmt.Errorf("restore open incidents: %w", err)
	}
	var restored []*state
	for _, inc := range incs {
		ic := domain.IncidentContext{Incident: inc, CreatedAt: inc.StartedAt}
		lctx, cancel := context.WithTimeout(ctx, m.d.StoreTimeout)
		if loaded, err := m.d.Store.LoadContext(lctx, inc.ID); err == nil {
			ic = loaded
		}
		cancel()
		m.mu.Lock()
		st := m.newState(inc)
		close(st.created)
		for _, a := range inc.Alerts {
			if a.State == domain.AlertResolved {
				continue
			}
			st.active[a.Key()] = &activeAlert{ev: a, confirmed: false}
		}
		for _, r := range inc.Messages {
			st.msgs.sentTo[r.Channel] = true
		}
		st.ctx.ic = ic
		st.ctx.ready = true
		st.msgs.first = firstDelivered
		st.msgs.announced = firingSeverityLocked(st)
		st.ai.schedGen = 0 // already analysed (or not) before the restart
		if len(inc.Messages) == 0 && m.allEditable() {
			// No ref although every channel tracks its messages: the
			// first alert was never delivered (held by a mute, which a
			// restart clears, or failed everywhere). Send it once an
			// alert is re-confirmed.
			st.msgs.first = firstHeld
			st.ai.schedGen = -1
			m.startHeldLoopLocked()
		}
		st.msgs.lastText = m.compose(st)
		st.markPostDone() // captured (or lost) before the restart
		m.open[st.lid] = st
		m.mu.Unlock()
		restored = append(restored, st)
	}
	for _, st := range restored {
		m.startReminders(st) // next reminder on the schedule from StartedAt; missed ones are not replayed
	}
	if len(restored) == 0 {
		return nil
	}
	m.sweepWG.Add(1)
	go func() {
		defer m.sweepWG.Done()
		t := time.NewTimer(m.d.RestoreGrace)
		defer t.Stop()
		select {
		case <-m.base.Done():
			return
		case <-t.C:
		}
		m.ReconcileRestored(m.base)
	}()
	return nil
}

// ReconcileRestored drops restored alerts that the rule engine has not
// re-confirmed. Incidents left without active alerts are resolved with a
// recovery message noting they recovered while TerseWatch was down. It is
// called automatically RestoreGrace after Restore.
func (m *Manager) ReconcileRestored(ctx context.Context) {
	now := m.now()
	var resolved, changed []*state
	m.mu.Lock()
	for _, lid := range m.sortedLIDs() {
		st := m.open[lid]
		dropped := false
		for k, a := range st.active {
			if a.confirmed {
				continue
			}
			delete(st.active, k)
			ev := a.ev
			ev.State = domain.AlertResolved
			ev.At = now
			upsertAlert(&st.inc, ev, st.active)
			dropped = true
		}
		if !dropped {
			continue
		}
		st.version++
		st.rearmEscalationLocked()
		if len(st.active) == 0 {
			st.inc.Status = domain.IncidentResolved
			st.inc.ResolvedAt = &now
			delete(m.open, lid)
			resolved = append(resolved, st)
		} else {
			changed = append(changed, st)
		}
	}
	m.mu.Unlock()
	for _, st := range changed {
		m.kick(st)
	}
	for _, st := range resolved {
		m.log.Info("restored incident not re-confirmed; auto-resolved", "root_cause", st.inc.RootCause)
		m.finish(st, true)
	}
}

// minRestoreGrace is the smallest re-confirmation window after a restart.
const minRestoreGrace = 10 * time.Minute

// RestoreGraceFor returns how long restored alerts wait for the rule engine
// to fire them again after a restart. The engine starts empty: a threshold
// rule fires again only after its first observation (up to one collection
// interval, plus the collect timeout, after start), its `for` duration and
// one more interval (the check runs on each observation). So the window is
// max(rule.For) + 2 × the slowest collection interval + the collect timeout
// + 1m margin, and never less than 10m. Trend rules open no incidents and
// are ignored.
func RestoreGraceFor(rules []config.Rule, iv config.Intervals) time.Duration {
	var maxFor time.Duration
	for _, r := range rules {
		if r.IsTrend() {
			continue
		}
		maxFor = max(maxFor, r.For.D())
	}
	slowest := max(iv.Liveness.D(), iv.Metrics.D(), iv.Heavy.D(), iv.Stream.D())
	return max(minRestoreGrace, maxFor+2*slowest+iv.Timeout.D()+time.Minute)
}

// allEditable reports whether every notifier returns message refs, so an
// incident without refs was certainly never delivered.
func (m *Manager) allEditable() bool {
	if len(m.d.Notifiers) == 0 {
		return false
	}
	for _, n := range m.d.Notifiers {
		if _, ok := n.(domain.EditableNotifier); !ok {
			return false
		}
	}
	return true
}
