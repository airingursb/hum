package api_test

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/api/idemtest"
)

func TestMemIdemStoreContract(t *testing.T) {
	idemtest.Run(t, func(_ *testing.T, now func() time.Time) api.IdemStore {
		return api.NewMemIdemStore(now)
	})
}
