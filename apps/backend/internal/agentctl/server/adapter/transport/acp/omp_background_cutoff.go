package acp

// ompReduceQueued reduces one dequeued item's inspection evidence under the
// claim and reports whether the item is job-only and stays off the card.
func (a *Adapter) ompReduceQueued(item notifWork) bool {
	s := a.omp
	if s == nil {
		return false
	}
	if item.ompReduced {
		return item.ompJobOnly
	}
	s.claim.Lock()
	defer s.claim.Unlock()
	jobOnly := a.observeOMPFrame(item.notif, item)
	s.observedThrough = max(s.observedThrough, item.ompSeq)
	s.claimCond.Broadcast()
	return jobOnly
}

func (a *Adapter) ompWorkerExited() {
	s := a.omp
	if s == nil {
		return
	}
	s.claim.Lock()
	s.workerDone = true
	s.claimCond.Broadcast()
	s.claim.Unlock()
}

// ompCutoff closes inspection intake and reduces the inspection evidence of
// every frame accepted before it, in ingress order, so a following freeze or
// reap sees all of it without waiting on foreground work. Frames still queued
// are reduced here and handed back to the worker for their foreground part.
func (a *Adapter) ompCutoff() {
	s := a.omp
	if s == nil {
		return
	}
	s.intake.Lock()
	defer s.intake.Unlock()
	s.mu.Lock()
	s.intakeClosed = true
	cutoff := s.stamped
	s.mu.Unlock()

	queued := a.reduceQueued(cutoff)
	for _, item := range queued {
		select {
		case a.notifQueue <- item:
		case <-a.lifetimeCtx.Done():
			return
		}
	}
}

func (a *Adapter) reduceQueued(cutoff uint64) []notifWork {
	s := a.omp
	s.claim.Lock()
	defer s.claim.Unlock()
	queued := a.takeQueuedWork()
	next := cutoff + 1
	for _, item := range queued {
		if item.ompSeq != 0 && !item.ompReduced {
			next = item.ompSeq
			break
		}
	}
	// A frame the worker dequeued but has not reduced yet precedes every
	// queued frame; wait for it so evidence stays in ingress order.
	for s.observedThrough+1 < next && !s.workerDone {
		s.claimCond.Wait()
	}
	for i := range queued {
		item := &queued[i]
		if item.ompReduced || item.sync != nil || item.cursorChild != nil || item.native != nil {
			continue
		}
		item.ompJobOnly = a.observeOMPFrame(item.notif, *item)
		item.ompReduced = true
	}
	return queued
}

// takeQueuedWork drains notifQueue without blocking.
func (a *Adapter) takeQueuedWork() []notifWork {
	var queued []notifWork
	for {
		select {
		case item := <-a.notifQueue:
			queued = append(queued, item)
		default:
			return queued
		}
	}
}
