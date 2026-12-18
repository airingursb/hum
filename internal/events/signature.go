// Package events delivers outbox rows to webhooks (15.4). Core writes events
// into the outbox inside business transactions; this package reads them after
// each webhook's cursor, filters, signs and POSTs them in order, at least once.
package events

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Request headers on every delivery (15.4, api/openapi.yaml webhooks.humEvent).
const (
	HeaderEventID   = "Hum-Event-Id"
	HeaderEventType = "Hum-Event-Type"
	HeaderAttempt   = "Hum-Delivery-Attempt"
	HeaderSignature = "Hum-Signature"
)

// DefaultTolerance is how far a signature timestamp may be from the
// receiver's clock before Verify rejects it (15.4 suggests 5 minutes).
const DefaultTolerance = 5 * time.Minute

// Verification errors. Callers should answer non-2xx for all of them and not
// tell the sender which one it was.
var (
	ErrSignatureMalformed = errors.New("events: malformed Hum-Signature header")
	ErrSignatureMismatch  = errors.New("events: no v1 signature matches")
	ErrSignatureExpired   = errors.New("events: signature timestamp outside tolerance")
)

// Sign returns the Hum-Signature header value for body sent at t:
//
//	t=<unix seconds>,v1=<hex HMAC-SHA256(secret, t + "." + body)>
//
// With more than one secret (rotation, 15.4) one v1 is added per secret, in
// the order given.
func Sign(t time.Time, body []byte, secrets ...[]byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	var b strings.Builder
	b.WriteString("t=")
	b.WriteString(ts)
	for _, s := range secrets {
		b.WriteString(",v1=")
		b.WriteString(hex.EncodeToString(mac(s, ts, body)))
	}
	return b.String()
}

func mac(secret []byte, ts string, body []byte) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(ts))
	h.Write([]byte{'.'})
	h.Write(body)
	return h.Sum(nil)
}

// Verify checks a Hum-Signature header against the raw request body, as a
// receiver should before parsing the JSON (15.4):
//
//  1. HMAC-SHA256(secret, t + "." + body) over the bytes as received;
//  2. constant-time compare with every v1; none matching is a failure;
//  3. t further than tolerance from now (either direction) is a failure.
//
// tolerance <= 0 means DefaultTolerance. Receivers still de-duplicate by
// Hum-Event-Id, since delivery is at least once.
func Verify(header string, body, secret []byte, now time.Time, tolerance time.Duration) error {
	if tolerance <= 0 {
		tolerance = DefaultTolerance
	}
	var ts string
	var sigs [][]byte
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return ErrSignatureMalformed
		}
		switch k {
		case "t":
			if ts != "" {
				return ErrSignatureMalformed
			}
			ts = v
		case "v1":
			raw, err := hex.DecodeString(v)
			if err != nil || len(raw) != sha256.Size {
				return ErrSignatureMalformed
			}
			sigs = append(sigs, raw)
		default:
			// Unknown schemes are ignored so new ones can be added later.
		}
	}
	if ts == "" || len(sigs) == 0 {
		return ErrSignatureMalformed
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrSignatureMalformed
	}
	want := mac(secret, ts, body)
	matched := false
	for _, s := range sigs {
		if hmac.Equal(s, want) {
			matched = true
		}
	}
	if !matched {
		return ErrSignatureMismatch
	}
	if d := now.Sub(time.Unix(sec, 0)); d > tolerance || d < -tolerance {
		return fmt.Errorf("%w: %s", ErrSignatureExpired, d.Round(time.Second))
	}
	return nil
}
