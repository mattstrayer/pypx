package main

import (
	"context"
	"database/sql"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/pypx/goopy"
)

// A release must prepare the same database files the API will use before
// Compose starts its health window (the v1.5.4 rollback): migrate both, and
// delete the docs rows of older extractor versions that the server would
// otherwise purge while its readiness check needs the cache.
func TestPrepareDatabasesMigratesAndPurgesLegacyFilesAndExits(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "pypx-api")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	open := func(path string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	seed := func(path string, statements ...string) {
		t.Helper()
		db := open(path)
		for _, query := range statements {
			if _, err := db.Exec(query); err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}

	path := filepath.Join(dir, "pypx.db")
	staleDocs := fmt.Sprintf("docs:v%d:requests:2.32.3", goopy.ExtractorVersion-1)
	currentDocs := fmt.Sprintf("docs:v%d:requests:2.32.3", goopy.ExtractorVersion)
	seed(path,
		`CREATE TABLE cache (key TEXT PRIMARY KEY, value BLOB NOT NULL, created_at INTEGER NOT NULL)`,
		fmt.Sprintf(`INSERT INTO cache VALUES ('%s', '{}', 1798000000), ('%s', '{}', 1798000000)`, staleDocs, currentDocs),
	)
	seed(path+"-search",
		`CREATE TABLE packages_meta (name TEXT PRIMARY KEY, summary TEXT, downloads INTEGER)`,
		`INSERT INTO packages_meta VALUES ('requests', 'Python HTTP for Humans.', 1475670244)`,
		`CREATE VIRTUAL TABLE packages_fts USING fts5(name, summary, downloads UNINDEXED, tokenize='porter unicode61')`,
		`INSERT INTO packages_fts SELECT name, summary, downloads FROM packages_meta`,
	)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "prepare-databases")
	cmd.Env = []string{"SQLITE_PATH=" + path, "API_PORT=0"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prepare-databases: %v\n%s", err, out)
	}

	c := open(path)
	defer func() { _ = c.Close() }()
	var cacheColumns int
	if err := c.QueryRow(`SELECT count(*) FROM pragma_table_info('cache') WHERE name = 'accessed_at'`).Scan(&cacheColumns); err != nil || cacheColumns != 1 {
		t.Errorf("cache migration: got %d access timestamp columns, err %v", cacheColumns, err)
	}
	var docsKeys []string
	rows, err := c.Query(`SELECT key FROM cache WHERE key LIKE 'docs:%' ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		docsKeys = append(docsKeys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	if len(docsKeys) != 1 || docsKeys[0] != currentDocs {
		t.Errorf("docs rows after preparation: got %q, want only %q", docsKeys, currentDocs)
	}

	idx := open(path + "-search")
	defer func() { _ = idx.Close() }()
	var name string
	if err := idx.QueryRow(`SELECT name FROM popular_fts WHERE popular_fts MATCH 'requ*'`).Scan(&name); err != nil || name != "requests" {
		t.Errorf("converted search for requ*: got %q, err %v; want requests", name, err)
	}
}
