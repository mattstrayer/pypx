package changelog

import (
	"errors"
	"io"
)

// MaxFileBytes is the largest changelog file a forge client reads. Anyone can
// point a package at a repository holding a changelog of up to 100 MB, and
// parsing, rendering and encoding it takes about 5 times its size in memory.
const MaxFileBytes = 2 << 20

// ErrFileTooLarge reports a changelog file longer than MaxFileBytes. Clients
// return it instead of a truncated file, because a cut file ends mid-entry and
// would show a wrong newest version.
var ErrFileTooLarge = errors.New("changelog file too large")

// ReadFile reads a changelog file from r, failing with ErrFileTooLarge when it
// is longer than MaxFileBytes.
func ReadFile(r io.Reader) (string, error) {
	// One byte past the cap tells an exact fit from an overflow.
	b, err := io.ReadAll(io.LimitReader(r, MaxFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(b) > MaxFileBytes {
		return "", ErrFileTooLarge
	}
	return string(b), nil
}
