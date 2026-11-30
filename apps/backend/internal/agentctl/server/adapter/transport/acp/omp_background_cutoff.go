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
	if !item.ompEvidence.reduced {
		a.ompReduceLocked(item.ompEvidence)
	}
	return item.ompEvidence.jobOnly
}

func (a *Adapter) ompReduceLocked(evidence *ompEvidence) {
	s := a.omp
	evidence.jobOnly = a.observeOMPFrame(evidence.item.notif, evidence.item)
	evidence.reduced = true
	for i, pending := range s.unreduced {
		if pending == evidence {
			s.unreduced = append(s.unreduced[:i], s.unreduced[i+1:]...)
			return
		}
	}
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
	for len(s.unreduced) > 0 {
		a.ompReduceLocked(s.unreduced[0])
	}
}
