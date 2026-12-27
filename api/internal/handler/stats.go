package handler

import (
	"context"
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
	"github.com/pypx/api/internal/stats"
	"github.com/pypx/api/internal/textfmt"
)

const statsTTL = 24 * time.Hour

// DateRange represents the bounding dates of the filtered data.
type DateRange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// CombinedStats holds all download statistics for a package.
type CombinedStats struct {
	Package        string            `json:"package"`
	Period         string            `json:"period"`
	DateRange      *DateRange        `json:"date_range,omitempty"`
	Overall        []stats.DataPoint `json:"overall"`
	PythonVersions []stats.DataPoint `json:"python_versions"`
	Systems        []stats.DataPoint `json:"systems"`
}

// periodConfig holds the parameters for a given time period.
type periodConfig struct {
	days       int
	maxWeeks   int
	pythonTopN int
}

var periods = map[string]periodConfig{
	"4w": {days: 28, maxWeeks: 4, pythonTopN: 8},
	"3m": {days: 90, maxWeeks: 12, pythonTopN: 8},
	"6m": {days: 180, maxWeeks: 24, pythonTopN: 8},
}

func parsePeriod(s string) (string, periodConfig) {
	if cfg, ok := periods[s]; ok {
		return s, cfg
	}
	return "4w", periods["4w"]
}

// StatsHandler serves package download statistics requests.
type StatsHandler struct {
	stats *stats.Client
	cache cache.Cacher
}

// NewStatsHandler creates a new StatsHandler.
func NewStatsHandler(statsClient *stats.Client, c cache.Cacher) *StatsHandler {
	return &StatsHandler{stats: statsClient, cache: c}
}

// resolveStats obtains a CombinedStats for name. A stale answer is returned at
// once and rebuilt in the background; a miss is fetched once however many
// visitors ask for it. It returns the decoded CombinedStats, the encoded JSON
// (needed by Get to avoid a redundant re-encode) and whether the answer is fresh;
// ok is false if fetching failed.
func (h *StatsHandler) resolveStats(r *http.Request, name string) (combined CombinedStats, encoded []byte, fresh, ok bool) {
	period, cfg := parsePeriod(r.URL.Query().Get("period"))
	cacheKey := "stats:" + pypi.NormalizeName(name) + ":" + period

	combined, entry, err := cache.LoadJSON(r.Context(), h.cache, cacheKey, statsTTL, func(ctx context.Context) (CombinedStats, bool, error) {
		return h.fetchStats(ctx, name, period, cfg)
	})
	if err != nil {
		log.Printf("stats: load %q: %v", cacheKey, err)
		return CombinedStats{}, nil, false, false
	}
	return combined, entry.Data, entry.Fresh, true
}

// statsCacheControl lets a client keep a fresh answer for the full TTL and a
// stale or partial one for a minute, so an empty chart caused by one failed
// pypistats call is not kept for a day.
func statsCacheControl(fresh bool) string {
	if fresh {
		return "public, max-age=86400"
	}
	return "public, max-age=60"
}

// Get handles GET /api/packages/{name}/stats?period=4w.
func (h *StatsHandler) Get(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if !validateName(w, name) {
		return
	}
	_, encoded, fresh, ok := h.resolveStats(r, name)
	if !ok {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", statsCacheControl(fresh))
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

// GetText handles GET /api/packages/{name}/stats.txt?period=4w.
func (h *StatsHandler) GetText(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if !validateName(w, name) {
		return
	}
	combined, _, fresh, ok := h.resolveStats(r, name)
	if !ok {
		http.Error(w, "failed to fetch stats", http.StatusInternalServerError)
		return
	}

	input := textfmt.StatsInput{
		Package:        combined.Package,
		Period:         combined.Period,
		Overall:        toStatPoints(combined.Overall),
		PythonVersions: toStatPoints(combined.PythonVersions),
		Systems:        toStatPoints(combined.Systems),
	}
	if combined.DateRange != nil {
		input.DateFrom = combined.DateRange.From
		input.DateTo = combined.DateRange.To
	}

	body := textfmt.FormatStats(input)

	w.Header().Set("Cache-Control", statsCacheControl(fresh))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write([]byte(body)) //nolint:errcheck
}

// toStatPoints maps stats.DataPoint (Category label) to textfmt.StatPoint.
func toStatPoints(points []stats.DataPoint) []textfmt.StatPoint {
	if len(points) == 0 {
		return nil
	}
	out := make([]textfmt.StatPoint, len(points))
	for i, p := range points {
		out[i] = textfmt.StatPoint{Label: p.Category, Downloads: p.Downloads}
	}
	return out
}

// filterByDate removes data points whose date falls outside the window.
func filterByDate(data []stats.DataPoint, cutoff time.Time) []stats.DataPoint {
	filtered := make([]stats.DataPoint, 0, len(data))
	for _, d := range data {
		t, err := time.Parse("2006-01-02", d.Date)
		if err != nil {
			continue
		}
		if !t.Before(cutoff) {
			filtered = append(filtered, d)
		}
	}
	return filtered
}

// computeDateRange returns the min and max dates found in any of the provided
// data slices.
func computeDateRange(slices ...[]stats.DataPoint) *DateRange {
	var minDate, maxDate string
	for _, data := range slices {
		for _, d := range data {
			if d.Date == "" {
				continue
			}
			if minDate == "" || d.Date < minDate {
				minDate = d.Date
			}
			if maxDate == "" || d.Date > maxDate {
				maxDate = d.Date
			}
		}
	}
	if minDate == "" {
		return nil
	}
	return &DateRange{From: minDate, To: maxDate}
}

// aggregateByWeek groups daily data points into ISO-week buckets, keeping only
// the "without_mirrors" category and returning the last maxWeeks weeks.
func aggregateByWeek(data []stats.DataPoint, maxWeeks int) []stats.DataPoint {
	type weekKey struct {
		year int
		week int
	}

	totals := make(map[weekKey]int64)
	for _, d := range data {
		if d.Category != "without_mirrors" {
			continue
		}
		t, err := time.Parse("2006-01-02", d.Date)
		if err != nil {
			continue
		}
		y, w := t.ISOWeek()
		totals[weekKey{y, w}] += d.Downloads
	}

	keys := make([]weekKey, 0, len(totals))
	for k := range totals {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].year != keys[j].year {
			return keys[i].year < keys[j].year
		}
		return keys[i].week < keys[j].week
	})

	if len(keys) > maxWeeks {
		keys = keys[len(keys)-maxWeeks:]
	}

	result := make([]stats.DataPoint, 0, len(keys))
	for _, k := range keys {
		label := time.Date(k.year, 1, 1, 0, 0, 0, 0, time.UTC).
			AddDate(0, 0, (k.week-1)*7).Format("Jan 02")
		result = append(result, stats.DataPoint{
			Category:  label,
			Downloads: totals[k],
		})
	}
	return result
}

// aggregateByCategory sums downloads per unique category, sorts descending by
// downloads, and returns the top N entries.
func aggregateByCategory(data []stats.DataPoint, topN int) []stats.DataPoint {
	totals := make(map[string]int64)
	for _, d := range data {
		if d.Category == "null" || d.Category == "" {
			continue
		}
		totals[d.Category] += d.Downloads
	}

	result := make([]stats.DataPoint, 0, len(totals))
	for cat, dl := range totals {
		result = append(result, stats.DataPoint{Category: cat, Downloads: dl})
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Downloads > result[j].Downloads
	})

	if topN > 0 && len(result) > topN {
		result = result[:topN]
	}
	return result
}

// fetchStats fetches all stat types from pypistats.org, filters by period and
// aggregates them. partial is true when any call failed (pypistats answers 429
// past 60 requests a minute) or nothing came back: a chart drawn from what was
// left would look final, and an empty one is the usual sign of an upstream
// error.
func (h *StatsHandler) fetchStats(ctx context.Context, name, period string, cfg periodConfig) (combined CombinedStats, partial bool, err error) {
	lower := pypi.NormalizeName(name)
	cutoff := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -cfg.days)

	var rawOverall, rawPython, rawSystem []stats.DataPoint

	if resp, err := h.stats.FetchOverall(ctx, lower); err != nil {
		log.Printf("stats: FetchOverall(%q) error: %v", name, err)
		partial = true
	} else {
		rawOverall = resp.Data
	}
	if resp, err := h.stats.FetchPythonVersions(ctx, lower); err != nil {
		log.Printf("stats: FetchPythonVersions(%q) error: %v", name, err)
		partial = true
	} else {
		rawPython = resp.Data
	}
	if resp, err := h.stats.FetchSystem(ctx, lower); err != nil {
		log.Printf("stats: FetchSystem(%q) error: %v", name, err)
		partial = true
	} else {
		rawSystem = resp.Data
	}

	// Filter by date window before aggregating.
	filteredOverall := filterByDate(rawOverall, cutoff)
	filteredPython := filterByDate(rawPython, cutoff)
	filteredSystem := filterByDate(rawSystem, cutoff)

	overall := aggregateByWeek(filteredOverall, cfg.maxWeeks)
	pythonVersions := aggregateByCategory(filteredPython, cfg.pythonTopN)
	systems := aggregateByCategory(filteredSystem, 0)

	combined = CombinedStats{
		Package:        name,
		Period:         period,
		DateRange:      computeDateRange(filteredOverall, filteredPython, filteredSystem),
		Overall:        overall,
		PythonVersions: pythonVersions,
		Systems:        systems,
	}
	if len(overall) == 0 && len(pythonVersions) == 0 && len(systems) == 0 {
		partial = true
	}
	return combined, partial, nil
}
