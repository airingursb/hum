//go:build !unix

package main

import (
	"errors"
	"io/fs"
	"os"

	"github.com/airingursb/hum/internal/apierr"
)

// wsLock is an exclusive create of .hum/local/lock where flock is not
// available; a crashed hum leaves the file behind, to be removed by hand.
type wsLock struct{ p string }

func acquireLock(p string) (*wsLock, error) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil, localError(apierr.Unavailable, "another hum is changing this workspace (lock "+p+"); retry when it is done, or remove the file if no hum is running",
			"retry the same command")
	}
	if err != nil {
		return nil, localError(apierr.Internal, "create workspace lock: "+err.Error())
	}
	f.Close()
	return &wsLock{p: p}, nil
}

func (l *wsLock) release() { _ = os.Remove(l.p) }
