package events

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	secret := []byte("whsec_test")
	body := []byte(`{"id":1,"type":"changeset.merged"}`)
	now := time.Unix(1_800_000_000, 0)
	hdr := Sign(now, body, secret)

	if !strings.HasPrefix(hdr, "t=1800000000,v1=") {
		t.Fatalf("header = %q", hdr)
	}
	if err := Verify(hdr, body, secret, now.Add(time.Minute), 0); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}

	cases := []struct {
		name   string
		header string
		body   []byte
		secret []byte
		now    time.Time
		want   error
	}{
		{"tampered body", hdr, []byte(`{"id":2,"type":"changeset.merged"}`), secret, now, ErrSignatureMismatch},
		{"re-serialised body", hdr, []byte(`{"id": 1, "type": "changeset.merged"}`), secret, now, ErrSignatureMismatch},
		{"wrong secret", hdr, body, []byte("other"), now, ErrSignatureMismatch},
		{"too old", hdr, body, secret, now.Add(DefaultTolerance + time.Second), ErrSignatureExpired},
		{"from the future", hdr, body, secret, now.Add(-DefaultTolerance - time.Second), ErrSignatureExpired},
		{"empty", "", body, secret, now, ErrSignatureMalformed},
		{"no v1", "t=1800000000", body, secret, now, ErrSignatureMalformed},
		{"no t", strings.SplitN(hdr, ",", 2)[1], body, secret, now, ErrSignatureMalformed},
		{"bad hex", "t=1800000000,v1=zz", body, secret, now, ErrSignatureMalformed},
		{"short mac", "t=1800000000,v1=abcd", body, secret, now, ErrSignatureMalformed},
		{"bad t", "t=soon," + strings.SplitN(hdr, ",", 2)[1], body, secret, now, ErrSignatureMalformed},
		{"two t", "t=1," + hdr, body, secret, now, ErrSignatureMalformed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Verify(c.header, c.body, c.secret, c.now, 0)
			if !errors.Is(err, c.want) {
				t.Fatalf("Verify = %v, want %v", err, c.want)
			}
		})
	}
}

func TestVerifyRotation(t *testing.T) {
	oldS, newS := []byte("old"), []byte("new")
	body := []byte(`{}`)
	now := time.Unix(1_800_000_000, 0)
	hdr := Sign(now, body, newS, oldS)
	if n := strings.Count(hdr, "v1="); n != 2 {
		t.Fatalf("want two v1 during rotation, got %d in %q", n, hdr)
	}
	for _, s := range [][]byte{oldS, newS} {
		if err := Verify(hdr, body, s, now, 0); err != nil {
			t.Fatalf("secret %q rejected: %v", s, err)
		}
	}
	if err := Verify(hdr, body, []byte("neither"), now, 0); !errors.Is(err, ErrSignatureMismatch) {
		t.Fatalf("unrelated secret: %v", err)
	}
}

func TestVerifyCustomToleranceAndUnknownScheme(t *testing.T) {
	secret := []byte("s")
	body := []byte(`x`)
	now := time.Unix(1_800_000_000, 0)
	hdr := Sign(now, body, secret) + ",v2=whatever"
	if err := Verify(hdr, body, secret, now.Add(30*time.Second), 10*time.Second); !errors.Is(err, ErrSignatureExpired) {
		t.Fatalf("custom tolerance: %v", err)
	}
	if err := Verify(hdr, body, secret, now, 10*time.Second); err != nil {
		t.Fatalf("unknown scheme should be ignored: %v", err)
	}
}
