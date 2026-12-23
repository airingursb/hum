package verify

// SetBatchSize sets the keyset page / lookup batch size for a test and
// returns a func restoring the old one.
func SetBatchSize(n int) (restore func()) {
	old := batchSize
	batchSize = n
	return func() { batchSize = old }
}
