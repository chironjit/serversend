// Package database owns local profile and queue persistence. Credentials and
// vault keys belong in the operating system credential store, never these tables.
package database

import (
	"context"
	"database/sql"
	_ "embed"
	"path/filepath"

	"github.com/chironjit/serversend/shared/sqlite"
)

const Filename = "desktop.sqlite"

//go:embed schema.sql
var initialSchema string

//go:embed queue.sql
var queueSchema string

//go:embed vault.sql
var vaultSchema string

var migrations = []sqlite.Migration{{Version: 1, SQL: initialSchema}, {Version: 2, SQL: queueSchema}, {Version: 3, SQL: vaultSchema}}

// Open requires an existing private application directory. Windows callers must
// provision a user-only ACL. Startup does not create directories or repair access.
func Open(ctx context.Context, dir string) (*sql.DB, error) {
	// The queue commits several times per transferred file. After a power
	// loss the last few transfers are repeated rather than every commit flushed.
	db, err := sqlite.OpenPrivateFast(ctx, filepath.Join(dir, Filename))
	if err != nil {
		return nil, err
	}
	if err := incrementalVacuum(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := sqlite.Migrate(ctx, db, migrations); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// incrementalVacuum lets a new database return freed pages in small steps.
// Opening in WAL mode has already written the header, so the mode needs a
// VACUUM, which is instant while empty. The queue converts older databases
// itself once that is worthwhile.
func incrementalVacuum(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx) // the mode applies to the connection that vacuums
	if err != nil {
		return err
	}
	defer conn.Close()
	var tables int
	if err = conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&tables); err != nil || tables > 0 {
		return err
	}
	if _, err = conn.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL`); err == nil {
		_, err = conn.ExecContext(ctx, `VACUUM`)
	}
	return err
}
