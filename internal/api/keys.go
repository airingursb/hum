package api

import (
	"context"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/airingursb/hum/internal/core"
)

// Key endpoints (13.1). Which keys a caller may see, issue or revoke (issuer
// chain, admin, narrower-than-parent) is core's (Keys comments); the HTTP
// layer checks only x-hum-ops.

// MaxKeyExpiresIn caps expires_in at 36500 days, in seconds. The value is
// multiplied into a time.Duration, which overflows past about 292 years;
// without a cap a huge expires_in wraps into a short or negative TTL
// (issue #150). api/openapi.yaml gives no maximum yet; hum key create uses
// the same cap.
const MaxKeyExpiresIn = 36500 * 24 * 60 * 60

func (rc *reqCtx) whoami() (int, any, error) {
	k, err := rc.s.core.GetKey(rc.r.Context(), rc.caller, rc.caller.KeyID)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toKey(k), nil
}

func (rc *reqCtx) getKey() (int, any, error) {
	k, err := rc.s.core.GetKey(rc.r.Context(), rc.caller, rc.r.PathValue("key_id"))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toKey(k), nil
}

func (rc *reqCtx) listKeys() (int, any, error) {
	q := rc.r.URL.Query()
	inc, err := boolParam(q, "include_revoked", false)
	if err != nil {
		return 0, nil, err
	}
	page, err := pageParams(q)
	if err != nil {
		return 0, nil, err
	}
	res, err := rc.s.core.ListKeys(rc.r.Context(), rc.caller, core.ListKeysRequest{Principal: q.Get("principal"), IncludeRevoked: inc, Page: page})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, toKeyList(res), nil
}

type issueKeyReq struct {
	Name         string            `json:"name"`
	Kind         *string           `json:"kind"`
	Principal    string            `json:"principal"`
	AuthorName   string            `json:"author_name"`
	AuthorEmail  string            `json:"author_email"`
	Paths        []string          `json:"paths"`
	Ops          []string          `json:"ops"`
	ExpiresIn    *int64            `json:"expires_in"`
	AgentSession string            `json:"agent_session"`
	AgentRuntime string            `json:"agent_runtime"`
	AgentModel   string            `json:"agent_model"`
	Ticket       string            `json:"ticket"`
	Labels       map[string]string `json:"labels"`
	MaxLevel     *int64            `json:"max_level"`
}

func (rc *reqCtx) issueKey() (writeOp, error) {
	var req issueKeyReq
	if err := rc.decodeBody(&req); err != nil {
		return writeOp{}, err
	}
	if req.Kind == nil {
		return writeOp{}, badArg("kind is required")
	}
	kind, err := parseKeyKind(*req.Kind)
	if err != nil {
		return writeOp{}, badArg(err.Error())
	}
	if utf8.RuneCountInString(req.Name) > MaxKeyNameLen {
		return writeOp{}, badArg("name is longer than 200 characters")
	}
	if len(req.Paths) == 0 {
		return writeOp{}, badArg("paths must list at least one prefix")
	}
	if len(req.Ops) == 0 {
		return writeOp{}, badArg("ops must list at least one operation")
	}
	ops := make([]core.Op, 0, len(req.Ops))
	for _, o := range req.Ops {
		switch core.Op(o) {
		case core.OpRead, core.OpWrite, core.OpMerge, core.OpAdmin, core.OpIssue,
			core.OpReview, core.OpAttest, core.OpActFor:
			ops = append(ops, core.Op(o))
		default:
			return writeOp{}, badArg("unknown op " + o)
		}
	}
	in := core.IssueKeyRequest{
		Name: req.Name, Kind: kind, Principal: req.Principal,
		AuthorName: req.AuthorName, AuthorEmail: req.AuthorEmail,
		Paths: req.Paths, Ops: ops,
		AgentSession: req.AgentSession, AgentRuntime: req.AgentRuntime, AgentModel: req.AgentModel,
		Ticket: req.Ticket, Labels: req.Labels,
	}
	if req.MaxLevel != nil {
		// openapi Level: an integer id from GET /levels. Whether the
		// level is configured and not above the caller's is core's
		// (IssueKey: 400 above the highest level, 403 above the caller's).
		if *req.MaxLevel < 0 || *req.MaxLevel > MaxLevelID {
			return writeOp{}, badArg("max_level must be a level id from 0 to 32767 (GET /levels)")
		}
		l := core.Level(*req.MaxLevel)
		in.MaxLevel = &l
	}
	if req.ExpiresIn != nil {
		if *req.ExpiresIn < MinKeyExpiresIn {
			return writeOp{}, badArg("expires_in must be at least 60 seconds")
		}
		if *req.ExpiresIn > MaxKeyExpiresIn {
			return writeOp{}, badArg("expires_in must be at most 3153600000 seconds (36500 days)")
		}
		in.ExpiresIn = time.Duration(*req.ExpiresIn) * time.Second
	}
	return writeOp{
		status: http.StatusCreated,
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			in.Idem = idem
			return rc.s.core.IssueKey(ctx, rc.caller, in)
		},
		// The secret is sent once and never stored for replay (D4, D40).
		wire:   wireAs(func(k core.IssuedKey) any { return wireKeyIssued{Key: toKey(k.Info), Secret: k.Secret} }),
		secret: keySecretReply,
	}, nil
}

// resumeKeyWrites serves POST /keys/{key_id}/resume (`hum key resume`;
// 9.8, D47). Who may lift the pause (issuer chain, admins, never the
// paused session itself) is core's (Keys.ResumeWrites). A paused session
// never gets here: the route costs a write, so the access layer answers
// SESSION_PAUSED before the Idempotency-Key is reserved. The route takes
// no body; one that is sent is ignored, like DELETE /keys/{key_id}'s.
//
// When core lifted a pause, the same subject is also lifted in the
// server's Pauser if it keeps pauses of its own (MemPauser), so a resume
// is seen by the next request whichever Pauser humd runs with.
func (rc *reqCtx) resumeKeyWrites() (writeOp, error) {
	id := rc.r.PathValue("key_id")
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			k, err := rc.s.core.ResumeWrites(ctx, rc.caller, id, idem)
			if err == nil {
				rc.s.liftPause(k)
			}
			return k, err
		},
		wire: wireAs(func(k core.KeyInfo) any { return toKey(k) }),
	}, nil
}

func (rc *reqCtx) revokeKey() (writeOp, error) {
	reason := rc.r.URL.Query().Get("reason")
	if utf8.RuneCountInString(reason) > MaxReasonLen {
		return writeOp{}, badArg("reason is longer than 500 characters")
	}
	id := rc.r.PathValue("key_id")
	return writeOp{
		run: func(ctx context.Context, idem *core.Idempotency) (any, error) {
			return rc.s.core.RevokeKey(ctx, rc.caller, id, reason, idem)
		},
		wire: wireAs(func(k core.KeyInfo) any { return toKey(k) }),
	}, nil
}
