package acp

// ompReduceQueued reduces one dequeued item's inspection evidence under the
// claim, unless the cutoff already did, and reports whether the item is
// job-only and stays off the card.
func (a *Adapter) ompReduceQueued(item notifWork) bool {
	s := a.omp
	if s == nil || item.ompEvidence == nil {
		return false
	}
	s.claim.Lock()
	defer s.claim.Unlock()
	for !item.ompEvidence.reduced {
		a.ompReduceNextLocked()
	}
	return item.ompEvidence.jobOnly
}

func (a *Adapter) ompReduceNextLocked() {
	s := a.omp
	evidence := s.unreduced[0]
	s.unreduced[0] = nil
	if len(s.unreduced) == 1 {
		s.unreduced = s.unreduced[:0]
	} else {
		s.unreduced = s.unreduced[1:]
	}
	a.ompReduceEvidenceLocked(evidence)
}

func (a *Adapter) ompReduceEvidenceLocked(evidence *ompEvidence) {
	evidence.jobOnly = a.observeOMPFrame(evidence.item.notif, evidence.item)
	evidence.item = notifWork{}
	evidence.reduced = true
}

// ompCutoff closes inspection intake and reduces, in ingress order, the
// evidence of every frame admitted before it that the worker has not reduced,
// so a following freeze or reap sees all of it. It holds only the claim: it
// never waits for the worker, for foreground work, or for a sender blocked on
// queue capacity, and every frame keeps its queue position for its foreground
// part.
func (a *Adapter) ompCutoff() {
	s := a.omp
	if s == nil {
		return
	}
	s.claim.Lock()
	defer s.claim.Unlock()
	s.intakeClosed = true
	a.ompReducePendingLocked()
}

func (a *Adapter) ompReducePendingLocked() {
	for _, evidence := range a.omp.unreduced {
		a.ompReduceEvidenceLocked(evidence)
	}
	clear(a.omp.unreduced)
	a.omp.unreduced = a.omp.unreduced[:0]
}
