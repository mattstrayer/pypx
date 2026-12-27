package isolate_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pypx/api/internal/isolate"
)

// childBinary is the helper in testdata/child. TestMain builds it once, without the
// race detector: the race runtime maps address space that a memory limit refuses,
// and the tests would then fail on `go test -race`, which is how CI runs them.
var childBinary string

func TestMain(m *testing.M) {
	// ISOLATE_TEST_CHILD names a prebuilt child, for a machine that has no Go
	// toolchain, such as a minimal container the test binary was copied into.
	if prebuilt := os.Getenv("ISOLATE_TEST_CHILD"); prebuilt != "" {
		childBinary = prebuilt
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "isolate-child-")
	if err != nil {
		panic(err)
	}
	childBinary = filepath.Join(dir, "child")
	build := exec.Command("go", "build", "-o", childBinary, "./testdata/child")
	build.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		os.RemoveAll(dir)
		panic("build the test child: " + err.Error() + "\n" + string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// stuck is how long a test waits for a child that a limit should have stopped. A
// platform that does not enforce the limit then fails the test, and the child is
// killed, instead of the test running for as long as the child.
const stuck = 30 * time.Second

func run(t *testing.T, ctx context.Context, args ...string) (isolate.Result, error) {
	t.Helper()
	return isolate.Run(ctx, isolate.Command{
		Path:       childBinary,
		Args:       args,
		MaxStdout:  1 << 20,
		StderrKeep: 1 << 10,
	})
}

func limited(mib, cpuSeconds int, mode string, args ...string) []string {
	return append([]string{"limited", strconv.Itoa(mib), strconv.Itoa(cpuSeconds), mode}, args...)
}

// A child that grows without end stops itself when it holds 90% of its limit,
// with one status that tells the server the release was too large. It does so on
// macOS too, which refuses to enforce the limit.
func TestRun_MemoryGrowthStopsTheChildItself(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), stuck)
	defer cancel()
	res, err := run(t, ctx, limited(128, 60, "hog")...)
	if err != nil {
		t.Fatalf("the memory limit did not stop the child: %v", err)
	}
	if res.ExitCode != isolate.ExitMemoryLimit {
		t.Errorf("exit code = %d, want %d; stderr: %s", res.ExitCode, isolate.ExitMemoryLimit, res.Stderr)
	}
	if !res.HitLimit() {
		t.Error("HitLimit() = false")
	}
}

// A child that allocates far past its limit in one step is stopped by the kernel's
// limit before it can check itself. The Go runtime then ends the process with
// status 2, whether it reports "out of memory" or crashes while it fails. Another
// status is the child's own check, a kill is the container's limit, which a child
// without the kernel's limit meets, and 0 or 3 is the child holding its gigabyte.
func TestRun_KernelLimitStopsAnAllocationAtOnce(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux enforces a limit on a process's data")
	}
	ctx, cancel := context.WithTimeout(t.Context(), stuck)
	defer cancel()
	res, err := run(t, ctx, limited(128, 60, "hog-at-once")...)
	if err != nil {
		t.Fatalf("the memory limit did not stop the child: %v", err)
	}
	if res.Signal != 0 || res.ExitCode != 2 {
		t.Errorf("exit code %d, signal %v, want the runtime's status 2; stderr: %s", res.ExitCode, res.Signal, res.Stderr)
	}
}

// A child that spins is killed by the kernel when it has used its CPU time.
func TestRun_CPULimitKillsSpinningChild(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("macOS does not kill a process that ignores SIGXCPU, as Go does")
	}
	ctx, cancel := context.WithTimeout(t.Context(), stuck)
	defer cancel()
	start := time.Now()
	res, err := run(t, ctx, limited(1024, 1, "spin")...)
	if err != nil {
		t.Fatalf("the CPU limit did not stop the child: %v", err)
	}
	if res.Signal != syscall.SIGKILL && res.Signal != syscall.SIGXCPU {
		t.Errorf("signal = %v, want the kernel's CPU-limit kill; exit code %d", res.Signal, res.ExitCode)
	}
	if !res.HitLimit() {
		t.Error("HitLimit() = false")
	}
	// The kernel kills a process that ignores SIGXCPU one second after the limit.
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %v to stop a child limited to 1 s of CPU", took)
	}
}

// A crash that is not a limit, and an ordinary failure, are not reported as one.
func TestRun_CrashAndFailureAreNotLimits(t *testing.T) {
	stack, err := run(t, t.Context(), "stack")
	if err != nil {
		t.Fatal(err)
	}
	if stack.ExitCode != 2 || !strings.Contains(string(stack.Stderr), "fatal error: stack overflow") {
		t.Fatalf("stack child: exit %d, stderr %q", stack.ExitCode, stack.Stderr)
	}
	if stack.HitLimit() {
		t.Error("a stack overflow was reported as a limit")
	}

	failed, err := run(t, t.Context(), "exit", "1")
	if err != nil {
		t.Fatal(err)
	}
	if failed.ExitCode != 1 || failed.HitLimit() {
		t.Errorf("exit 1: code %d, HitLimit %v", failed.ExitCode, failed.HitLimit())
	}
}

// When the context ends the child is killed, not left running.
func TestRun_ContextEndKillsChild(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	res, err := run(t, ctx, "pid")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's deadline error", err)
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(string(res.Stdout)))
	if perr != nil {
		t.Fatalf("the child did not report its pid: %q", res.Stdout)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Errorf("process %d is still running after the context ended", pid)
	}
}

// A child that writes without end is killed at the output limit, not read to the end.
func TestRun_OutputPastLimitKillsChild(t *testing.T) {
	start := time.Now()
	res, err := run(t, t.Context(), "flood")
	if !errors.Is(err, isolate.ErrOutputTooLarge) {
		t.Fatalf("err = %v, want ErrOutputTooLarge", err)
	}
	if len(res.Stdout) > 1<<20 {
		t.Errorf("kept %d bytes, limit is %d", len(res.Stdout), 1<<20)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %v to stop a flooding child", took)
	}
}

// A Go crash names itself in its first lines and shows where in its last, so
// stderr keeps both ends of a long trace.
func TestRun_StderrKeepsBothEnds(t *testing.T) {
	res, err := run(t, t.Context(), "stderr-flood")
	if err != nil {
		t.Fatal(err)
	}
	got := string(res.Stderr)
	if !strings.HasPrefix(got, "line 0000 of a long log\n") {
		t.Errorf("stderr does not start with the first line: %.60q", got)
	}
	if !strings.HasSuffix(got, "line 4999 of a long log\n") {
		t.Errorf("stderr does not end with the last line: %q", got[max(0, len(got)-60):])
	}
	if !strings.Contains(got, "\n...\n") || len(got) > 1<<10+len("\n...\n") {
		t.Errorf("kept %d bytes, want the two ends of 1 KiB around a gap marker", len(got))
	}
}

func TestRun_ChildGetsOnlyTheEnvironmentItIsGiven(t *testing.T) {
	t.Setenv("PYPX_TEST_TOKEN", "secret")
	for name, env := range map[string][]string{
		"one variable": {"HTTPS_PROXY=http://proxy.example:3128"},
		// A server with no proxy configured passes none, and exec reads a nil
		// environment as "inherit this process's".
		"none": nil,
	} {
		t.Run(name, func(t *testing.T) {
			res, err := isolate.Run(t.Context(), isolate.Command{
				Path:       childBinary,
				Args:       []string{"env"},
				Env:        env,
				MaxStdout:  1 << 20,
				StderrKeep: 1 << 10,
			})
			if err != nil {
				t.Fatal(err)
			}
			got := strings.TrimSpace(string(res.Stdout))
			if want := strings.Join(env, "\n"); got != want {
				t.Errorf("child environment = %q, want %q", got, want)
			}
		})
	}
}

func TestApply_ChildPrefersBeingTheOOMVictim(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("oom_score_adj is Linux's")
	}
	res, err := run(t, t.Context(), limited(1024, 60, "oom-score")...)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(res.Stdout); got != "1000" {
		t.Errorf("oom_score_adj = %q, want 1000", got)
	}
}

func TestRun_FramedOutput(t *testing.T) {
	run := func(announced, written string) (isolate.Result, error) {
		return isolate.Run(t.Context(), isolate.Command{
			Path:       childBinary,
			Args:       []string{"framed", announced, written},
			MaxStdout:  1000,
			Framed:     true,
			StderrKeep: 1 << 10,
		})
	}

	res, err := run("300", "300")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Complete || len(res.Stdout) != 300 {
		t.Errorf("whole output: complete %v, %d bytes", res.Complete, len(res.Stdout))
	}
	// The buffer is the announced size and no larger: growing one by doubling
	// leaves up to twice the memory, for tens of megabytes of docs.
	if cap(res.Stdout) != 300 {
		t.Errorf("capacity = %d, want 300", cap(res.Stdout))
	}

	res, err = run("300", "120")
	if err != nil {
		t.Fatal(err)
	}
	if res.Complete {
		t.Error("a child that stopped short of its announced length was reported complete")
	}

	if _, err = run("1001", "10"); !errors.Is(err, isolate.ErrOutputTooLarge) {
		t.Errorf("announcing more than the limit: err = %v, want ErrOutputTooLarge", err)
	}
	if _, err = run("5", "9"); !errors.Is(err, isolate.ErrOutputTooLarge) {
		t.Errorf("writing more than announced: err = %v, want ErrOutputTooLarge", err)
	}
}
