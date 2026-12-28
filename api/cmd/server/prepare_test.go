package main

import (
	"context"
	"database/sql"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A release must prepare the same database files the API will use before
// Compose starts its health window (the v1.5.4 rollback).
func TestPrepareDatabasesMigratesLegacyFilesAndExits(t *testing.T) {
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
	seed(path, `CREATE TABLE cache (key TEXT PRIMARY KEY, value BLOB NOT NULL, created_at INTEGER NOT NULL)`)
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

	idx := open(path + "-search")
	defer func() { _ = idx.Close() }()
	var name string
	if err := idx.QueryRow(`SELECT name FROM popular_fts WHERE popular_fts MATCH 'requ*'`).Scan(&name); err != nil || name != "requests" {
		t.Errorf("converted search for requ*: got %q, err %v; want requests", name, err)
	}
}
