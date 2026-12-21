package incident

import (
	"context"
	"fmt"
	"time"

	"github.com/Devterse/TerseWatch/internal/domain"
	"github.com/Devterse/TerseWatch/internal/notify"
)

// Reanalyze loads the frozen context of incident id (refreshing the incident
// row itself) and runs the Analyzer on it. The context is returned even when
// the analysis fails, so callers can show the stored evidence. A nil
// Analyzer yields Analysis{Disabled: true}.
func (m *Manager) Reanalyze(ctx context.Context, id int64) (domain.Analysis, domain.IncidentContext, error) {
	lctx, cancel := context.WithTimeout(ctx, m.d.StoreTimeout)
	ic, err := m.d.Store.LoadContext(lctx, id)
	cancel()
	if err != nil {
		return domain.Analysis{}, domain.IncidentContext{}, fmt.Errorf("load context #%d: %w", id, err)
	}
	gctx, cancel := context.WithTimeout(ctx, m.d.StoreTimeout)
	if inc, err := m.d.Store.GetIncident(gctx, id); err == nil {
		ic.Incident = inc
	}
	cancel()
	if m.d.Analyzer == nil {
		return domain.Analysis{Disabled: true}, ic, nil
	}
	actx, cancel := context.WithTimeout(ctx, m.d.AnalyzeTimeout)
	defer cancel()
	a, err := m.safeAnalyze(actx, ic)
	if err != nil {
		return domain.Analysis{}, ic, fmt.Errorf("analyze #%d: %w", id, err)
	}
	return a, ic, nil
}

func (m *Manager) safeAnalyze(ctx context.Context, ic domain.IncidentContext) (a domain.Analysis, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("analyzer panicked")
		}
	}()
	return m.d.Analyzer.Analyze(ctx, ic)
}

// maxAnalysisPasses bounds how many times one pending analysis re-runs
// because the context changed (attach / re-root) while it was analysing.
const maxAnalysisPasses = 3

// scheduleAnalysis runs the AI analysis of the current generation in the
// background after AIDelay and appends it to the first alert. One pending
// analysis per incident (st.ai.pass): a schedule while one is pending is
// absorbed by it (it analyses the latest generation once its context is
// ready, and runs again — at most maxAnalysisPasses times — if the
// generation changed while analysing). At most one analysis per generation;
// bounded by MaxPending; failures only log. The analysis goroutine is
// detached from the caller's context (the AI wrapper applies its own timeout).
//
//nolint:contextcheck // detached background work by design (see internal/incident doc); each I/O is bounded by StoreTimeout/SendTimeout
func (m *Manager) scheduleAnalysis(st *state) {
	if m.d.Analyzer == nil {
		return
	}
	m.mu.Lock()
	if st.ai.pass.running || st.ai.schedGen == st.ctx.gen || len(st.msgs.sentTo) == 0 || st.mergedInto != nil {
		m.mu.Unlock()
		return
	}
	st.ai.pass.start()
	id := st.inc.ID
	m.mu.Unlock()
	select {
	case m.sem <- struct{}{}:
	default:
		m.stopAnalysis(st)
		m.log.Warn("ai analysis skipped: too many pending analyses", "incident", id)
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer func() { <-m.sem }()
		m.runAnalysis(st, id)
	}()
}

// stopAnalysis marks st's analysis goroutine as finished.
func (m *Manager) stopAnalysis(st *state) {
	m.mu.Lock()
	st.ai.pass.another(true)
	m.mu.Unlock()
}

func (m *Manager) runAnalysis(st *state, id int64) {
	if !sleepCtx(m.base, m.d.AIDelay) {
		m.stopAnalysis(st)
		return
	}
	for pass := 1; ; pass++ {
		ic, ok := m.awaitContext(st)
		if !ok {
			return
		}
		actx, cancel := context.WithTimeout(m.base, m.d.AnalyzeTimeout)
		a, err := m.safeAnalyze(actx, ic)
		cancel()
		text := ""
		if err != nil {
			m.log.Warn("ai analysis failed; first alert kept", "incident", id, "err", err)
		} else {
			text = notify.RenderAnalysis(a)
			if a.Disabled {
				text = ""
			}
		}
		m.mu.Lock()
		merged := st.mergedInto != nil
		stale := st.ai.pass.dirty // the generation changed after awaitContext
		show := !stale && !merged && text != ""
		if show {
			st.ai.text = text
		}
		more := st.ai.pass.another(merged || pass >= maxAnalysisPasses || m.base.Err() != nil)
		m.mu.Unlock()
		if show {
			m.kick(st) // the ioWorker edits the first alert
			m.followUp(st, fmt.Sprintf("#%d %s", id, text))
		}
		if !more {
			return
		}
	}
}

// awaitContext waits (bounded) for the context of the current generation,
// captures the post-detection window first if it has already elapsed, and
// returns the context to analyse; the pass begins (st.ai.pass.beginPass) as
// that generation is captured, so a later bumpGen marks the pass stale. ok
// is false (and the analysis stopped) if the incident was merged or the
// manager shuts down.
func (m *Manager) awaitContext(st *state) (domain.IncidentContext, bool) {
	abort := func() (domain.IncidentContext, bool) {
		m.stopAnalysis(st)
		return domain.IncidentContext{}, false
	}
	lastGen := -1
	var deadline time.Time
	for {
		m.mu.Lock()
		merged, gen, ready := st.mergedInto != nil, st.ctx.gen, st.ctx.ready
		m.mu.Unlock()
		if merged {
			return abort()
		}
		if gen != lastGen {
			lastGen = gen
			deadline = time.Now().Add(m.d.SnapshotTimeout + m.d.StoreTimeout + m.d.AttachCoalesce + time.Second)
		}
		if ready || time.Now().After(deadline) {
			break
		}
		if !sleepCtx(m.base, 50*time.Millisecond) {
			return abort()
		}
	}
	m.mu.Lock()
	elapsed := !st.post.done && !m.now().Before(st.post.detectedAt.Add(m.d.Config.MetricWindow.D()))
	m.mu.Unlock()
	if elapsed {
		m.capturePostWindow(st)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if st.mergedInto != nil {
		st.ai.pass.another(true)
		return domain.IncidentContext{}, false
	}
	st.ai.pass.beginPass()
	st.ai.schedGen = st.ctx.gen
	ic := st.ctx.ic
	ic.Incident = cloneIncident(st.inc)
	return ic, true
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
