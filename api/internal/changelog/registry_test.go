package changelog_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pypx/api/internal/changelog"
)

type stubSource struct {
	name    string
	entries []changelog.Entry
	err     error
	delay   time.Duration
	// gotCtxErr, when non-nil, receives ctx.Err() if Fetch is cancelled during
	// its delay. Buffered (cap 1) so the send never blocks.
	gotCtxErr chan error
}

func (s *stubSource) Name() string { return s.name }
func (s *stubSource) Fetch(ctx context.Context) ([]changelog.Entry, error) {
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			if s.gotCtxErr != nil {
				s.gotCtxErr <- ctx.Err()
			}
			return nil, ctx.Err()
		}
	}
	return s.entries, s.err
}

func TestRegistry_ReturnsHighestPriorityNonEmpty(t *testing.T) {
	sources := []changelog.Source{
		&stubSource{name: "empty", entries: nil},
		&stubSource{name: "has_data", entries: []changelog.Entry{{Version: "1.0.0"}}},
		&stubSource{name: "also_data", entries: []changelog.Entry{{Version: "2.0.0"}}},
	}
	reg := changelog.NewRegistry(sources...)
	result := reg.Fetch(context.Background())

	if result.Source != "has_data" {
		t.Errorf("result.Source = %q, want has_data", result.Source)
	}
	if len(result.Entries) != 1 || result.Entries[0].Version != "1.0.0" {
		t.Errorf("unexpected entries: %+v", result.Entries)
	}
}

func TestRegistry_HigherPriorityWinsEvenIfSlower(t *testing.T) {
	sources := []changelog.Source{
		&stubSource{name: "slow_winner", entries: []changelog.Entry{{Version: "1.0.0"}}, delay: 50 * time.Millisecond},
		&stubSource{name: "fast_loser", entries: []changelog.Entry{{Version: "2.0.0"}}},
	}
	reg := changelog.NewRegistry(sources...)
	result := reg.Fetch(context.Background())

	if result.Source != "slow_winner" {
		t.Errorf("result.Source = %q, want slow_winner", result.Source)
	}
}

func TestRegistry_AllEmpty_ReturnsNone(t *testing.T) {
	sources := []changelog.Source{
		&stubSource{name: "a", entries: nil},
		&stubSource{name: "b", entries: nil},
	}
	reg := changelog.NewRegistry(sources...)
	result := reg.Fetch(context.Background())

	if result.Source != "none" {
		t.Errorf("result.Source = %q, want none", result.Source)
	}
	if len(result.Entries) != 0 {
		t.Errorf("expected empty entries, got %+v", result.Entries)
	}
}

func TestRegistry_ErrorSourceSkipped(t *testing.T) {
	sources := []changelog.Source{
		&stubSource{name: "erroring", err: errors.New("network failure")},
		&stubSource{name: "good", entries: []changelog.Entry{{Version: "1.0.0"}}},
	}
	reg := changelog.NewRegistry(sources...)
	result := reg.Fetch(context.Background())

	if result.Source != "good" {
		t.Errorf("result.Source = %q, want good", result.Source)
	}
}

func TestRegistry_NoSources_ReturnsNone(t *testing.T) {
	reg := changelog.NewRegistry()
	result := reg.Fetch(context.Background())
	if result.Source != "none" {
		t.Errorf("result.Source = %q, want none", result.Source)
	}
}

func TestRegistry_CancelsLosersOnWin(t *testing.T) {
	slowLoser := &stubSource{
		name:      "slow_loser",
		entries:   []changelog.Entry{{Version: "2.0.0"}},
		delay:     5 * time.Second,
		gotCtxErr: make(chan error, 1),
	}
	sources := []changelog.Source{
		&stubSource{name: "winner", entries: []changelog.Entry{{Version: "1.0.0"}}, delay: 10 * time.Millisecond},
		slowLoser,
	}
	reg := changelog.NewRegistry(sources...)

	start := time.Now()
	result := reg.Fetch(context.Background())
	elapsed := time.Since(start)

	if result.Source != "winner" {
		t.Errorf("result.Source = %q, want winner", result.Source)
	}
	if elapsed > time.Second {
		t.Errorf("fetch took %v, expected it not to wait for the 5s loser", elapsed)
	}

	select {
	case err := <-slowLoser.gotCtxErr:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("loser observed ctx error %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("slow loser was not cancelled after winner resolved")
	}
}

func TestRegistry_ReturnsEarlyWithoutWaitingForLosers(t *testing.T) {
	sources := []changelog.Source{
		&stubSource{name: "winner", entries: []changelog.Entry{{Version: "1.0.0"}}},
		&stubSource{name: "slow_a", entries: []changelog.Entry{{Version: "2.0.0"}}, delay: 5 * time.Second},
		&stubSource{name: "slow_b", entries: []changelog.Entry{{Version: "3.0.0"}}, delay: 5 * time.Second},
	}
	reg := changelog.NewRegistry(sources...)

	start := time.Now()
	result := reg.Fetch(context.Background())
	elapsed := time.Since(start)

	if result.Source != "winner" {
		t.Errorf("result.Source = %q, want winner", result.Source)
	}
	if elapsed > time.Second {
		t.Errorf("fetch took %v, expected early return well under 1s", elapsed)
	}
}

func TestRegistry_SlowHighPriorityStillWins_FastLoserNotReturned(t *testing.T) {
	sources := []changelog.Source{
		&stubSource{name: "slow_winner", entries: []changelog.Entry{{Version: "1.0.0"}}, delay: 100 * time.Millisecond},
		&stubSource{name: "fast_loser", entries: []changelog.Entry{{Version: "2.0.0"}}, gotCtxErr: make(chan error, 1)},
	}
	reg := changelog.NewRegistry(sources...)

	start := time.Now()
	result := reg.Fetch(context.Background())
	elapsed := time.Since(start)

	if result.Source != "slow_winner" {
		t.Errorf("result.Source = %q, want slow_winner", result.Source)
	}
	if elapsed < 90*time.Millisecond {
		t.Errorf("fetch took %v, expected it to wait for the slow priority-0 source (~100ms)", elapsed)
	}
}

func TestRegistry_RunsInParallel(t *testing.T) {
	sources := []changelog.Source{
		&stubSource{name: "a", entries: nil, delay: 100 * time.Millisecond},
		&stubSource{name: "b", entries: nil, delay: 100 * time.Millisecond},
		&stubSource{name: "c", entries: []changelog.Entry{{Version: "1.0.0"}}, delay: 100 * time.Millisecond},
	}
	reg := changelog.NewRegistry(sources...)
	start := time.Now()
	result := reg.Fetch(context.Background())
	elapsed := time.Since(start)

	if elapsed > 250*time.Millisecond {
		t.Errorf("fetch took %v, expected parallel execution (~100ms)", elapsed)
	}
	if result.Source != "c" {
		t.Errorf("result.Source = %q, want c", result.Source)
	}
}

// panickingSource stands in for a source whose parser hit a bug on a hostile
// file.
type panickingSource struct{ name string }

func (s *panickingSource) Name() string { return s.name }
func (s *panickingSource) Fetch(context.Context) ([]changelog.Entry, error) {
	var entries []changelog.Entry
	return entries[:1], nil // slice bounds out of range
}

// A source that panics is a failed source: the registry moves on to the next
// one instead of ending the process or waiting for an outcome that never
// arrives.
func TestRegistry_PanickingSourceIsSkipped(t *testing.T) {
	reg := changelog.NewRegistry(
		&panickingSource{name: "boom"},
		&stubSource{name: "has_data", entries: []changelog.Entry{{Version: "1.0.0"}}},
	)

	result := reg.Fetch(context.Background())

	if result.Source != "has_data" {
		t.Errorf("result.Source = %q, want has_data", result.Source)
	}
	if len(result.Entries) != 1 || result.Entries[0].Version != "1.0.0" {
		t.Errorf("unexpected entries: %+v", result.Entries)
	}
}

func TestRegistry_AllSourcesPanicking_ReturnsNone(t *testing.T) {
	reg := changelog.NewRegistry(&panickingSource{name: "a"}, &panickingSource{name: "b"})

	if got := reg.Fetch(context.Background()).Source; got != "none" {
		t.Errorf("result.Source = %q, want none", got)
	}
}

// ---- Incomplete results and staged fallbacks ----
// Source: the cache-refresh audit. A source that failed was treated like one
// that had nothing, so a rate-limited GitHub produced a "no changelog" answer
// that was cached for a week.

// countingSource counts how often Fetch ran.
type countingSource struct {
	stubSource
	calls atomic.Int32
}

func (s *countingSource) Fetch(ctx context.Context) ([]changelog.Entry, error) {
	s.calls.Add(1)
	return s.stubSource.Fetch(ctx)
}

func TestRegistry_Incomplete(t *testing.T) {
	boom := errors.New("github: rate limited")
	entries := []changelog.Entry{{Version: "1.0.0"}}

	tests := []struct {
		name           string
		sources        []changelog.Source
		cancelledCtx   bool
		wantSource     string
		wantIncomplete bool
	}{
		{
			name:       "winner with nothing failing",
			sources:    []changelog.Source{&stubSource{name: "releases", entries: entries}},
			wantSource: "releases",
		},
		{
			name: "lower source wins after the higher one failed",
			sources: []changelog.Source{
				&stubSource{name: "releases", err: boom},
				&stubSource{name: "file", entries: entries},
			},
			wantSource:     "file",
			wantIncomplete: true,
		},
		{
			name: "a source below the winner failing changes nothing",
			sources: []changelog.Source{
				&stubSource{name: "releases", entries: entries},
				&stubSource{name: "file", err: boom},
			},
			wantSource: "releases",
		},
		{
			name: "nothing found and nothing failed",
			sources: []changelog.Source{
				&stubSource{name: "releases"},
				&stubSource{name: "file"},
			},
			wantSource: "none",
		},
		{
			name: "nothing found and one source failed",
			sources: []changelog.Source{
				&stubSource{name: "releases"},
				&stubSource{name: "file", err: boom},
			},
			wantSource:     "none",
			wantIncomplete: true,
		},
		{
			name:           "nothing found because the caller gave up",
			sources:        []changelog.Source{&stubSource{name: "releases", delay: time.Minute}},
			cancelledCtx:   true,
			wantSource:     "none",
			wantIncomplete: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.cancelledCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			got := changelog.NewRegistry(tt.sources...).Fetch(ctx)
			if got.Source != tt.wantSource || got.Incomplete != tt.wantIncomplete {
				t.Errorf("Source=%q Incomplete=%v, want Source=%q Incomplete=%v", got.Source, got.Incomplete, tt.wantSource, tt.wantIncomplete)
			}
		})
	}
}

func TestRegistry_ThenRunsLaterStagesOnlyWhenEarlierOnesFoundNothing(t *testing.T) {
	entries := []changelog.Entry{{Version: "1.0.0"}}

	t.Run("earlier stage found entries", func(t *testing.T) {
		tags := &countingSource{stubSource: stubSource{name: "tags", entries: entries}}
		got := changelog.NewRegistry(&stubSource{name: "releases", entries: entries}).Then(tags).Fetch(context.Background())
		if got.Source != "releases" {
			t.Errorf("Source = %q, want releases", got.Source)
		}
		if tags.calls.Load() != 0 {
			t.Errorf("tags ran %d times, want 0: it costs a request per tag", tags.calls.Load())
		}
	})

	t.Run("earlier stage found nothing", func(t *testing.T) {
		tags := &countingSource{stubSource: stubSource{name: "tags", entries: entries}}
		got := changelog.NewRegistry(&stubSource{name: "releases"}, &stubSource{name: "file"}).Then(tags).Fetch(context.Background())
		if got.Source != "tags" || tags.calls.Load() != 1 {
			t.Errorf("Source = %q, tags ran %d times, want tags once", got.Source, tags.calls.Load())
		}
		if got.Incomplete {
			t.Error("Incomplete = true, but no source failed")
		}
	})

	t.Run("earlier stage failed", func(t *testing.T) {
		tags := &countingSource{stubSource: stubSource{name: "tags", entries: entries}}
		got := changelog.NewRegistry(&stubSource{name: "releases", err: errors.New("503")}).Then(tags).Fetch(context.Background())
		if got.Source != "tags" || !got.Incomplete {
			t.Errorf("Source = %q Incomplete = %v, want tags and incomplete: releases could have answered", got.Source, got.Incomplete)
		}
	})
}
