package pgcore

// LevelPolicy answers a path's current confidentiality level (13.4; blobs.level:
// 0 public, 1 internal, 2 restricted). The content of a file at level L is
// stored as the blobs row (sha256, L); a path moved to another level gets
// its content copied to the new level by the regrade job, whose source is
// the copy at the old level.
//
// Directory levels are not implemented on this branch: Service.policy is
// uniformLevel(blobLevel), every path at level 1, which is what every writer
// stores. ReclaimBlobs is written against this interface (R5, K-5 #177) so
// it keeps the right copies once levels land; tests set other policies.
type LevelPolicy interface {
	LevelOf(path string) int16
}

// uniformLevel puts every path at one level.
type uniformLevel int16

func (u uniformLevel) LevelOf(string) int16 { return int16(u) }
