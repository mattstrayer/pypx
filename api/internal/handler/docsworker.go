package handler

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pypx/api/internal/isolate"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/goopy/wheel"
)

// DocsWorkerCommand is the first argument that makes the API binary extract one
// release and exit, in place of serving. The server starts it as a child process:
// `pypx-api goopy-worker -memory MiB -cpu DURATION name version`. It writes the
// encoded docs to stdout, and its exit status says how it went.
const DocsWorkerCommand = "goopy-worker"

// Exit statuses of the worker. A Go runtime crash, such as a stack overflow or an
// out-of-memory stop, exits with 2, and a kill by a signal has no status.
const (
	// workerExitFailed means the extraction failed. The last line of stderr says why.
	workerExitFailed = 1
	// workerExitNotFound means PyPI has no such release.
	workerExitNotFound = 3
	// workerExitUsage means the arguments were wrong.
	workerExitUsage = 64
	// workerExitLimits means the worker could not put its limits on itself, and so
	// did not run: an unlimited worker is no isolation.
	workerExitLimits = 70
)

const (
	// workerMemoryMiB is the most memory one worker may map. pulumi-aws, the
	// heaviest release the route accepts, maps up to 440 MiB; a smaller limit stops
	// it. The container holds 512 MiB for the API and every worker together, so a
	// worker that runs away is ended by the kernel, which prefers it to the API (see
	// isolate.Apply), before it reaches this limit. A worker that reaches either
	// limit has its release reported as too large.
	workerMemoryMiB = 448
	// workerCPULimit is the most processor time one worker may use. Real releases
	// need under 10 s. The container offers 1.5 cores, so the work timeout of 60 s
	// would let a worker use 90 s of processor time, and this limit ends a runaway
	// one first.
	workerCPULimit = 40 * time.Second
	// workerMaxStdout is the most output the server reads. The worker encodes within
	// maxEncodedDocs, so a worker that writes more is defective.
	workerMaxStdout = maxEncodedDocs + 1<<20
	// workerStderrKeep is how much of a worker's stderr is kept for the log: the
	// start and the end of what it wrote.
	workerStderrKeep = 8 << 10
)

// extractionWorker runs each extraction in a child process of the API binary.
type extractionWorker struct {
	// exe is the binary to start. It is the running server's own.
	exe           string
	memory        uint64 // MiB
	cpu           time.Duration
	releaseSource ReleaseSource
}

// WithExtractionWorker makes the handler extract every release in a child process
// that runs the binary at exe with DocsWorkerCommand. A defect in the extraction
// then ends the child, not the API.
func WithExtractionWorker(exe string, source ReleaseSource) DocsOption {
	return func(h *DocsHandler) {
		h.worker = &extractionWorker{exe: exe, memory: workerMemoryMiB, cpu: workerCPULimit, releaseSource: source}
	}
}

// run extracts one release in a child process and returns its encoded docs. It
// returns wheel.ErrNotFound if PyPI has no such release, an error wrapping
// wheel.ErrTooLarge if the release exceeded a limit of the worker, and any other
// error for a failure that repeats until the release or the extractor changes. ctx
// ending kills the child.
func (w *extractionWorker) run(ctx context.Context, name, version string) ([]byte, error) {
	res, err := isolate.Run(ctx, isolate.Command{
		Path: w.exe,
		Args: []string{
			DocsWorkerCommand,
			"-memory", strconv.FormatUint(w.memory, 10),
			"-cpu", w.cpu.String(),
			"-releases-source", string(w.releaseSource),
			"--", name, version,
		},
		Env:        workerEnv(os.Environ()),
		MaxStdout:  workerMaxStdout,
		Framed:     true,
		StderrKeep: workerStderrKeep,
	})
	switch {
	case errors.Is(err, isolate.ErrOutputTooLarge):
		return nil, fmt.Errorf("%w: the worker wrote more than %d MiB", wheel.ErrTooLarge, workerMaxStdout>>20)
	case err != nil:
		return nil, err
	}

	stderr := strings.TrimSpace(string(res.Stderr))
	switch res.ExitCode {
	case 0:
		if _, ok := docsAvailable(res.Stdout); !ok || !res.Complete {
			return nil, fmt.Errorf("goopy worker wrote no docs (%d bytes, complete=%v)", len(res.Stdout), res.Complete)
		}
		// What a worker logs on success is its extraction summary line.
		if stderr != "" {
			log.Print(stderr)
		}
		return res.Stdout, nil
	case workerExitNotFound:
		return nil, wheel.ErrNotFound
	case workerExitFailed:
		return nil, errors.New(lastLine(stderr))
	}

	// The worker did not stop on its own terms. Log what it said before it died: a
	// crash's stack is the only trace of the defect.
	log.Printf("docs: worker for %s==%s ended with %s\n%s", name, version, describeExit(res), stderr)
	if res.HitLimit() {
		return nil, fmt.Errorf("%w: the worker ended with %s", wheel.ErrTooLarge, describeExit(res))
	}
	return nil, fmt.Errorf("goopy worker crashed: %s: %s", describeExit(res), crashSummary(stderr))
}

// workerEnv returns the environment of a worker: what it needs to reach PyPI and
// nothing else, so no token or secret of the server is in the child.
func workerEnv(environ []string) []string {
	var env []string
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR":
			env = append(env, kv)
		}
	}
	return env
}

func describeExit(res isolate.Result) string {
	if res.Signal != 0 {
		return "signal " + res.Signal.String()
	}
	return "exit status " + strconv.Itoa(res.ExitCode)
}

// crashSummary is the line of a Go crash that names it, such as "fatal error:
// stack overflow" or "panic: runtime error: ...", cut short to fit a cache row.
func crashSummary(stderr string) string {
	for line := range strings.Lines(stderr) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "fatal error:") || strings.HasPrefix(line, "panic:") {
			return truncate(line, 200)
		}
	}
	return truncate(lastLine(stderr), 200)
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if s == "" {
		return "no message"
	}
	return truncate(s, 500)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

// RunDocsWorker is the main of the worker: it puts its limits on itself, extracts
// the release named by args, writes the encoded docs to stdout and returns the
// exit status. Only stdout carries data. Everything else goes to stderr.
func RunDocsWorker(args []string, stdout, stderr io.Writer) int {
	return runDocsWorker(args, stdout, stderr, func() *DocsHandler {
		return NewDocsHandler(pypi.NewClient(), nil)
	})
}

// runDocsWorker is RunDocsWorker with the handler as a parameter, so a test can
// replace the extraction with a stand-in that fails in a chosen way.
func runDocsWorker(args []string, stdout, stderr io.Writer, newHandler func() *DocsHandler) int {
	flags := flag.NewFlagSet(DocsWorkerCommand, flag.ContinueOnError)
	flags.SetOutput(stderr)
	memory := flags.Uint64("memory", 0, "memory limit in MiB")
	cpu := flags.Duration("cpu", 0, "processor time limit")
	sourceFlag := flags.String("releases-source", "json", "PyPI release source")
	if err := flags.Parse(args); err != nil || flags.NArg() != 2 || *memory == 0 || *cpu <= 0 {
		_, _ = fmt.Fprintf(stderr, "usage: %s -memory MiB -cpu DURATION [-releases-source json|compare|simple] [--] name version\n", DocsWorkerCommand)
		return workerExitUsage
	}
	source, err := ParseReleaseSource(*sourceFlag)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return workerExitUsage
	}
	name, version := flags.Arg(0), flags.Arg(1)

	if err := isolate.Apply(isolate.Limits{Memory: *memory << 20, CPU: *cpu}); err != nil {
		_, _ = fmt.Fprintf(stderr, "goopy worker: %v\n", err)
		return workerExitLimits
	}
	log.SetOutput(stderr)
	log.SetFlags(0)

	h := newHandler()
	h.releaseSource = source
	ctx := context.Background()
	stubs, stubPkgName := h.findStubs(ctx, name, version)
	resp, err := h.buildResponse(ctx, name, version, stubs, stubPkgName)
	if err != nil {
		reason := docsFailureReason(err)
		switch {
		case errors.Is(err, wheel.ErrNotFound):
			_, _ = fmt.Fprintln(stderr, err)
			return workerExitNotFound
		case reason != "":
			// The server stores this answer as it stores any other.
			resp, err = DocsResponse{Package: name, Version: version, Reason: reason, Modules: []DocModule{}}, nil
		}
	}
	var enc *encodedDocs
	if err == nil {
		enc, err = h.newEncoded(name, version, resp)
	}
	if err == nil {
		err = writeFramed(stdout, enc)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, strings.ReplaceAll(err.Error(), "\n", " "))
		return workerExitFailed
	}
	return 0
}

// writeFramed writes the length of enc as isolate.FrameHeader bytes, then enc.
func writeFramed(w io.Writer, enc *encodedDocs) error {
	var header [isolate.FrameHeader]byte
	binary.BigEndian.PutUint64(header[:], uint64(enc.length))
	if _, err := w.Write(header[:]); err != nil {
		return fmt.Errorf("write docs: %w", err)
	}
	if err := enc.writeTo(w); err != nil {
		return fmt.Errorf("write docs: %w", err)
	}
	return nil
}
