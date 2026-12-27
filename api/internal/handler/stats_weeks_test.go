package handler_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/handler"
	"github.com/pypx/api/internal/stats"
)

// serveRequestsStats serves testdata/pypistats-requests.json: pypistats.org's
// real daily answers for requests from 2026-10-26 through Saturday 2026-12-26,
// the day the data was saved. The week of Monday 2026-12-21 is unfinished.
func serveRequestsStats(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	raw, err := os.ReadFile("testdata/pypistats-requests.json")
	if err != nil {
		t.Fatal(err)
	}
	var byKind map[string]json.RawMessage
	if err := json.Unmarshal(raw, &byKind); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		for kind, body := range byKind {
			if strings.HasSuffix(r.URL.Path, "/"+kind) {
				w.Write(body) //nolint:errcheck
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newStatsRouter(t *testing.T, upstream *httptest.Server) *chi.Mux {
	t.Helper()
	c, err := cache.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	h := handler.NewStatsHandler(stats.NewClient(stats.WithBaseURL(upstream.URL)), c)
	r := chi.NewRouter()
	r.Get("/api/packages/{name}/stats", h.Get)
	r.Get("/api/packages/{name}/stats.txt", h.GetText)
	return r
}

func serveStats(r http.Handler, path string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
	return rr
}

// PYPX-18 audit, P12: the Stats tab ended on the unfinished week of Dec 21
// (296M against about 350M for a full week) and labelled the weeks three days
// after their Mondays ("Dec 24" for the week starting Monday Dec 21). The
// expected totals are the sums of the saved daily rows per Monday-to-Sunday
// week, worked out outside the handler.
func TestStats_ChartsCompleteWeeksLabelledByMonday(t *testing.T) {
	var calls atomic.Int32
	r := newStatsRouter(t, serveRequestsStats(t, &calls))

	rr := serveStats(r, "/api/packages/requests/stats?period=4w")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	var got handler.CombinedStats
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}

	want := []stats.DataPoint{
		{Category: "Nov 23", Downloads: 329655064},
		{Category: "Nov 30", Downloads: 355232693},
		{Category: "Dec 07", Downloads: 351720952},
		{Category: "Dec 14", Downloads: 350404892},
	}
	if len(got.Overall) != len(want) {
		t.Fatalf("overall = %+v, want %+v", got.Overall, want)
	}
	for i := range want {
		if got.Overall[i] != want[i] {
			t.Errorf("overall[%d] = %+v, want %+v", i, got.Overall[i], want[i])
		}
	}
	if got.DateRange == nil || got.DateRange.From != "2026-11-23" || got.DateRange.To != "2026-12-20" {
		t.Errorf("date_range = %+v, want 2026-11-23 to 2026-12-20, the span of the four weeks", got.DateRange)
	}
	// The breakdowns cover the same days as the chart.
	if len(got.PythonVersions) == 0 || got.PythonVersions[0] != (stats.DataPoint{Category: "3.12", Downloads: 512321257}) {
		t.Errorf("python_versions[0] = %+v, want 3.12 with 512321257", got.PythonVersions)
	}
	if len(got.Systems) == 0 || got.Systems[0] != (stats.DataPoint{Category: "Linux", Downloads: 1325947353}) {
		t.Errorf("systems[0] = %+v, want Linux with 1325947353", got.Systems)
	}
	if cc := rr.Header().Get("Cache-Control"); cc != "public, max-age=86400" {
		t.Errorf("Cache-Control = %q, want a day for a complete answer", cc)
	}
}

// PYPX-18 audit, P12: when pypistats.org rate-limited or failed, the handler
// answered 200 with empty charts and told browsers to keep them for a day.
func TestStats_UpstreamFailureIsUnavailableAndNotKept(t *testing.T) {
	var calls atomic.Int32
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer down.Close()
	r := newStatsRouter(t, down)

	for _, path := range []string{"/api/packages/requests/stats", "/api/packages/requests/stats.txt"} {
		before := calls.Load()
		rr := serveStats(r, path)
		if rr.Code != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502", path, rr.Code)
		}
		if cc := rr.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", path, cc)
		}
		if calls.Load() == before {
			t.Errorf("%s: answered without asking pypistats again, so the failure was kept", path)
		}
	}
}

// A package pypistats has not processed yet answers 404 on every call. That is
// no data, not an outage, and is rechecked after a minute rather than a day.
func TestStats_UnknownToPypistatsIsEmptyNotUnavailable(t *testing.T) {
	none := httptest.NewServer(http.NotFoundHandler())
	defer none.Close()
	r := newStatsRouter(t, none)

	rr := serveStats(r, "/api/packages/brand-new-package/stats")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if cc := rr.Header().Get("Cache-Control"); cc != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", cc)
	}
	var got handler.CombinedStats
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Overall) != 0 || got.DateRange != nil {
		t.Errorf("got %+v, want no weeks and no date range", got)
	}
}

// One breakdown failing must not be stored for the day or kept by browsers for
// longer than a minute.
func TestStats_PartialFailureIsNotKept(t *testing.T) {
	var calls atomic.Int32
	good := serveRequestsStats(t, &calls)
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/system") {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		good.Config.Handler.ServeHTTP(w, r)
	}))
	defer flaky.Close()
	r := newStatsRouter(t, flaky)

	first := serveStats(r, "/api/packages/requests/stats")
	if first.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 with the data that did arrive", first.Code)
	}
	if cc := first.Header().Get("Cache-Control"); cc != "public, max-age=60" {
		t.Errorf("Cache-Control = %q, want public, max-age=60", cc)
	}
	before := calls.Load()
	serveStats(r, "/api/packages/requests/stats")
	if calls.Load() == before {
		t.Error("second request was served from cache although the first was incomplete")
	}
}

func TestStats_RejectsInvalidNameBeforeCallingPypistats(t *testing.T) {
	var calls atomic.Int32
	r := newStatsRouter(t, serveRequestsStats(t, &calls))

	for _, path := range []string{"/api/packages/not..a..name/stats", "/api/packages/not..a..name/stats.txt"} {
		if rr := serveStats(r, path); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, rr.Code)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("pypistats was called %d times for an invalid name", n)
	}
}
