package api

import (
	"context"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// fakeFeatures implements Events, Webhooks and Jobs on top of fakeCore's
// call recorder.
type fakeFeatures struct {
	*fakeCore
	listEvents func(core.Caller, EventQuery) (EventPage, error)
	// listEventsCtx, when set, replaces listEvents and sees the context.
	listEventsCtx func(context.Context, core.Caller, EventQuery) (EventPage, error)
	createHook    func(core.Caller, CreateWebhookRequest) (CreatedWebhook, error)
	listHooks     func(core.Caller) ([]Webhook, error)
	deleteHook    func(core.Caller, string) error
	startImport   func(core.Caller, ImportRequest) (Job, error)
	startExport   func(core.Caller, ExportRequest) (Job, error)
	job           func(core.Caller, string) (Job, error)
}

// newFeatureHarness is newHarness with Events, Webhooks and Jobs wired.
func newFeatureHarness(t *testing.T) (*harness, *fakeFeatures) {
	h := newHarness(t)
	ff := &fakeFeatures{fakeCore: h.core}
	h.srv = New(Config{Core: h.core, Idem: h.idem, Version: "0.1.0-test", Now: h.srv.now, Logger: quiet,
		Events: ff, Webhooks: ff, Jobs: ff})
	return h, ff
}

func (f *fakeFeatures) ListEvents(ctx context.Context, c core.Caller, q EventQuery) (EventPage, error) {
	f.record("ListEvents", nil)
	if f.listEventsCtx != nil {
		return f.listEventsCtx(ctx, c, q)
	}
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

func (f *fakeFeatures) StartImport(_ context.Context, c core.Caller, r ImportRequest) (Job, error) {
	f.record("StartImport", r.Idem)
	return f.startImport(c, r)
}

func (f *fakeFeatures) StartExport(_ context.Context, c core.Caller, r ExportRequest) (Job, error) {
	f.record("StartExport", r.Idem)
	return f.startExport(c, r)
}

func (f *fakeFeatures) Job(_ context.Context, c core.Caller, id string) (Job, error) {
	f.record("Job", nil)
	return f.job(c, id)
}
