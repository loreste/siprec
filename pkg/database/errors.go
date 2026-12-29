package database

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// IsTransient reports whether a failed write may succeed if retried
// unchanged: connection problems, timeouts, server shutdown or overload, and
// serialization failures. SQL errors such as constraint violations or bad
// data are permanent; retrying them would block the write queue forever.
func IsTransient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) ||
		errors.Is(err, ErrNotFound) || errors.Is(err, ErrCallErased) {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if len(pgErr.Code) < 2 {
			return false
		}
		switch pgErr.Code[:2] {
		case "08", // connection exception
			"40", // transaction rollback (serialization failure, deadlock)
			"53", // insufficient resources (too many connections, disk full)
			"57", // operator intervention (admin shutdown, statement timeout)
			"58": // system error (I/O)
			return true
		}
		return false
	}
	// No server-side SQL error: network failure, dial/TLS error, per-attempt
	// deadline, or a closed connection.
	return true
}
