//go:build !unix

package main

import (
	"errors"
	"os"
)

// lockFile, without flock, creates name exclusively; a crash leaves it
// behind and it must be removed by hand.
func lockFile(name string) (unlock func(), err error) {
	fh, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, errors.New("lock file exists; remove it if no hum follow is running")
	}
	if err != nil {
		return nil, err
	}
	fh.Close()
	return func() { _ = os.Remove(name) }, nil
}
