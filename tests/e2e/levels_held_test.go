package e2e

import (
	"net/http"
	"testing"
)

// A 200 exists: false for a restricted file counts as a level turning the
// read down only once a higher key showed the file exists with the
// expected content: a file the fixture failed to write reads the same, and
// must not pass rows 23-29 as "levels in force". A plain unit test: it
// needs no server and is not a row of the report.
func TestLevelsAbsentNeedsHeldFile(t *testing.T) {
	const want = "restricted content\n"
	absent := resp{status: http.StatusOK, body: []byte(`{"path":"/r/secret/a.md","exists":false}`)}
	content := resp{status: http.StatusOK, body: []byte(`{"path":"/r/secret/a.md","exists":true,"content":"restricted content\n"}`)}
	other := resp{status: http.StatusOK, body: []byte(`{"path":"/r/secret/a.md","exists":true,"content":"something else\n"}`)}
	notFound := resp{status: http.StatusNotFound, body: []byte(`{"error":{"code":"NOT_FOUND","message":"no such path"}}`)}

	// levelDenied and readHigh/checkPathLevel through it.
	if levelDenied(absent, false) {
		t.Errorf("levelDenied(200 exists: false, not held) = true; a missing file is not a level")
	}
	if !levelDenied(absent, true) {
		t.Errorf("levelDenied(200 exists: false, held) = false")
	}
	if !levelDenied(notFound, false) {
		t.Errorf("levelDenied(404 NOT_FOUND) = false")
	}

	// heldBy: only a read with the content confirms the file.
	for _, c := range []struct {
		name string
		x    resp
		ok   bool
	}{{"content", content, true}, {"other content", other, false}, {"exists false", absent, false}, {"404", notFound, false}} {
		if got := heldBy(c.x, want); got != c.ok {
			t.Errorf("heldBy(%s) = %v, want %v", c.name, got, c.ok)
		}
	}

	// probeConceal (rows 24, 25): not held, exists: false is an error, never "enforced".
	if enf, err := concealVerdict(absent, false, want); enf || err == nil {
		t.Errorf("concealVerdict(exists false, not held) = %v, %v; want false and an error", enf, err)
	}
	if enf, err := concealVerdict(absent, true, want); !enf || err != nil {
		t.Errorf("concealVerdict(exists false, held) = %v, %v; want true, nil", enf, err)
	}
	if enf, err := concealVerdict(content, false, want); enf || err != nil {
		t.Errorf("concealVerdict(content) = %v, %v; want false, nil (not enforced)", enf, err)
	}

	// The probe fixture (rows 27-29): the high key's reads before and after the policy.
	for _, c := range []struct {
		name     string
		pre, hx  resp
		hiLevel2 bool
		ok       bool
	}{
		{"never written", absent, absent, false, false},
		{"never written, level-2 key", absent, absent, true, false},
		{"written, level-2 key reads it", content, content, true, true},
		{"written, level-2 key sees exists false", content, absent, true, false},
		{"written, level-2 key reads other content", content, other, true, false},
		{"written, high key is level 1", content, absent, false, true},
	} {
		if err := absentHeld(c.pre, c.hx, c.hiLevel2, want); (err == nil) != c.ok {
			t.Errorf("absentHeld(%s) = %v, want ok %v", c.name, err, c.ok)
		}
	}
}
