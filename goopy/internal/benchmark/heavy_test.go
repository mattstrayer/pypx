package benchmark

import (
	"context"
	"runtime/debug"
	"runtime/metrics"
	"testing"
	"time"

	"github.com/pypx/goopy"
)

// heavyWheels are the packages that size goopy's memory limits: the docs route
// runs ExtractDocsFromPyPI on them with GOMEMLIMIT=300MiB in a 512M container
// (deploy/docker-compose.prod.yml, goopy/flatten.go). Versions are pinned so a
// change in the numbers comes from goopy, not from a new release.
var heavyWheels = []benchPkg{
	{"pulumi-aws", "7.58.0"},
	{"transformers", "5.27.1"},
	{"sympy", "1.14.0"},
	{"scipy", "1.18.1"},
}

// BenchmarkExtractDocsHeavyWheels downloads each heavy wheel from PyPI and
// extracts it the way the docs route does, reporting the most memory the Go
// runtime held meanwhile next to the usual time and allocation figures.
//
// Run: cd goopy && GOMEMLIMIT=300MiB go test -run '^$' -bench HeavyWheels \
// -benchtime 1x -benchmem -timeout 25m ./internal/benchmark/
// It needs network access to PyPI, and the scheduled workflow
// .github/workflows/goopy-memory.yml runs it weekly.
func BenchmarkExtractDocsHeavyWheels(b *testing.B) {
	if testing.Short() {
		b.Skip("downloads wheels from PyPI")
	}
	for _, pkg := range heavyWheels {
		b.Run(pkg.Name, func(b *testing.B) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()

			// What the docs route weighs before it extracts, so the benchmark
			// shows how far that estimate sits from the memory used.
			weighed, err := goopy.WeighFromPyPI(ctx, pkg.Name, pkg.Version)
			if err != nil {
				b.Fatalf("weigh %s %s: %v", pkg.Name, pkg.Version, err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				// The previous run's garbage would count toward this run's peak.
				debug.FreeOSMemory()
				sampler := startPeakSampler()
				b.StartTimer()

				extracted, err := goopy.ExtractDocsFromPyPI(ctx, pkg.Name, pkg.Version)

				b.StopTimer()
				held, live := sampler.finish()
				if err != nil {
					b.Fatalf("extract %s %s: %v", pkg.Name, pkg.Version, err)
				}
				var symbols int
				for _, mod := range extracted.Modules {
					symbols += len(mod.Functions) + len(mod.Classes)
				}
				if symbols == 0 {
					b.Fatalf("extract %s %s found no functions or classes", pkg.Name, pkg.Version)
				}
				b.ReportMetric(float64(held), "peak-held-B")
				b.ReportMetric(float64(live), "peak-live-B")
				b.ReportMetric(float64(weighed), "weighed-B")
				b.ReportMetric(float64(symbols), "symbols")
				b.StartTimer()
			}
		})
	}
}

// peakSampler records the most memory the Go runtime held while it ran. held is
// the quantity GOMEMLIMIT limits (memory mapped by the runtime less what it
// returned to the OS), so it is the figure to compare with the container limit.
// live is the largest heap that survived a collection.
type peakSampler struct {
	stop       chan struct{}
	done       chan struct{}
	held, live uint64
}

func startPeakSampler() *peakSampler {
	s := &peakSampler{stop: make(chan struct{}), done: make(chan struct{})}
	samples := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
		{Name: "/gc/heap/live:bytes"},
	}
	read := func() {
		metrics.Read(samples)
		s.held = max(s.held, samples[0].Value.Uint64()-samples[1].Value.Uint64())
		s.live = max(s.live, samples[2].Value.Uint64())
	}
	go func() {
		defer close(s.done)
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			read()
			select {
			case <-s.stop:
				read()
				return
			case <-tick.C:
			}
		}
	}()
	return s
}

func (s *peakSampler) finish() (held, live uint64) {
	close(s.stop)
	<-s.done
	return s.held, s.live
}
