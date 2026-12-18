package api

import (
	"context"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// fakeFeatures implements Events and Webhooks on top of fakeCore's
// call recorder.
type fakeFeatures struct {
	*fakeCore
	listEvents func(core.Caller, EventQuery) (EventPage, error)
	createHook func(core.Caller, CreateWebhookRequest) (CreatedWebhook, error)
	listHooks  func(core.Caller) ([]Webhook, error)
	deleteHook func(core.Caller, string) error
}

// newFeatureHarness is newHarness with Events and Webhooks wired.
func newFeatureHarness(t *testing.T) (*harness, *fakeFeatures) {
	h := newHarness(t)
	ff := &fakeFeatures{fakeCore: h.core}
	h.srv = New(Config{Core: h.core, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet,
		Events: ff, Webhooks: ff})
	return h, ff
}

func (f *fakeFeatures) ListEvents(_ context.Context, c core.Caller, q EventQuery) (EventPage, error) {
	f.record("ListEvents", nil)
	return f.listEvents(c, q)
}

func (f *fakeFeatures) CreateWebhook(_ context.Context, c core.Caller, r CreateWebhookRequest) (CreatedWebhook, error) {
	f.record("CreateWebhook", r.Idem)
	return f.createHook(c, r)
}

func (f *fakeFeatures) ListWebhooks(_ context.Context, c core.Caller) ([]Webhook, error) {
	f.record("ListWebhooks", nil)
	return f.listHooks(c)
}

func (f *fakeFeatures) DeleteWebhook(_ context.Context, c core.Caller, id string, idem *core.Idempotency) error {
	f.record("DeleteWebhook", idem)
	return f.deleteHook(c, id)
}
