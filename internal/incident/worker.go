package incident

import (
	"context"
	"fmt"
	"slices"

	"github.com/Devterse/TerseWatch/internal/domain"
)

// setContext stores a built context if it still matches gen (appending the
// post-detection window evidence if already captured), and saves it. A stale
// build is still used for display while the current generation is being
// built and nothing better is available, but it is neither marked ready nor
// saved.
func (m *Manager) setContext(st *state, ic domain.IncidentContext, snaps map[string][]domain.EvidenceItem, gen int) {
	m.mu.Lock()
	if st.mergedInto != nil {
		m.mu.Unlock()
		return
	}
	if st.ctx.gen != gen {
		if !st.ctx.ready && len(st.ctx.ic.Evidence) == 0 {
			st.ctx.ic = ic
		}
		m.mu.Unlock()
		return
	}
	if len(st.post.items) > 0 {
		ic = appendEvidence(ic, st.post.items)
	}
	st.ctx.ic = ic
	st.ctx.ready = true
	if st.ctx.snaps == nil {
		st.ctx.snaps = map[string][]domain.EvidenceItem{}
	}
	for t, items := range snaps {
		st.ctx.snaps[t] = items
	}
	save := ic
	save.Incident = cloneIncident(st.inc)
	m.mu.Unlock()
	m.saveContext(save)
}

// passState coalesces repeated triggers into at most one running goroutine
// plus one more pass. It is used by the ioWorker (persist + edits +
// recovery), the attach rebuild and the AI analysis. All methods require
// Manager.mu.
type passState struct {
	running bool // a goroutine is active
	dirty   bool // triggered again during the current pass
}

// start reports whether the caller must start the goroutine; if one is
// already running the trigger is recorded as a pending pass.
func (p *passState) start() bool {
	if p.running {
		p.dirty = true
		return false
	}
	p.running = true
	return true
}

// touch records a trigger for a running goroutine without starting one.
func (p *passState) touch() {
	if p.running {
		p.dirty = true
	}
}

// beginPass clears the pending flag before a pass.
func (p *passState) beginPass() { p.dirty = false }

// another reports whether another pass is needed after one finished; if not
// (or stop is set) the goroutine goes idle.
func (p *passState) another(stop bool) bool {
	if !p.dirty || stop {
		p.running = false
		return false
	}
	return true
}

// runPasses is the loop of a goroutine that won p.start(): each pass calls
// prepare under Manager.mu (after beginPass) for the pass input; if prepare
// reports false the goroutine goes idle at once, otherwise do runs without
// the lock and a trigger that arrived meanwhile causes one more pass. It
// reports whether the last pass ran.
func runPasses[T any](m *Manager, p *passState, prepare func() (T, bool), do func(T)) bool {
	for {
		m.mu.Lock()
		p.beginPass()
		in, ok := prepare()
		if !ok {
			p.another(true)
			m.mu.Unlock()
			return false
		}
		m.mu.Unlock()
		do(in)
		m.mu.Lock()
		more := p.another(false)
		m.mu.Unlock()
		if !more {
			return true
		}
	}
}

// ioWorker is the per-incident background I/O worker. kick runs at most one
// goroutine per incident at a time; it owns every write of the incident row
// (persist), every message edit (pushEdits), the escalations, the reminders
// and the recovery message, so those never run concurrently for one incident
// (a reminder or an escalation can never follow its recovery). Kicks that
// arrive while it runs are coalesced into one more pass.
type ioWorker struct {
	passState              // guarded by Manager.mu
	recovery  *recoveryJob // guarded by Manager.mu; queued by finish, taken by the next pass
	remind    bool         // guarded by Manager.mu; reminder due (queued by the reminder timer)
	release   bool         // guarded by Manager.mu; check a held first alert (queued by the held loop)
}

// workerJobs are the queued jobs one ioWorker pass takes. A reminder taken
// together with a recovery is dropped: recovery wins.
type workerJobs struct {
	recovery *recoveryJob
	remind   bool
	release  bool
}

// recoveryJob asks the worker to finish a resolved incident: capture the
// post-detection window, persist, edit, then send the recovery message.
type recoveryJob struct {
	unconfirmed bool // auto-resolved after a restart without re-confirmation
}

// kick schedules a coalesced background sync of st: persist changed state,
// edit its messages to the latest text and run a queued recovery. The
// worker outlives the event that kicked it, so it is detached from any
// caller context.
//
//nolint:contextcheck // detached background work by design (see internal/incident doc); each I/O is bounded by StoreTimeout/SendTimeout
func (m *Manager) kick(st *state) {
	m.mu.Lock()
	start := st.worker.start()
	m.mu.Unlock()
	if !start {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		<-st.created
		m.mu.Lock()
		parent := st.mergedInto
		m.mu.Unlock()
		if parent != nil {
			<-parent.created
		}
		runPasses(m, &st.worker.passState, func() (workerJobs, bool) {
			jobs := workerJobs{recovery: st.worker.recovery, remind: st.worker.remind, release: st.worker.release}
			st.worker.recovery = nil
			st.worker.remind = false
			st.worker.release = false
			return jobs, !st.failed
		}, func(jobs workerJobs) {
			job := jobs.recovery
			if job != nil {
				m.capturePostWindow(st) // recovered before MetricWindow elapsed: keep what there is
			}
			// Before the store write and the edits: it is the one message
			// here that must reach the user quickly.
			escalated := job == nil && m.escalate(st)
			m.persist(st)
			m.pushEdits(st) // after a recovery: the first alert shows every alert as 복구됨
			if job != nil {
				m.recover(st, job.unconfirmed)
				return
			}
			// A held first alert is checked first (on every reminder slot
			// too); once it or an escalation went out, the slot's reminder
			// is not needed.
			if (jobs.remind || jobs.release) && m.releaseHeld(st) {
				m.kick(st) // persist the new message refs
				return
			}
			if !escalated && jobs.remind {
				m.remind(st) // re-checks under m.mu that st is still open
			}
		})
	}()
}

// persist writes st to the store if it changed since the last write. Only
// the ioWorker calls it.
func (m *Manager) persist(st *state) {
	m.mu.Lock()
	if st.failed || st.inc.ID == 0 || st.version == st.persisted {
		m.mu.Unlock()
		return
	}
	inc := cloneIncident(st.inc)
	if st.mergedInto != nil {
		inc.Summary = fmt.Sprintf("#%d에 병합 (root cause: %s)", st.mergedInto.inc.ID, st.mergedInto.inc.RootCause)
	}
	v := st.version
	m.mu.Unlock()
	if err := m.storeUpdate(inc); err != nil {
		return
	}
	m.mu.Lock()
	if v > st.persisted {
		st.persisted = v
	}
	m.mu.Unlock()
}

// pushEdits edits st's tracked messages if the rendered text changed. Only
// the ioWorker calls it.
func (m *Manager) pushEdits(st *state) {
	m.mu.Lock()
	if len(st.inc.Messages) == 0 { // refs exist only once the first alert was delivered
		m.mu.Unlock()
		return
	}
	text := m.compose(st)
	if text == st.msgs.lastText {
		st.msgs.editFailed = false
		m.mu.Unlock()
		return
	}
	refs := slices.Clone(st.inc.Messages)
	id := st.inc.ID
	m.mu.Unlock()
	ok := m.editRefs(id, refs, text)
	m.mu.Lock()
	defer m.mu.Unlock()
	if ok {
		st.msgs.lastText = text
		st.msgs.editFailed = false
		st.msgs.editAttempts = 0
		return
	}
	// lastText stays: the next pass (any kick, or the delivery loop after
	// the backoff) edits again.
	st.msgs.editFailed = true
	st.msgs.editAttempts++
	st.msgs.editRetryAt = m.now().Add(retryDelay(st.msgs.editAttempts))
	m.startHeldLoopLocked()
}

func (m *Manager) storeCreate(ctx context.Context, inc domain.Incident) (int64, error) {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.d.StoreTimeout)
	defer cancel()
	return m.d.Store.CreateIncident(c, inc)
}

// storeUpdate persists inc from background workers, detached from any
// caller context.
//
//nolint:contextcheck // detached background work by design (see internal/incident doc); each I/O is bounded by StoreTimeout/SendTimeout
func (m *Manager) storeUpdate(inc domain.Incident) error {
	c, cancel := context.WithTimeout(context.Background(), m.d.StoreTimeout)
	defer cancel()
	if err := m.d.Store.UpdateIncident(c, inc); err != nil {
		m.log.Warn("update incident failed", "incident", inc.ID, "err", err)
		return fmt.Errorf("update incident #%d: %w", inc.ID, err)
	}
	return nil
}

// saveContext is detached from any caller context on purpose: the analysis
// context must be persisted even when the triggering event's context is
// cancelled (shutdown, collector timeout); StoreTimeout bounds it.
//
//nolint:contextcheck // detached by design, bounded by StoreTimeout
func (m *Manager) saveContext(ic domain.IncidentContext) {
	c, cancel := context.WithTimeout(context.Background(), m.d.StoreTimeout)
	defer cancel()
	if err := m.d.Store.SaveContext(c, ic); err != nil {
		m.log.Warn("save incident context failed", "incident", ic.Incident.ID, "err", err)
	}
}
