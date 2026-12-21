package client_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/api"
	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
	"github.com/airingursb/hum/internal/core"
)

// mergeVersion writes content to path through a draft and merges it.
func mergeVersion(t *testing.T, c *client.Client, path, content string) {
	t.Helper()
	ctx := context.Background()
	d, err := c.OpenDraft(ctx, client.OpenDraftRequest{Title: "v", Paths: []string{path}}, "")
	if err != nil {
		t.Fatal(err)
	}
	op := "add"
	var base *string
	if f, err := c.ReadFile(ctx, client.ReadFileRequest{Path: path}); err == nil {
		op, base = "modify", &f.Blob
	}
	rr, err := c.WriteChanges(ctx, d.DraftID, client.ChangesRequest{ExpectedRev: d.Rev,
		Changes: []client.Change{{Path: path, Op: op, BaseBlob: base, ContentB64: client.InlineContent([]byte(content))}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Merge(ctx, d.DraftID, rr.Rev, ""); err != nil {
		t.Fatal(err)
	}
}

func TestRetentionAdmin(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()

	st, err := c.RetentionStatus(ctx, "hum")
	if err != nil || st.Repo != "/hum/" || st.Enabled || st.HoldUntil != nil || st.HoldReason != nil || st.ReclaimHeld {
		t.Fatalf("status: %v %+v", err, st)
	}
	if req := srv.Requests()[0]; req.Method != "GET" || req.Path != "/admin/retention" || req.Query != "repo=hum" {
		t.Fatalf("status request: %+v", req)
	}
	if !json.Valid(st.Raw) || !strings.Contains(string(st.Raw), `"reclaim_pending_bytes"`) {
		t.Fatalf("raw: %s", st.Raw)
	}

	until := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)
	st, err = c.HoldRetention(ctx, client.RetentionHoldRequest{Repo: "hum", Until: until, Reason: "wrong rule"}, "hold-1")
	if err != nil || st.HoldUntil == nil || *st.HoldUntil != until || st.HoldReason == nil || *st.HoldReason != "wrong rule" || !st.ReclaimHeld {
		t.Fatalf("hold: %v %+v", err, st)
	}
	last := srv.Requests()[len(srv.Requests())-1]
	if last.Path != "/admin/retention:hold" || last.IdempotencyKey != "hold-1" ||
		last.Body != `{"repo":"hum","until":"`+until+`","reason":"wrong rule"}` {
		t.Fatalf("hold request: %+v", last)
	}
	// A retry with the same key is replayed, not run again.
	if _, err := c.HoldRetention(ctx, client.RetentionHoldRequest{Repo: "hum", Until: until, Reason: "wrong rule"}, "hold-1"); err != nil {
		t.Fatal(err)
	}
	// No reason is left out of the body; the client makes up a key.
	if _, err := c.HoldRetention(ctx, client.RetentionHoldRequest{Repo: "hum", Until: until}, ""); err != nil {
		t.Fatal(err)
	}
	if last = srv.Requests()[len(srv.Requests())-1]; last.Body != `{"repo":"hum","until":"`+until+`"}` || last.IdempotencyKey == "" {
		t.Fatalf("hold without reason: %+v", last)
	}

	st, err = c.ReleaseRetention(ctx, client.RetentionReleaseRequest{Repo: "hum"}, "")
	if err != nil || st.HoldUntil != nil || st.ReclaimHeld {
		t.Fatalf("release: %v %+v", err, st)
	}
	if last = srv.Requests()[len(srv.Requests())-1]; last.Body != `{"repo":"hum"}` || last.IdempotencyKey == "" {
		t.Fatalf("release request: %+v", last)
	}

	// Errors come back as *client.Error with the server's code.
	for _, c2 := range []struct {
		name string
		call func() error
		code apierr.Code
	}{
		{"unknown repo", func() error { _, err := c.RetentionStatus(ctx, "nope"); return err }, apierr.NotFound},
		{"until in the past", func() error {
			_, err := c.HoldRetention(ctx, client.RetentionHoldRequest{Repo: "hum", Until: "2020-01-01T00:00:00Z"}, "")
			return err
		}, apierr.InvalidArgument},
		{"until too far", func() error {
			_, err := c.HoldRetention(ctx, client.RetentionHoldRequest{Repo: "hum",
				Until: time.Now().Add(clienttest.MaxHold + time.Hour).UTC().Format(time.RFC3339)}, "")
			return err
		}, apierr.InvalidArgument},
	} {
		if e, ok := client.AsError(c2.call()); !ok || e.Code != c2.code || e.Local {
			t.Errorf("%s: %v", c2.name, e)
		}
	}
	srv.NoAdmin = true
	if _, err := c.RetentionStatus(ctx, "hum"); err == nil {
		t.Fatal("no admin: want OP_FORBIDDEN")
	} else if e, _ := client.AsError(err); e.Code != apierr.OpForbidden || e.Status != 403 {
		t.Fatalf("no admin: %v", err)
	}
}

// Once versions of a path are pruned: history folds them into one entry,
// a read of one answers VERSION_PRUNED with its details, and a
// retention.pruned event decodes.
func TestPrunedReads(t *testing.T) {
	srv := clienttest.New(map[string]string{"/hum/state/x.json": "1"})
	defer srv.Close()
	c, _ := newClient(t, srv)
	ctx := context.Background()
	for _, v := range []string{"2", "3", "4"} {
		mergeVersion(t, c, "/hum/state/x.json", v)
	}
	srv.PruneHistory("/hum/state/x.json", 1, 3) // main@1 and main@2

	h, err := c.History(ctx, client.HistoryRequest{Path: "/hum/state/x.json"})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range h.Entries {
		kinds = append(kinds, e.Kind)
	}
	if !reflect.DeepEqual(kinds, []string{"change", "change", "pruned"}) {
		t.Fatalf("folded history: %v", kinds)
	}
	p, err := h.Entries[2].PrunedRange()
	if err != nil || p == nil || p.From != "main@1" || p.To != "main@3" || p.Changes != 2 || p.FirstAt == nil {
		t.Fatalf("pruned range: %v %+v", err, p)
	}
	if p, err := h.Entries[0].PrunedRange(); p != nil || err != nil {
		t.Fatalf("a change has no pruned range: %v %v", p, err)
	}
	if h, err = c.History(ctx, client.HistoryRequest{Path: "/hum/state/x.json", Expand: true}); err != nil || len(h.Entries) != 4 {
		t.Fatalf("expanded: %v %+v", err, h)
	}
	bad := client.HistoryEntry{Kind: "pruned", Pruned: json.RawMessage(`{"from":1}`)}
	if _, err := bad.PrunedRange(); err == nil {
		t.Fatal("bad pruned range must be an error")
	}

	_, err = c.ReadFile(ctx, client.ReadFileRequest{Path: "/hum/state/x.json", Ref: "main@2"})
	d, ok := client.VersionPruned(err)
	if !ok || d.Path != "/hum/state/x.json" || d.Version != "main@2" || d.OldestKept != "main@3" ||
		d.Pruned == nil || d.Pruned.Changes != 2 || d.Rule == nil || *d.Rule.KeepVersions != 1 || d.Rule.KeepDays != nil {
		t.Fatalf("VERSION_PRUNED: %v %+v", err, d)
	}
	if e, _ := client.AsError(err); e.Status != 410 || e.ExitCode() != apierr.ExitNotFound || e.Next[0] != "hum cat /hum/state/x.json --ref main@3" {
		t.Fatalf("error: %+v", e)
	}
	if _, ok := client.VersionPruned(nil); ok {
		t.Fatal("nil is not VERSION_PRUNED")
	}
	_, err = c.ReadFile(ctx, client.ReadFileRequest{Path: "/hum/nope"})
	if _, ok := client.VersionPruned(err); ok {
		t.Fatal("NOT_FOUND is not VERSION_PRUNED")
	}
	// A closed draft's revision: only path and version (D42).
	var rev client.VersionPrunedDetails
	if err := json.Unmarshal([]byte(`{"path":"/hum/a","version":"draft/d_1@r2"}`), &rev); err != nil || rev.Pruned != nil || rev.OldestKept != "" || rev.Rule != nil {
		t.Fatalf("revision details: %v %+v", err, rev)
	}

	st, err := c.RetentionStatus(ctx, "hum")
	if err != nil || st.PrunedRanges != 1 || st.PrunedChanges != 2 {
		t.Fatalf("status counts: %v %+v", err, st)
	}

	evs, err := c.ListEvents(ctx, client.EventQuery{Types: []string{client.EventRetentionPruned}, Prefix: "/hum/state/"})
	if err != nil || len(evs.Events) != 1 {
		t.Fatalf("events: %v %+v", err, evs)
	}
	data, err := evs.Events[0].RetentionPruned()
	if err != nil || data.Repo != "/hum/" || data.VersionCount != 2 || data.FromSeq != 1 || data.ToSeq != 3 ||
		!reflect.DeepEqual(data.Files, []string{"/hum/state/x.json"}) || data.FilesTruncated {
		t.Fatalf("retention.pruned data: %v %+v", err, data)
	}
	other := client.Event{ID: 1, Type: "changeset.merged", Data: json.RawMessage(`{}`)}
	if _, err := other.RetentionPruned(); err == nil {
		t.Fatal("decoding another type must fail")
	}
}

// ---------- against the real HTTP layer ----------

var adminSecret = "hum_" + strings.Repeat("A", 43)

// retentionCore is just enough of api.Core for the retention admin routes:
// it authenticates one admin key and implements core.RetentionAdmin. Other
// methods are nil and are never called here.
type retentionCore struct {
	api.Core
	hold core.RetentionHoldRequest
}

func (f *retentionCore) Authenticate(_ context.Context, secret string) (core.Caller, error) {
	if secret != adminSecret {
		return core.Caller{}, &core.Error{Code: apierr.Unauthenticated, Message: "unknown key"}
	}
	return core.Caller{Principal: "user:alice", Paths: []string{"/"}, Ops: []core.Op{core.OpRead, core.OpAdmin}}, nil
}

func (f *retentionCore) RetentionStatus(_ context.Context, _ core.Caller, repo string) (core.RetentionStatus, error) {
	if repo != "kb" {
		return core.RetentionStatus{}, &core.Error{Code: apierr.NotFound, Message: "no repo " + repo}
	}
	return core.RetentionStatus{Repo: "/kb/", Enabled: true, LastSeq: 9, QueueTotal: 2, ReclaimPendingBytes: 1 << 40}, nil
}

func (f *retentionCore) HoldRetention(_ context.Context, _ core.Caller, req core.RetentionHoldRequest) (core.RetentionStatus, error) {
	f.hold = req
	u := req.Until
	return core.RetentionStatus{Repo: "/kb/", HoldUntil: &u, HoldReason: req.Reason, ReclaimHeld: true}, nil
}

func (f *retentionCore) ReleaseRetention(context.Context, core.Caller, core.RetentionReleaseRequest) (core.RetentionStatus, error) {
	return core.RetentionStatus{Repo: "/kb/"}, nil
}

// The client's requests are what the real handlers parse, and their replies
// decode into the client's types.
func TestRetentionAdminAgainstAPI(t *testing.T) {
	fc := &retentionCore{}
	hs := httptest.NewServer(api.New(api.Config{Core: fc, MemoryIdem: true}).Handler())
	defer hs.Close()
	c := client.New(hs.URL, adminSecret)
	ctx := context.Background()

	st, err := c.RetentionStatus(ctx, "kb")
	if err != nil || st.Repo != "/kb/" || !st.Enabled || st.LastSeq != 9 || st.QueueTotal != 2 || st.ReclaimPendingBytes != 1<<40 ||
		st.HoldUntil != nil || st.HoldReason != nil {
		t.Fatalf("status: %v %+v", err, st)
	}
	st, err = c.HoldRetention(ctx, client.RetentionHoldRequest{Repo: "kb", Until: "2027-01-02T03:04:05+08:00", Reason: "rollback window"}, "")
	if err != nil || st.HoldUntil == nil || *st.HoldUntil != "2027-01-01T19:04:05Z" || *st.HoldReason != "rollback window" || !st.ReclaimHeld {
		t.Fatalf("hold: %v %+v", err, st)
	}
	if fc.hold.Repo != "kb" || fc.hold.Reason != "rollback window" || fc.hold.Idem == nil || fc.hold.Idem.Key == "" ||
		!fc.hold.Until.Equal(time.Date(2027, 1, 1, 19, 4, 5, 0, time.UTC)) {
		t.Fatalf("core got %+v", fc.hold)
	}
	if st, err = c.ReleaseRetention(ctx, client.RetentionReleaseRequest{Repo: "kb"}, ""); err != nil || st.HoldUntil != nil {
		t.Fatalf("release: %v %+v", err, st)
	}
	_, err = c.RetentionStatus(ctx, "nope")
	if e, ok := client.AsError(err); !ok || e.Code != apierr.NotFound || e.Status != 404 {
		t.Fatalf("unknown repo: %v", err)
	}
	_, err = c.HoldRetention(ctx, client.RetentionHoldRequest{Repo: "kb", Until: "tomorrow"}, "")
	if e, ok := client.AsError(err); !ok || e.Code != apierr.InvalidArgument || e.Status != 400 {
		t.Fatalf("bad until: %v", err)
	}
}
