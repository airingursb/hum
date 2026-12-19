package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/airingursb/hum/internal/core"
)

// enumCase holds one enum mapping: the string of every Go value (in order),
// what an unknown value maps to, the openapi enum it must fall in, and the
// openapi values no Go value produces yet (reserved).
type enumCase struct {
	name     string
	got      []string
	unknown  string
	enum     []string
	reserved []string
}

func strs[T any](f func(T) string, vs ...T) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = f(v)
	}
	return out
}

func TestEnumStringsMatchOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	cases := []enumCase{
		{"modeStr", strs(modeStr, core.ModeFile, core.ModeExec, core.ModeSymlink, core.ModeGitlink),
			modeStr(99), specEnum(t, spec, "Mode"), nil},
		{"fileOpStr", strs(fileOpStr, core.OpAdd, core.OpModify, core.OpDelete, core.OpChmod),
			fileOpStr(99), specEnum(t, spec, "FileOp"), nil},
		{"draftStateStr", strs(draftStateStr, core.DraftOpen, core.DraftInReview, core.DraftMergeable, core.DraftConflicted,
			core.DraftMerged, core.DraftAbandoned, core.DraftExpired, core.DraftFolded),
			draftStateStr(99), specEnum(t, spec, "DraftState"), nil},
		{"strategyStr", strs(strategyStr, core.StrategyText, core.StrategyAppend, core.StrategyRegenerate, core.StrategyJSON,
			core.StrategyAST, core.StrategyNone),
			strategyStr(99), specEnum(t, spec, "Strategy"), nil},
		{"conflictKindStr", strs(conflictKindStr, core.ConflictBothModified, core.ConflictModifyDelete, core.ConflictAddAdd,
			core.ConflictBinary, core.ConflictMode, core.ConflictRegenerate, core.ConflictCaseCollision, core.ConflictFileDir,
			core.ConflictStackParentGone),
			conflictKindStr(99), specEnum(t, spec, "ConflictKind"), nil},
		{"keyKindStr", strs(keyKindStr, core.KeyPerson, core.KeyService, core.KeySession, core.KeyBuild),
			keyKindStr(99), specEnum(t, spec, "KeyKind"), nil},
		{"actorKindStr", strs(actorKindStr, core.ActorHuman, core.ActorAgent, core.ActorService, core.ActorImport),
			actorKindStr(99), specEnum(t, spec, "ActorKind"), nil},
		{"refKindStr", strs(refKindStr, core.RefMain, core.RefRelease, core.RefLegacy),
			refKindStr(99), specEnum(t, spec, "RefKind"), nil},
		{"auditResultStr", strs(auditResultStr, core.AuditOK, core.AuditDenied, core.AuditUnchanged),
			auditResultStr(99), specEnum(t, spec, "AuditEntry", "result"), nil},
		{"changesetKindStr", strs(changesetKindStr, core.ChangesetNormal, core.ChangesetRevert, core.ChangesetImport),
			changesetKindStr(99), specEnum(t, spec, "Changeset", "kind"), []string{"cherry_pick", "purge"}},
		{"changesetKindStr (event)", strs(changesetKindStr, core.ChangesetNormal, core.ChangesetRevert, core.ChangesetImport),
			changesetKindStr(99), specEnum(t, spec, "ChangesetMergedData", "kind"), []string{"cherry_pick", "purge"}},
		{"mergeKindStr", strs(mergeKindStr, core.MergeAsIs, core.MergeDiff3, core.MergeAppend),
			mergeKindStr(99), specEnum(t, spec, "ChangesetFile", "merge_kind"), nil},
		{"gitRelationStr", strs(gitRelationStr, core.GitOneToOne, core.GitSideMerge, core.GitExported),
			gitRelationStr(99), specEnum(t, spec, "GitResolution", "relation"), nil},
		{"repoModeStr", strs(repoModeStr, core.RepoNormal, core.RepoFollow, core.RepoFrozen),
			repoModeStr(99), specEnum(t, spec, "Repo", "mode"), nil},
		// uploads.state 1..5 (migrations); 0 and unknown read as verified.
		{"uploadStateStr", strs(uploadStateStr, 1, 2, 3, 4, 5),
			"", specEnum(t, spec, "Upload", "state"), nil},
		{"webhookStateStr", strs(webhookStateStr, WebhookActive, WebhookRetrying, WebhookPaused),
			webhookStateStr(99), specEnum(t, spec, "Webhook", "state"), nil},
		{"jobStateStr", strs(jobStateStr, JobQueued, JobRunning, JobSucceeded, JobFailed),
			jobStateStr(99), specEnum(t, spec, "JobState"), nil},
	}
	for _, c := range cases {
		seen := map[string]bool{}
		for i, s := range c.got {
			if !slices.Contains(c.enum, s) {
				t.Errorf("%s: value #%d gives %q, not in openapi enum %v", c.name, i, s, c.enum)
			}
			if seen[s] {
				t.Errorf("%s: %q produced twice", c.name, s)
			}
			seen[s] = true
		}
		for _, e := range c.enum {
			if !seen[e] && !slices.Contains(c.reserved, e) {
				t.Errorf("%s: openapi value %q is produced by no Go value", c.name, e)
			}
		}
		for _, r := range c.reserved {
			if seen[r] {
				t.Errorf("%s: %q is listed as reserved but is produced; drop it from reserved", c.name, r)
			}
		}
		if c.unknown != "" {
			t.Errorf("%s: an unknown value gives %q, want \"\"", c.name, c.unknown)
		}
	}
	if s := uploadStateStr(0); s != "verified" {
		t.Errorf("uploadStateStr(0) = %q, want verified", s)
	}
	if s := uploadStateStr(9); s != "verified" {
		t.Errorf("uploadStateStr(9) = %q, want verified", s)
	}
}

// The parsers accept exactly the openapi values and round-trip with the
// matching ...Str.
func TestEnumParsersMatchOpenAPI(t *testing.T) {
	spec := loadSpec(t)
	for _, s := range specEnum(t, spec, "Mode") {
		m, err := parseMode(s)
		if err != nil || modeStr(m) != s {
			t.Errorf("parseMode(%q) = %v %v", s, m, err)
		}
	}
	if m, err := parseMode(""); err != nil || m != 0 {
		t.Errorf("parseMode(\"\") = %v %v, want 0 (unset)", m, err)
	}
	for _, s := range specEnum(t, spec, "FileOp") {
		o, err := parseFileOp(s)
		if err != nil || fileOpStr(o) != s {
			t.Errorf("parseFileOp(%q) = %v %v", s, o, err)
		}
	}
	for _, s := range specEnum(t, spec, "KeyKind") {
		k, err := parseKeyKind(s)
		if err != nil || keyKindStr(k) != s {
			t.Errorf("parseKeyKind(%q) = %v %v", s, k, err)
		}
	}
	for _, bad := range []string{"File", "dir", "100644", " file"} {
		if _, err := parseMode(bad); err == nil {
			t.Errorf("parseMode(%q) accepted", bad)
		}
	}
	for _, bad := range []string{"", "Add", "rename"} {
		if _, err := parseFileOp(bad); err == nil {
			t.Errorf("parseFileOp(%q) accepted", bad)
		}
	}
	for _, bad := range []string{"", "robot", "Person"} {
		if _, err := parseKeyKind(bad); err == nil {
			t.Errorf("parseKeyKind(%q) accepted", bad)
		}
	}

	takes := specEnum(t, spec, "Take")
	for _, s := range takes {
		if !takeOK(s) {
			t.Errorf("takeOK(%q) = false", s)
		}
	}
	for _, s := range []string{"", "base", "ours", "theirs", "Draft"} {
		if takeOK(s) {
			t.Errorf("takeOK(%q) = true", s)
		}
	}
	if !slices.Equal(takes, []string{string(core.TakeDraft), string(core.TakeTarget), string(core.TakeContent)}) {
		t.Errorf("core Take values %v differ from openapi %v", []core.Take{core.TakeDraft, core.TakeTarget, core.TakeContent}, takes)
	}
}

func TestToCopySource(t *testing.T) {
	if c, err := toCopySource("f", nil); c != nil || err != nil {
		t.Fatalf("nil: %v %v", c, err)
	}
	for _, in := range []wireCopyFrom{{}, {Path: "/a"}, {Version: "main@1"}} {
		c, err := toCopySource("changes[2].copy_from", &in)
		if c != nil || err == nil || !strings.Contains(err.Error(), "changes[2].copy_from needs path and version") {
			t.Errorf("%+v: %v %v", in, c, err)
		}
	}
	c, err := toCopySource("f", &wireCopyFrom{Path: "/hum/a.go", Version: "main@12"})
	if err != nil || *c != (core.CopySource{Path: "/hum/a.go", Version: "main@12"}) {
		t.Fatalf("ok: %v %v", c, err)
	}
}
