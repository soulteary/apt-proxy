package resource

import "container/list"

// Manager.mu protects both FIFOs. busy covers the direct owner's probe and
// any continuation that serves the queue after that probe.
type strictProbeQueue struct {
	busy, lastFinal bool
	ordinary, final list.List
}

type probeRequest struct {
	lease    *Lease
	bytes    int64
	sequence uint64
	element  *list.Element
	result   chan error
}

// reserveLocked consumes Manager.mu. With no contention, the caller runs its
// own probe without allocating a request, channel or goroutine.
func (q *strictProbeQueue) reserveLocked(l *Lease, n int64, minSequence uint64, final bool) error {
	m := l.manager
	if !q.busy {
		q.busy = true
		q.lastFinal = final
		_, err := l.reserveAgainstProbeLocked(n, minSequence, true)
		if q.ordinary.Len() == 0 && q.final.Len() == 0 {
			q.busy = false
		} else {
			// Keep ownership across handoff. Only the initial caller can start
			// this continuation, and only when there is already queued work.
			go q.drain(m)
		}
		m.mu.Unlock()
		return err
	}

	queue := &q.ordinary
	if final {
		queue = &q.final
	}
	w := &probeRequest{lease: l, bytes: n, sequence: minSequence, result: make(chan error, 1)}
	w.element = queue.PushBack(w)
	if l.waitClosed == nil {
		l.waitClosed = make(chan struct{})
	}
	closed := l.waitClosed
	m.mu.Unlock()
	return w.wait(queue, closed)
}

func (w *probeRequest) wait(queue *list.List, closed <-chan struct{}) error {
	l := w.lease
	select {
	case err := <-w.result:
		return err
	case <-l.ctx.Done():
	case <-closed:
	}

	m := l.manager
	m.mu.Lock()
	if w.element != nil {
		queue.Remove(w.element)
		w.element = nil
		err := l.check(0) // Caller was cancelled or the lease was closed.
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()
	// The drainer already owns this request. If its final quota check
	// committed, returning that outcome prevents leaking a successful charge.
	return <-w.result
}

func (q *strictProbeQueue) drain(m *Manager) {
	m.mu.Lock()
	for q.ordinary.Len() != 0 || q.final.Len() != 0 {
		final := q.final.Len() != 0 && (q.ordinary.Len() == 0 || !q.lastFinal)
		queue := &q.ordinary
		if final {
			queue = &q.final
		}
		w := queue.Remove(queue.Front()).(*probeRequest)
		w.element = nil
		if err := w.lease.check(0); err != nil {
			// Cancellation prior to selection consumes no turn.
			w.result <- err
			continue
		}
		q.lastFinal = final
		// The existing routine drops Manager.mu for the actual filesystem
		// query and rechecks the lease, quota and disk headroom before charging.
		_, err := w.lease.reserveAgainstProbeLocked(w.bytes, w.sequence, true)
		w.result <- err
	}
	q.busy = false
	m.mu.Unlock()
}
