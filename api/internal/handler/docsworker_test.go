package handler

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pypx/api/internal/isolate"
	"github.com/pypx/goopy/model"
	"github.com/pypx/goopy/wheel"
	"golang.org/x/sync/semaphore"
)

// These tests start the test binary itself as the docs worker, the way the server
// starts its own binary. The package name picks what the worker's extraction does.
// Each behaviour is a real way for a process to end, not a value a stand-in
// returns: a stack overflow, a kill by signal, a hang, an exit status.

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == DocsWorkerCommand {
		os.Exit(runTestWorker(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func runTestWorker(args []string) int {
	// The last two arguments are the package and its version.
	switch args[len(args)-2] {
	case "not-docs":
		writeTestFrame(len("an answer"), "an answer")
		return 0
	case "short":
		// A whole answer, announced as longer than what arrives.
		const docs = `{"package":"short","version":"1.0","available":true,"modules":[]}`
		writeTestFrame(len(docs)+1000, docs)
		return 0
	case "overlong":
		writeTestFrame(workerMaxStdout+1, "")
		select {}
	}
	h := &DocsHandler{extract: testWorkerExtract}
	h.stubs = func(ctx context.Context, name, version string) (stubIndex, string) {
		if name == "reports-release-source" {
			// The stub package name carries back the release source the worker
			// parsed, since a stub pick is what reads release history.
			return stubIndex{}, string(h.releaseSource)
		}
		return testWorkerStubs(ctx, name, version)
	}
	return runDocsWorker(args, os.Stdout, os.Stderr, func() *DocsHandler { return h })
}

func writeTestFrame(announced int, body string) {
	var header [isolate.FrameHeader]byte
	binary.BigEndian.PutUint64(header[:], uint64(announced))
	os.Stdout.Write(header[:])
	os.Stdout.WriteString(body)
}

func testWorkerStubs(_ context.Context, name, _ string) (stubIndex, string) {
	if name == "with-stubs" {
		return stubIndex{}, "with-stubs-stubs"
	}
	return stubIndex{}, ""
}

func testWorkerExtract(_ context.Context, name, version string) (*model.Package, error) {
	switch name {
	case "stack-overflow":
		debug.SetMaxStack(1 << 20)
		overflow(0)
	case "self-kill":
		syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	case "limit-exit":
		os.Exit(isolate.ExitMemoryLimit)
	case "hang":
		// The version is the file that tells the test which process to look for.
		os.WriteFile(version, []byte(strconv.Itoa(os.Getpid())), 0o600)
		select {}
	case "sleeps":
		d, _ := time.ParseDuration(version)
		time.Sleep(d)
	case "too-large":
		return nil, fmt.Errorf("%w: 150 MiB of source", wheel.ErrTooLarge)
	case "no-artifact":
		return nil, wheel.ErrNoArtifact
	case "missing":
		return nil, wheel.ErrNotFound
	case "corrupt":
		return nil, errors.New("bad zip: unexpected EOF\nwhile reading the central directory")
	}
	return &model.Package{Modules: []*model.Module{{
		Name:      name,
		Docstring: &model.Docstring{Text: fmt.Sprintf("pid=%d token=%q", os.Getpid(), os.Getenv("GITHUB_TOKEN"))},
		Functions: []*model.Function{{Name: "f"}},
	}}}, nil
}

// overflow recurses until the stack limit ends the process. n never goes
// negative, so the base case is not reached.
func overflow(n int) int {
	if n < 0 {
		return n
	}
	var pad [128]byte
	pad[n%128] = byte(n)
	return overflow(n+1) + int(pad[0])
}

// isolatedHandler is a handler that extracts through workers. Its own extract and
// stubs fail the test if the server process ever runs them.
func isolatedHandler(t *testing.T) (*DocsHandler, *ttlCache, *atomic.Int32) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := newTTLCache()
	var weighed atomic.Int32
	h := &DocsHandler{
		cache:       c,
		budget:      semaphore.NewWeighted(extractionBudget),
		workTimeout: 30 * time.Second,
		weigh: func(context.Context, string, string) (int64, error) {
			weighed.Add(1)
			return 1 << 20, nil
		},
		extract: func(context.Context, string, string) (*model.Package, error) {
			t.Error("the server process ran an extraction")
			return nil, errors.New("must not run")
		},
		stubs: func(context.Context, string, string) (stubIndex, string) {
			t.Error("the server process resolved stubs")
			return stubIndex{}, ""
		},
		// The limits are far above any test's use: the test binary may be built with the
		// race detector, whose address space a memory limit would refuse. The isolate
		// tests hold the limits to account.
		worker: &extractionWorker{exe: exe, memory: 1 << 30, cpu: time.Hour},
	}
	return h, c, &weighed
}

func TestDocsIsolation_ExtractionRunsInAnotherProcess(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_example")
	h, c, weighed := isolatedHandler(t)

	resp, _, err := h.fetchDocsAtVersion(t.Context(), "with-stubs", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Available || len(resp.Modules) != 1 || resp.Modules[0].Name != "with-stubs" {
		t.Fatalf("response = %+v", resp)
	}
	if resp.StubPackage != "with-stubs-stubs" {
		t.Errorf("StubPackage = %q: the worker's stubs did not reach the response", resp.StubPackage)
	}
	var pid int
	var token string
	if _, err := fmt.Sscanf(resp.Modules[0].Docstring, "pid=%d token=%q", &pid, &token); err != nil {
		t.Fatalf("docstring = %q: %v", resp.Modules[0].Docstring, err)
	}
	if pid == os.Getpid() || pid <= 0 {
		t.Errorf("extraction ran in process %d, the server's is %d", pid, os.Getpid())
	}
	if token != "" {
		t.Errorf("the worker saw the server's GITHUB_TOKEN: %q", token)
	}
	if !c.wrote(DocsCacheKey("with-stubs", "1.0")) {
		t.Error("docs were not cached")
	}

	// A cached release answers without admission, so without a worker.
	if _, _, err := h.fetchDocsAtVersion(t.Context(), "with-stubs", "1.0"); err != nil {
		t.Fatal(err)
	}
	if got := weighed.Load(); got != 1 {
		t.Errorf("the cached request reached admission: weighed %d times, want 1", got)
	}
}

// The worker gets no environment, so PYPX_RELEASES_SOURCE must reach it as an
// argument: its stub pick reads release history the way the server's pages do.
func TestDocsIsolation_WorkerUsesTheServersReleaseSource(t *testing.T) {
	h, _, _ := isolatedHandler(t)
	h.worker.releaseSource = ReleasesSimple

	resp, _, err := h.fetchDocsAtVersion(t.Context(), "reports-release-source", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StubPackage != "simple" {
		t.Errorf("the worker read releases from %q, want the server's simple", resp.StubPackage)
	}
}

func TestDocsIsolation_CrashedWorkerLeavesAnErrorRowAndTheServerAnswers(t *testing.T) {
	h, c, weighed := isolatedHandler(t)

	_, _, err := h.fetchDocsAtVersion(t.Context(), "stack-overflow", "1.0")
	if !errors.Is(err, ErrDocsExtractionFailed) {
		t.Fatalf("err = %v, want ErrDocsExtractionFailed", err)
	}
	row, fresh, _ := c.Get(DocsErrKey("stack-overflow", "1.0"), docsErrTTL)
	if !fresh || !strings.Contains(string(row), "fatal error: stack overflow") {
		t.Errorf("error row = %q (fresh %v), want one that names the stack overflow", row, fresh)
	}
	if c.wrote(DocsCacheKey("stack-overflow", "1.0")) {
		t.Error("a crash was stored as docs")
	}

	// The next request is refused from the row: no admission, no worker.
	if _, _, err := h.fetchDocsAtVersion(t.Context(), "stack-overflow", "1.0"); !errors.Is(err, ErrDocsExtractionFailed) {
		t.Fatalf("second request: err = %v", err)
	}
	if got := weighed.Load(); got != 1 {
		t.Errorf("the repeat started another worker: weighed %d times, want 1", got)
	}

	// This test is still running, and another release extracts.
	if _, _, err := h.fetchDocsAtVersion(t.Context(), "fine", "1.0"); err != nil {
		t.Errorf("the next release: %v", err)
	}
}

// A worker that the kernel kills, or that stops itself for its memory, is a
// release the server cannot read, and the answer is stored as one.
func TestDocsIsolation_WorkerStoppedByALimitIsTooLarge(t *testing.T) {
	for _, name := range []string{"self-kill", "limit-exit"} {
		t.Run(name, func(t *testing.T) {
			h, c, weighed := isolatedHandler(t)
			resp, _, err := h.docsAtVersion(t.Context(), name, "1.0", true)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Available || resp.Reason != docsReasonTooLarge {
				t.Errorf("response = %+v, want unavailable with reason too_large", resp)
			}
			if c.wrote(DocsErrKey(name, "1.0")) {
				t.Error("an error row was written beside the stored answer")
			}
			if _, _, err := h.docsAtVersion(t.Context(), name, "1.0", true); err != nil || weighed.Load() != 1 {
				t.Errorf("the repeat: err %v, weighed %d times, want a stored answer and 1", err, weighed.Load())
			}
		})
	}
}

func TestDocsIsolation_ReleaseThatIsTooLargeOrHasNoArtifactIsAStoredAnswer(t *testing.T) {
	for name, reason := range map[string]string{"too-large": docsReasonTooLarge, "no-artifact": docsReasonNoArtifact} {
		t.Run(name, func(t *testing.T) {
			h, c, _ := isolatedHandler(t)
			resp, data, err := h.docsAtVersion(t.Context(), name, "1.0", true)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Reason != reason || resp.Available || resp.Modules == nil {
				t.Errorf("response = %+v, want unavailable with reason %s and an empty module list", resp, reason)
			}
			if string(data) != fmt.Sprintf(`{"package":%q,"version":"1.0","available":false,"reason":%q,"modules":[]}`, name, reason) {
				t.Errorf("stored bytes = %s", data)
			}
			if c.wrote(DocsErrKey(name, "1.0")) {
				t.Error("an error row was written")
			}
		})
	}
}

func TestDocsIsolation_MissingReleaseWritesNothing(t *testing.T) {
	h, c, _ := isolatedHandler(t)
	_, _, err := h.docsAtVersion(t.Context(), "missing", "9.9", true)
	if !errors.Is(err, ErrDocsPackageNotFound) {
		t.Fatalf("err = %v, want ErrDocsPackageNotFound", err)
	}
	if len(c.sets) != 0 {
		t.Errorf("wrote %v, want nothing", c.sets)
	}
}

func TestDocsIsolation_FailureMessageReachesTheErrorRow(t *testing.T) {
	h, c, _ := isolatedHandler(t)
	if _, _, err := h.docsAtVersion(t.Context(), "corrupt", "1.0", true); !errors.Is(err, ErrDocsExtractionFailed) {
		t.Fatalf("err = %v", err)
	}
	row, _, _ := c.Get(DocsErrKey("corrupt", "1.0"), docsErrTTL)
	if want := "bad zip: unexpected EOF while reading the central directory"; string(row) != want {
		t.Errorf("error row = %q, want %q", row, want)
	}
}

func TestDocsIsolation_WorkerThatBreaksTheProtocolIsRefused(t *testing.T) {
	for _, name := range []string{"not-docs", "short"} {
		t.Run(name, func(t *testing.T) {
			h, c, _ := isolatedHandler(t)
			if _, _, err := h.docsAtVersion(t.Context(), name, "1.0", true); !errors.Is(err, ErrDocsExtractionFailed) {
				t.Fatalf("err = %v", err)
			}
			if !c.wrote(DocsErrKey(name, "1.0")) || c.wrote(DocsCacheKey(name, "1.0")) {
				t.Error("the answer was not recorded as a failure, or was cached as docs")
			}
		})
	}
	t.Run("more output than any docs", func(t *testing.T) {
		h, c, _ := isolatedHandler(t)
		start := time.Now()
		resp, _, err := h.docsAtVersion(t.Context(), "overlong", "1.0", true)
		if err != nil || resp.Reason != docsReasonTooLarge {
			t.Fatalf("response %+v, err %v, want the too_large answer", resp, err)
		}
		if took := time.Since(start); took > 20*time.Second {
			t.Errorf("took %v: the worker was not killed when it announced too much", took)
		}
		if c.wrote(DocsErrKey("overlong", "1.0")) {
			t.Error("an error row was written beside the stored answer")
		}
	})
}

// The work timeout ends a worker that does not finish, and the process is gone.
func TestDocsIsolation_WorkerIsKilledWhenItsContextEnds(t *testing.T) {
	h, _, _ := isolatedHandler(t)
	pidFile := t.TempDir() + "/pid"
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := h.worker.run(ctx, "hang", pidFile)
		done <- err
	}()

	var pid int
	deadline := time.Now().Add(20 * time.Second)
	for pid == 0 {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(string(b))
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want the context's", err)
	}
	if syscall.Kill(pid, 0) == nil {
		t.Errorf("worker %d still runs after its context ended", pid)
	}
}

func TestDocsIsolation_TimeoutWritesTheErrorRow(t *testing.T) {
	h, c, _ := isolatedHandler(t)
	h.workTimeout = 300 * time.Millisecond
	pidFile := t.TempDir() + "/pid"
	start := time.Now()
	_, _, err := h.docsAtVersion(t.Context(), "hang", pidFile, true)
	if !errors.Is(err, ErrDocsExtractionFailed) {
		t.Fatalf("err = %v, want ErrDocsExtractionFailed", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %v for a 300 ms timeout", took)
	}
	if !c.wrote(DocsErrKey("hang", pidFile)) {
		t.Error("the timeout wrote no error row")
	}
}

// The budget is still the admission control: it is held for as long as the worker
// runs, and released when it ends.
func TestDocsIsolation_BudgetIsHeldWhileTheWorkerRuns(t *testing.T) {
	h, _, _ := isolatedHandler(t)
	h.weigh = func(context.Context, string, string) (int64, error) { return extractionBudget, nil }
	done := make(chan error, 1)
	go func() {
		_, _, err := h.docsAtVersion(t.Context(), "sleeps", "700ms", false)
		done <- err
	}()

	deadline := time.Now().Add(10 * time.Second)
	for h.budget.TryAcquire(minExtractionCost) {
		h.budget.Release(minExtractionCost)
		if time.Now().After(deadline) {
			t.Fatal("the budget was never taken")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !h.budget.TryAcquire(extractionBudget) {
		t.Error("the budget is still held after the worker ended")
	}
}

// Source: the audit's finding that extraction in the API process outlived its work
// timeout: a hostile release held the whole budget for 13 s past a 2 s timeout, and
// unrelated packages failed meanwhile. A worker is killed at the timeout, so the
// budget it held is free at once.
func TestDocsIsolation_HostileReleaseDoesNotHoldTheBudgetPastTheTimeout(t *testing.T) {
	h, _, _ := isolatedHandler(t)
	const (
		timeout = 4 * time.Second
		// The unrelated request arrives while the hostile worker holds the budget,
		// and has its own timeout. What is left of that timeout after the hostile
		// worker is killed is delay, and a worker of the race detector starts in
		// well under that on a busy machine.
		delay = 3 * time.Second
	)
	h.workTimeout = timeout
	h.weigh = func(_ context.Context, name, _ string) (int64, error) {
		if name == "hang" {
			return extractionBudget, nil
		}
		return minExtractionCost, nil
	}

	hostile := make(chan error, 1)
	start := time.Now()
	go func() {
		_, _, err := h.docsAtVersion(t.Context(), "hang", t.TempDir()+"/pid", true)
		hostile <- err
	}()
	for h.budget.TryAcquire(minExtractionCost) {
		h.budget.Release(minExtractionCost)
		if time.Since(start) > 10*time.Second {
			t.Fatal("the hostile release never took the budget")
		}
		time.Sleep(5 * time.Millisecond)
	}

	time.Sleep(delay)
	if _, _, err := h.docsAtVersion(t.Context(), "fine", "1.0", true); err != nil {
		t.Fatalf("an unrelated release failed behind the hostile one: %v", err)
	}
	if err := <-hostile; !errors.Is(err, ErrDocsExtractionFailed) {
		t.Errorf("hostile release: err = %v, want ErrDocsExtractionFailed", err)
	}
}

func TestWorkerEnv_KeepsOnlyWhatReachesPyPI(t *testing.T) {
	environ := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"GITHUB_TOKEN=ghp_example",
		"GITLAB_TOKEN=glpat_example",
		"SQLITE_PATH=/data/pypx.db",
		"GOMEMLIMIT=300MiB",
		"HTTPS_PROXY=http://proxy.internal:3128",
		"no_proxy=localhost",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
	}
	got := workerEnv(environ)
	want := []string{
		"HTTPS_PROXY=http://proxy.internal:3128",
		"no_proxy=localhost",
		"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("workerEnv = %v, want %v", got, want)
	}
}

func TestRunDocsWorker_RefusesToRunWithoutLimits(t *testing.T) {
	for _, args := range [][]string{
		{"requests", "2.32.3"},
		{"-memory", "448", "requests", "2.32.3"},
		{"-cpu", "40s", "requests", "2.32.3"},
		{"-memory", "448", "-cpu", "40s", "requests"},
	} {
		var out, errOut countingWriter
		code := runDocsWorker(args, &out, &errOut, func() *DocsHandler {
			t.Error("the worker built its handler")
			return nil
		})
		if code != workerExitUsage || out.n != 0 {
			t.Errorf("args %v: exit %d with %d bytes on stdout, want exit %d and none", args, code, out.n, workerExitUsage)
		}
	}
}

type countingWriter struct{ n int }

func (w *countingWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }
