package safego_test

import (
	"bytes"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/pypx/api/internal/safego"
)

// logBuffer is a log destination safe to read after safego.Wait returns.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *logBuffer {
	t.Helper()
	b := &logBuffer{}
	prev := log.Writer()
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(prev) })
	return b
}

// A panic in a goroutine started by Go must not end the process, must be
// counted and logged with its label and stack, and must still run the
// goroutine's own deferred WaitGroup.Done.
func TestGo_RecoversPanicLogsAndCounts(t *testing.T) {
	logged := captureLog(t)
	before := safego.Panics()

	var wg sync.WaitGroup
	wg.Add(1)
	safego.Go("compare.fetchOne", func() {
		defer wg.Done()
		var m map[string]int
		m["boom"] = 1 // assignment to a nil map panics
	})
	wg.Wait()
	safego.Wait()

	if got := safego.Panics() - before; got != 1 {
		t.Errorf("Panics() grew by %d, want 1", got)
	}
	out := logged.String()
	for _, want := range []string{"compare.fetchOne", "assignment to entry in nil map", "safego_test.go"} {
		if !strings.Contains(out, want) {
			t.Errorf("log %q does not contain %q", out, want)
		}
	}
}

func TestGo_NoPanicIsNotCounted(t *testing.T) {
	before := safego.Panics()

	ran := false
	safego.Go("quiet", func() { ran = true })
	safego.Wait()

	if !ran {
		t.Error("fn did not run")
	}
	if got := safego.Panics() - before; got != 0 {
		t.Errorf("Panics() grew by %d, want 0", got)
	}
}
