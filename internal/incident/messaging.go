package incident

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
)

// openNew persists a new incident and sends its first alert.
func (m *Manager) openNew(ctx context.Context, st *state) error {
	m.mu.Lock()
	inc := cloneIncident(st.inc)
	m.mu.Unlock()
	id, err := m.storeCreate(ctx, inc)

	m.mu.Lock()
	if err != nil {
		st.failed = true
		delete(m.open, st.lid)
		alerts := slices.Clone(st.inc.Alerts)
		root := notify.RootImpactLine(st.inc)
		muted := m.d.Mute.SuppressesFor(domain.MsgIncident, st.inc.RootCause) // current root
		close(st.created)
		m.mu.Unlock()
		m.log.Error("create incident failed; sending untracked alert", "target", inc.RootCause, "err", err)
		if !muted {
			text := "🚨 " + root
			for _, a := range alerts {
				text += "\n- " + notify.FormatAlert(a)
			}
			text += "\n(인시던트 저장 실패: 추적되지 않음)"
			m.sendAll(ctx, domain.AlertMessage{Kind: domain.MsgIncident, Text: text})
		}
		return fmt.Errorf("create incident for %s: %w", inc.RootCause, err)
	}
	st.inc.ID = id
	st.persisted = -1 // force a persist of anything attached while creating
	inc = cloneIncident(st.inc)
	gen := st.ctx.gen
	close(st.created)
	m.mu.Unlock()

	m.startPostWindowTimer(st)
	m.startReminders(st)

	// Build the context, waiting at most FirstAlertBudget before alerting.
	type built struct {
		ic    domain.IncidentContext
		snaps map[string][]domain.EvidenceItem
	}
	ch := make(chan built, 1)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ic, snaps, err := m.buildContext(context.WithoutCancel(ctx), inc, nil)
		if err != nil {
			m.log.Warn("build incident context failed", "incident", id, "err", err)
			ic = domain.IncidentContext{Incident: inc, CreatedAt: m.now()}
		}
		ch <- built{ic, snaps}
	}()
	budget := time.NewTimer(m.d.FirstAlertBudget)
	defer budget.Stop()
	select {
	case b := <-ch:
		m.setContext(st, b.ic, b.snaps, gen)
	case <-budget.C:
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			b := <-ch
			m.setContext(st, b.ic, b.snaps, gen)
			m.kick(st) // edit the provisional message with the full context
		}()
	}

	// Decide with the root cause as it is NOW: a re-root during the budget
	// may have changed it (afterReRoot leaves undecided incidents to us).
	m.mu.Lock()
	send := m.decideFirstLocked(st)
	root := st.inc.RootCause
	m.mu.Unlock()
	if !send {
		m.log.Info("incident muted; first alert held", "incident", id, "root_cause", root)
		m.kick(st)
		return nil
	}
	if m.sendFirst(st) {
		m.scheduleAnalysis(st)
	}
	m.kick(st)
	return nil
}

// startPostWindowTimer captures the post-detection metric window once
// MetricWindow has elapsed since detection, unless it was captured earlier
// (recovery, AI analysis) or the manager shuts down. The timer goroutine is
// tracked by sweepWG (not Wait) because it outlives ordinary background work.
func (m *Manager) startPostWindowTimer(st *state) {
	win := m.d.Config.MetricWindow.D()
	m.mu.Lock()
	if win <= 0 {
		st.markPostDone()
	}
	done := st.post.done
	wait := st.post.detectedAt.Add(win).Sub(m.now())
	m.mu.Unlock()
	if done {
		return
	}
	fire := m.d.After(max(wait, 0))
	m.sweepWG.Add(1)
	go func() {
		defer m.sweepWG.Done()
		select {
		case <-m.base.Done():
		case <-st.post.ch:
		case <-fire:
			m.capturePostWindow(st)
		}
	}()
}

// capturePostWindow appends a summary of the fired metrics over
// [detection, min(now, detection+MetricWindow)] to st's context and saves it
// (once per incident). No message is sent for it; the evidence is part of
// the context used by the next edit / analysis. It runs on timers and
// background workers after the triggering event is gone, so it is detached
// from any caller context; StoreTimeout bounds the query.
//
//nolint:contextcheck // detached by design, bounded by StoreTimeout
func (m *Manager) capturePostWindow(st *state) {
	win := m.d.Config.MetricWindow.D()
	m.mu.Lock()
	if !st.markPostDone() || win <= 0 || st.failed || st.mergedInto != nil || st.inc.ID == 0 {
		m.mu.Unlock()
		return
	}
	from := st.post.detectedAt
	to := from.Add(win)
	if now := m.now(); now.Before(to) {
		to = now
	}
	inc := cloneIncident(st.inc)
	m.mu.Unlock()
	if !to.After(from) {
		return
	}
	qctx, cancel := context.WithTimeout(context.Background(), m.d.StoreTimeout)
	items := m.metricWindows(qctx, inc, from, to, true)
	cancel()
	if len(items) == 0 {
		return
	}
	m.mu.Lock()
	st.post.items = items
	if !st.ctx.ready {
		m.mu.Unlock() // setContext appends st.post.items when the build lands
		return
	}
	st.ctx.ic = appendEvidence(st.ctx.ic, items)
	save := st.ctx.ic
	save.Incident = cloneIncident(st.inc)
	m.mu.Unlock()
	m.saveContext(save)
}

// decideFirstLocked decides st's first alert now, with its CURRENT root
// cause. It returns true when the caller must send it (the send is claimed,
// so the first alert never goes out twice). While the root is muted the alert
// is held (firstHeld) and the delivery loop retries it; false is also
// returned when a send was already claimed or delivered. Caller holds m.mu.
func (m *Manager) decideFirstLocked(st *state) bool {
	switch st.msgs.first {
	case firstSending, firstDelivered:
		return false
	}
	if m.d.Mute.SuppressesFor(domain.MsgIncident, st.inc.RootCause) {
		if st.msgs.first != firstHeld {
			st.msgs.first = firstHeld
			m.startHeldLoopLocked()
		}
		return false
	}
	st.msgs.first = firstSending
	return true
}

// heldCheckEvery is how often the delivery loop runs: held first alerts are
// re-checked against the mute (besides every reminder slot), and first
// alerts / edits / escalations that failed are retried once their backoff is
// due.
const heldCheckEvery = time.Minute

// startHeldLoopLocked starts the manager-level delivery loop unless it runs.
// Caller holds m.mu.
func (m *Manager) startHeldLoopLocked() {
	if m.heldLoop || m.base.Err() != nil {
		return
	}
	m.heldLoop = true
	m.sweepWG.Add(1)
	go m.runHeldLoop()
}

// runHeldLoop wakes every heldCheckEvery and kicks the ioWorker of every
// open incident whose first alert is held, whose failed first alert is due
// for a retry (both queue a release check), whose failed edit is due or whose
// escalation was muted or failed. It ends when no open incident needs it (the next hold or failure starts it
// again) or on Shutdown. One goroutine for the whole manager, tracked by
// sweepWG.
func (m *Manager) runHeldLoop() {
	defer m.sweepWG.Done()
	for {
		select {
		case <-m.base.Done():
			m.mu.Lock()
			m.heldLoop = false
			m.mu.Unlock()
			return
		case <-m.d.After(heldCheckEvery):
		}
		m.mu.Lock()
		now := m.now()
		var due []*state
		pending := false
		for _, lid := range m.sortedLIDs() {
			st := m.open[lid]
			escalate := escalationPendingLocked(st)
			if !st.msgs.undelivered() && !st.msgs.editFailed && !escalate {
				continue
			}
			pending = true
			kick := false
			if st.msgs.first == firstHeld || (st.msgs.first == firstRetrying && !now.Before(st.msgs.retryAt)) {
				st.worker.release = true
				kick = true
			}
			if st.msgs.editFailed && !now.Before(st.msgs.editRetryAt) {
				kick = true // pushEdits runs on every worker pass
			}
			if escalate && !now.Before(st.msgs.escalationRetryAt) {
				kick = true // so does escalate
			}
			if kick {
				due = append(due, st)
			}
		}
		if !pending || m.base.Err() != nil {
			m.heldLoop = false
			m.mu.Unlock()
			return
		}
		m.mu.Unlock()
		for _, st := range due {
			m.kick(st)
		}
	}
}

// releaseHeld sends st's undelivered first alert (ioWorker only): a held one
// once its root cause is no longer muted, a failed one once its retry is
// due. It needs an open incident with at least one confirmed alert (a
// restored incident waits for re-confirmation). It reports whether the first
// alert was delivered now.
func (m *Manager) releaseHeld(st *state) bool {
	m.mu.Lock()
	retry := st.msgs.first == firstRetrying
	due := st.msgs.first == firstHeld || (retry && !m.now().Before(st.msgs.retryAt))
	if !due || !m.remindableLocked(st) || !anyConfirmedLocked(st) {
		m.mu.Unlock()
		return false
	}
	send := m.decideFirstLocked(st)
	id, root, attempt := st.inc.ID, st.inc.RootCause, st.msgs.attempts+1
	m.mu.Unlock()
	if !send {
		return false
	}
	if retry {
		m.log.Info("retrying undelivered first alert", "incident", id, "root_cause", root, "attempt", attempt)
	} else {
		m.log.Info("mute ended; sending held first alert", "incident", id, "root_cause", root)
	}
	if !m.sendFirst(st) {
		return false
	}
	m.scheduleAnalysis(st)
	return true
}

// anyConfirmedLocked reports whether st has an active alert confirmed by the
// rule engine since (re)start. Caller holds m.mu.
func anyConfirmedLocked(st *state) bool {
	for _, a := range st.active {
		if a.confirmed {
			return true
		}
	}
	return false
}

// sendFirst sends the first alert of st and records the message refs. It is
// detached from the caller's context on purpose: the rule-based first alert
// must go out even if the event context is cancelled; sendAll applies
// SendTimeout per notifier. When no notifier delivered it (429, 5xx,
// transport errors on every channel) the alert becomes firstRetrying and the
// delivery loop resends it in full after retryDelay; it reports whether the
// alert was delivered.
//
//nolint:contextcheck // detached by design, bounded per send by SendTimeout
func (m *Manager) sendFirst(st *state) bool {
	m.mu.Lock()
	text := m.compose(st)
	id := st.inc.ID
	st.msgs.announced = firingSeverityLocked(st)
	m.mu.Unlock()
	refs, sentTo := m.sendAll(context.Background(), domain.AlertMessage{Kind: domain.MsgIncident, IncidentID: id, Text: text})
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(sentTo) == 0 && len(m.d.Notifiers) > 0 {
		st.msgs.attempts++
		wait := retryDelay(st.msgs.attempts)
		st.msgs.first = firstRetrying
		st.msgs.retryAt = m.now().Add(wait)
		m.startHeldLoopLocked()
		m.log.Warn("first alert not delivered to any channel; will retry", "incident", id,
			"attempt", st.msgs.attempts, "retry_in", wait)
		return false
	}
	st.inc.Messages = append(st.inc.Messages, refs...)
	for k := range sentTo {
		st.msgs.sentTo[k] = true
	}
	st.msgs.first = firstDelivered
	st.msgs.attempts = 0
	st.msgs.lastText = text
	st.version++
	return true
}

// finish queues the recovery of a resolved incident on its ioWorker, which
// captures the post-detection window, persists, edits the first alert and
// then sends the recovery message.
func (m *Manager) finish(st *state, unconfirmed bool) {
	m.mu.Lock()
	st.stopRemindersLocked()
	st.worker.recovery = &recoveryJob{unconfirmed: unconfirmed}
	m.mu.Unlock()
	m.kick(st)
}

// recover sends the recovery message of a resolved incident (ioWorker only,
// after the final persist and edit).
func (m *Manager) recover(st *state, unconfirmed bool) {
	m.mu.Lock()
	inc := cloneIncident(st.inc)
	first := st.msgs.first
	delivered := len(st.msgs.sentTo) > 0
	m.mu.Unlock()
	switch first {
	case firstHeld:
		m.log.Info("recovery not sent: first alert was held by a mute and never delivered", "incident", inc.ID)
		return
	case firstRetrying:
		m.log.Info("recovery not sent: first alert failed on every channel and was never delivered", "incident", inc.ID)
		return
	}

	rctx, cancel := context.WithTimeout(context.Background(), m.d.StoreTimeout)
	res, err := m.d.Store.Resolutions(rctx, inc.ID)
	cancel()
	if err != nil {
		m.log.Warn("load resolutions failed", "incident", inc.ID, "err", err)
	}
	// A delivered first alert always gets its recovery (closes the loop even
	// if the root was muted meanwhile). Only when delivery is unknown (a
	// restored incident whose channels keep no refs) does the mute still
	// apply.
	if !delivered && m.d.Mute.SuppressesFor(domain.MsgRecovery, inc.RootCause) {
		return
	}
	text := notify.RenderRecovery(inc, len(res) > 0)
	if unconfirmed {
		text += "\n(TerseWatch 중단 중 복구되었거나 재시작 후 다시 확인되지 않아 자동 종료됨)"
	}
	m.sendRecovery(inc, text)
}

// sendRecovery replies to the first alert in every chat where it was
// delivered; notifiers without tracked refs get a plain Send.
func (m *Manager) sendRecovery(inc domain.Incident, text string) {
	m.sendReplies(inc, domain.MsgRecovery, text)
}

// chatLister is optionally implemented by notifiers that fan out to several
// chats (Telegram), so replies can reach a chat that missed the first alert.
type chatLister interface {
	ChatIDs() []int64
}

// sendReplies sends text as a reply to the first alert in every chat where
// it was delivered (AlertMessage.ChatID/ReplyTo from the tracked refs);
// notifiers without tracked refs get a plain Send, and configured chats of a
// chatLister without a ref (first send failed there) get a plain message to
// that chat. It reports whether any of them was delivered.
func (m *Manager) sendReplies(inc domain.Incident, kind domain.MessageKind, text string) bool {
	byChannel := map[string][]domain.MessageRef{}
	for _, r := range inc.Messages {
		byChannel[r.Channel] = append(byChannel[r.Channel], r)
	}
	msg := domain.AlertMessage{Kind: kind, IncidentID: inc.ID, Text: text}
	var jobs []outgoing
	for _, n := range m.d.Notifiers {
		refs := byChannel[n.Name()]
		if len(refs) == 0 {
			jobs = append(jobs, outgoing{n: n, msg: msg})
			continue
		}
		hasRef := map[int64]bool{}
		for _, r := range refs {
			reply := msg
			reply.ChatID, reply.ReplyTo = r.ChatID, r.MessageID
			jobs = append(jobs, outgoing{n: n, msg: reply})
			hasRef[r.ChatID] = true
		}
		if cl, ok := n.(chatLister); ok {
			for _, chat := range cl.ChatIDs() {
				if chat != 0 && !hasRef[chat] {
					plain := msg
					plain.ChatID = chat
					jobs = append(jobs, outgoing{n: n, msg: plain})
					hasRef[chat] = true
				}
			}
		}
	}
	return slices.ContainsFunc(m.deliver(context.Background(), jobs), func(o outcome) bool { return o.delivered })
}

// compose renders the current first-alert text of st. Caller holds m.mu.
func (m *Manager) compose(st *state) string {
	if st.mergedInto != nil {
		return fmt.Sprintf("🔁 인시던트 #%d → #%d에 병합됨\nroot cause: %s", st.inc.ID, st.mergedInto.inc.ID, st.mergedInto.inc.RootCause)
	}
	ic := st.ctx.ic
	ic.Incident = cloneIncident(st.inc)
	text := notify.RenderIncident(ic)
	if !st.ctx.ready {
		text += "\n(증거·평소 값 수집 중… 곧 갱신됩니다)"
	}
	if st.ai.text != "" {
		text += "\n\n" + st.ai.text
	}
	return text
}

// editRefs edits every tracked message to text (refs of channels that cannot
// edit are skipped). It reports whether every edit is settled: succeeded, or
// was refused for good (a Telegram 400 such as a deleted message, which a
// retry cannot fix).
func (m *Manager) editRefs(id int64, refs []domain.MessageRef, text string) bool {
	msg := domain.AlertMessage{Kind: domain.MsgIncident, IncidentID: id, Text: text}
	var jobs []outgoing
	for _, r := range refs {
		if n, ok := m.notifier(r.Channel).(domain.EditableNotifier); ok {
			jobs = append(jobs, outgoing{n: n, msg: msg, edit: &r})
		}
	}
	ok := true
	for _, o := range m.deliver(context.Background(), jobs) {
		if o.err != nil && !permanentEditError(o.err) {
			ok = false
		}
	}
	return ok
}

// permanentEditError reports whether a failed edit cannot succeed on retry
// (Telegram 400: message deleted, not found, …).
func permanentEditError(err error) bool {
	var apiErr *notify.APIError
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusBadRequest
}

// followUp sends text as a separate message to notifiers that received the
// first alert but cannot edit it (non-editable, or editable without refs).
func (m *Manager) followUp(st *state, text string) {
	m.mu.Lock()
	msg := domain.AlertMessage{Kind: domain.MsgAnalysis, IncidentID: st.inc.ID, Text: text}
	withRefs := map[string]bool{}
	for _, r := range st.inc.Messages {
		withRefs[r.Channel] = true
	}
	var jobs []outgoing
	for _, n := range m.d.Notifiers {
		if st.msgs.sentTo[n.Name()] && !withRefs[n.Name()] {
			jobs = append(jobs, outgoing{n: n, msg: msg})
		}
	}
	m.mu.Unlock()
	m.deliver(context.Background(), jobs)
}

func (m *Manager) notifier(name string) domain.Notifier {
	for _, n := range m.d.Notifiers {
		if n.Name() == name {
			return n
		}
	}
	return nil
}

// sendAll sends msg through every notifier (tracked where the channel can
// edit) and returns the tracked refs, sorted by channel and chat, plus the
// names of notifiers that delivered.
func (m *Manager) sendAll(ctx context.Context, msg domain.AlertMessage) ([]domain.MessageRef, map[string]bool) {
	jobs := make([]outgoing, len(m.d.Notifiers))
	for i, n := range m.d.Notifiers {
		jobs[i] = outgoing{n: n, msg: msg, tracked: true}
	}
	var refs []domain.MessageRef
	sentTo := map[string]bool{}
	for i, r := range m.deliver(ctx, jobs) {
		refs = append(refs, r.refs...)
		if r.delivered {
			sentTo[jobs[i].n.Name()] = true
		}
	}
	sort.SliceStable(refs, func(i, j int) bool {
		if refs[i].Channel != refs[j].Channel {
			return refs[i].Channel < refs[j].Channel
		}
		return refs[i].ChatID < refs[j].ChatID
	})
	return refs, sentTo
}

// outgoing is one notifier call of a fan-out.
type outgoing struct {
	n       domain.Notifier
	msg     domain.AlertMessage
	edit    *domain.MessageRef // edit this message (n must be editable) instead of sending
	tracked bool               // send with SendTracked when n is editable
}

// outcome is the result of one outgoing call.
type outcome struct {
	refs      []domain.MessageRef // tracked refs (SendTracked only)
	delivered bool                // succeeded, or returned refs despite a partial failure
	err       error               // the call's error (nil on success)
}

// deliver performs every call in parallel, each with its own SendTimeout
// (not cancelled with ctx), logs failures and returns the outcomes in job
// order. It is the only place the Manager calls a notifier.
func (m *Manager) deliver(ctx context.Context, jobs []outgoing) []outcome {
	out := make([]outcome, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.d.SendTimeout)
			defer cancel()
			var (
				refs []domain.MessageRef
				err  error
			)
			en, editable := j.n.(domain.EditableNotifier)
			switch {
			case j.edit != nil && editable:
				err = en.Edit(sctx, *j.edit, j.msg)
			case j.edit != nil:
				return // not editable: nothing to do
			case j.tracked && editable:
				refs, err = en.SendTracked(sctx, j.msg)
			default:
				err = j.n.Send(sctx, j.msg)
			}
			if err != nil {
				op := "send failed"
				if j.edit != nil {
					op = "edit message failed"
				}
				m.log.Warn(op, "kind", j.msg.Kind, "incident", j.msg.IncidentID, "channel", j.n.Name(), "err", err)
			}
			out[i] = outcome{refs: refs, delivered: err == nil || len(refs) > 0, err: err}
		}()
	}
	wg.Wait()
	return out
}
