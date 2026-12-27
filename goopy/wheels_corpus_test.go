//go:build unix

package goopy

// Real-wheel corpus. Set GOOPY_WHEELS to a directory of downloaded wheels named
// as pip names them (numpy-2.5.5-cp313-...whl). Each is served from a local server
// shaped like PyPI, with Range support, and read through wheel.Source as in
// production. Everything here skips when GOOPY_WHEELS is unset, so CI needs no
// network and no wheels.
//
//	GOOPY_WHEELS=$DIR go test -run '^$' -bench Corpus -benchmem -cpu 2 .
//	GOOPY_WHEELS=$DIR GOOPY_WHEELS_DIGESTS=$FILE go test -run TestCorpusOutput .
//	GOOPY_WHEELS=$DIR GOOPY_WHEEL_ONE=django go test -c -o corpus.test . &&
//	  /usr/bin/time -l ./corpus.test -test.run TestCorpusOnce -test.v
//
// TestCorpusOutput writes one digest per wheel to GOOPY_WHEELS_DIGESTS when that
// file does not exist, and compares against it when it does. Record digests before
// a change that must not alter extraction output, then rerun after it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pypx/goopy/model"
	"github.com/pypx/goopy/wheel"
)

type corpusWheel struct {
	name, version, file string
	size                int64
}

// corpusServer serves PyPI's JSON API and the wheel files, and counts what goes out.
type corpusServer struct {
	*httptest.Server
	wheels   []corpusWheel
	requests atomic.Int64
	bytes    atomic.Int64
}

func newCorpusServer(tb testing.TB) *corpusServer {
	tb.Helper()
	dir := os.Getenv("GOOPY_WHEELS")
	if dir == "" {
		tb.Skip("GOOPY_WHEELS is not set")
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.whl"))
	if err != nil || len(paths) == 0 {
		tb.Fatalf("no wheels in %s: %v", dir, err)
	}
	cs := &corpusServer{}
	byFile := map[string]string{}
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			tb.Fatal(err)
		}
		base := filepath.Base(p)
		parts := strings.SplitN(base, "-", 3)
		cs.wheels = append(cs.wheels, corpusWheel{name: parts[0], version: parts[1], file: base, size: st.Size()})
		byFile[base] = p
	}
	sort.Slice(cs.wheels, func(i, j int) bool { return cs.wheels[i].name < cs.wheels[j].name })

	mux := http.NewServeMux()
	mux.HandleFunc("/files/{file}", func(w http.ResponseWriter, r *http.Request) {
		path, ok := byFile[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		// Serve from the file, so the server's copy of a wheel is not part of the
		// process's resident memory.
		f, err := os.Open(path)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer f.Close()
		cs.requests.Add(1)
		http.ServeContent(&countingWriter{ResponseWriter: w, n: &cs.bytes}, r, "", time.Time{}, f)
	})
	mux.HandleFunc("/pypi/{name}/{rest...}", func(w http.ResponseWriter, r *http.Request) {
		name := strings.ToLower(r.PathValue("name"))
		for _, cw := range cs.wheels {
			if strings.ToLower(cw.name) != name {
				continue
			}
			cs.requests.Add(1)
			fmt.Fprintf(w, `{"info":{"version":%q},"urls":[{"filename":%q,"url":%q,"size":%d,"packagetype":"bdist_wheel"}]}`,
				cw.version, cw.file, "http://"+r.Host+"/files/"+cw.file, cw.size)
			return
		}
		http.NotFound(w, r)
	})
	cs.Server = httptest.NewServer(mux)
	tb.Cleanup(cs.Close)
	return cs
}

type countingWriter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(int64(n))
	return n, err
}

func (cs *corpusServer) source() *wheel.Source {
	return &wheel.Source{
		HTTPClient:   cs.Client(),
		MaxSize:      wheel.DefaultMaxSize,
		MaxRangeSize: wheel.DefaultMaxRangeSize,
		BaseURL:      cs.URL,
	}
}

// sourceWith is source with a handoff between the weighing and the fetch that
// follows it, which the docs handler runs for every cold extraction.
func (cs *corpusServer) sourceWith(h *wheel.Handoff) *wheel.Source {
	src := cs.source()
	src.Handoff = h
	return src
}

func (cs *corpusServer) reset() (requests, bytes int64) {
	return cs.requests.Swap(0), cs.bytes.Swap(0)
}

// extractCorpusWheel runs what the docs handler runs: Fetch, then extraction with
// the type flattener that ExtractDocsFromPyPI uses.
func extractCorpusWheel(ctx context.Context, cs *corpusServer, cw corpusWheel) (*model.Package, error) {
	return extractWheel(ctx, cs.source(), cw.name, cw.version, newTypeFlattener().module)
}

// cpuTime is the process's CPU time. A shared machine makes wall time noisy, and
// CPU time, which includes GC workers and the local server, is not.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// report adds the per-operation request, transfer and CPU figures to a benchmark.
func report(b *testing.B, cs *corpusServer, cpuStart time.Duration) {
	b.Helper()
	cpu := cpuTime() - cpuStart
	reqs, bytes := cs.reset()
	b.ReportMetric(float64(cpu.Milliseconds())/float64(b.N), "cpu-ms/op")
	b.ReportMetric(float64(reqs)/float64(b.N), "requests/op")
	b.ReportMetric(float64(bytes)/float64(b.N)/(1<<20), "MiB-sent/op")
}

func forEachWheel(b *testing.B, fn func(b *testing.B, cs *corpusServer, cw corpusWheel)) {
	cs := newCorpusServer(b)
	for _, cw := range cs.wheels {
		b.Run(cw.name, func(b *testing.B) { fn(b, cs, cw) })
	}
}

// BenchmarkCorpusExtract is a cold extraction: weigh-free fetch plus parse.
func BenchmarkCorpusExtract(b *testing.B) {
	forEachWheel(b, func(b *testing.B, cs *corpusServer, cw corpusWheel) {
		ctx := context.Background()
		cs.reset()
		b.ReportAllocs()
		cpu := cpuTime()
		for b.Loop() {
			if _, err := extractCorpusWheel(ctx, cs, cw); err != nil {
				b.Fatal(err)
			}
		}
		report(b, cs, cpu)
	})
}

// BenchmarkCorpusFetch is the network and unzip half of a cold extraction.
func BenchmarkCorpusFetch(b *testing.B) {
	forEachWheel(b, func(b *testing.B, cs *corpusServer, cw corpusWheel) {
		ctx := context.Background()
		src := cs.source()
		cs.reset()
		b.ReportAllocs()
		cpu := cpuTime()
		for b.Loop() {
			if _, err := src.Fetch(ctx, cw.name, cw.version); err != nil {
				b.Fatal(err)
			}
		}
		report(b, cs, cpu)
	})
}

// BenchmarkCorpusParse is the parse and extract half, on sources already fetched.
func BenchmarkCorpusParse(b *testing.B) {
	forEachWheel(b, func(b *testing.B, cs *corpusServer, cw corpusWheel) {
		ctx := context.Background()
		contents, err := cs.source().Fetch(ctx, cw.name, cw.version)
		if err != nil {
			b.Fatal(err)
		}
		cs.reset()
		b.ReportAllocs()
		cpu := cpuTime()
		for b.Loop() {
			// extractPackage clears each source once it is parsed, so give it a
			// copy of the map.
			files := make(map[string][]byte, len(contents.Files))
			for k, v := range contents.Files {
				files[k] = v
			}
			extractPackage(ctx, cw.name, files, contents.TopLevelPkgs, newTypeFlattener().module)
		}
		report(b, cs, cpu)
	})
}

// BenchmarkCorpusWeigh is the admission read: release metadata plus the zip directory.
// BenchmarkCorpusAdmitExtract is the docs handler's cold path: weigh a release to
// admit it, then fetch and extract it. "handoff" passes what the weighing read to the
// fetch; "separate" reads it again.
func BenchmarkCorpusAdmitExtract(b *testing.B) {
	for _, mode := range []string{"separate", "handoff"} {
		b.Run(mode, func(b *testing.B) {
			forEachWheel(b, func(b *testing.B, cs *corpusServer, cw corpusWheel) {
				ctx := context.Background()
				var h *wheel.Handoff
				if mode == "handoff" {
					h = wheel.NewHandoff()
				}
				cs.reset()
				b.ReportAllocs()
				cpu := cpuTime()
				for b.Loop() {
					if _, err := cs.sourceWith(h).Weigh(ctx, cw.name, cw.version); err != nil {
						b.Fatal(err)
					}
					if _, err := extractWheel(ctx, cs.sourceWith(h), cw.name, cw.version, newTypeFlattener().module); err != nil {
						b.Fatal(err)
					}
				}
				report(b, cs, cpu)
			})
		})
	}
}

func BenchmarkCorpusWeigh(b *testing.B) {
	forEachWheel(b, func(b *testing.B, cs *corpusServer, cw corpusWheel) {
		ctx := context.Background()
		src := cs.source()
		cs.reset()
		b.ReportAllocs()
		cpu := cpuTime()
		for b.Loop() {
			if _, err := src.Weigh(ctx, cw.name, cw.version); err != nil {
				b.Fatal(err)
			}
		}
		report(b, cs, cpu)
	})
}

// digestOf hashes every field reachable from v, including the fields JSON leaves
// out (the API reads some of them), except the run's Stats, which describe the
// run and not its output. Maps are visited in
// key order and shared pointers by first visit, so equal values give equal digests.
func digestOf(v any) string {
	h := sha256.New()
	d := &dumper{h: h, seen: map[uintptr]int{}}
	d.dump(reflect.ValueOf(v))
	return hex.EncodeToString(h.Sum(nil))
}

type dumper struct {
	h    hash.Hash
	seen map[uintptr]int
}

func (d *dumper) w(format string, args ...any) { fmt.Fprintf(d.h, format, args...) }

func (d *dumper) dump(v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			d.w("nil;")
			return
		}
		if n, ok := d.seen[v.Pointer()]; ok {
			d.w("ref%d;", n)
			return
		}
		d.seen[v.Pointer()] = len(d.seen)
		d.dump(v.Elem())
	case reflect.Interface:
		if v.IsNil() {
			d.w("nil;")
			return
		}
		d.w("%s:", v.Elem().Type())
		d.dump(v.Elem())
	case reflect.Struct:
		d.w("{")
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if f.Name == "Stats" {
				continue
			}
			d.w("%s=", f.Name)
			d.dump(v.Field(i))
		}
		d.w("}")
	case reflect.Slice, reflect.Array:
		d.w("[%d:", v.Len())
		for i := range v.Len() {
			d.dump(v.Index(i))
		}
		d.w("]")
	case reflect.Map:
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		d.w("<%d:", len(keys))
		for _, k := range keys {
			d.dump(k)
			d.dump(v.MapIndex(k))
		}
		d.w(">")
	case reflect.String:
		d.w("%q;", v.String())
	case reflect.Bool:
		d.w("%t;", v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		d.w("%d;", v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		d.w("%d;", v.Uint())
	case reflect.Float32, reflect.Float64:
		d.w("%g;", v.Float())
	default:
		panic("digestOf: unsupported kind " + v.Kind().String())
	}
}

// TestCorpusOutput guards extraction output across a change that must not alter it:
// the digest of each wheel's extracted package must match the recorded one.
func TestCorpusOutput(t *testing.T) {
	cs := newCorpusServer(t)
	path := os.Getenv("GOOPY_WHEELS_DIGESTS")
	if path == "" {
		t.Skip("GOOPY_WHEELS_DIGESTS is not set")
	}
	got := map[string]string{}
	for _, cw := range cs.wheels {
		res, err := extractCorpusWheel(context.Background(), cs, cw)
		if err != nil {
			t.Fatalf("%s: %v", cw.name, err)
		}
		got[cw.name] = digestOf(res)
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		var sb strings.Builder
		for _, cw := range cs.wheels {
			fmt.Fprintf(&sb, "%s %s\n", cw.name, got[cw.name])
		}
		if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("recorded digests of %d wheels in %s", len(got), path)
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		name, sum, _ := strings.Cut(line, " ")
		want[name] = sum
	}
	for _, cw := range cs.wheels {
		if got[cw.name] != want[cw.name] {
			t.Errorf("%s: extraction output changed: digest %s, recorded %s", cw.name, got[cw.name], want[cw.name])
		}
	}
}

// TestCorpusOnce runs one extraction of the wheel GOOPY_WHEEL_ONE and prints its
// time and peak live heap, for use under /usr/bin/time -l (maximum resident set
// size). It is a measuring tool, not a check.
func TestCorpusOnce(t *testing.T) {
	cs := newCorpusServer(t)
	name := os.Getenv("GOOPY_WHEEL_ONE")
	if name == "" {
		t.Skip("GOOPY_WHEEL_ONE is not set")
	}
	var cw corpusWheel
	for _, w := range cs.wheels {
		if w.name == name {
			cw = w
		}
	}
	if cw.name == "" {
		t.Fatalf("no wheel named %s", name)
	}

	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > peak.Load() {
				peak.Store(m.HeapAlloc)
			}
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	start := time.Now()
	res, err := extractCorpusWheel(context.Background(), cs, cw)
	took := time.Since(start)
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	reqs, bytes := cs.reset()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	t.Logf("%s: %v, peak heap %.1f MiB, allocated %.1f MiB, %d GC cycles, %d requests, %.2f MiB sent, files %d, parse errors %d, digest %s",
		cw.name, took.Round(time.Millisecond), float64(peak.Load())/(1<<20), float64(m.TotalAlloc)/(1<<20),
		m.NumGC, reqs, float64(bytes)/(1<<20), res.Stats.Files, res.Stats.Errors, digestOf(res)[:12])
}
