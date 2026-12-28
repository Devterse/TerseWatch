package incident

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
)

// dependsOn reports whether a transitively depends on b in dep (direct
// depends_on edges).
func dependsOn(dep map[string][]string, a, b string) bool {
	seen := map[string]bool{}
	stack := append([]string(nil), dep[a]...)
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n == b {
			return true
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		stack = append(stack, dep[n]...)
	}
	return false
}

// firingKind is what handleFiring does with a firing alert.
type firingKind int

const (
	// firingOpen opens a new incident rooted at the alert's target.
	firingOpen firingKind = iota
	// firingDuplicate refreshes an alert already active in an incident.
	firingDuplicate
	// firingAttachRoot adds the alert to the incident its target is the
	// root cause of.
	firingAttachRoot
	// firingAttachImpact adds the alert to an incident as impact: its
	// target is already impacted there or depends on one of its members.
	firingAttachImpact
	// firingReroot makes the alert's target the new root cause of every
	// incident whose root depends on it, merging them into the first.
	firingReroot
)

// firingView is the part of one open incident that decideFiring reads.
type firingView struct {
	hasAlert bool     // the firing alert's key is active in the incident
	root     string   // RootCause
	impacted []string // Impacted
}

// firingDecision is decideFiring's result. incident and reroot index the
// views passed to decideFiring.
type firingDecision struct {
	kind      firingKind
	incident  int   // duplicate, attach: the incident to update
	newMember bool  // attach: the target joins the incident (context rebuild)
	reroot    []int // reroot: the incidents to re-root; the first survives
}

// decideFiring decides, without side effects, what a firing alert for
// target does given the open incidents (in lid order) and the depends_on
// graph dep. Precedence: an incident already holding the alert
// (duplicate), then the first incident with target as a member or with a
// member target depends on (attach), then every incident whose root
// depends on target (reroot), else a new incident (open).
func decideFiring(views []firingView, target string, dep map[string][]string) firingDecision {
	for i, v := range views {
		if v.hasAlert {
			return firingDecision{kind: firingDuplicate, incident: i}
		}
	}
	var reroot []int
	for i, v := range views {
		if v.root == target {
			return firingDecision{kind: firingAttachRoot, incident: i}
		}
		if slices.Contains(v.impacted, target) {
			return firingDecision{kind: firingAttachImpact, incident: i}
		}
		if dependsOn(dep, target, v.root) || slices.ContainsFunc(v.impacted, func(member string) bool { return dependsOn(dep, target, member) }) {
			return firingDecision{kind: firingAttachImpact, incident: i, newMember: true}
		}
		if dependsOn(dep, v.root, target) {
			reroot = append(reroot, i)
		}
	}
	if len(reroot) > 0 {
		return firingDecision{kind: firingReroot, reroot: reroot}
	}
	return firingDecision{kind: firingOpen}
}

// handleFiring decides under m.mu what a firing alert does (decideFiring),
// applies the in-memory transition, releases m.mu and then performs the
// I/O. Only a new incident blocks the caller (first alert).
func (m *Manager) handleFiring(ctx context.Context, ev domain.AlertEvent) error {
	m.mu.Lock()
	lids := m.sortedLIDs()
	views := make([]firingView, len(lids))
	for i, lid := range lids {
		st := m.open[lid]
		_, has := st.active[ev.Key()]
		views[i] = firingView{hasAlert: has, root: st.inc.RootCause, impacted: st.inc.Impacted}
	}
	d := decideFiring(views, ev.Target, m.dep)

	switch d.kind {
	case firingDuplicate:
		st := m.open[lids[d.incident]]
		wasConfirmed := refireLocked(st, ev)
		id := st.inc.ID
		m.mu.Unlock()
		if !wasConfirmed {
			m.log.Info("restored alert re-confirmed", "incident", id, "target", ev.Target, "rule", ev.Rule)
		}
		m.kick(st)
		return nil

	case firingAttachRoot, firingAttachImpact:
		st := m.open[lids[d.incident]]
		rebuild := attachLocked(st, ev, d.newMember)
		id := st.inc.ID
		m.mu.Unlock()
		m.log.Info("alert attached to incident", "incident", id, "target", ev.Target, "rule", ev.Rule)
		m.kick(st)
		if rebuild {
			m.rebuildAfterAttach(st)
		}
		return nil

	case firingReroot:
		victims := make([]*state, len(d.reroot))
		for i, idx := range d.reroot {
			victims[i] = m.open[lids[idx]]
		}
		survivor, others, oldRoot := m.reRootLocked(victims, ev)
		m.mu.Unlock()
		m.afterReRoot(survivor, others, oldRoot, ev)
		return nil

	default:
		st := m.openLocked(ev)
		m.mu.Unlock()
		return m.openNew(ctx, st)
	}
}

// refireLocked records a repeat of an alert already active in st and
// reports whether it was confirmed before (false: restored, now
// re-confirmed). Caller holds m.mu.
func refireLocked(st *state, ev domain.AlertEvent) bool {
	a := st.active[ev.Key()]
	wasConfirmed := a.confirmed
	a.ev = ev
	a.confirmed = true
	upsertAlert(&st.inc, ev, st.active)
	st.version++
	return wasConfirmed
}

// attachLocked adds ev to st; newMember adds its target to Impacted. It
// reports whether the caller won the context rebuild (see
// rebuildAfterAttach). Caller holds m.mu.
func attachLocked(st *state, ev domain.AlertEvent, newMember bool) bool {
	st.active[ev.Key()] = &activeAlert{ev: ev, confirmed: true}
	upsertAlert(&st.inc, ev, st.active)
	rebuild := false
	if newMember {
		st.inc.Impacted = append(st.inc.Impacted, ev.Target)
		// New member: the frozen context lacks its changes, baseline,
		// rule and snapshot evidence. Start a new generation (stale
		// builds and analyses are discarded) and rebuild.
		st.bumpGen()
		rebuild = st.ctx.rebuild.start()
	}
	if severityOf(ev) == domain.SeverityCritical {
		st.inc.Severity = domain.SeverityCritical
	}
	st.version++
	return rebuild
}

// openLocked registers a new incident rooted at ev.Target. Caller holds
// m.mu; openNew persists and announces it.
func (m *Manager) openLocked(ev domain.AlertEvent) *state {
	started := ev.Since
	if started.IsZero() {
		started = ev.At
	}
	if started.IsZero() {
		started = m.now()
	}
	st := m.newState(domain.Incident{
		Signature: domain.IncidentSignature{RootCause: ev.Target, Rule: ev.Rule, Signal: ev.Signal},
		RootCause: ev.Target,
		Severity:  severityOf(ev),
		Status:    domain.IncidentOpen,
		Summary:   summaryOf(ev),
		StartedAt: started,
	})
	st.active[ev.Key()] = &activeAlert{ev: ev, confirmed: true}
	upsertAlert(&st.inc, ev, st.active)
	st.ctx.ic = domain.IncidentContext{Incident: cloneIncident(st.inc), CreatedAt: m.now()}
	m.open[st.lid] = st
	return st
}

// reRootLocked mutates in-memory state for a re-root. Caller holds m.mu.
func (m *Manager) reRootLocked(victims []*state, ev domain.AlertEvent) (*state, []*state, string) {
	survivor, others := victims[0], victims[1:]
	oldRoot := survivor.inc.RootCause
	var impacted []string
	for _, v := range victims {
		for _, t := range involvedTargets(v.inc) {
			if t != ev.Target && !slices.Contains(impacted, t) {
				impacted = append(impacted, t)
			}
		}
	}
	for _, o := range others {
		for k, a := range o.active {
			survivor.active[k] = a
			upsertAlert(&survivor.inc, a.ev, survivor.active)
		}
		if o.inc.StartedAt.Before(survivor.inc.StartedAt) {
			survivor.inc.StartedAt = o.inc.StartedAt
		}
		if o.inc.Severity == domain.SeverityCritical {
			survivor.inc.Severity = domain.SeverityCritical
		}
		// An escalation still being sent may fail, and o would not retry it
		// once merged: the survivor then notifies itself. A rare second
		// message is better than none.
		if o.msgs.first == firstDelivered && o.msgs.announced == domain.SeverityCritical && !o.msgs.escalating {
			survivor.msgs.announced = domain.SeverityCritical // o's message already notified it
		}
		o.active = map[string]*activeAlert{}
		o.mergedInto = survivor
		o.inc.Status = domain.IncidentMerged
		now := m.now()
		o.inc.ResolvedAt = &now
		o.bumpGen()
		o.version++
		o.markPostDone()
		o.stopRemindersLocked()
		delete(m.open, o.lid)
	}
	survivor.active[ev.Key()] = &activeAlert{ev: ev, confirmed: true}
	upsertAlert(&survivor.inc, ev, survivor.active)
	survivor.inc.RootCause = ev.Target
	survivor.inc.Impacted = impacted
	survivor.inc.Signature = domain.IncidentSignature{RootCause: ev.Target, Rule: ev.Rule, Signal: ev.Signal}
	survivor.inc.Summary = summaryOf(ev)
	if severityOf(ev) == domain.SeverityCritical {
		survivor.inc.Severity = domain.SeverityCritical
	}
	survivor.bumpGen()
	survivor.version++
	return survivor, others, oldRoot
}

// afterReRoot performs the I/O of a re-root in the background, detached
// from the caller's context.
//
//nolint:contextcheck // detached background work by design (see internal/incident doc); each I/O is bounded by StoreTimeout/SendTimeout
func (m *Manager) afterReRoot(survivor *state, others []*state, oldRoot string, ev domain.AlertEvent) {
	for _, o := range others {
		m.kick(o) // persist Status=merged and edit its message
	}
	m.kick(survivor) // an escalation does not wait for the context rebuild
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		<-survivor.created
		m.mu.Lock()
		if survivor.failed {
			m.mu.Unlock()
			return
		}
		inc := cloneIncident(survivor.inc)
		gen := survivor.ctx.gen
		reuse := maps.Clone(survivor.ctx.snaps)
		m.mu.Unlock()
		m.log.Info("incident re-rooted", "incident", inc.ID, "old_root", oldRoot, "new_root", ev.Target, "merged", len(others))

		ic, snaps, err := m.buildContext(context.Background(), inc, reuse)
		if err != nil {
			ic = domain.IncidentContext{Incident: inc, CreatedAt: m.now()}
		}
		m.setContext(survivor, ic, snaps, gen)
		m.kick(survivor)

		// Decide under m.mu with the current root. A first alert not decided
		// yet is left to openNew, which decides with the current root too.
		m.mu.Lock()
		delivered := len(survivor.msgs.sentTo) > 0
		release := !delivered && survivor.msgs.undelivered() && m.decideFirstLocked(survivor)
		m.mu.Unlock()
		switch {
		case delivered:
			m.followUp(survivor, fmt.Sprintf("🔁 #%d root cause 재지정: %s → %s", inc.ID, oldRoot, ev.Target))
			m.scheduleAnalysis(survivor)
		case release:
			// First alert was held for the old root (or failed everywhere):
			// alert now with the new one.
			if m.sendFirst(survivor) {
				m.scheduleAnalysis(survivor)
			}
			m.kick(survivor)
		}
	}()
}

// rebuildAfterAttach rebuilds and saves the context of st after new targets
// attached (the caller won st.ctx.rebuild.start). It waits AttachCoalesce
// first so a burst of dependents costs one rebuild; attaches during a build
// cause one more pass. Then the message is edited and the AI analysis
// rescheduled. Detached from the caller's context.
//
//nolint:contextcheck // detached background work by design (see internal/incident doc); each I/O is bounded by StoreTimeout/SendTimeout
func (m *Manager) rebuildAfterAttach(st *state) {
	type input struct {
		inc   domain.Incident
		gen   int
		reuse map[string][]domain.EvidenceItem
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		<-st.created
		ok := sleepCtx(m.base, m.d.AttachCoalesce)
		built := runPasses(m, &st.ctx.rebuild, func() (input, bool) {
			in := input{inc: cloneIncident(st.inc), gen: st.ctx.gen, reuse: maps.Clone(st.ctx.snaps)}
			return in, ok && !st.failed && st.mergedInto == nil
		}, func(in input) {
			m.log.Info("rebuilding incident context after attach", "incident", in.inc.ID, "impacted", in.inc.Impacted)
			ic, snaps, err := m.buildContext(context.Background(), in.inc, in.reuse)
			if err != nil {
				ic = domain.IncidentContext{Incident: in.inc, CreatedAt: m.now()}
			}
			m.setContext(st, ic, snaps, in.gen)
		})
		if built {
			m.kick(st)
			m.scheduleAnalysis(st)
		}
	}()
}

func (m *Manager) handleResolved(ev domain.AlertEvent) {
	key := ev.Key()
	m.mu.Lock()
	var st *state
	for _, lid := range m.sortedLIDs() {
		if _, ok := m.open[lid].active[key]; ok {
			st = m.open[lid]
			break
		}
	}
	if st == nil {
		m.mu.Unlock()
		m.log.Debug("resolved alert without open incident", "target", ev.Target, "rule", ev.Rule)
		return
	}
	prev := st.active[key].ev
	delete(st.active, key)
	st.rearmEscalationLocked()
	rec := prev
	rec.State = domain.AlertResolved
	if !ev.At.IsZero() {
		rec.At = ev.At
	}
	upsertAlert(&st.inc, rec, st.active)
	st.version++
	if len(st.active) > 0 {
		m.mu.Unlock()
		m.kick(st)
		return
	}
	at := ev.At
	if at.IsZero() {
		at = m.now()
	}
	st.inc.Status = domain.IncidentResolved
	st.inc.ResolvedAt = &at
	delete(m.open, st.lid)
	m.mu.Unlock()
	m.finish(st, false)
}

// upsertAlert keeps one Alerts entry per alert key (latest state/value/at)
// and caps the list at MaxAlertsPerIncident, evicting the oldest inactive
// entries first.
func upsertAlert(inc *domain.Incident, ev domain.AlertEvent, active map[string]*activeAlert) {
	key := ev.Key()
	for i := range inc.Alerts {
		if inc.Alerts[i].Key() == key {
			if ev.Since.IsZero() {
				ev.Since = inc.Alerts[i].Since
			}
			inc.Alerts[i] = ev
			return
		}
	}
	inc.Alerts = append(inc.Alerts, ev)
	for len(inc.Alerts) > MaxAlertsPerIncident {
		idx := 0
		for i, a := range inc.Alerts {
			if _, ok := active[a.Key()]; !ok {
				idx = i
				break
			}
		}
		inc.Alerts = slices.Delete(inc.Alerts, idx, idx+1)
	}
}

func severityOf(ev domain.AlertEvent) domain.Severity {
	if ev.Severity == "" {
		return domain.SeverityCritical
	}
	return ev.Severity
}

func summaryOf(ev domain.AlertEvent) string {
	if ev.Message != "" {
		return ev.Message
	}
	return notify.FormatAlert(ev)
}
