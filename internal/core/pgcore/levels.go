package pgcore

// LevelPolicy answers a path's current confidentiality level (13.4; blobs.level:
// 0 public, 1 internal, 2 restricted). The content of a file at level L is
// stored as the blobs row (sha256, L); a path moved to another level gets
// its content copied to the new level by the regrade job, whose source is
// the copy at the old level.
//
// Directory levels are not implemented on this branch: Service.levelPolicy
// is uniformLevel(blobLevel), every path at level 1, which is what every
// writer stores. ReclaimBlobs is written against this interface (R5, K-5
// #177) so it keeps the right copies once levels land; tests set other
// policies.
//
// Temporary: delete this file once K-3 (policy_head, readpolicy.go) is on
// main. reclaimRefs then takes the levels from the snapshot K-3 gives
// inside the job transaction, s.policyOn(ctx, tx), not from a field read
// outside it, and pins that snapshot until commit: policy_head read FOR
// SHARE (or its version re-checked just before commit, the job failing and
// retrying when it moved). Without that, a policy change committed while
// the job runs is not seen by it: the job deletes (h, L) by the levels it
// read, the change moves a referencing path to a level L' with no (h, L')
// copy yet, and the regrade job, which writes (h, L') from the copy at the
// old level, finds no source.
type LevelPolicy interface {
	LevelOf(path string) int16
}

// uniformLevel puts every path at one level.
type uniformLevel int16

func (u uniformLevel) LevelOf(string) int16 { return int16(u) }
