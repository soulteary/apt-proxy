package resource

import "container/list"

// Manager.mu protects the queues and transfers ownership before waking the
// next waiter, so new arrivals cannot take a probe ahead of queued writers.
type strictProbeQueue struct {
	busy, lastFinal bool
	ordinary, final list.List
}

type probeWaiter struct {
	lease   *Lease
	ready   chan struct{}
	granted bool
}

// acquireLocked returns with Manager.mu held. The uncontended path uses no
// waiter or channel. Each successful acquisition requires one releaseLocked.
func (q *strictProbeQueue) acquireLocked(l *Lease, final bool) error {
	if !q.busy {
		q.busy = true
		q.lastFinal = final
		return nil
	}
	queue := &q.ordinary
	if final {
		queue = &q.final
	}
	w := &probeWaiter{lease: l, ready: make(chan struct{})}
	entry := queue.PushBack(w)
	if l.waitClosed == nil {
		l.waitClosed = make(chan struct{})
	}
	closed := l.waitClosed
	l.manager.mu.Unlock()
	select {
	case <-w.ready:
	case <-l.ctx.Done():
	case <-closed:
	}
	l.manager.mu.Lock()
	if w.granted {
		// Cancellation can race handoff. The owner rechecks the lease before
		// sampling or charging, and releases the slot even on refusal.
		return nil
	}
	queue.Remove(entry)
	return l.check(0)
}

func (q *strictProbeQueue) releaseLocked() {
	for q.ordinary.Len() != 0 || q.final.Len() != 0 {
		final := q.final.Len() != 0 && (q.ordinary.Len() == 0 || !q.lastFinal)
		queue := &q.ordinary
		if final {
			queue = &q.final
		}
		w := queue.Remove(queue.Front()).(*probeWaiter)
		// A cancelled or closed waiter wakes independently and uses no turn.
		if w.lease.closed || w.lease.ctx.Err() != nil {
			continue
		}
		q.lastFinal = final
		w.granted = true
		close(w.ready)
		return
	}
	q.busy = false
}
