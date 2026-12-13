package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"

	"github.com/mattn/go-sqlite3"
)

// connector opens SQLite connections through a driver whose ConnectHook applies the PRAGMAs, so every
// pooled connection gets them, including ones database/sql reopens later.
type connector struct {
	drv *sqlite3.SQLiteDriver
	dsn string
}

func (c connector) Connect(context.Context) (driver.Conn, error) { return c.drv.Open(c.dsn) }
func (c connector) Driver() driver.Driver                        { return c.drv }

func fileDSN(path string, query url.Values) string {
	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(), RawQuery: query.Encode()}
	return u.String()
}

// commonPragmas are set on every connection (Master Plan 3.3 and C9).
func commonPragmas(o Options, cacheKiB int64) []string {
	temp := "FILE"
	if o.TempStoreMemory {
		temp = "MEMORY"
	}
	return []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA foreign_keys = ON",
		"PRAGMA temp_store = " + temp,
		fmt.Sprintf("PRAGMA cache_size = -%d", cacheKiB),
		fmt.Sprintf("PRAGMA mmap_size = %d", o.MmapSizeBytes),
	}
}

func hookFor(pragmas []string) func(*sqlite3.SQLiteConn) error {
	return func(c *sqlite3.SQLiteConn) error {
		for _, p := range pragmas {
			if _, err := c.Exec(p, nil); err != nil {
				return fmt.Errorf("store: %s: %w", p, err)
			}
		}
		return nil
	}
}

// openWriterDB returns the single-connection pool of the writer.
func openWriterDB(o Options) *sql.DB {
	pragmas := append([]string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA wal_autocheckpoint = 1000",
	}, commonPragmas(o, o.writerCacheKiB())...)
	q := url.Values{"mode": {"rwc"}, "_txlock": {"immediate"}}
	db := sql.OpenDB(connector{drv: &sqlite3.SQLiteDriver{ConnectHook: hookFor(pragmas)}, dsn: fileDSN(o.Path, q)})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	return db
}

// openReaderDB returns the read-only pool (mode=ro and query_only).
func openReaderDB(o Options) *sql.DB {
	pragmas := append(commonPragmas(o, o.readerCacheKiB()), "PRAGMA query_only = 1")
	q := url.Values{"mode": {"ro"}}
	db := sql.OpenDB(connector{drv: &sqlite3.SQLiteDriver{ConnectHook: hookFor(pragmas)}, dsn: fileDSN(o.Path, q)})
	db.SetMaxOpenConns(o.Readers)
	db.SetMaxIdleConns(o.Readers)
	db.SetConnMaxLifetime(0)
	return db
}
