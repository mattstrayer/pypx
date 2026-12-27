//go:build !unix

package isolate

import (
	"os"
	"syscall"
)

func signalOf(*os.ProcessState) syscall.Signal { return 0 }

func killedByLimit(syscall.Signal) bool { return false }
