package handler

import (
	"context"
	"errors"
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
// ok is false when there is no answer, which is when every pypistats call failed
// and nothing is cached.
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
// stale or partial one for a minute, so a chart missing a breakdown, or a
// package pypistats has not processed yet, is not kept for a day.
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
		statsUnavailable(w)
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
		statsUnavailable(w)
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

// statsUnavailable answers a request that has no download statistics to give.
// The status is 502 so the page can say the numbers are unavailable instead of
// drawing empty charts, and no-store keeps a browser or edge cache from
// holding on to the failure.
func statsUnavailable(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "download statistics are unavailable", http.StatusBadGateway)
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

const dateLayout = "2006-01-02"

// completeWeeks returns the Mondays of the last maxWeeks ISO weeks that the
// data covers from Monday through Sunday, oldest first. The week holding the
// newest date is left out unless that date is its Sunday: pypistats data runs
// up to a day behind, so the current week is almost always unfinished and
// would show as a sharp drop. dates are every date seen in any series.
func completeWeeks(dates []time.Time, maxWeeks int) []time.Time {
	if len(dates) == 0 || maxWeeks < 1 {
		return nil
	}
	minDate, maxDate := dates[0], dates[0]
	for _, d := range dates[1:] {
		if d.Before(minDate) {
			minDate = d
		}
		if d.After(maxDate) {
			maxDate = d
		}
	}

	lastSunday := maxDate
	if maxDate.Weekday() != time.Sunday {
		lastSunday = mondayOf(maxDate).AddDate(0, 0, -1)
	}
	lastMonday := lastSunday.AddDate(0, 0, -6)
	firstMonday := mondayOf(minDate)
	if lastMonday.Before(firstMonday) {
		return nil
	}
	if earliest := lastMonday.AddDate(0, 0, -7*(maxWeeks-1)); earliest.After(firstMonday) {
		firstMonday = earliest
	}

	var weeks []time.Time
	for m := firstMonday; !m.After(lastMonday); m = m.AddDate(0, 0, 7) {
		weeks = append(weeks, m)
	}
	return weeks
}

// mondayOf returns the Monday of the ISO week containing t.
func mondayOf(t time.Time) time.Time {
	offset := (int(t.Weekday()) + 6) % 7 // Monday is 0
	return t.AddDate(0, 0, -offset)
}

// parseDates returns the parseable dates of the data points.
func parseDates(slices ...[]stats.DataPoint) []time.Time {
	var out []time.Time
	for _, data := range slices {
		for _, d := range data {
			if t, err := time.Parse(dateLayout, d.Date); err == nil {
				out = append(out, t)
			}
		}
	}
	return out
}

// filterToWeeks keeps the data points dated within the weeks, which are
// consecutive Mondays.
func filterToWeeks(data []stats.DataPoint, weeks []time.Time) []stats.DataPoint {
	if len(weeks) == 0 {
		return nil
	}
	start := weeks[0]
	end := weeks[len(weeks)-1].AddDate(0, 0, 7) // exclusive
	filtered := make([]stats.DataPoint, 0, len(data))
	for _, d := range data {
		t, err := time.Parse(dateLayout, d.Date)
		if err != nil {
			continue
		}
		if !t.Before(start) && t.Before(end) {
			filtered = append(filtered, d)
		}
	}
	return filtered
}

// weekRange returns the first Monday through last Sunday of the weeks.
func weekRange(weeks []time.Time) *DateRange {
	if len(weeks) == 0 {
		return nil
	}
	return &DateRange{
		From: weeks[0].Format(dateLayout),
		To:   weeks[len(weeks)-1].AddDate(0, 0, 6).Format(dateLayout),
	}
}

// aggregateByWeek sums the "without_mirrors" downloads of each week in weeks
// (Mondays, oldest first), labelling each bucket with its Monday.
func aggregateByWeek(data []stats.DataPoint, weeks []time.Time) []stats.DataPoint {
	totals := make(map[string]int64, len(weeks))
	for _, d := range data {
		if d.Category != "without_mirrors" {
			continue
		}
		t, err := time.Parse(dateLayout, d.Date)
		if err != nil {
			continue
		}
		totals[mondayOf(t).Format(dateLayout)] += d.Downloads
	}

	result := make([]stats.DataPoint, 0, len(weeks))
	for _, monday := range weeks {
		result = append(result, stats.DataPoint{
			Category:  monday.Format("Jan 02"),
			Downloads: totals[monday.Format(dateLayout)],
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

// errStatsUnavailable is the failure of a build for which every pypistats call
// failed, so nothing was learned about the package.
var errStatsUnavailable = errors.New("every pypistats call failed")

// fetchStats fetches all stat types from pypistats.org, keeps the last complete
// weeks the period asks for and aggregates them. partial is true when some
// calls failed or pypistats has no complete week yet: a chart drawn from what
// was left would look final, so the answer is served but not stored. A 404 is
// no data rather than a failure, which is how pypistats answers a package it
// has not processed yet.
func (h *StatsHandler) fetchStats(ctx context.Context, name, period string, cfg periodConfig) (combined CombinedStats, partial bool, err error) {
	lower := pypi.NormalizeName(name)

	var rawOverall, rawPython, rawSystem []stats.DataPoint
	failed := 0
	note := func(label string, err error) {
		if errors.Is(err, stats.ErrNotFound) {
			return
		}
		failed++
		log.Printf("stats: %s(%q) error: %v", label, name, err)
	}

	if resp, err := h.stats.FetchOverall(ctx, lower); err != nil {
		note("FetchOverall", err)
	} else {
		rawOverall = resp.Data
	}
	if resp, err := h.stats.FetchPythonVersions(ctx, lower); err != nil {
		note("FetchPythonVersions", err)
	} else {
		rawPython = resp.Data
	}
	if resp, err := h.stats.FetchSystem(ctx, lower); err != nil {
		note("FetchSystem", err)
	} else {
		rawSystem = resp.Data
	}
	if failed == 3 {
		return CombinedStats{}, false, errStatsUnavailable
	}

	weeks := completeWeeks(parseDates(rawOverall, rawPython, rawSystem), cfg.maxWeeks)
	combined = CombinedStats{
		Package:        name,
		Period:         period,
		DateRange:      weekRange(weeks),
		Overall:        aggregateByWeek(filterToWeeks(rawOverall, weeks), weeks),
		PythonVersions: aggregateByCategory(filterToWeeks(rawPython, weeks), cfg.pythonTopN),
		Systems:        aggregateByCategory(filterToWeeks(rawSystem, weeks), 0),
	}
	return combined, failed > 0 || len(weeks) == 0, nil
}
