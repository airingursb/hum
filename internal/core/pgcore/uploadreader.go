package pgcore

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// textProbeBytes is how much of the content isText looks at.
const textProbeBytes = 8000

var errUploadTooLong = errors.New("upload body is longer than declared")

// uploadReader reads an upload body once and takes, as the bytes go by,
// everything Upload records about it: the sha256 to check, the git blob
// sha1 and the text check (isText's rule on the first 8000 bytes). It reads
// at most size+1 bytes, enough to tell a longer body.
type uploadReader struct {
	r       io.Reader
	size    int64
	n       int64
	sha     hash.Hash
	git     hash.Hash
	head    []byte
	readErr error // from the body itself; io.EOF is not one
	// eof says the body was read to its end: the reader returned io.EOF,
	// or more than size bytes came. Until then a short or wrong body cannot
	// be told from a store that stopped reading early.
	eof bool
}

func newUploadReader(body io.Reader, size int64) *uploadReader {
	u := &uploadReader{r: io.LimitReader(body, size+1), size: size, sha: sha256.New(), git: sha1.New()}
	// The git header needs the size first; it is the declared one, and the
	// sha1 is only kept when the body turned out to have that size.
	fmt.Fprintf(u.git, "blob %d\x00", size)
	return u
}

func (u *uploadReader) Read(p []byte) (int, error) {
	n, err := u.r.Read(p)
	if n > 0 {
		u.sha.Write(p[:n])
		u.git.Write(p[:n])
		if len(u.head) < textProbeBytes {
			u.head = append(u.head, p[:min(n, textProbeBytes-len(u.head))]...)
		}
		u.n += int64(n)
	}
	if err == io.EOF || u.n > u.size {
		u.eof = true
	}
	if err != nil && err != io.EOF && u.readErr == nil {
		u.readErr = err
	}
	return n, err
}

// check compares what was read with the declared hash and size.
func (u *uploadReader) check(sum core.Hash) error {
	var actual core.Hash
	copy(actual[:], u.sha.Sum(nil))
	if u.n != u.size || actual != sum {
		return withDetails(cerr(apierr.HashMismatch, "uploaded content does not match its sha256 or size"),
			&core.HashMismatchDetails{Declared: sum, Actual: actual, Size: u.n})
	}
	return nil
}

func (u *uploadReader) isText() bool { return bytes.IndexByte(u.head, 0) < 0 }

func (u *uploadReader) gitSHA1() []byte { return u.git.Sum(nil) }
