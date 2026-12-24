package api

import (
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// commit is POST /commit (#84, design 7.8, D45). Until the implementation
// lands it answers 503 UNAVAILABLE; the contract is in api/openapi.yaml
// and core.Committer.
func (rc *reqCtx) commit() (writeOp, error) {
	return writeOp{}, &core.Error{Code: apierr.Unavailable, Message: "POST /commit is not implemented yet"}
}
