package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// ConflictDetails.draft_state is set only by POST /commit (D45); every other
// conflict leaves it out.
func TestConflictDetailsDraftState(t *testing.T) {
	plain, _ := json.Marshal(toConflictDetails(core.ConflictDetails{DraftID: "d_1"}))
	if strings.Contains(string(plain), "draft_state") {
		t.Fatalf("draft_state on a plain conflict: %s", plain)
	}
	kept, _ := json.Marshal(toConflictDetails(core.ConflictDetails{DraftID: "d_1", DraftState: core.DraftAbandoned}))
	if !strings.Contains(string(kept), `"draft_state":"abandoned"`) {
		t.Fatalf("draft_state missing: %s", kept)
	}
}
