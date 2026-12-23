package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// Events and webhooks (15, D19) are served by internal/events, not core, so
// the API declares the small interfaces it needs here; humd adapts the
// events package to them. Both are optional: a server built without them
// answers 503 UNAVAILABLE (featureOff).

// Events reads the outbox for GET /events.
type Events interface {
	// ListEvents returns events with id > q.After, oldest first, that the
	// caller's key may read (its paths, then q.Prefix and q.Types). With
	// q.Wait > 0 it holds until an event arrives or the wait ends, and then
	// returns an empty page.
	ListEvents(ctx context.Context, c core.Caller, q EventQuery) (EventPage, error)
}

// EventQuery is GET /events' query.
type EventQuery struct {
	After  int64
	Types  []core.EventType // empty = all
	Prefix string           // "" = everything the key can read
	Wait   time.Duration    // 0..MaxEventWait
	Limit  int
}

// MaxEventWait caps GET /events?wait= (openapi: 0..60 seconds).
const MaxEventWait = 60 * time.Second

// Event is one outbox row as delivered (15.3). Actor and Data are the JSON
// the outbox stores, sent as is so GET /events and webhooks carry the same
// bytes.
type Event struct {
	ID     int64
	Type   core.EventType
	Schema int16
	At     time.Time
	Actor  json.RawMessage
	Data   json.RawMessage
}

// EventPage is one page of events. NextAfter is the cursor to pass next; it
// may be past the last event when rows the key can't read were skipped.
// 0 means "the last event's id, or the request's after when empty".
type EventPage struct {
	Events    []Event
	NextAfter int64
}

// Webhooks manages webhook subscriptions (D19). Delivery is not part of it.
type Webhooks interface {
	// CreateWebhook registers r.URL for the caller's key; deliveries start
	// after the current newest event. The signing secret is returned once.
	CreateWebhook(ctx context.Context, c core.Caller, r CreateWebhookRequest) (CreatedWebhook, error)
	ListWebhooks(ctx context.Context, c core.Caller) ([]Webhook, error)
	// DeleteWebhook returns NOT_FOUND for an unknown hook_id.
	DeleteWebhook(ctx context.Context, c core.Caller, hookID string, idem *core.Idempotency) error
}

type CreateWebhookRequest struct {
	URL      string
	Types    []core.EventType // empty = all
	Prefixes []string         // empty = everything the key can read
	Idem     *core.Idempotency
}

type CreatedWebhook struct {
	Webhook Webhook
	Secret  string
}

// WebhookState mirrors webhooks.state (6.x).
type WebhookState int16

const (
	WebhookActive   WebhookState = 1
	WebhookRetrying WebhookState = 2
	WebhookPaused   WebhookState = 3
)

// Webhook is a subscription and its delivery progress, never its secret.
type Webhook struct {
	HookID        string
	URL           string
	Types         []core.EventType
	Prefixes      []string
	KeyID         string
	Owner         string
	State         WebhookState
	Cursor        int64
	Attempts      int
	NextAttemptAt time.Time // zero = null
	LastStatus    int       // 0 = null
	LastError     string    // "" = null
	CreatedAt     time.Time
}

// featureOff is the error of an optional feature this server was built
// without (9.7: UNAVAILABLE; see docs/design/09-api-v1.md 9.7).
func featureOff(name string) error {
	return &core.Error{Code: apierr.Unavailable, Message: name + " is not enabled on this server"}
}

// eventTypes are the EventType values of api/openapi.yaml.
var eventTypes = []core.EventType{core.EventChangesetMerged, core.EventDraftConflict, core.EventDraftCreated,
	core.EventDraftRevised, core.EventDraftStateChanged, core.EventRetentionPruned,
	core.EventPolicyChanged, core.EventReclassifyDone, core.EventAttestationAdded, core.EventRefGreenAdvanced,
	core.EventThreadCreated, core.EventCommentAdded, core.EventThreadStateChanged,
	core.EventNoteCreated, core.EventImportCompleted, core.EventExportCompleted}

// attestationsOff, attestationsWriteOff and greenLineOff answer the
// verification evidence and pointer routes until their handlers land (D44).
func (rc *reqCtx) attestationsOff() (int, any, error) {
	return 0, nil, featureOff("verification evidence")
}

func (rc *reqCtx) attestationsWriteOff() (writeOp, error) {
	return writeOp{}, featureOff("verification evidence")
}

func (rc *reqCtx) greenLineOff() (int, any, error) { return 0, nil, featureOff("green line") }

// expressionOff and expressionWriteOff answer the v0.3 discussion,
// activity and session routes (D51, #195) until their handlers land: the
// contract is in api/openapi.yaml, the feature is not built yet.
func (rc *reqCtx) expressionOff() (int, any, error) {
	return 0, nil, featureOff("discussion, activity and sessions")
}

func (rc *reqCtx) expressionWriteOff() (writeOp, error) {
	return writeOp{}, featureOff("discussion, activity and sessions")
}

func parseEventTypes(field string, in []string) ([]core.EventType, error) {
	out := make([]core.EventType, 0, len(in))
	for _, s := range in {
		t := core.EventType(s)
		if !slices.Contains(eventTypes, t) {
			return nil, badArg(field + ": " + s + " is not an event type")
		}
		out = append(out, t)
	}
	return out, nil
}

func (rc *reqCtx) listEvents() (int, any, error) {
	if rc.s.events == nil {
		return 0, nil, featureOff("events")
	}
	q := rc.r.URL.Query()
	after, err := int64Param(q, "after", 0, 0)
	if err != nil {
		return 0, nil, err
	}
	var types []core.EventType
	if raw := q.Get("types"); raw != "" {
		if types, err = parseEventTypes("types", strings.Split(raw, ",")); err != nil {
			return 0, nil, err
		}
	}
	prefix := q.Get("prefix")
	if err := prefixParam("prefix", prefix); err != nil {
		return 0, nil, err
	}
	wait, err := intParam(q, "wait", 0, 0, int(MaxEventWait/time.Second))
	if err != nil {
		return 0, nil, err
	}
	limit, err := intParam(q, "limit", core.DefaultPageLimit, 1, core.MaxPageLimit)
	if err != nil {
		return 0, nil, err
	}
	page, err := rc.s.events.ListEvents(rc.r.Context(), rc.caller, EventQuery{After: after, Types: types, Prefix: prefix,
		Wait: time.Duration(wait) * time.Second, Limit: limit})
	if err != nil {
		return 0, nil, err
	}
	out := wireEventList{Events: make([]wireEvent, 0, len(page.Events)), NextAfter: max(after, page.NextAfter)}
	for _, e := range page.Events {
		out.Events = append(out.Events, wireEvent{ID: e.ID, Type: string(e.Type), Schema: e.Schema, At: timeStr(e.At),
			Actor: rawOr(e.Actor, "{}"), Data: rawOr(e.Data, "{}")})
		out.NextAfter = max(out.NextAfter, e.ID)
	}
	return http.StatusOK, out, nil
}

func rawOr(b json.RawMessage, def string) json.RawMessage {
	if len(b) == 0 {
		return json.RawMessage(def)
	}
	return b
}

type wireEvent struct {
	ID     int64           `json:"id"`
	Type   string          `json:"type"`
	Schema int16           `json:"schema"`
	At     string          `json:"at"`
	Actor  json.RawMessage `json:"actor"`
	Data   json.RawMessage `json:"data"`
}

type wireEventList struct {
	Events    []wireEvent `json:"events"`
	NextAfter int64       `json:"next_after"`
}

// hookIDRE is the hook_id pattern of api/openapi.yaml.
var hookIDRE = regexp.MustCompile(`^wh_[0-9A-HJKMNP-TV-Z]{26}$`)

type createWebhookReq struct {
	URL      *string  `json:"url"`
	Types    []string `json:"types"`
	Prefixes []string `json:"prefixes"`
}

// MaxWebhookPrefixes caps prefixes on one webhook. Initial value.
const MaxWebhookPrefixes = 100

func (rc *reqCtx) createWebhook() (writeOp, error) {
	if rc.s.webhooks == nil {
		return writeOp{}, featureOff("webhooks")
	}
	var req createWebhookReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.URL == nil {
		return writeOp{}, badArg("url is required")
	}
	// https only, unless the deployment allows http for local tests
	// (Config.WebhookAllowHTTP). Which hosts are refused is the
	// implementation's (15.x).
	u, err := url.Parse(*req.URL)
	if err != nil || !(u.Scheme == "https" || (u.Scheme == "http" && rc.s.hookHTTP)) || u.Host == "" || u.User != nil {
		if rc.s.hookHTTP {
			return writeOp{}, badArg("url must be an absolute http or https URL without credentials")
		}
		return writeOp{}, badArg("url must be an absolute https URL without credentials")
	}
	types, err := parseEventTypes("types", req.Types)
	if err != nil {
		return writeOp{}, err
	}
	if len(req.Prefixes) > MaxWebhookPrefixes {
		return writeOp{}, badArg("prefixes has more than 100 entries")
	}
	for _, p := range req.Prefixes {
		if !strings.HasPrefix(p, "/") {
			return writeOp{}, badArg("prefixes must be absolute paths starting with /")
		}
	}
	in := CreateWebhookRequest{URL: *req.URL, Types: types, Prefixes: req.Prefixes}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.webhooks.CreateWebhook(ctx, rc.caller, in)
		},
		// The signing secret is sent once and never stored for replay (D38, D40).
		wire:   wireAs(func(r CreatedWebhook) any { return wireWebhookCreated{Webhook: toWebhook(r.Webhook), Secret: r.Secret} }),
		secret: webhookSecretReply,
	}, nil
}

func (rc *reqCtx) listWebhooks() (int, any, error) {
	if rc.s.webhooks == nil {
		return 0, nil, featureOff("webhooks")
	}
	hooks, err := rc.s.webhooks.ListWebhooks(rc.r.Context(), rc.caller)
	if err != nil {
		return 0, nil, err
	}
	out := wireWebhookList{Webhooks: make([]wireWebhook, 0, len(hooks))}
	for _, h := range hooks {
		out.Webhooks = append(out.Webhooks, toWebhook(h))
	}
	return http.StatusOK, out, nil
}

func (rc *reqCtx) deleteWebhook() (writeOp, error) {
	if rc.s.webhooks == nil {
		return writeOp{}, featureOff("webhooks")
	}
	id := rc.r.PathValue("hook_id")
	if !hookIDRE.MatchString(id) {
		// An id that can't exist is not found
		// (x-hum-errors lists no INVALID_ARGUMENT); it consumes no key.
		return writeOp{}, &core.Error{Code: apierr.NotFound, Message: "no webhook " + id}
	}
	return writeOp{
		status: http.StatusNoContent,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			return nil, rc.s.webhooks.DeleteWebhook(ctx, rc.caller, id, idem)
		},
	}, nil
}

func webhookStateStr(s WebhookState) string {
	switch s {
	case WebhookActive:
		return "active"
	case WebhookRetrying:
		return "retrying"
	case WebhookPaused:
		return "paused"
	}
	return ""
}

type wireWebhook struct {
	HookID        string   `json:"hook_id"`
	URL           string   `json:"url"`
	Types         []string `json:"types"`
	Prefixes      []string `json:"prefixes"`
	KeyID         string   `json:"key_id,omitempty"`
	Owner         string   `json:"owner,omitempty"`
	State         string   `json:"state"`
	Cursor        int64    `json:"cursor"`
	Attempts      int      `json:"attempts"`
	NextAttemptAt *string  `json:"next_attempt_at"`
	LastStatus    *int     `json:"last_status"`
	LastError     *string  `json:"last_error"`
	CreatedAt     string   `json:"created_at"`
}

type wireWebhookCreated struct {
	Webhook wireWebhook `json:"webhook"`
	Secret  string      `json:"secret"`
}

type wireWebhookList struct {
	Webhooks []wireWebhook `json:"webhooks"`
}

func toWebhook(h Webhook) wireWebhook {
	w := wireWebhook{HookID: h.HookID, URL: h.URL, Types: make([]string, 0, len(h.Types)), Prefixes: h.Prefixes,
		KeyID: h.KeyID, Owner: h.Owner, State: webhookStateStr(h.State), Cursor: h.Cursor, Attempts: h.Attempts,
		NextAttemptAt: timeOmit(h.NextAttemptAt), LastError: strPtr(h.LastError), CreatedAt: timeStr(h.CreatedAt)}
	for _, t := range h.Types {
		w.Types = append(w.Types, string(t))
	}
	if w.Prefixes == nil {
		w.Prefixes = []string{}
	}
	if h.LastStatus != 0 {
		st := h.LastStatus
		w.LastStatus = &st
	}
	return w
}
