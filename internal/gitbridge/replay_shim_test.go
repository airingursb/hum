package gitbridge

import (
	"context"

	"github.com/airingursb/hum/internal/core"
)

// CoreTreeHash exposes coreTree to tests in package gitbridge_test, which
// exist because internal/store (and so pgtest) imports gitbridge: a test in
// this package cannot import them.
func CoreTreeHash(ctx context.Context, cc Core, c core.Caller, version, prefix string) (core.SHA1, int, error) {
	t, files, err := coreTree(ctx, cc, c, version, prefix, nil)
	if err != nil {
		return core.SHA1{}, 0, err
	}
	h, _ := t.Hash()
	return h, len(files), nil
}
