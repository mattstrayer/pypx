//go:build unix

package isolate

import (
	"os"
	"syscall"
)

func signalOf(ps *os.ProcessState) syscall.Signal {
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal()
	}
	return 0
}

// killedByLimit reports whether sig is what a limit ends a process with: SIGKILL
// from the CPU limit or from the kernel's out-of-memory kill, or SIGXCPU.
func killedByLimit(sig syscall.Signal) bool {
	return sig == syscall.SIGKILL || sig == syscall.SIGXCPU
}
