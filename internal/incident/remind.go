package incident

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
)

// reminders is the reminder schedule of one incident. stop is closed (once,
// under Manager.mu) when the incident leaves the open set: recovery or merge.
type reminders struct {
	stop    chan struct{}
	stopped bool
}

// stopRemindersLocked ends st's reminder timer. Caller holds m.mu.
func (st *state) stopRemindersLocked() {
	if !st.remind.stopped {
		st.remind.stopped = true
		close(st.remind.stop)
	}
}

// nextReminder returns the index k and time StartedAt+k·every of the next
// reminder: the first slot strictly after now, after the last one fired
// (k > last) and at least every after the previous reminder (lastAt; zero if
// none). The lastAt bound matters when a merge moves StartedAt earlier: the
// shifted schedule never fires two reminders closer together than every.
// Slots missed while TerseWatch was down are skipped, so a restart never
// fires a burst.
func nextReminder(start, now time.Time, every time.Duration, last int, lastAt time.Time) (int, time.Time) {
	k := 1
	if el := now.Sub(start); el >= 0 {
		k = int(el/every) + 1
	}
	k = max(k, last+1)
	if !lastAt.IsZero() {
		earliest := lastAt.Add(every)
		if el := earliest.Sub(start); el > 0 {
			kk := int(el / every)
			if start.Add(time.Duration(kk) * every).Before(earliest) {
				kk++
			}
			k = max(k, kk)
		}
	}
	return k, start.Add(time.Duration(k) * every)
}

// remindableLocked reports whether st is an open, tracked incident. Caller
// holds m.mu.
func (m *Manager) remindableLocked(st *state) bool {
	return !st.failed && st.inc.ID != 0 && st.mergedInto == nil &&
		st.inc.Status == domain.IncidentOpen && m.open[st.lid] == st
}

// startReminders starts st's reminder timer when Config.RemindEvery > 0: a
// single goroutine per incident that sleeps until the next slot
// (nextReminder, recomputed from the current StartedAt each time, so a
// re-root to an earlier start is followed, but never sooner than every after
// the previous reminder) and then queues the reminder on st's ioWorker. It
// exits on recovery/merge (st.remind.stop) or Shutdown and is tracked by
// sweepWG like the other long-lived timers.
func (m *Manager) startReminders(st *state) {
	every := m.d.Config.RemindEvery.D()
	if every <= 0 {
		return
	}
	m.sweepWG.Add(1)
	go func() {
		defer m.sweepWG.Done()
		last := 0
		var lastAt time.Time
		for {
			m.mu.Lock()
			if !m.remindableLocked(st) {
				m.mu.Unlock()
				return
			}
			now := m.now()
			k, at := nextReminder(st.inc.StartedAt, now, every, last, lastAt)
			m.mu.Unlock()
			select {
			case <-m.base.Done():
				return
			case <-st.remind.stop:
				return
			case <-m.d.After(max(at.Sub(now), 0)):
			}
			if m.base.Err() != nil {
				return // shutting down: no new background work
			}
			last = k
			lastAt = at
			if n := m.now(); n.After(lastAt) {
				lastAt = n // woke late: space the next one from the actual send
			}
			m.mu.Lock()
			st.worker.remind = true
			m.mu.Unlock()
			m.kick(st)
		}
	}()
}

// remind sends one reminder for st (ioWorker only, so it cannot race with
// the recovery message). It is skipped — not deferred — when st is no longer
// open, when its first alert was held by a mute and never delivered, when
// none of its alerts has been (re-)confirmed since a restart, or while the
// incident's CURRENT root cause is muted (global or per-target mute; checked
// under m.mu right before the send).
//
// "현재:" shows the newest stored value of each alert's series (the rule
// engine only reports the value at detection); only confirmed alerts are
// shown.
//
//nolint:contextcheck // detached background work by design (see internal/incident doc)
func (m *Manager) remind(st *state) {
	m.mu.Lock()
	if !m.remindableLocked(st) || st.msgs.undelivered() {
		m.mu.Unlock()
		return
	}
	id := st.inc.ID
	targets := map[string]bool{}
	for _, a := range st.active {
		if a.confirmed && seriesValued(a.ev) {
			targets[a.ev.Target] = true
		}
	}
	confirmed := anyConfirmedLocked(st)
	m.mu.Unlock()
	if !confirmed {
		m.log.Info("reminder skipped: alerts not re-confirmed since restart", "incident", id)
		return
	}

	// I/O first, without the lock.
	qctx, cancel := context.WithTimeout(context.Background(), m.d.StoreTimeout)
	res, err := m.d.Store.Resolutions(qctx, id)
	if err != nil {
		m.log.Warn("load resolutions failed", "incident", id, "err", err)
	}
	latest := map[string][]domain.Metric{}
	for _, t := range slices.Sorted(maps.Keys(targets)) {
		ms, err := m.d.Store.LatestMetrics(qctx, t)
		if err != nil {
			m.log.Warn("load latest metrics for reminder failed", "incident", id, "target", t, "err", err)
			continue
		}
		latest[t] = ms
	}
	cancel()

	// Decide and render with the state as it is now.
	m.mu.Lock()
	if !m.remindableLocked(st) || st.msgs.undelivered() {
		m.mu.Unlock()
		return
	}
	if m.d.Mute.SuppressesFor(domain.MsgReminder, st.inc.RootCause) {
		m.mu.Unlock()
		m.log.Info("reminder muted", "incident", id)
		return
	}
	inc := cloneIncident(st.inc)
	var active []domain.AlertEvent
	for _, a := range st.active {
		if a.confirmed {
			active = append(active, withLatest(a.ev, latest[a.ev.Target]))
		}
	}
	elapsed := m.now().Sub(inc.StartedAt)
	m.mu.Unlock()

	m.log.Info("incident reminder", "incident", id, "elapsed", elapsed.Truncate(time.Minute))
	m.sendReplies(inc, domain.MsgReminder, notify.RenderReminder(inc, elapsed, active, len(res) > 0))
}

// seriesValued reports whether ev's value comes from a stored metric series
// (a threshold-like alert), so a newer stored sample can replace it.
func seriesValued(ev domain.AlertEvent) bool {
	return ev.Metric != "" && ev.Metric != domain.MetricUp && ev.Signal != "down"
}

// withLatest returns ev with Value/At replaced by the newest stored sample of
// its series (same metric and labels) when that sample is newer.
func withLatest(ev domain.AlertEvent, latest []domain.Metric) domain.AlertEvent {
	if !seriesValued(ev) {
		return ev
	}
	for _, mt := range latest {
		if mt.Name == ev.Metric && maps.Equal(mt.Labels, ev.Labels) && mt.At.After(ev.At) {
			ev.Value, ev.At = mt.Value, mt.At
			return ev
		}
	}
	return ev
}
