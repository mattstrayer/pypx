package enrichment

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pypx/api/internal/pypi"
)

// SimpleToReleases groups PEP 700 files under the versions PyPI lists. The index
// does not say which release a file was uploaded to or what kind of distribution
// it is, so both come from the filename. While the JSON API still sends releases,
// legacy is that history: a file it lists keeps the release, distribution type
// and Python label PyPI recorded at upload, because some old uploads disagree with
// their filename (PyMuPDF 1.14.21 wheels filed under 1.14.20, a .src.rpm recorded
// as bdist_egg). The count reports the files where that record replaced what the
// filename says, or named a file the filename rules cannot read.
func SimpleToReleases(name string, index *pypi.SimpleIndex, legacy map[string][]pypi.ReleaseFile) (map[string][]pypi.ReleaseFile, int, error) {
	releases := make(map[string][]pypi.ReleaseFile, len(index.Versions))
	for _, v := range index.Versions {
		releases[v] = nil
	}
	type recorded struct {
		version string
		file    pypi.ReleaseFile
	}
	known := make(map[string]recorded)
	for version, files := range legacy {
		for _, file := range files {
			known[file.Filename] = recorded{version, file}
		}
	}
	var sortedVersions []string
	var overrides int
	seen := make(map[string]bool, len(index.Files))
	for _, f := range index.Files {
		v, kind, python := distributionParts(name, f.Filename)
		if _, listed := releases[v]; v != "" && !listed {
			// An equivalent spelling of a listed version (3.1.0.rc1 for 3.1.0rc1)
			// stands for it only when no other listed spelling is equivalent.
			if sortedVersions == nil {
				sortedVersions = slices.Clone(index.Versions)
				slices.SortFunc(sortedVersions, Compare)
			}
			i, ok := slices.BinarySearchFunc(sortedVersions, v, Compare)
			if ok && (i+1 == len(sortedVersions) || Compare(sortedVersions[i+1], v) != 0) {
				v = sortedVersions[i]
			} else {
				v = ""
			}
		}
		if rec, ok := known[f.Filename]; ok {
			if _, listed := releases[rec.version]; listed {
				if v != rec.version || kind != rec.file.PackageType {
					overrides++
				}
				v, kind, python = rec.version, rec.file.PackageType, rec.file.PythonVer
			}
		}
		if v == "" {
			return nil, 0, fmt.Errorf("no unique index version for %q", f.Filename)
		}
		if seen[f.Filename] || f.Size == nil || *f.Size < 0 || f.URL == "" {
			return nil, 0, fmt.Errorf("invalid or duplicate file %q", f.Filename)
		}
		seen[f.Filename] = true
		if f.UploadTime != "" {
			if _, err := time.Parse(time.RFC3339Nano, f.UploadTime); err != nil {
				return nil, 0, fmt.Errorf("invalid upload time for %q: %w", f.Filename, err)
			}
		}
		rf := pypi.ReleaseFile{
			Filename: f.Filename, URL: f.URL, Size: *f.Size, PackageType: kind, PythonVer: python,
			RequiresPy: f.RequiresPy, UploadTime: f.UploadTime, Yanked: f.Yanked.Yanked, YankedReason: f.Yanked.Reason,
		}
		rf.Digests.SHA256 = f.Hashes["sha256"]
		releases[v] = append(releases[v], rf)
	}
	for _, files := range releases {
		// Consumers use the first file for the version date and the first wheel
		// for module format. Keep a deterministic order without the JSON index.
		slices.SortFunc(files, func(a, b pypi.ReleaseFile) int {
			if aWheel, bWheel := a.PackageType == "bdist_wheel", b.PackageType == "bdist_wheel"; aWheel != bWheel {
				if aWheel {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Filename, b.Filename)
		})
	}
	return releases, overrides, nil
}

func distributionParts(name, filename string) (version, kind, python string) {
	// PyPI limits filenames to 255 characters. Bound prefix matching on
	// malformed data before scanning any of the separators.
	if len(filename) > 255 {
		return "", "", ""
	}
	// Before wheel and sdist names were standardized, the distribution name
	// could contain literal hyphens (typed-ast-0.5.tar.gz).
	var rest string
	for i, c := range filename {
		if c == '-' && pypi.NormalizeName(filename[:i]) == name {
			rest = filename[i+1:]
			break
		}
	}
	if rest == "" {
		return "", "", ""
	}
	switch {
	case strings.HasSuffix(rest, ".whl"):
		parts := strings.Split(strings.TrimSuffix(rest, ".whl"), "-")
		if len(parts) == 4 || len(parts) == 5 { // optional build tag
			return parts[0], "bdist_wheel", parts[len(parts)-3]
		}
	case strings.HasSuffix(rest, ".egg"):
		v, tag, ok := strings.Cut(strings.TrimSuffix(rest, ".egg"), "-py")
		if ok {
			py, _, _ := strings.Cut(tag, "-")
			return v, "bdist_egg", py
		}
	case strings.HasSuffix(rest, ".exe"), strings.HasSuffix(rest, ".msi"):
		ext := rest[len(rest)-4:]
		v, platform, ok := strings.Cut(rest[:len(rest)-4], ".win")
		if ok {
			_, py, _ := strings.Cut(platform, "-py")
			if ext == ".msi" {
				return v, "bdist_msi", py
			}
			return v, "bdist_wininst", py
		}
	default:
		for _, ext := range []string{".tar.gz", ".zip", ".tar.bz2", ".tar.xz", ".tar.Z", ".tar", ".tgz"} {
			if v, ok := strings.CutSuffix(rest, ext); ok {
				return v, "sdist", "source"
			}
		}
	}
	return "", "", ""
}
