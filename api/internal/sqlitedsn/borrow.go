package sqlitedsn

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"time"
)

// BorrowBusyTimeout sets the busy timeout of one pooled connection to d and
// returns the function that puts back the value it had. The timeout belongs to
// the connection, and database/sql keeps a connection after Close, so a
// timeout left on it would be the next caller's: a 30 second sweep timeout
// would hold every later request on that connection for 30 seconds.
//
// The caller defers restore after it defers conn.Close, so that restore runs
// first. When the value cannot be put back, restore discards the connection
// from the pool instead of returning it.
func BorrowBusyTimeout(ctx context.Context, conn *sql.Conn, d time.Duration) (restore func(), err error) {
	var prior int64
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&prior); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA busy_timeout=%d`, d.Milliseconds())); err != nil {
		discard(conn)
		return nil, err
	}
	return func() {
		// The caller's context may be cancelled by now, which must not leave
		// the borrowed timeout on the connection.
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf(`PRAGMA busy_timeout=%d`, prior)); err != nil {
			discard(conn)
		}
	}, nil
}

// discard makes database/sql close the connection instead of pooling it: a
// driver error of ErrBadConn from Raw is the documented way to do that.
func discard(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}
