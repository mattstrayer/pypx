// Package sqlitedsn builds DSNs for the modernc.org/sqlite driver.
package sqlitedsn

import "strings"

// pragmas are set through the DSN because SQLite pragmas such as busy_timeout
// and synchronous belong to one connection, and database/sql opens, closes and
// recycles connections on its own. A PRAGMA run with db.Exec reaches only the
// pooled connection that happened to serve it; every other connection then runs
// with a zero busy timeout and answers a concurrent write with SQLITE_BUSY.
const pragmas = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"

// File returns the DSN that opens the database at path with busy_timeout, WAL
// and synchronous=NORMAL applied to every pooled connection. A path that is
// already a file: URI is returned unchanged.
func File(path string) string {
	if strings.HasPrefix(path, "file:") {
		return path
	}
	return path + "?" + pragmas
}

// WriteTx is File for a database whose transactions all write: each begins with
// BEGIN IMMEDIATE and takes the write lock up front, where the busy timeout
// applies. A deferred transaction that reads before it writes is refused at once
// with SQLITE_BUSY when another connection committed in between, because
// waiting could deadlock, and the busy timeout is never consulted.
func WriteTx(path string) string {
	dsn := File(path)
	if dsn == path {
		return path
	}
	return dsn + "&_txlock=immediate"
}
