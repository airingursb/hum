//go:build unix

package main

import (
	"os"
	"syscall"

	"github.com/airingursb/hum/internal/apierr"
)

// wsLock is an exclusive flock on .hum/local/lock. The kernel drops it
// when the process ends, so a crashed hum leaves no stale lock.
type wsLock struct{ f *os.File }

func acquireLock(p string) (*wsLock, error) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, localError(apierr.Internal, "open workspace lock: "+err.Error())
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, localError(apierr.Unavailable, "another hum is changing this workspace (lock "+p+"); retry when it is done",
			"retry the same command")
	}
	return &wsLock{f: f}, nil
}

func (l *wsLock) release() {
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	l.f.Close()
}
