// Package isolate runs work in a child process, under hard limits, so that a
// defect in the work ends the child and not the process that asked for it.
//
// A Go stack overflow, a concurrent map write and a kernel out-of-memory kill
// are all fatal to the process that hits them, and no recover can catch them.
// Only a process boundary contains them.
package isolate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// FrameHeader is the size of the length a framed child writes before its output.
const FrameHeader = 8

// ErrOutputTooLarge is returned by Run when the child writes more to stdout than
// Command.MaxStdout allows. The child is killed as soon as it does.
var ErrOutputTooLarge = errors.New("isolate: child output exceeds its limit")

// Command describes one child process.
type Command struct {
	// Path is the program to run. Args are its arguments after the program name.
	Path string
	Args []string
	// Env is the whole environment of the child. It is never the caller's own, so
	// a secret in the parent's environment does not reach the child.
	Env []string
	// MaxStdout is the most stdout bytes kept. The child is killed past it.
	MaxStdout int
	// Framed means the child writes the length of its output first, as FrameHeader
	// bytes in big-endian order, and the output after it. Run then holds the
	// output in a buffer of exactly that size. A buffer that grows as the child
	// writes ends up with up to twice the capacity, and for tens of megabytes of
	// docs that is memory the container does not have.
	Framed bool
	// StderrKeep is how many bytes of stderr are kept: the first half and the last
	// half. A Go crash names itself in its first lines and shows where in its last.
	StderrKeep int
}

// Result is how a child ended. A child that exits non-zero or is killed by a
// signal is a Result, not an error: the caller decides what that means.
type Result struct {
	// Stdout is the child's output. It is whole only if Complete is true.
	Stdout []byte
	// Complete is false for a framed child that stopped before it had written all
	// the length it announced. Output that is not framed is always complete.
	Complete bool
	// Stderr holds the start and the end of what the child wrote, with "..." between
	// them if it wrote more than Command.StderrKeep.
	Stderr []byte
	// ExitCode is the exit status, or -1 if a signal ended the child.
	ExitCode int
	// Signal is the signal that ended the child, or 0.
	Signal syscall.Signal
}

// HitLimit reports whether the child was stopped by a limit on its memory or its
// processor time. A child stops itself with ExitMemoryLimit when it holds too
// much memory. The kernel ends a child past its CPU limit, or past the
// container's memory, with a signal, and the Go runtime stops a child that
// outgrew the kernel's memory limit with an out-of-memory error. The same input does the same
// again, so the caller can treat the input as too large to read.
func (r Result) HitLimit() bool {
	if r.ExitCode == ExitMemoryLimit || killedByLimit(r.Signal) {
		return true
	}
	for _, msg := range [][]byte{
		[]byte("out of memory"),
		[]byte("cannot allocate memory"),
		[]byte("failed to create new OS thread"),
	} {
		if bytes.Contains(r.Stderr, msg) {
			return true
		}
	}
	return false
}

// Run starts the child, waits for it and returns how it ended. The child is
// killed when ctx ends or when it writes more than MaxStdout, and Run then
// returns ctx's error or ErrOutputTooLarge with the partial Result.
func Run(ctx context.Context, c Command) (Result, error) {
	runCtx, kill := context.WithCancel(ctx)
	defer kill()

	cmd := exec.CommandContext(runCtx, c.Path, c.Args...)
	// A nil Env would make exec give the child this process's environment.
	cmd.Env = append([]string{}, c.Env...)
	// A killed child can leave a pipe open through a process it started. Without
	// a delay Wait would block on that pipe for as long as the process lives.
	cmd.WaitDelay = 2 * time.Second
	out := &cappedBuffer{max: c.MaxStdout, framed: c.Framed, onFull: kill}
	errTail := &edgesBuffer{half: c.StderrKeep / 2}
	cmd.Stdout = out
	cmd.Stderr = errTail

	waitErr := cmd.Run()

	res := Result{Stderr: errTail.bytes(), ExitCode: -1}
	res.Stdout, res.Complete = out.result()
	if ps := cmd.ProcessState; ps != nil {
		res.ExitCode = ps.ExitCode()
		res.Signal = signalOf(ps)
	}
	switch {
	case out.overflowed():
		return res, ErrOutputTooLarge
	case ctx.Err() != nil:
		return res, ctx.Err()
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		// The child did not start, or its pipes failed.
		return res, waitErr
	}
	return res, nil
}

// cappedBuffer keeps up to max bytes and calls onFull the first time a write
// would pass it. Writes after that are refused, so the child's pipe stops being
// drained and the kill is not delayed by a flood.
type cappedBuffer struct {
	mu     sync.Mutex
	buf    []byte
	max    int
	full   bool
	onFull func()

	framed bool
	header []byte // the bytes of the length read so far
	want   int    // the announced length, once the header is whole
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.full {
		return 0, errOutputLimit
	}
	limit := b.max
	if b.framed {
		if len(b.header) < FrameHeader {
			take := min(FrameHeader-len(b.header), len(p))
			b.header = append(b.header, p[:take]...)
			p = p[take:]
			if len(b.header) < FrameHeader {
				return n, nil
			}
			want := binary.BigEndian.Uint64(b.header)
			if want > uint64(b.max) {
				return 0, b.overflow()
			}
			b.want = int(want)
			b.buf = make([]byte, 0, b.want)
		}
		limit = b.want
	}
	if len(b.buf)+len(p) > limit {
		return 0, b.overflow()
	}
	b.buf = append(b.buf, p...)
	return n, nil
}

var errOutputLimit = errors.New("output limit reached")

func (b *cappedBuffer) overflow() error {
	b.full = true
	b.onFull()
	return errOutputLimit
}

func (b *cappedBuffer) overflowed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.full
}

// result returns what was kept and whether it is all the child meant to write.
func (b *cappedBuffer) result() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.framed {
		return b.buf, true
	}
	return b.buf, len(b.header) == FrameHeader && len(b.buf) == b.want
}

// edgesBuffer keeps the first half and the last half bytes written to it.
type edgesBuffer struct {
	mu      sync.Mutex
	half    int
	head    []byte
	tail    []byte
	skipped bool
}

func (b *edgesBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if room := b.half - len(b.head); room > 0 {
		take := min(room, len(p))
		b.head = append(b.head, p[:take]...)
		p = p[take:]
	}
	if len(p) == 0 {
		return n, nil
	}
	if len(p) > b.half {
		p = p[len(p)-b.half:]
	}
	if over := len(b.tail) + len(p) - b.half; over > 0 {
		b.tail = append(b.tail[:0], b.tail[over:]...)
		b.skipped = true
	}
	b.tail = append(b.tail, p...)
	return n, nil
}

func (b *edgesBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := bytes.Clone(b.head)
	if b.skipped {
		out = append(out, "\n...\n"...)
	}
	return append(out, b.tail...)
}
