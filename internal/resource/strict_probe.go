package resource

import "container/list"

// Manager.mu protects both FIFOs. busy stays set across a slot transfer even
// while the next owner is waiting for CPU.
type strictProbeQueue struct {
	busy, lastFinal bool
	ordinary, final list.List
}

type probeResult struct {
	checkInCaller bool
	err           error
}

type probeRequest struct {
	lease    *Lease
	bytes    int64
	sequence uint64
	element  *list.Element
	result   chan probeResult
}

// reserveLocked consumes Manager.mu. An uncontended reservation performs the
// disk check on the caller with no request, channel or goroutine allocation.
func (q *strictProbeQueue) reserveLocked(l *Lease, n int64, minSequence uint64, final bool) error {
	if !q.busy {
		q.busy = true
		q.lastFinal = final
		return q.checkInCallerLocked(l, n, minSequence)
	}
	queue := &q.ordinary
	if final {
		queue = &q.final
	}
	w := &probeRequest{lease: l, bytes: n, sequence: minSequence, result: make(chan probeResult, 1)}
	w.element = queue.PushBack(w)
	if l.waitClosed == nil {
		l.waitClosed = make(chan struct{})
	}
	closed := l.waitClosed
	l.manager.mu.Unlock()
	return w.wait(queue, closed)
}

func (w *probeRequest) wait(queue *list.List, closed <-chan struct{}) error {
	l := w.lease
	var result probeResult
	select {
	case result = <-w.result:
	case <-l.ctx.Done():
		return w.cancel(queue)
	case <-closed:
		return w.cancel(queue)
	}
	return w.finish(result)
}

func (w *probeRequest) cancel(queue *list.List) error {
	m := w.lease.manager
	m.mu.Lock()
	if w.element != nil {
		queue.Remove(w.element)
		w.element = nil
		err := w.lease.check(0)
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()
	// Already selected. An assigned caller must return its slot; a worker's
	// completed reservation must deliver its authoritative quota result.
	return w.finish(<-w.result)
}

func (w *probeRequest) finish(r probeResult) error {
	if !r.checkInCaller {
		return r.err
	}
	l := w.lease
	l.manager.mu.Lock()
	return l.manager.strictProbe.checkInCallerLocked(l, w.bytes, w.sequence)
}

// liveFront removes cancelled entries before they can consume a scheduling
// turn or cause a worker to start. The mutex protects element and both FIFOs.
func liveFront(queue *list.List) *probeRequest {
	for e := queue.Front(); e != nil; e = queue.Front() {
		w := e.Value.(*probeRequest)
		if err := w.lease.check(0); err != nil {
			queue.Remove(e)
			w.element = nil
			w.result <- probeResult{err: err}
			continue
		}
		return w
	}
	return nil
}

func (q *strictProbeQueue) checkInCallerLocked(l *Lease, n int64, minSequence uint64) error {
	m := l.manager
	_, err := l.reserveAgainstProbeLocked(n, minSequence, true)
	if liveFront(&q.final) == nil {
		q.passOrdinaryLocked()
	} else {
		// Keep slot ownership through startup. The worker rechecks the final
		// queue before doing any work in case its waiter has since cancelled.
		go q.drain(m)
	}
	m.mu.Unlock()
	return err
}

// Without a final waiter, return the probe to the oldest ordinary caller. No
// bytes are promised until that caller finishes its own disk and quota checks.
func (q *strictProbeQueue) passOrdinaryLocked() {
	w := liveFront(&q.ordinary)
	if w == nil {
		q.busy = false
		return
	}
	q.ordinary.Remove(w.element)
	w.element = nil
	q.lastFinal = false
	w.result <- probeResult{checkInCaller: true}
}

func (q *strictProbeQueue) drain(m *Manager) {
	m.mu.Lock()
	for {
		w := liveFront(&q.final)
		if w == nil {
			q.passOrdinaryLocked()
			m.mu.Unlock()
			return
		}
		queue := &q.final
		if q.lastFinal {
			if ordinary := liveFront(&q.ordinary); ordinary != nil {
				w, queue = ordinary, &q.ordinary
			}
		}
		queue.Remove(w.element)
		w.element = nil
		q.lastFinal = queue == &q.final
		_, err := w.lease.reserveAgainstProbeLocked(w.bytes, w.sequence, true)
		w.result <- probeResult{err: err}
	}
}
