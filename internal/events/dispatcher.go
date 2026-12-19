package events

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/core"
)

// Defaults. The backoff cap is the D26 initial value; the rest are this
// package's initial values and are deployment config.
const (
	DefaultTimeout      = 10 * time.Second
	DefaultBackoffBase  = 5 * time.Second
	DefaultBackoffMax   = 10 * time.Minute    // D26, 15.4
	DefaultPauseAfter   = 29 * 24 * time.Hour // just inside the 30-day outbox retention (15.1, 15.4 step 6)
	DefaultPollInterval = 30 * time.Second
	DefaultBatchSize    = 100
	DefaultWorkers      = 8
	DefaultLeaseTTL     = time.Minute

	maxLastError    = 512
	maxResponseRead = 64 << 10
)

// ErrKeyInactive is returned by Access when the hook's key is revoked or
// expired; the hook is paused (15.4 step 3).
var ErrKeyInactive = errors.New("events: webhook key revoked or expired")

// Access applies the hook key's current rights to an event before it is sent
// (15.4 step 3, 13.3, 13.4): drop paths the key cannot read, redact, or skip
// the event. It returns the event to send and whether to send it at all, or
// ErrKeyInactive to pause the hook. It is implemented next to keys and
// policies (internal/auth or core). It is the only path-scope check on
// delivery (Matches only applies the hook's own filters), so Config.Access
// is required.
type Access interface {
	Visible(ctx context.Context, h Webhook, ev OutboxEvent) (OutboxEvent, bool, error)
}

// Config configures a Dispatcher. Store, OpenSecret and Access are required.
type Config struct {
	Store Store
	// OpenSecret decrypts webhooks.secret_enc (HUM_MASTER_KEY) into the HMAC
	// signing secret.
	OpenSecret func(enc []byte) ([]byte, error)
	// Access applies the hook key's rights to every event before it is sent.
	Access Access

	// Client sends deliveries. The default does not follow redirects (a 3xx
	// is a failed attempt), ignores proxy settings, and refuses loopback,
	// link-local, private, unspecified and multicast addresses at dial time
	// unless AllowInternal is set. A Client given here replaces all of that:
	// it must do its own address checks.
	Client *http.Client
	// AllowHTTP lets deliveries go to http:// URLs. By default only https://
	// is sent (15.4); the scheme is checked on every attempt.
	AllowHTTP bool
	// AllowInternal lets the default Client connect to the refused address
	// ranges, for deployments whose receivers are on a private network.
	AllowInternal bool

	Timeout      time.Duration // per POST
	BackoffBase  time.Duration // first retry delay
	BackoffMax   time.Duration // cap on the retry delay
	PauseAfter   time.Duration // pause when the stuck event is older than this
	PollInterval time.Duration // safety poll besides Notify
	BatchSize    int           // outbox rows read per query
	Workers      int           // hooks delivered concurrently
	LeaseTTL     time.Duration // per-hook lease, renewed before each POST
	Holder       string        // this instance in the leases table
	UserAgent    string

	Now    func() time.Time
	Logger *slog.Logger
	// OnPause is called when a hook is paused, for alerting (16.6).
	OnPause func(hookID, reason string)
}

// Dispatcher delivers outbox events to webhooks: per hook strictly in
// event_id order, at least once, one worker per hook across instances (lease
// "webhook:<hook_id>"). A failed event blocks the events after it until it is
// delivered or the hook is paused.
//
// The cursor only ever moves to an id OutboxAfter returned, and the Store
// contract says OutboxAfter never returns an id while a lower one can still
// commit, so an event that commits after a higher one is not skipped.
type Dispatcher struct {
	cfg  Config
	wake chan struct{}
	sem  chan struct{}
	wg   sync.WaitGroup

	mu       sync.Mutex
	inflight map[string]bool
	rerun    map[string]bool
}

// New returns a Dispatcher with defaults filled in.
func New(cfg Config) (*Dispatcher, error) {
	if cfg.Store == nil {
		return nil, errors.New("events: Config.Store is required")
	}
	if cfg.OpenSecret == nil {
		return nil, errors.New("events: Config.OpenSecret is required")
	}
	if cfg.Access == nil {
		// Without it a hook whose key is scoped to /docs/ would get events
		// and paths from all of /.
		return nil, errors.New("events: Config.Access is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = DefaultBackoffBase
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = DefaultBackoffMax
	}
	if cfg.PauseAfter <= 0 {
		cfg.PauseAfter = DefaultPauseAfter
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	if cfg.Workers <= 0 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = DefaultLeaseTTL
	}
	if cfg.LeaseTTL < 2*cfg.Timeout {
		cfg.LeaseTTL = 2 * cfg.Timeout
	}
	if cfg.Holder == "" {
		var b [8]byte
		_, _ = rand.Read(b[:])
		cfg.Holder = "humd-" + hex.EncodeToString(b[:])
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "hum-webhook/1"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Client == nil {
		cfg.Client = newClient(cfg.AllowInternal)
	}
	return &Dispatcher{
		cfg:      cfg,
		wake:     make(chan struct{}, 1),
		sem:      make(chan struct{}, cfg.Workers),
		inflight: map[string]bool{},
		rerun:    map[string]bool{},
	}, nil
}

var _ core.Notifier = (*Dispatcher)(nil)

// Notify wakes the dispatcher. It implements core.Notifier for in-process
// wake-ups; the PG listener on 'hum_events' calls it too. It never blocks.
func (d *Dispatcher) Notify(int64) {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Backoff is the delay before retry number attempts (1-based): BackoffBase
// doubled per attempt, capped at BackoffMax.
func (d *Dispatcher) Backoff(attempts int) time.Duration {
	return backoff(d.cfg.BackoffBase, d.cfg.BackoffMax, attempts)
}

func backoff(base, ceiling time.Duration, attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	delay := base
	for i := 1; i < attempts; i++ {
		delay *= 2
		if delay >= ceiling || delay <= 0 {
			return ceiling
		}
	}
	return min(delay, ceiling)
}

// Run delivers until ctx is done: on Notify, on the poll interval, and when
// the earliest retry falls due. It waits for running deliveries before
// returning ctx.Err().
func (d *Dispatcher) Run(ctx context.Context) error {
	ticker := time.NewTicker(d.cfg.PollInterval)
	defer ticker.Stop()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			d.wg.Wait()
			return ctx.Err()
		case <-d.wake:
		case <-ticker.C:
		case <-timer.C:
		}
		next := d.start(ctx)
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if !next.IsZero() {
			timer.Reset(max(next.Sub(d.cfg.Now()), 0))
		}
	}
}

// DeliverOnce runs one pass over all due hooks and waits for it to finish.
// Each hook is delivered until it is caught up or an attempt fails.
func (d *Dispatcher) DeliverOnce(ctx context.Context) error {
	hooks, _, err := d.due(ctx)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, h := range hooks {
		if !d.claim(h.HookID) {
			continue
		}
		wg.Add(1)
		go func(h Webhook) {
			defer wg.Done()
			defer d.release(h.HookID)
			select {
			case d.sem <- struct{}{}:
				d.deliverHook(ctx, h)
				<-d.sem
			case <-ctx.Done():
			}
		}(h)
	}
	wg.Wait()
	return nil
}

// start launches workers for due hooks and returns the earliest pending retry
// time (zero if none).
func (d *Dispatcher) start(ctx context.Context) time.Time {
	hooks, next, err := d.due(ctx)
	if err != nil {
		d.logf(slog.LevelWarn, "list webhooks", "err", err)
		return time.Time{}
	}
	for _, h := range hooks {
		if !d.claim(h.HookID) {
			continue
		}
		d.wg.Add(1)
		go func(h Webhook) {
			defer d.wg.Done()
			select {
			case d.sem <- struct{}{}:
				d.deliverHook(ctx, h)
				<-d.sem
			case <-ctx.Done():
			}
			if d.release(h.HookID) {
				d.Notify(0)
			}
		}(h)
	}
	return next
}

// due lists hooks that are not paused and not waiting for a retry, and the
// earliest retry time among the waiting ones.
func (d *Dispatcher) due(ctx context.Context) ([]Webhook, time.Time, error) {
	all, err := d.cfg.Store.Webhooks(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	now := d.cfg.Now()
	var out []Webhook
	var next time.Time
	for _, h := range all {
		if h.State == HookPaused {
			continue
		}
		if !h.NextAttemptAt.IsZero() && now.Before(h.NextAttemptAt) {
			if next.IsZero() || h.NextAttemptAt.Before(next) {
				next = h.NextAttemptAt
			}
			continue
		}
		out = append(out, h)
	}
	return out, next, nil
}

// claim marks a hook in flight in this process; if it already is, it asks for
// another pass when the running one ends (an event may have landed after it
// read the outbox).
func (d *Dispatcher) claim(hookID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inflight[hookID] {
		d.rerun[hookID] = true
		return false
	}
	d.inflight[hookID] = true
	return true
}

// release clears the in-flight mark and reports whether another pass was
// asked for, or the pass ended in a scheduled retry the timer must learn of.
func (d *Dispatcher) release(hookID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.inflight, hookID)
	again := d.rerun[hookID]
	delete(d.rerun, hookID)
	return again
}

// deliverHook delivers events after h.Cursor until caught up, an attempt
// fails, or the hook is paused, holding the hook's lease throughout.
func (d *Dispatcher) deliverHook(ctx context.Context, h Webhook) {
	lease := LeaseName(h.HookID)
	ok, err := d.cfg.Store.AcquireLease(ctx, lease, d.cfg.Holder, d.cfg.LeaseTTL)
	if err != nil || !ok {
		if err != nil {
			d.logf(slog.LevelWarn, "acquire lease", "hook", h.HookID, "err", err)
		}
		return
	}
	defer func() {
		// Release even if ctx is done, so another instance can take over.
		_ = d.cfg.Store.ReleaseLease(context.WithoutCancel(ctx), lease, d.cfg.Holder)
	}()

	saved := h.Cursor  // cursor as stored in the row
	cursor := h.Cursor // cursor including skipped events not yet stored
	attempts := h.Attempts
	var secret []byte

	save := func(dl Delivery) bool {
		err := d.cfg.Store.SaveDelivery(ctx, h.HookID, saved, dl)
		if err != nil {
			if !errors.Is(err, ErrHookNotFound) {
				d.logf(slog.LevelWarn, "save delivery", "hook", h.HookID, "err", err)
			}
			return false
		}
		saved = dl.Cursor
		return true
	}
	flushSkipped := func() {
		if cursor != saved {
			save(Delivery{State: HookActive, Cursor: cursor, Attempts: attempts, LastStatus: h.LastStatus, LastError: h.LastError})
		}
	}
	pause := func(reason string, status int) {
		if save(Delivery{State: HookPaused, Cursor: cursor, Attempts: attempts, LastStatus: status, LastError: truncate(reason)}) {
			d.logf(slog.LevelWarn, "webhook paused", "hook", h.HookID, "cursor", cursor, "reason", reason)
			if d.cfg.OnPause != nil {
				d.cfg.OnPause(h.HookID, reason)
			}
		}
	}

	for {
		evs, err := d.cfg.Store.OutboxAfter(ctx, cursor, d.cfg.BatchSize)
		if err != nil {
			d.logf(slog.LevelWarn, "read outbox", "hook", h.HookID, "err", err)
			flushSkipped()
			return
		}
		if len(evs) == 0 {
			flushSkipped()
			return
		}
		for _, ev := range evs {
			if ctx.Err() != nil {
				flushSkipped()
				return
			}
			if !Matches(h, ev) {
				cursor = ev.EventID
				continue
			}
			vis, send, err := d.cfg.Access.Visible(ctx, h, ev)
			switch {
			case errors.Is(err, ErrKeyInactive):
				pause(err.Error(), 0)
				return
			case err != nil:
				d.fail(h, ev, &cursor, &attempts, 0, fmt.Errorf("access check: %w", err), save, pause)
				return
			case !send:
				cursor = ev.EventID
				continue
			}
			ev = vis
			if ok, err := d.cfg.Store.AcquireLease(ctx, lease, d.cfg.Holder, d.cfg.LeaseTTL); err != nil || !ok {
				// Lost the lease (e.g. paused long enough to expire): stop;
				// the cursor check in SaveDelivery guards the rest.
				flushSkipped()
				return
			}
			if secret == nil {
				s, err := d.cfg.OpenSecret(h.SecretEnc)
				if err != nil {
					d.fail(h, ev, &cursor, &attempts, 0, fmt.Errorf("open secret: %w", err), save, pause)
					return
				}
				secret = s
			}
			status, err := d.post(ctx, h, ev, attempts+1, secret)
			if err != nil {
				if ctx.Err() != nil {
					// Shutting down: the attempt was cut short, not failed.
					flushSkipped()
					return
				}
				d.fail(h, ev, &cursor, &attempts, status, err, save, pause)
				return
			}
			cursor, attempts = ev.EventID, 0
			if !save(Delivery{State: HookActive, Cursor: cursor, LastStatus: status}) {
				return
			}
			h.LastStatus, h.LastError = status, ""
		}
	}
}

// fail records a failed attempt on ev: back off, or pause when ev has waited
// longer than PauseAfter.
func (d *Dispatcher) fail(h Webhook, ev OutboxEvent, cursor *int64, attempts *int, status int, cause error,
	save func(Delivery) bool, pause func(string, int)) {
	*attempts++
	now := d.cfg.Now()
	msg := cause.Error()
	if age := now.Sub(ev.CreatedAt); age >= d.cfg.PauseAfter {
		pause(fmt.Sprintf("event %d undelivered for %s: %s", ev.EventID, age.Round(time.Minute), msg), status)
		return
	}
	next := now.Add(d.Backoff(*attempts))
	d.logf(slog.LevelInfo, "delivery failed", "hook", h.HookID, "event", ev.EventID, "attempt", *attempts, "next", next, "err", msg)
	save(Delivery{State: HookRetrying, Cursor: *cursor, Attempts: *attempts, NextAttemptAt: next, LastStatus: status, LastError: truncate(msg)})
	// Make Run's timer pick up the new retry time.
	d.mu.Lock()
	d.rerun[h.HookID] = true
	d.mu.Unlock()
}

// post sends one signed delivery and returns the HTTP status (0 when there
// was no response) and an error unless the receiver answered 2xx.
func (d *Dispatcher) post(ctx context.Context, h Webhook, ev OutboxEvent, attempt int, secret []byte) (int, error) {
	if err := checkScheme(h.URL, d.cfg.AllowHTTP); err != nil {
		return 0, err
	}
	body, err := MarshalEvent(ev)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, d.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", d.cfg.UserAgent)
	req.Header.Set(HeaderEventID, strconv.FormatInt(ev.EventID, 10))
	req.Header.Set(HeaderEventType, string(ev.Type))
	req.Header.Set(HeaderAttempt, strconv.Itoa(attempt))
	req.Header.Set(HeaderSignature, Sign(d.cfg.Now(), body, secret))

	resp, err := d.cfg.Client.Do(req)
	if err != nil {
		// Only these generic texts reach last_error (shown by GET /webhooks),
		// so it cannot be used to probe which hosts and ports answer: a
		// timeout and a refused connection read the same, and the detail
		// goes to the log only.
		if errors.Is(err, errRefused) {
			d.logf(slog.LevelWarn, "webhook address refused by policy", "hook", h.HookID, "err", err)
			return 0, errRefused
		}
		if errors.Is(err, context.DeadlineExceeded) {
			d.logf(slog.LevelInfo, "webhook delivery timed out", "hook", h.HookID, "timeout", d.cfg.Timeout, "err", err)
		} else {
			d.logf(slog.LevelInfo, "webhook connection failed", "hook", h.HookID, "err", err)
		}
		return 0, errDelivery
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseRead))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("receiver answered %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// envelope is the Event schema shared by webhooks and GET /events (15.3).
type envelope struct {
	ID     int64           `json:"id"`
	Type   core.EventType  `json:"type"`
	Schema int16           `json:"schema"`
	At     string          `json:"at"`
	Actor  json.RawMessage `json:"actor"`
	Data   json.RawMessage `json:"data"`
}

// MarshalEvent renders an outbox row as the Event envelope (id, type, schema,
// at, actor, data) that webhooks POST and GET /events returns.
func MarshalEvent(ev OutboxEvent) ([]byte, error) {
	env := envelope{
		ID:     ev.EventID,
		Type:   ev.Type,
		Schema: ev.Schema,
		At:     ev.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		Actor:  ev.Actor,
		Data:   ev.Payload,
	}
	if env.Schema == 0 {
		env.Schema = 1
	}
	if len(env.Actor) == 0 {
		env.Actor = json.RawMessage(`{}`)
	}
	if len(env.Data) == 0 {
		env.Data = json.RawMessage(`{}`)
	}
	b, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("event %d: %w", ev.EventID, err)
	}
	return b, nil
}

func truncate(s string) string {
	if len(s) <= maxLastError {
		return s
	}
	return strings.ToValidUTF8(s[:maxLastError], "")
}

func (d *Dispatcher) logf(level slog.Level, msg string, args ...any) {
	if d.cfg.Logger != nil {
		d.cfg.Logger.Log(context.Background(), level, msg, args...)
	}
}
