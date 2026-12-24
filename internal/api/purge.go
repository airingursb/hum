package api

import (
	"context"
	"net/http"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// Hard delete of content (13.9): POST /admin/purge:preview and POST
// /admin/purge (`hum admin purge`). The HTTP layer checks x-hum-ops (admin)
// and the request's shape; whether the key covers "/" and the content's
// levels, whether the head of main still holds it (CONTENT_IN_USE) and the
// rest are core's (core.Purger).

// purgerOf returns c's purge surface, or nil when the core was built without
// it; the two routes then answer 503 UNAVAILABLE, like retention admin.
func purgerOf(c Core) core.Purger {
	p, _ := c.(core.Purger)
	return p
}

func purgeOff() error { return featureOff("purge") }

// purgeTargetReq is openapi PurgeTarget: blob, or path with an optional ref.
type purgeTargetReq struct {
	Blob *string `json:"blob"`
	Path *string `json:"path"`
	Ref  *string `json:"ref"`
}

type purgeReq struct {
	purgeTargetReq
	Reason *string `json:"reason"`
}

func (t purgeTargetReq) target() (core.PurgeTarget, error) {
	var out core.PurgeTarget
	if (t.Blob == nil) == (t.Path == nil) {
		return out, badArg("give exactly one of blob and path")
	}
	if t.Blob != nil {
		if t.Ref != nil {
			return out, badArg("ref goes with path, not with blob")
		}
		h, err := parseHash(*t.Blob)
		if err != nil {
			return out, badArg("blob: " + err.Error())
		}
		out.Blob = &h
		return out, nil
	}
	out.Path = *t.Path
	if t.Ref != nil {
		out.Version = *t.Ref
	}
	return out, nil
}

func (rc *reqCtx) previewPurge() (int, any, error) {
	if rc.s.purger == nil {
		return 0, nil, purgeOff()
	}
	var req purgeTargetReq
	if err := rc.decodeBody(&req); err != nil {
		return 0, nil, err
	}
	t, err := req.target()
	if err != nil {
		return 0, nil, err
	}
	plan, err := rc.s.purger.PreviewPurge(rc.r.Context(), rc.caller, t)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toPurgePlan(plan), nil
}

func (rc *reqCtx) purge() (writeOp, error) {
	if rc.s.purger == nil {
		return writeOp{}, purgeOff()
	}
	var req purgeReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	t, err := req.target()
	if err != nil {
		return writeOp{}, err
	}
	if req.Reason == nil || *req.Reason == "" {
		return writeOp{}, badArg("reason is required")
	}
	if utf8.RuneCountInString(*req.Reason) > core.MaxPurgeReason {
		return writeOp{}, badArg("reason is longer than 500 characters")
	}
	in := core.PurgeRequest{Target: t, Reason: *req.Reason}
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.purger.Purge(ctx, rc.caller, in)
		},
		wire: wireAs(func(r core.PurgeResult) any { return toPurgeResult(r) }),
	}, nil
}

// ---------- wire shapes (openapi PurgePlan, PurgeResult, PurgeRecord) ----------

type wirePurgeRecord struct {
	Record    int64   `json:"record"`
	Blob      string  `json:"blob"`
	Size      int64   `json:"size"`
	GitSHA1   string  `json:"git_sha1"`
	PurgedAt  string  `json:"purged_at"`
	Principal string  `json:"principal"`
	KeyID     *string `json:"key_id"`
	Reason    string  `json:"reason"`
	Done      bool    `json:"done"`
	DoneAt    *string `json:"done_at"`
}

type wirePurgeVersion struct {
	Ref     string `json:"ref"`
	Path    string `json:"path"`
	FromSeq int64  `json:"from_seq"`
	ToSeq   *int64 `json:"to_seq"`
}

type wirePurgeDraft struct {
	DraftID string  `json:"draft_id"`
	State   string  `json:"state"`
	Path    *string `json:"path"`
	Rev     int     `json:"rev"`
	Where   string  `json:"where"`
}

type wirePurgeGitCommit struct {
	Repo     string `json:"repo"`
	GitSHA   string `json:"git_sha"`
	Ref      string `json:"ref"`
	Seq      int64  `json:"seq"`
	Relation string `json:"relation"`
}

type wirePurgePlan struct {
	Blob       string               `json:"blob"`
	Size       int64                `json:"size"`
	GitSHA1    string               `json:"git_sha1"`
	IsText     bool                 `json:"is_text"`
	Levels     []int                `json:"levels"`
	Purged     *wirePurgeRecord     `json:"purged"`
	Blocked    []string             `json:"blocked"`
	Versions   []wirePurgeVersion   `json:"versions"`
	Drafts     []wirePurgeDraft     `json:"drafts"`
	GitCommits []wirePurgeGitCommit `json:"git_commits"`
	Uploads    int                  `json:"uploads"`
	Bundles    []string             `json:"bundles"`
	Truncated  bool                 `json:"truncated"`
}

type wirePurgeDeleted struct {
	Objects  int      `json:"objects"`
	Versions int      `json:"versions"`
	Bundles  []string `json:"bundles"`
}

type wirePurgeResult struct {
	wirePurgeRecord
	Already bool             `json:"already"`
	Plan    wirePurgePlan    `json:"plan"`
	Deleted wirePurgeDeleted `json:"deleted"`
}

func toPurgeRecord(r core.PurgeRecord) wirePurgeRecord {
	return wirePurgeRecord{Record: r.ID, Blob: hashStr(r.Blob), Size: r.Size, GitSHA1: sha1Str(r.GitSHA1), PurgedAt: timeStr(r.PurgedAt),
		Principal: r.Principal, KeyID: strPtr(r.KeyID), Reason: r.Reason, Done: r.Done, DoneAt: timePtr(r.DoneAt)}
}

func toPurgePlan(p core.PurgePlan) wirePurgePlan {
	w := wirePurgePlan{Blob: hashStr(p.Blob), Size: p.Size, GitSHA1: sha1Str(p.GitSHA1), IsText: p.IsText, Levels: []int{},
		Blocked: nonNil(p.Blocked), Versions: []wirePurgeVersion{}, Drafts: []wirePurgeDraft{}, GitCommits: []wirePurgeGitCommit{},
		Uploads: p.Uploads, Bundles: nonNil(p.Bundles), Truncated: p.Truncated}
	for _, l := range p.Levels {
		w.Levels = append(w.Levels, int(l))
	}
	if p.Purged != nil {
		r := toPurgeRecord(*p.Purged)
		w.Purged = &r
	}
	for _, v := range p.Versions {
		wv := wirePurgeVersion{Ref: v.Ref, Path: v.Path, FromSeq: v.FromSeq}
		if v.ToSeq != 0 {
			to := v.ToSeq
			wv.ToSeq = &to
		}
		w.Versions = append(w.Versions, wv)
	}
	for _, d := range p.Drafts {
		w.Drafts = append(w.Drafts, wirePurgeDraft{DraftID: d.DraftID, State: draftStateStr(d.State), Path: strPtr(d.Path), Rev: d.Rev, Where: d.Where})
	}
	for _, g := range p.GitCommits {
		w.GitCommits = append(w.GitCommits, wirePurgeGitCommit{Repo: g.Repo, GitSHA: sha1Str(g.GitSHA), Ref: g.Ref, Seq: g.Seq, Relation: gitRelationStr(g.Relation)})
	}
	return w
}

func toPurgeResult(r core.PurgeResult) wirePurgeResult {
	return wirePurgeResult{wirePurgeRecord: toPurgeRecord(r.Record), Already: r.Already, Plan: toPurgePlan(r.Plan),
		Deleted: wirePurgeDeleted{Objects: r.Deleted.Objects, Versions: r.Deleted.Versions, Bundles: nonNil(r.Deleted.Bundles)}}
}

// wirePurgedDet is openapi PurgedDetails (410 PURGED, batch read marks).
type wirePurgedDet struct {
	Path     *string `json:"path,omitempty"`
	Version  *string `json:"version,omitempty"`
	Blob     string  `json:"blob"`
	PurgedAt *string `json:"purged_at"`
	Record   *int64  `json:"record"`
}

func toPurgedDet(d core.PurgedDetails) wirePurgedDet {
	w := wirePurgedDet{Path: strPtr(d.Path), Version: strPtr(d.Version), Blob: hashStr(d.Blob), PurgedAt: timeOmit(d.PurgedAt)}
	if d.Record != 0 {
		id := d.Record
		w.Record = &id
	}
	return w
}

// wireContentInUseDet is openapi ContentInUseDetails.
type wireContentInUseDet struct {
	Blob      string   `json:"blob"`
	Paths     []string `json:"paths"`
	Truncated bool     `json:"truncated"`
}
