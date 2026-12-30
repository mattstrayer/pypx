package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/pypi"
)

const simpleTTL = time.Hour

// ReleaseFileLinks lists the links PyPI publishes for a distribution, not a verification result.
type ReleaseFileLinks struct {
	Filename      string `json:"filename"`
	MetadataURL   string `json:"metadata_url,omitempty"`
	ProvenanceURL string `json:"provenance_url,omitempty"`
}

func loadSimple(ctx context.Context, c cache.Cacher, client *pypi.Client, name string, opts ...cache.LoadOption) (*pypi.SimpleIndex, cache.Entry, error) {
	return cache.LoadJSON(ctx, c, "simple:"+pypi.NormalizeName(name), simpleTTL, func(ctx context.Context) (*pypi.SimpleIndex, bool, error) {
		index, err := client.FetchSimple(ctx, name)
		return index, false, err
	}, opts...)
}

// GetReleaseFileLinks enriches the version page without making its file list wait for the Simple API.
func (h *PackageHandler) GetReleaseFileLinks(w http.ResponseWriter, r *http.Request) {
	name, ok := packageName(w, r)
	if !ok {
		return
	}
	version := chi.URLParam(r, "version")
	if pypi.ValidateVersion(version) != nil {
		http.Error(w, "invalid version", http.StatusBadRequest)
		return
	}

	pkg, err := h.fetchPackage(r.Context(), name)
	if errors.Is(err, pypi.ErrNotFound) {
		http.Error(w, "package not found", http.StatusNotFound)
		return
	}
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "failed to fetch package", http.StatusBadGateway)
		return
	}
	if len(pkg.Releases[version]) == 0 {
		http.Error(w, "version not found", http.StatusNotFound)
		return
	}

	index, entry, err := loadSimple(r.Context(), h.cache, h.pypiClient, name)
	if err != nil || index == nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "failed to fetch PyPI file links", http.StatusBadGateway)
		return
	}

	byFilename := make(map[string]pypi.SimpleFile, len(index.Files))
	for _, file := range index.Files {
		byFilename[file.Filename] = file
	}
	links := make([]ReleaseFileLinks, 0)
	for _, release := range pkg.Releases[version] {
		file, ok := byFilename[release.Filename]
		if !ok {
			continue
		}
		link := publishedFileLinks(file)
		if link.MetadataURL != "" || link.ProvenanceURL != "" {
			links = append(links, link)
		}
	}
	encoded, err := json.Marshal(links)
	if err != nil {
		http.Error(w, "failed to encode response", http.StatusInternalServerError)
		return
	}
	if entry.Fresh {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=60")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(encoded) //nolint:errcheck
}

func publishedFileLinks(file pypi.SimpleFile) ReleaseFileLinks {
	links := ReleaseFileLinks{Filename: file.Filename}
	if u := pypiLink(file.Provenance, "pypi.org"); u != nil {
		links.ProvenanceURL = u.String()
	}

	metadata := file.CoreMetadata
	if len(metadata) == 0 {
		metadata = file.DistInfoMetadata
	}
	// PEP 658 appends the suffix to the distribution's path, not its query or hash fragment.
	if len(metadata) > 0 && (metadata[0] == '{' || string(metadata) == "true") {
		if u := pypiLink(file.URL, "files.pythonhosted.org"); u != nil {
			u.Path += ".metadata"
			if u.RawPath != "" {
				u.RawPath += ".metadata"
			}
			u.Fragment, u.RawFragment = "", ""
			links.MetadataURL = u.String()
		}
	}
	return links
}

func pypiLink(raw, host string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != host || u.User != nil || u.Path == "" {
		return nil
	}
	return u
}
