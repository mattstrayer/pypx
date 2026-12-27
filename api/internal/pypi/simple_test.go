package pypi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// serveSimple answers /simple/{name}/ from the recorded v1 JSON index files in
// testdata, and records the Accept header it was asked with.
func serveSimple(t *testing.T) (*Client, *string, *string) {
	t.Helper()
	var accept, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept = r.Header.Get("Accept")
		path = r.URL.Path
		rest, ok := strings.CutPrefix(r.URL.Path, "/simple/")
		name, ok2 := strings.CutSuffix(rest, "/")
		if !ok || !ok2 {
			http.NotFound(w, r)
			return
		}
		body, err := os.ReadFile(filepath.Join("testdata", "simple-"+name+".json"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", simpleJSONAccept)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return NewClient(WithBaseURL(srv.URL)), &accept, &path
}

// PYPX-18 audit, P12: PEP 792 status is only in the Simple API. Recorded
// indexes: typed-ast is archived, livetech-utils is quarantined (its JSON API
// page is 404) and requests is active.
func TestFetchProjectStatus(t *testing.T) {
	client, accept, path := serveSimple(t)

	tests := []struct {
		name string
		want string
	}{
		{"typed-ast", StatusArchived},
		{"livetech-utils", StatusQuarantined},
		{"requests", StatusActive},
		{"Typed_AST", StatusArchived},
	}
	for _, tt := range tests {
		got, err := client.FetchProjectStatus(context.Background(), tt.name)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got.Status != tt.want {
			t.Errorf("%s: status = %q, want %q", tt.name, got.Status, tt.want)
		}
	}
	// The last request was for Typed_AST; PyPI's index lives at the PEP 503 name.
	if *path != "/simple/typed-ast/" {
		t.Errorf("path = %q, want the normalized /simple/typed-ast/", *path)
	}
	if *accept != "application/vnd.pypi.simple.v1+json" {
		t.Errorf("Accept = %q, want the PEP 691 JSON type", *accept)
	}
}

func TestFetchProjectStatus_UnknownProjectIsNotFound(t *testing.T) {
	client, _, _ := serveSimple(t)
	_, err := client.FetchProjectStatus(context.Background(), "no-such-project-here")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}
