package api

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// serveWrite runs one idempotent write (9.6, 7.7, D1, D5, D21):
//
//  1. Idempotency-Key present (else 400 IDEM_KEY_REQUIRED) and at most 200
//     chars (else 400 INVALID_ARGUMENT);
//  2. parse and validate the request (400s here consume no key);
//  3. reserve the placeholder (core.IdempotencyLease, renewed while the
//     write runs). An existing row answers by itself: different request
//     hash -> 422 IDEM_KEY_REUSED, done -> the stored (status, body) with
//     Idempotent-Replayed: true, in progress -> wait up to Config.IdemWait
//     for it to finish (replay) or for its lease to run out (take over),
//     then 409 IDEM_IN_PROGRESS with Retry-After;
//  4. call core with core.Idempotency{Key, ScopeHash, Encode}; Encode is the
//     same function that renders this response, so what core stores is
//     byte-for-byte what is sent now;
//  5. a final outcome is recorded with Complete (a no-op when core already
//     wrote it in its transaction); anything else releases the placeholder.
//
// Exception (D40): for a create whose reply carries a secret (op.secret),
// Encode renders the reply without the secret, which is what core and
// Complete store; only this response carries the secret. A replay of such a
// stored 2xx reply answers 409 SECRET_NOT_REPLAYABLE with the created id.
func (s *Server) serveWrite(rc *reqCtx, rt route) {
	w, r := rc.w, rc.r
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		writeError(w, &core.Error{Code: apierr.IdemKeyRequired, Message: "writes need an Idempotency-Key header"}, rc.ec)
		return
	}
	if len(key) > MaxIdempotencyKeyLen {
		writeError(w, badArg("Idempotency-Key is longer than 200 characters"), rc.ec)
		return
	}
	op, err := rt.write(rc)
	if err != nil {
		writeError(w, err, rc.ec)
		return
	}

	routeTmpl := apiPrefix + rt.path
	scope := ScopeHash(rc.caller.Principal, r.Method, routeTmpl, key)
	reqHash := RequestHash(r.URL.EscapedPath(), r.URL.Query(), rc.body)
	ctx := r.Context()
	got, reserved, err := s.reserve(ctx, IdemRecord{
		ScopeHash:     scope,
		Principal:     rc.caller.Principal,
		Method:        r.Method,
		Route:         routeTmpl,
		Key:           key,
		RequestSHA256: reqHash,
	})
	if err != nil {
		writeError(w, &core.Error{Code: apierr.Unavailable, Message: "idempotency store unavailable", Cause: err}, rc.ec)
		return
	}
	if !reserved {
		switch {
		case !bytes.Equal(got.RequestSHA256, reqHash):
			writeError(w, &core.Error{Code: apierr.IdemKeyReused, Message: "Idempotency-Key was already used with a different request"}, rc.ec)
		case got.State == IdemDone && op.secret != nil && got.StatusCode >= 200 && got.StatusCode < 300:
			// The stored reply has no secret (D40): say what was created
			// instead of answering 201 without the secret.
			w.Header().Set("Idempotent-Replayed", "true")
			writeError(w, op.secret.replay(got.Response), rc.ec)
		case got.State == IdemDone:
			w.Header().Set("Idempotent-Replayed", "true")
			writeJSONBytes(w, got.StatusCode, got.Response)
		default:
			wait := math.Ceil(got.LockedUntil.Sub(s.now()).Seconds())
			if wait < 1 {
				wait = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(int(wait)))
			writeError(w, &core.Error{Code: apierr.IdemInProgress, Message: "a request with this Idempotency-Key is still being processed"}, rc.ec)
		}
		return
	}

	// Cleanup must happen even if the client went away.
	bg := context.WithoutCancel(ctx)
	hb := s.keepIdemLease(bg, scope, got.LockedUntil)
	settled := false
	defer func() {
		if !settled {
			// core panicked: free the key so a retry runs again; the base
			// handler turns the panic into 500 INTERNAL.
			_ = s.idem.Release(bg, scope, hb.stop())
		}
	}()

	encode := encoder(op, rc.ec)
	store := storedEncoder(op, rc.ec)
	res, callErr := op.run(ctx, &core.Idempotency{Key: key, ScopeHash: scope, Encode: store})
	status, body, encErr := encode(res, callErr)
	if encErr != nil {
		callErr = &core.Error{Code: apierr.Internal, Message: "internal error", Cause: encErr}
		status, body, _ = encodeError(callErr, rc.ec)
	}
	if finalOutcome(status, callErr) {
		sStatus, sBody := status, body
		if op.secret != nil && encErr == nil {
			sStatus, sBody, encErr = store(res, callErr)
			if encErr != nil {
				// Never fall back to storing the reply with the secret.
				callErr = &core.Error{Code: apierr.Internal, Message: "internal error", Cause: encErr}
				status, body, _ = encodeError(callErr, rc.ec)
				sStatus, sBody = status, body
			}
		}
		lease := hb.stop()
		if finalOutcome(sStatus, callErr) {
			err = s.idem.Complete(bg, scope, lease, sStatus, sBody)
		} else {
			err = s.idem.Release(bg, scope, lease)
		}
	} else {
		err = s.idem.Release(bg, scope, hb.stop())
	}
	settled = true
	if err != nil {
		s.log.Error("idempotency settle failed", "request_id", rc.ec.requestID, "err", rc.ec.mask.masker()(err.Error()))
	}
	if callErr != nil {
		logServerError(rc.ec, status, callErr)
		switch toCoreError(callErr).Code {
		case apierr.RateLimited, apierr.Unavailable, apierr.IdemInProgress:
			w.Header().Set("Retry-After", "1")
		}
	}
	writeJSONBytes(w, status, body)
}

// storedEncoder returns the core.Idempotency.Encode function of a write: the
// reply kept for replay. It is encoder's, except that a create with a secret
// (op.secret, D40) leaves the secret out of a successful reply.
func storedEncoder(op writeOp, ec errorContext) func(any, error) (int, []byte, error) {
	if op.secret == nil {
		return encoder(op, ec)
	}
	stored := op
	stored.wire = op.secret.stored
	return encoder(stored, ec)
}

// encoder renders (result, err) exactly as the handler sends it.
func encoder(op writeOp, ec errorContext) func(any, error) (int, []byte, error) {
	return func(result any, err error) (int, []byte, error) {
		if err != nil {
			return encodeError(err, ec)
		}
		if op.status == http.StatusNoContent {
			// 204 has no body; the idempotency row stores a NULL response.
			return op.status, nil, nil
		}
		v, werr := op.wire(result)
		if werr != nil {
			return 0, nil, werr
		}
		b, merr := json.Marshal(v)
		if merr != nil {
			return 0, nil, merr
		}
		status := op.status
		if status == 0 {
			status = http.StatusOK
		}
		return status, b, nil
	}
}

// idemPoll is how often a write waiting for another request with its key
// (Config.IdemWait) looks at the row again.
const idemPoll = 200 * time.Millisecond

// DefaultIdemWait is the Config.IdemWait humd uses: a whole lease and a
// little, so a retry after a crash gets taken over instead of a 409.
const DefaultIdemWait = core.IdempotencyLease + 2*time.Second

// reserve is IdemStore.Reserve, waiting up to s.idemWait while the row is
// another request's of the same body still in progress (see Config.IdemWait).
// It stops waiting when the server drains, so the wait never holds a
// shutdown.
func (s *Server) reserve(ctx context.Context, rec IdemRecord) (IdemRecord, bool, error) {
	deadline := time.Now().Add(s.idemWait)
	for {
		got, reserved, err := s.idem.Reserve(ctx, rec, core.IdempotencyLease)
		if err != nil || reserved || got.State != IdemInProgress || !bytes.Equal(got.RequestSHA256, rec.RequestSHA256) ||
			s.Draining() || !time.Now().Add(idemPoll).Before(deadline) {
			return got, reserved, err
		}
		t := time.NewTimer(idemPoll)
		select {
		case <-ctx.Done():
			t.Stop()
			return got, false, nil
		case <-s.drain.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

// idemHeartbeat renews a reserved placeholder every third of the lease
// while the write runs; stop ends it and returns the lease token (the row's
// locked_until) that Complete and Release must use.
type idemHeartbeat struct {
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	token  time.Time
}

func (s *Server) keepIdemLease(ctx context.Context, scope []byte, token time.Time) *idemHeartbeat {
	ctx, cancel := context.WithCancel(ctx)
	hb := &idemHeartbeat{cancel: cancel, done: make(chan struct{}), token: token}
	go func() {
		defer close(hb.done)
		t := time.NewTicker(s.idemRenewEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			hb.mu.Lock()
			cur := hb.token
			hb.mu.Unlock()
			next, ok, err := s.idem.Renew(ctx, scope, cur, core.IdempotencyLease)
			switch {
			case err != nil:
				if ctx.Err() == nil {
					s.log.Warn("idempotency lease renew failed", "err", err)
				}
			case !ok:
				// Done (core stored the result) or taken over: nothing to keep.
				return
			default:
				hb.mu.Lock()
				hb.token = next
				hb.mu.Unlock()
			}
		}
	}()
	return hb
}

func (h *idemHeartbeat) stop() time.Time {
	h.cancel()
	<-h.done
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.token
}
