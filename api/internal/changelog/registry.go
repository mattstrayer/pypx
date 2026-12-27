package changelog

import (
	"context"
	"errors"
	"log"

	"github.com/pypx/api/internal/safego"
)

// Registry resolves a changelog from sources in priority order. The sources of
// one stage run concurrently; a later stage runs only when every earlier stage
// produced no entries, so a costly source can be kept for last.
type Registry struct {
	stages [][]Source
}

// NewRegistry constructs a Registry whose first stage holds sources. Sources are
// provided in priority order: index 0 is highest priority.
func NewRegistry(sources ...Source) *Registry {
	return &Registry{stages: [][]Source{sources}}
}

// Then returns a Registry that falls back to sources, in priority order below
// every source already registered, when none of them produced entries. The
// receiver is not changed.
func (r *Registry) Then(sources ...Source) *Registry {
	stages := make([][]Source, 0, len(r.stages)+1)
	stages = append(stages, r.stages...)
	return &Registry{stages: append(stages, sources)}
}

type outcome struct {
	priority int
	result   Result
	err      error
}

// Fetch resolves the changelog stage by stage; see fetchStage for how a stage
// picks its winner.
//
// Result.Incomplete is set when the answer may not be the final one: a source
// that ranks above the winner failed, or nothing won and a source failed or ctx
// ended. A caller must not store such a result as if it were settled.
//
// Never returns an error — individual source errors are logged and reported
// through Incomplete.
func (r *Registry) Fetch(ctx context.Context) Result {
	incomplete := false
	for _, stage := range r.stages {
		if len(stage) == 0 {
			continue
		}
		result, failed := fetchStage(ctx, stage)
		incomplete = incomplete || failed
		if len(result.Entries) > 0 {
			result.Incomplete = incomplete
			return result
		}
	}
	return Result{Source: "none", Incomplete: incomplete || ctx.Err() != nil}
}

// fetchStage runs sources concurrently and resolves the winner incrementally:
// as each source finishes it scans priorities from highest (index 0) upward,
// returning as soon as the highest-priority source that could still win has
// produced non-empty entries. Once a winner is found, the deferred cancel stops
// any still-running lower-priority sources (they can no longer win), which frees
// GitHub/GitLab rate-limit budget and bounds latency by the winner, not the
// slowest source.
//
// Correctness: a source at index i is returned only when every index < i has
// already resolved to empty-or-error. Every still-running source therefore has
// an index > i and cannot beat i, so cancellation only ever hits guaranteed
// losers. This preserves the invariant that a lower index never loses to a
// higher one — in particular Fetch still waits for a slow priority-0 source
// before returning a fast priority-1 result.
//
// failed reports whether a source ranking above the winner returned an error, or
// whether any source did when there is no winner.
func fetchStage(ctx context.Context, sources []Source) (result Result, failed bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Buffered to len(sources) so a goroutine can always send its outcome and
	// exit even after Fetch has returned early — no blocked/leaked goroutines.
	ch := make(chan outcome, len(sources))

	for i, src := range sources {
		safego.Go("changelog.Registry.Fetch", func() {
			// A source that panics reports failure, so the stage still receives one
			// outcome per source and never waits on a goroutine that is gone.
			out := outcome{priority: i, err: safego.ErrPanicked}
			defer func() { ch <- out }()
			entries, err := src.Fetch(ctx)
			// Suppress spurious logs from losers we cancelled after a winner.
			if err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("changelog: source %T failed: %v", src, err)
			}
			out = outcome{priority: i, result: Result{Source: src.Name(), Entries: entries}, err: err}
		})
	}

	resolved := make([]*outcome, len(sources))
	for range sources {
		o := <-ch
		resolved[o.priority] = &o

		// Decision scan: walk from highest priority upward. Stop at the first
		// unresolved index (that source could still win — keep waiting). Return
		// the first resolved index with non-empty entries (it is the winner).
		decided := true
		failedAbove := false
		for i := range resolved {
			if resolved[i] == nil {
				decided = false
				break
			}
			if resolved[i].err != nil {
				failedAbove = true
				continue
			}
			if len(resolved[i].result.Entries) > 0 {
				return resolved[i].result, failedAbove
			}
		}
		if decided {
			// All sources resolved, none produced entries.
			return Result{Source: "none"}, failedAbove
		}
	}
	return Result{Source: "none"}, false
}
