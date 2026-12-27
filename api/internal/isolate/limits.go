package isolate

import (
	"fmt"
	"os"
	"runtime/metrics"
	"time"
)

// Limits are the hard limits a child puts on itself with Apply.
type Limits struct {
	// Memory is the most private writable memory the process may map, in bytes. It
	// is the heap and everything else the process allocates, not the address space
	// that Go only reserves. Zero means no limit.
	Memory uint64
	// CPU is the most processor time all the process's threads may use. Zero means
	// no limit.
	CPU time.Duration
}

// ExitMemoryLimit is the exit status of a child that stopped itself for holding
// more memory than its limit allows. See Apply.
const ExitMemoryLimit = 75

// memoryPoll is how often a child checks its own memory.
const memoryPoll = 2 * time.Millisecond

// memoryMargin is how far below the kernel's limit a child stops itself, for the
// growth between two checks. A process allocates and touches memory at a few
// gigabytes a second at most, so 16 MiB is several checks' worth.
const memoryMargin = 16 << 20

// heapFraction is the share of Memory the Go collector aims to stay under. Memory
// counts the memory the process has mapped, which is more than the live heap: the
// runtime keeps freed spans mapped, and metadata and stacks come on top. The
// collector works harder as the heap nears this share, so a package that fits
// under Memory is not stopped for garbage that has not been collected yet. At 3/4
// the heaviest package pypx reads, pulumi-aws, reached the container limit before
// the collector slowed down. At 1/2 it finished under it.
const heapFraction = 1.0 / 2.0

// cpuGrace is how long a process that ignores the CPU limit's first signal
// lives before the kernel kills it. Go ignores that signal.
const cpuGrace = time.Second

func heapTarget(memory uint64) int64 {
	return int64(float64(memory) * heapFraction)
}

// watchMemory stops the process with ExitMemoryLimit once its memory is within
// memoryMargin of limit. The kernel's limit alone does not give a reliable
// answer: a process that reaches it dies with "out of memory" or with a
// segmentation fault inside the collector, in the same run of the same input.
// Checking early gives the caller one status for "too large". It also works where
// the kernel does not enforce the limit.
//
// The check reads the memory the Go runtime has mapped. The kernel's limit counts
// that and the program's own data too, which is about 40 MiB for the API binary
// and is known only to the kernel, so overhead is measured as the process starts.
func watchMemory(limit uint64) {
	sample := []metrics.Sample{{Name: "/memory/classes/total:bytes"}}
	metrics.Read(sample)
	mapped := mappedData()
	overhead := mapped - min(mapped, sample[0].Value.Uint64())
	if limit <= overhead+memoryMargin {
		return
	}
	stop := limit - overhead - memoryMargin
	go func() {
		for range time.Tick(memoryPoll) {
			metrics.Read(sample)
			if used := sample[0].Value.Uint64(); used > stop {
				fmt.Fprintf(os.Stderr, "isolate: memory limit exceeded: %d MiB mapped by the runtime of %d MiB\n", used>>20, limit>>20)
				os.Exit(ExitMemoryLimit)
			}
		}
	}()
}
