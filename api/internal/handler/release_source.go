package handler

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/enrichment"
	"github.com/pypx/api/internal/pypi"
)

type ReleaseSource string

const (
	ReleasesJSON    ReleaseSource = "json"
	ReleasesCompare ReleaseSource = "compare"
	ReleasesSimple  ReleaseSource = "simple"
)

// ParseReleaseSource keeps the JSON default until the rollout has been verified.
func ParseReleaseSource(value string) (ReleaseSource, error) {
	switch value {
	case "", string(ReleasesJSON):
		return ReleasesJSON, nil
	case string(ReleasesCompare), string(ReleasesSimple):
		return ReleaseSource(value), nil
	default:
		return "", fmt.Errorf("release source must be json, compare or simple, got %q", value)
	}
}

// The optional second fetch must leave room for a cold JSON fetch (15 s) and
// enrichment inside the package handler's 20 s budget.
const simpleReleaseTimeout = 4 * time.Second

type releaseReader struct {
	client *pypi.Client
	cache  cache.Cacher
	source ReleaseSource
}

func (r releaseReader) read(ctx context.Context, name string, legacy map[string][]pypi.ReleaseFile, opts ...cache.LoadOption) (map[string][]pypi.ReleaseFile, bool) {
	if r.source != ReleasesSimple && r.source != ReleasesCompare {
		return legacy, true
	}
	name = pypi.NormalizeName(name)

	var index *pypi.SimpleIndex
	var fresh bool
	var err error
	if r.cache == nil {
		// Docs extraction runs in an isolated process without a database.
		ctx, cancel := context.WithTimeout(ctx, simpleReleaseTimeout)
		defer cancel()
		index, err = r.client.FetchSimple(ctx, name)
		fresh = err == nil
	} else {
		var entry cache.Entry
		index, entry, err = loadSimple(ctx, r.cache, r.client, name, append(slices.Clip(opts), cache.Timeout(simpleReleaseTimeout))...)
		fresh = entry.Fresh
	}

	var releases map[string][]pypi.ReleaseFile
	if err == nil {
		releases, err = simpleReleases(name, index, legacy)
	}
	if err != nil {
		log.Printf("releases: simple index for %q: %v", name, err)
		fresh = false
	}

	if r.source == ReleasesCompare {
		if fresh {
			if detail := releaseDifference(legacy, releases); detail != "" {
				log.Printf("releases: simple and JSON differ for %q: %s", name, detail)
			}
		}
		return legacy, true
	}
	if err != nil {
		return legacy, false
	}

	// PyPI does not order files the same way on the two endpoints. Keep the
	// previous order when available so timestamps, yanking reasons and first
	// wheel choices stay stable. File membership and metadata are from Simple.
	for v, files := range releases {
		old := legacy[v]
		if len(files) < 2 || len(old) == 0 {
			continue
		}
		ranks := make(map[string]int, len(old))
		for i, f := range old {
			ranks[f.Filename] = i - len(old)
		}
		slices.SortStableFunc(files, func(a, b pypi.ReleaseFile) int {
			return ranks[a.Filename] - ranks[b.Filename]
		})
	}
	return releases, fresh
}

// The index is cached as PyPI sent it, shared with project status and file
// links, so its files are placed in releases on each read.
func simpleReleases(name string, index *pypi.SimpleIndex, legacy map[string][]pypi.ReleaseFile) (map[string][]pypi.ReleaseFile, error) {
	// Without the PEP 700 versions list, fileless releases and the versions
	// that filenames spell differently cannot be placed.
	if index == nil || index.Versions == nil || index.Files == nil {
		return nil, fmt.Errorf("index has no PEP 700 versions or files list")
	}
	releases, overrides, err := enrichment.SimpleToReleases(name, index, legacy)
	if overrides != 0 {
		log.Printf("releases: %q kept the JSON release or type for %d files whose filename disagrees", name, overrides)
	}
	return releases, err
}

// Compare by filename, not by index order. The JSON API's empty release rows
// are not published files, and its old Python labels can differ from wheel tags.
func releaseDifference(legacy, simple map[string][]pypi.ReleaseFile) string {
	for v, old := range legacy {
		if len(old) != 0 && len(simple[v]) != len(old) {
			return fmt.Sprintf("file count for %q: JSON %d, Simple %d", v, len(old), len(simple[v]))
		}
	}
	for v, files := range simple {
		old, ok := legacy[v]
		if !ok || len(old) != len(files) {
			return fmt.Sprintf("release or file count for %q: JSON %d, Simple %d", v, len(old), len(files))
		}
		byName := make(map[string]pypi.ReleaseFile, len(old))
		for _, f := range old {
			byName[f.Filename] = f
		}
		for _, f := range files {
			prev, ok := byName[f.Filename]
			switch {
			case !ok:
				return fmt.Sprintf("file %q is missing in JSON release %q", f.Filename, v)
			case f.Size != prev.Size || f.UploadTime != prev.UploadTime || f.PackageType != prev.PackageType ||
				f.Yanked != prev.Yanked || strings.TrimSpace(f.YankedReason) != strings.TrimSpace(prev.YankedReason):
				return fmt.Sprintf("size, upload time, distribution type or yanking differs for %q in %q", f.Filename, v)
			}
		}
	}
	return ""
}
