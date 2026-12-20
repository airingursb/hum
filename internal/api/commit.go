package api

// commitOff is POST /commit (7.8, #84) until the access layer lands: the
// contract and core.Committer are in, the handler (request checks, wire
// format, error mapping) is siyao's part. Like the retention admin routes
// of #135 it answers 503 UNAVAILABLE before the idempotency key is reserved,
// so nothing is stored and a client can retry the same key later.
func (rc *reqCtx) commitOff() (writeOp, error) {
	return writeOp{}, featureOff("POST /commit")
}
