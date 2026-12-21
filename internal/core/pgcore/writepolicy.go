package pgcore

import (
	"context"
	"fmt"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
	"github.com/airingursb/hum/internal/core/policy"
)

// Write-side level checks (4.4 of #118, DECISIONS D43 Q6): every write is
// decided by policy.CanWrite, and copy_from may not move content to a
// lower level.

// writeDeny turns a failed policy.CanWrite into the error the API sends
// (D43 Q6, Q8): 403 PATH_FORBIDDEN, never "does not exist"; need_level and
// path_level only when the key's level was the reason and the level is not
// concealed.
func (s *Service) writeDeny(c core.Caller, p string, d core.Decision) error {
	if d.OK {
		return nil
	}
	det := &core.PathForbiddenDetails{Path: p, Need: core.OpWrite, KeyID: c.KeyID,
		KeyPaths: append([]string(nil), c.Paths...), KeyOps: append([]core.Op(nil), c.Ops...)}
	msg := fmt.Sprintf("key %s cannot write %s", c.KeyID, p)
	switch d.Reason {
	case core.DenyLevel:
		if def, ok := s.levelDef(d.PathLevel); ok && !def.Conceal {
			need, at := d.PathLevel, d.PathLevel
			det.NeedLevel, det.PathLevel = &need, &at
			msg = fmt.Sprintf("key %s cannot write %s: the path is at level %d, above the key's max_level %d", c.KeyID, p, d.PathLevel, c.MaxLevel)
		}
	case core.DenyAgent:
		// On a concealed level the reason is not told either: the text
		// would set an agent rule apart from other denials there.
		if def, ok := s.levelDef(d.PathLevel); !ok || def.Conceal {
			break
		}
		msg = fmt.Sprintf("key %s cannot write %s: the directory's agent_read condition does not admit this session key", c.KeyID, p)
	}
	return withDetails(cerr(apierr.PathForbidden, msg), det)
}

// checkWrites runs policy.CanWrite on each path under snap (4.4).
func (s *Service) checkWrites(c core.Caller, snap core.PolicySnapshot, paths ...string) error {
	for _, p := range paths {
		if err := s.writeDeny(c, p, policy.CanWrite(c, snap, s.levels, p)); err != nil {
			return err
		}
	}
	return nil
}

// copyDown refuses copy_from from a source at a higher level than the
// destination (Airing, K-1): content moves down a level only through a
// policy change and its reclassification. Same level and lower to higher
// are allowed. 403 PATH_FORBIDDEN on the destination, as for any write the
// key may not make there; the levels are given only when neither is
// concealed.
func (s *Service) copyDown(c core.Caller, dest string, destLevel core.Level, src string, srcLevel core.Level) error {
	if srcLevel <= destLevel {
		return nil
	}
	return s.levelDownErr(c, dest, destLevel, srcLevel,
		fmt.Sprintf("copy_from %s into %s would move content to a lower level; change the level with .hum/policy.yaml instead", src, dest))
}

// copyLevel is copyDown for a copy_from that copySource already accepted
// (its path normalises).
func (s *Service) copyLevel(c core.Caller, snap core.PolicySnapshot, dest string, destLevel core.Level, src core.CopySource) error {
	p, err := normPath(src.Path, false)
	if err != nil {
		return err
	}
	return s.copyDown(c, dest, destLevel, p, snap.LevelOf(p))
}

// levelDownErr is the PATH_FORBIDDEN of copyDown and of its merge-time
// re-check: need_level is the level the content is held at, path_level the
// destination's.
func (s *Service) levelDownErr(c core.Caller, dest string, destLevel, contentLevel core.Level, msg string) error {
	det := &core.PathForbiddenDetails{Path: dest, Need: core.OpWrite, KeyID: c.KeyID,
		KeyPaths: append([]string(nil), c.Paths...), KeyOps: append([]core.Op(nil), c.Ops...)}
	dd, ok1 := s.levelDef(destLevel)
	cd, ok2 := s.levelDef(contentLevel)
	if ok1 && ok2 && !dd.Conceal && !cd.Conceal {
		need, at := contentLevel, destLevel
		det.NeedLevel, det.PathLevel = &need, &at
	}
	return withDetails(cerr(apierr.PathForbidden, msg), det)
}

// checkHeld is the merge-time re-check of copyDown: the destination's level
// may have dropped since the write. Every new content of the draft must be
// held (a live blobs row) at a level no higher than its path's, judged as
// the higher of the levels before and after this merge: a merge that
// itself lowers a prefix is that prefix's reclassification (admin), and a
// merge that raises one only moves content up. Content held only above is
// what copy_from brought down; content written inline or uploaded was
// archived at its path's level then (K-2), so it passes unless an earlier
// policy change lowered the path, in which case the reclassify job of that
// change archives it at the new level (phase 2, drafts) and the merge
// passes once it ran. Runs before archiveOverlay, which would add the row.
func (s *Service) checkHeld(ctx context.Context, c core.Caller, mp *mergePolicy, ov []overlayRow) error {
	var raw [][]byte
	seen := map[core.Hash]bool{}
	for _, o := range ov {
		if o.newBlob != nil && !seen[*o.newBlob] {
			seen[*o.newBlob] = true
			raw = append(raw, append([]byte(nil), o.newBlob[:]...))
		}
	}
	if len(raw) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `SELECT sha256, min(level) FROM blobs
	  WHERE sha256 = ANY($1) AND reclaimed_at IS NULL AND purged_at IS NULL GROUP BY sha256`, raw)
	if err != nil {
		return internal(err, "read blob levels")
	}
	defer rows.Close()
	lowest := map[core.Hash]core.Level{}
	for rows.Next() {
		var h []byte
		var l int16
		if err := rows.Scan(&h, &l); err != nil {
			return internal(err, "scan blob level")
		}
		lowest[mustHash(h)] = core.Level(l)
	}
	if err := rows.Err(); err != nil {
		return internal(err, "read blob levels")
	}
	for _, o := range ov {
		if o.newBlob == nil {
			continue
		}
		low, ok := lowest[*o.newBlob]
		if !ok {
			continue // no live row: archiveRefs reports it
		}
		at := max(mp.before.LevelOf(o.path), mp.after.LevelOf(o.path))
		if low > at {
			return s.levelDownErr(c, o.path, at, low,
				fmt.Sprintf("the content of %s comes from a higher level than the path's level %d; change the level with .hum/policy.yaml instead", o.path, at))
		}
	}
	return nil
}
