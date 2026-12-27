//go:build !unix

package isolate

import "errors"

// Apply cannot limit a process on this platform.
func Apply(Limits) error { return errors.New("isolate: resource limits need a Unix system") }
