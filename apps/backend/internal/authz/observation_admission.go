package authz

import "sync"

// ObservationAdmission serializes authorizing and admitting an observation
// to a socket with changes to the access facts that authorized it. Callers
// must release it before writing to the connection or publishing events.
func ObservationAdmission(workspaceID string) func() {
	observationRevocation.RLock()
	workspace := observationWorkspaceFence(workspaceID)
	workspace.RLock()
	return func() {
		workspace.RUnlock()
		observationRevocation.RUnlock()
	}
}

// ObservationRevocation spans the authoritative write. An empty workspace
// fences mutations whose scope crosses workspace boundaries.
func ObservationRevocation(workspaceID string) func() {
	if workspaceID == "" {
		observationRevocation.Lock()
		return observationRevocation.Unlock
	}
	observationRevocation.RLock()
	workspace := observationWorkspaceFence(workspaceID)
	workspace.Lock()
	return func() {
		workspace.Unlock()
		observationRevocation.RUnlock()
	}
}

var observationRevocation sync.RWMutex
var observationWorkspaceFences [64]sync.RWMutex

func observationWorkspaceFence(workspaceID string) *sync.RWMutex {
	// Stripes bound memory independently of workspace churn.
	var hash uint32 = 2166136261
	for i := range len(workspaceID) {
		hash = (hash ^ uint32(workspaceID[i])) * 16777619
	}
	return &observationWorkspaceFences[hash%uint32(len(observationWorkspaceFences))]
}
