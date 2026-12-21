package e2e

import "testing"

// HUM_E2E_LEVELS: "required" turns the gaps of rows 23-29 into failures,
// other rows are not affected, and an unknown value is an error. A plain
// unit test: it needs no server and is not a row of the report.
func TestLevelsModeEnv(t *testing.T) {
	for _, c := range []struct {
		v       string
		on, err bool
	}{{"", false, false}, {"required", true, false}, {"require", false, true}, {"1", false, true}} {
		on, err := levelsMode(c.v)
		if on != c.on || (err != nil) != c.err {
			t.Errorf("levelsMode(%q) = %v, %v; want %v, error %v", c.v, on, err, c.on, c.err)
		}
	}

	t.Setenv("HUM_E2E_LEVELS", "required")
	for n, want := range map[int]bool{17: false, 22: false, 23: true, 25: true, 27: true, 29: true, 30: false} {
		if got := levelsRequired(&R{T: t, n: n}); got != want {
			t.Errorf("HUM_E2E_LEVELS=required: levelsRequired(row %d) = %v, want %v", n, got, want)
		}
	}
	t.Setenv("HUM_E2E_LEVELS", "")
	if levelsRequired(&R{T: t, n: 28}) {
		t.Errorf("HUM_E2E_LEVELS unset: levelsRequired(row 28) = true")
	}
}
