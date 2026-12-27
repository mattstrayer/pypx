//go:build unix

package isolate

import (
	"fmt"
	"math"
	"runtime/debug"
	"syscall"
	"time"
)

// Apply puts l on the calling process, for good: a non-root process cannot raise
// a hard limit again. A child calls it before it does any work.
//
// A process whose runtime has mapped nearly all of its memory limit stops itself
// with ExitMemoryLimit. The kernel's limit behind it is for a process that grows
// faster than that is noticed, and the Go runtime then stops with "out of memory"
// or crashes. The kernel enforces it on Linux only: macOS refuses a limit on data
// or address space, and there the child has its own check and the collector's soft
// limit. Past the CPU limit the kernel kills the process with SIGKILL, on Linux;
// macOS does not kill a process that ignores the signal, as Go does.
func Apply(l Limits) error {
	if l.Memory > 0 {
		if err := limitMemory(l.Memory); err != nil {
			return fmt.Errorf("limit memory: %w", err)
		}
		debug.SetMemoryLimit(heapTarget(l.Memory))
		watchMemory(l.Memory)
	}
	if l.CPU > 0 {
		soft := uint64(math.Ceil(l.CPU.Seconds()))
		err := syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: soft, Max: soft + uint64(cpuGrace/time.Second)})
		if err != nil {
			return fmt.Errorf("limit cpu: %w", err)
		}
	}
	preferAsOOMVictim()
	return nil
}
