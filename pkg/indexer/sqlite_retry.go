package indexer

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

var lastIndexedAtRetryMaxAttempts = 5

var lastIndexedAtRetryInitialBackoff = 10 * time.Millisecond

var writeLastIndexedAt = func(db *sql.DB, indexedAt time.Time) error {
	_, err := db.Exec(
		`INSERT INTO meta (key, value) VALUES ('last_indexed_at', ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		indexedAt.UTC().Format(time.RFC3339),
	)
	return err
}

func updateLastIndexedAt(db *sql.DB, indexedAt time.Time) error {
	return retrySQLiteBusy(func() error { return writeLastIndexedAt(db, indexedAt) })
}

func retrySQLiteBusy(run func() error) error {
	backoff := lastIndexedAtRetryInitialBackoff

	for attempt := 1; attempt <= lastIndexedAtRetryMaxAttempts; attempt++ {
		err := run()
		if err == nil {
			return nil
		}
		if !isRetryableSQLiteBusy(err) || attempt == lastIndexedAtRetryMaxAttempts {
			return err
		}
		time.Sleep(backoff)
		backoff *= 2
	}

	return nil
}

// EnableWAL switches db to WAL mode, which allows concurrent readers even when
// a writer is active.
//
// On a new database this upgrades a read lock to a write lock. If another
// process is doing the same, SQLite reports SQLITE_BUSY at once, whatever the
// busy_timeout, so wait here for as long as busy_timeout would.
func EnableWAL(db *sql.DB) error {
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		_, err := db.Exec(`PRAGMA journal_mode = WAL`)
		if err == nil {
			return nil
		}
		if !isRetryableSQLiteBusy(err) || time.Now().After(deadline) {
			return fmt.Errorf("cannot set WAL mode: %w", err)
		}
	}
}

func isRetryableSQLiteBusy(err error) bool {
	var sqliteErr interface{ Code() int }
	if !errors.As(err, &sqliteErr) {
		return false
	}

	return sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY
}
