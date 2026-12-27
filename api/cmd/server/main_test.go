package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
)

// Source: the cache-refresh audit. The Invalidate Cache workflow deleted rows
// from SQLite only, so the memory tier kept serving them. The workflow now sends
// SIGHUP; the process must then stop serving a row deleted behind its back.
func TestSIGHUPClearsTheMemoryTier(t *testing.T) {
	sqliteCache, err := cache.New(t.TempDir() + "/pypx.db")
	if err != nil {
		t.Fatal(err)
	}
	c := cache.NewMemoryCache(sqliteCache, 100)
	defer func() { _ = c.Close() }()
	defer clearMemoryOnSIGHUP(c)()

	if err := c.Set("stats:requests:4w", []byte(`{"old":true}`), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	// What the workflow does: delete from the database, not through the memory tier.
	if err := sqliteCache.Delete("stats:requests:4w"); err != nil {
		t.Fatal(err)
	}
	if data, _, _ := c.Get("stats:requests:4w", 24*time.Hour); data == nil {
		t.Fatal("precondition: the memory tier should still answer for the purged row")
	}

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, _, _ := c.Get("stats:requests:4w", 24*time.Hour); data == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the purged row is still served after SIGHUP")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Source: docs extraction in a child process. The server starts its own binary as
// a worker, so the binary must answer goopy-worker before it reads its
// configuration or opens its database: a worker that opened the database would
// hold it beside the server.
func TestServerBinaryRunsAsDocsWorker(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "pypx-api")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	db := filepath.Join(dir, "pypx.db")
	// No limits are given, so the worker refuses before it extracts anything.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, handler.DocsWorkerCommand, "requests", "2.32.3")
	cmd.Env = []string{"SQLITE_PATH=" + db, "API_PORT=0"}
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()

	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 64 {
		t.Fatalf("exit = %v, want status 64 (usage)\n%s", err, out)
	}
	if !strings.Contains(string(out), "usage: goopy-worker") {
		t.Errorf("output = %q, want the worker's usage line", out)
	}
	if matches, _ := filepath.Glob(db + "*"); len(matches) != 0 {
		t.Errorf("the worker created %v: it opened the database", matches)
	}
}
