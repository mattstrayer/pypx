package goopy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pypx/goopy/model"
)

// extractionDigests holds, for each ExtractorVersion, the SHA-256 of the corpus's
// extraction output. The API caches docs for good under a key with the version,
// so output that changes while the version stays the same leaves visitors with
// stale docs for every package already cached. Add the new version's line when
// you bump it, and never edit an older one.
var extractionDigests = map[int]string{
	5: "db495119dd1619d6a363ca1b21152b3cb2bc6b5d3b82899e439abb8abcf47415",
	6: "db495119dd1619d6a363ca1b21152b3cb2bc6b5d3b82899e439abb8abcf47415",
}

const extractionCorpus = "internal/testdata/extraction"

// corpusJSON extracts the corpus the way the API does and returns the JSON of
// the model. Timing is zeroed because it differs on every run.
func corpusJSON(t *testing.T) []byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(extractionCorpus, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(extractionCorpus, path)
		files[filepath.ToSlash(rel)] = src
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	pkg := ExtractPackage(t.Context(), "glib", files, []string{"glib", "_gcore"})
	pkg.Stats = model.Stats{}
	out, err := json.MarshalIndent(pkg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Source: pypx audit. Nothing enforced the rule in goopy.go that extraction
// changes bump ExtractorVersion, so a forgotten bump would have hidden every
// docs fix from packages already cached.
func TestExtractionOutputMatchesExtractorVersion(t *testing.T) {
	out := corpusJSON(t)
	if again := corpusJSON(t); string(again) != string(out) {
		t.Fatal("extraction output differs between two runs on the same corpus, so it cannot be compared")
	}
	if dump := os.Getenv("GOOPY_DUMP_EXTRACTION"); dump != "" {
		if err := os.WriteFile(dump, out, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256(out)
	got := hex.EncodeToString(sum[:])

	want, recorded := extractionDigests[ExtractorVersion]
	if recorded && got == want {
		return
	}
	var b strings.Builder
	if recorded {
		b.WriteString("extraction output changed but ExtractorVersion is still the same. ")
	} else {
		b.WriteString("ExtractorVersion has no recorded digest. ")
	}
	b.WriteString("Cached docs are keyed by the version, so raise ExtractorVersion in goopy.go and add its line to extractionDigests:\n")
	b.WriteString("\t" + got + "\n")
	b.WriteString("Set GOOPY_DUMP_EXTRACTION=<file> to write the output and diff it against the previous run.")
	t.Fatal(b.String())
}
