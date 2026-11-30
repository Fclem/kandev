package journal

// HoldReadTransactionForTest pins the current mapping so that a real writer
// which needs to grow it waits inside bbolt, not at a simulated I/O boundary.
func HoldReadTransactionForTest(j *Journal) (func() error, error) {
	j.mu.RLock()
	tx, err := j.db.Begin(false)
	if err != nil {
		j.mu.RUnlock()
		return nil, err
	}
	return func() error {
		defer j.mu.RUnlock()
		return tx.Rollback()
	}, nil
}
