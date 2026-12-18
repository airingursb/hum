package events_test

import (
	"testing"
	"time"

	"github.com/airingursb/hum/internal/events/eventstest"
)

func TestMemStoreContract(t *testing.T) {
	eventstest.Run(t, func(_ *testing.T, now func() time.Time) eventstest.Fixture {
		return eventstest.Mem(now)
	})
}
