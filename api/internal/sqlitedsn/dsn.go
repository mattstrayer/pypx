// Package sqlitedsn builds DSNs for the modernc.org/sqlite driver.
package sqlitedsn

import "strings"

// WithConnectionPragmas sets busy_timeout and synchronous on every pooled
// connection. It leaves the file's journal mode alone. A path that is already
// a file: URI is returned unchanged.
func WithConnectionPragmas(path string) string {
	if strings.HasPrefix(path, "file:") {
		return path
	}
	return path + "?_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
}

// File returns the DSN that opens the database at path with busy_timeout, WAL
// and synchronous=NORMAL applied to every pooled connection. A path that is
// already a file: URI is returned unchanged.
func File(path string) string {
	dsn := WithConnectionPragmas(path)
	if dsn == path {
		return path
	}
	return dsn + "&_pragma=journal_mode(WAL)"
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
