package pgcore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// Current policy (13.3, 4.6 of #118, DECISIONS D43 Q11).
//
// Every request reads policy_head.version (one primary-key row) and compares
// it with the compiled snapshot held in memory. When they differ, the newest
// policy set of every repo is reloaded from policy_sets / policy_rules and
// compiled again, so no instance decides on an old policy after the merge
// that changed it committed. The policy.changed event may trigger an early
// reload; correctness never depends on it.

// policyCache holds the compiled snapshot of one Service.
type policyCache struct {
	cur atomic.Pointer[policyEntry]
	mu  sync.Mutex // serialises reloads
}

type policyEntry struct {
	version int64
	snap    core.PolicySnapshot
	// repos is what snap was compiled from: the newest live policy set of
	// each repo, by repo_id. A merge compares a changed policy file with it
	// and compiles the result (mergepolicy.go). Read-only once stored.
	repos map[int16]core.HumPolicy
}

// Policy implements core.PolicyReader.
func (s *Service) Policy(ctx context.Context) (core.PolicySnapshot, error) {
	return s.policyOn(ctx, s.pool)
}

// policyOn is Policy on tx, for callers inside a transaction: a pool of one
// connection must not deadlock on a second one.
func (s *Service) policyOn(ctx context.Context, tx q) (core.PolicySnapshot, error) {
	e, err := s.policyEntryOn(ctx, tx)
	if err != nil {
		return nil, err
	}
	return e.snap, nil
}

// policyEntryOn is policyOn with the policies the snapshot was compiled
// from and its version.
func (s *Service) policyEntryOn(ctx context.Context, tx q) (*policyEntry, error) {
	var head int64
	if err := tx.QueryRow(ctx, `SELECT version FROM policy_head WHERE one`).Scan(&head); err != nil {
		return nil, internal(err, "read policy head")
	}
	if e := s.policy.cur.Load(); e != nil && e.version == head {
		return e, nil
	}
	s.policy.mu.Lock()
	defer s.policy.mu.Unlock()
	if e := s.policy.cur.Load(); e != nil && e.version >= head {
		// Another request reloaded meanwhile, at this head or a newer one.
		return e, nil
	}
	e, err := s.loadPolicy(ctx, tx)
	if err != nil {
		return nil, err
	}
	if cur := s.policy.cur.Load(); cur == nil || e.version >= cur.version {
		s.policy.cur.Store(e)
	}
	return e, nil
}

// loadPolicySQL reads policy_head and the newest policy set of each repo,
// with its rules, in one statement, so the version the snapshot is labelled
// with is the one its rules belong to. A set with no rules and no default
// is a removed policy file: that repo has no policy, as if the file had
// never been merged.
const loadPolicySQL = `
SELECT h.version, s.repo_id, s.name, s.default_level, pr.prefix, pr.level, pr.agent_read, pr.agent_labels
FROM policy_head h
LEFT JOIN (
  SELECT ps.repo_id, ps.source_seq, ps.default_level, r.name
  FROM policy_sets ps JOIN repos r ON r.repo_id = ps.repo_id
  WHERE ps.source_seq = (SELECT max(x.source_seq) FROM policy_sets x WHERE x.repo_id = ps.repo_id)
    AND (ps.rule_count > 0 OR ps.default_level IS NOT NULL)
) s ON true
LEFT JOIN policy_rules pr ON pr.repo_id = s.repo_id AND pr.source_seq = s.source_seq
WHERE h.one
ORDER BY s.repo_id, pr.ord`

func (s *Service) loadPolicy(ctx context.Context, tx q) (*policyEntry, error) {
	rows, err := tx.Query(ctx, loadPolicySQL)
	if err != nil {
		return nil, internal(err, "read policy")
	}
	defer rows.Close()
	var version int64
	byRepo := map[int16]*core.HumPolicy{}
	var order []int16
	for rows.Next() {
		var repoID *int16
		var name, prefix *string
		var dl, lv, agent *int16
		var labels []byte
		if err := rows.Scan(&version, &repoID, &name, &dl, &prefix, &lv, &agent, &labels); err != nil {
			return nil, internal(err, "scan policy")
		}
		if repoID == nil {
			continue // no policy set at all
		}
		p := byRepo[*repoID]
		if p == nil {
			p = &core.HumPolicy{Repo: *name}
			if dl != nil {
				l := core.Level(*dl)
				p.Default = &l
			}
			byRepo[*repoID] = p
			order = append(order, *repoID)
		}
		if prefix == nil {
			continue // a set with a default and no rules
		}
		r := core.PolicyRule{Prefix: *prefix}
		if lv != nil {
			l := core.Level(*lv)
			r.Level = &l
		}
		// 0 stays 0 (inherit): Compile must see "not written" (D43).
		if agent != nil {
			r.AgentRead = core.AgentRead(*agent)
		}
		if len(labels) > 0 && string(labels) != "null" {
			if err := json.Unmarshal(labels, &r.AgentLabels); err != nil {
				return nil, internal(fmt.Errorf("policy rule %s: agent_labels: %w", r.Prefix, err), "read policy")
			}
		}
		p.Rules = append(p.Rules, r)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err, "read policy")
	}
	ps := make([]core.HumPolicy, 0, len(order))
	repos := make(map[int16]core.HumPolicy, len(order))
	for _, id := range order {
		ps = append(ps, *byRepo[id])
		repos[id] = *byRepo[id]
	}
	snap, err := policy.Compile(s.Levels(), version, ps)
	if err != nil {
		// The tables hold what the merge precheck accepted; a snapshot that
		// does not compile means they are damaged. Fail closed: no read is
		// decided without a policy.
		return nil, &core.Error{Code: apierr.Internal, Message: "internal error", Cause: fmt.Errorf("compile stored policy: %w", err)}
	}
	return &policyEntry{version: version, snap: snap, repos: repos}, nil
}

// readAuth decides reads for one request: the caller, the policy snapshot
// read once for the request, and the level config.
type readAuth struct {
	c    core.Caller
	snap core.PolicySnapshot
	lc   core.LevelConfig
}

func (s *Service) readAuth(ctx context.Context, c core.Caller) (readAuth, error) {
	return s.readAuthOn(ctx, s.pool, c)
}

func (s *Service) readAuthOn(ctx context.Context, tx q, c core.Caller) (readAuth, error) {
	snap, err := s.policyOn(ctx, tx)
	if err != nil {
		return readAuth{}, err
	}
	return readAuth{c: c, snap: snap, lc: s.Levels()}, nil
}

// file decides a read of a file path.
func (a readAuth) file(p string) core.Decision { return policy.CanRead(a.c, a.snap, a.lc, p) }

// dir decides whether a directory is visible (listed and listable).
func (a readAuth) dir(p string) core.Decision { return policy.CanReadDir(a.c, a.snap, a.lc, p) }

// path decides p as a directory when it ends in "/", else as a file.
func (a readAuth) path(p string) core.Decision {
	if strings.HasSuffix(p, "/") {
		return a.dir(p)
	}
	return a.file(p)
}

// levelOnly decides p on level and agent condition only, for callers whose
// path coverage was settled elsewhere: an admin listing repos or seeing
// drafts outside its paths (D43 Q4: admin does not raise the level), and
// drafts whose every path the existing checks already found covered.
func (a readAuth) levelOnly(p string) bool {
	c := a.c
	c.Paths = []string{"/"}
	return policy.CanRead(c, a.snap, a.lc, p).OK
}

// fileLevel is the current level of a file; dirLevel of a directory.
func (a readAuth) fileLevel(p string) core.Level { return a.snap.LevelOf(p) }

func (a readAuth) dirLevel(p string) core.Level {
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return a.snap.LevelOf(p)
}

// deny turns a failed read decision into the error the API sends (D43):
// concealed levels are "does not exist" (404 without details); otherwise 403
// PATH_FORBIDDEN, with need_level and path_level only when the key's level
// was the reason.
func (a readAuth) deny(p string, d core.Decision) error {
	if d.OK {
		return nil
	}
	if d.Conceal {
		return cerrf(apierr.NotFound, "%s not found", p)
	}
	det := &core.PathForbiddenDetails{Path: p, Need: core.OpRead, KeyID: a.c.KeyID,
		KeyPaths: append([]string(nil), a.c.Paths...), KeyOps: append([]core.Op(nil), a.c.Ops...)}
	msg := fmt.Sprintf("key %s cannot read %s", a.c.KeyID, p)
	switch d.Reason {
	case core.DenyLevel:
		need, at := d.PathLevel, d.PathLevel
		det.NeedLevel, det.PathLevel = &need, &at
		msg = fmt.Sprintf("key %s cannot read %s: the path is at level %d, above the key's max_level %d", a.c.KeyID, p, d.PathLevel, a.c.MaxLevel)
	case core.DenyAgent:
		msg = fmt.Sprintf("key %s cannot read %s: the directory's agent_read condition does not admit this session key", a.c.KeyID, p)
	}
	return withDetails(cerr(apierr.PathForbidden, msg), det)
}
