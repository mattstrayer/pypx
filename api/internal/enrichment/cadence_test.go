package enrichment_test

import (
	"testing"
	"time"

	"github.com/pypx/api/internal/enrichment"
	"github.com/pypx/api/internal/pypi"
)

func TestComputeReleaseCadence(t *testing.T) {
	now := time.Now()
	releases := map[string][]pypi.ReleaseFile{
		"1.0.0": {{UploadTime: now.AddDate(-2, 6, 0).UTC().Format(time.RFC3339), PackageType: "bdist_wheel"}},
		"1.1.0": {{UploadTime: now.AddDate(-1, -9, 0).UTC().Format(time.RFC3339), PackageType: "bdist_wheel"}},
		"2.0.0": {{UploadTime: now.AddDate(0, -6, 0).UTC().Format(time.RFC3339), PackageType: "bdist_wheel"}},
		"2.1.0": {{UploadTime: now.AddDate(0, -1, 0).UTC().Format(time.RFC3339), PackageType: "bdist_wheel"}},
	}

	cadence := enrichment.ComputeReleaseCadence(releases)

	if cadence.LastReleasedAt == "" {
		t.Error("LastReleasedAt should not be empty")
	}
	// 2.0.0 (6 months ago) and 2.1.0 (1 month ago) are within 12 months
	if cadence.ReleasesLast12Mo < 2 {
		t.Errorf("ReleasesLast12Mo = %d, want >= 2", cadence.ReleasesLast12Mo)
	}
	if cadence.AvgDaysBetweenReleases <= 0 {
		t.Errorf("AvgDaysBetweenReleases = %f, want > 0", cadence.AvgDaysBetweenReleases)
	}
	if len(cadence.QuarterlyCounts) == 0 {
		t.Error("QuarterlyCounts should not be empty")
	}
}

func TestComputeReleaseCadenceEmpty(t *testing.T) {
	cadence := enrichment.ComputeReleaseCadence(map[string][]pypi.ReleaseFile{})
	if cadence.LastReleasedAt != "" {
		t.Errorf("expected empty LastReleasedAt for empty releases, got %q", cadence.LastReleasedAt)
	}
	if cadence.AvgDaysBetweenReleases != 0 {
		t.Errorf("expected 0 avg days for empty releases, got %f", cadence.AvgDaysBetweenReleases)
	}
}

func TestComputeReleaseCadenceSingleRelease(t *testing.T) {
	releases := map[string][]pypi.ReleaseFile{
		"1.0.0": {{UploadTime: "2025-01-01T10:00:00Z", PackageType: "bdist_wheel"}},
	}
	cadence := enrichment.ComputeReleaseCadence(releases)
	if cadence.AvgDaysBetweenReleases != 0 {
		t.Errorf("single release: avg days should be 0, got %f", cadence.AvgDaysBetweenReleases)
	}
}

// PYPX-18 audit, P12: requests 2.32.0 and 2.32.1 were yanked, and their upload
// dates still counted as releases and as the last release.
func TestComputeReleaseCadenceSkipsYankedReleases(t *testing.T) {
	yanked := func(at string) []pypi.ReleaseFile {
		return []pypi.ReleaseFile{{UploadTime: at, Yanked: true, YankedReason: "broken"}, {UploadTime: at, Yanked: true}}
	}
	releases := map[string][]pypi.ReleaseFile{
		"2.31.0": {{UploadTime: "2023-05-22T15:12:42.313790Z"}},
		"2.32.0": yanked("2024-05-20T16:08:19.530618Z"),
		"2.32.1": yanked("2024-05-20T22:08:45.850542Z"),
	}
	cadence := enrichment.ComputeReleaseCadence(releases)
	if cadence.LastReleasedAt != "2023-05-22T15:12:42Z" {
		t.Errorf("LastReleasedAt = %q, want the last release that is not yanked", cadence.LastReleasedAt)
	}
	if cadence.AvgDaysBetweenReleases != 0 {
		t.Errorf("AvgDaysBetweenReleases = %v, want 0 with a single release", cadence.AvgDaysBetweenReleases)
	}

	// A release with one yanked file and one live file is still a release.
	releases["2.31.1"] = []pypi.ReleaseFile{{UploadTime: "2023-06-01T00:00:00Z", Yanked: true}, {UploadTime: "2023-06-01T00:00:01Z"}}
	if got := enrichment.ComputeReleaseCadence(releases).LastReleasedAt; got != "2023-06-01T00:00:00Z" {
		t.Errorf("partly yanked release dropped: LastReleasedAt = %q", got)
	}
}
