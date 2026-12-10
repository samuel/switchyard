package jobdb

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

// migrations[i] moves the schema from version i to i+1. Append to change the schema;
// never edit an entry that has shipped.
var migrations = []string{
	`CREATE TABLE meta (key TEXT PRIMARY KEY, value INTEGER NOT NULL);
	INSERT INTO meta (key, value) VALUES ('seq', 0);
	CREATE TABLE jobs (
		id TEXT PRIMARY KEY,
		seq INTEGER NOT NULL,
		owner TEXT NOT NULL,
		state INTEGER NOT NULL,
		finished INTEGER NOT NULL,
		data BLOB NOT NULL
	);
	CREATE INDEX jobs_owner ON jobs (owner);
	CREATE TABLE tasks (
		job TEXT NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
		op TEXT NOT NULL,
		src_site TEXT NOT NULL,
		src_path TEXT NOT NULL,
		dst_path TEXT NOT NULL,
		state INTEGER NOT NULL,
		action TEXT NOT NULL,
		resolved TEXT NOT NULL,
		partial TEXT NOT NULL,
		err TEXT NOT NULL,
		PRIMARY KEY (job, op, src_site, src_path, dst_path)
	);`,
}

func version(q interface {
	QueryRow(query string, args ...any) *sql.Row
}) (int, error) {
	var v int
	err := q.QueryRow(`PRAGMA user_version`).Scan(&v)
	return v, err
}

// migrate brings the schema up to date. An existing database is first backed up to
// path.bak-<version>.
func migrate(db *sql.DB, path string, log *slog.Logger) error {
	v, err := version(db)
	if err != nil {
		return err
	}
	want := len(migrations)
	switch {
	case v > want:
		return fmt.Errorf("%w (schema %d, this version reads up to %d)", ErrNewerSchema, v, want)
	case v == want:
		return check(db)
	case v > 0:
		if err := check(db); err != nil {
			return err
		}
		bak := fmt.Sprintf("%s.bak-%d", path, v)
		if _, err := os.Stat(bak); errors.Is(err, os.ErrNotExist) {
			log.Info("backing up job database before upgrading", "from", v, "to", want, "backup", bak)
			if _, err := db.Exec(`VACUUM INTO ?`, bak); err != nil {
				return fmt.Errorf("back up job database: %w", err)
			}
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	// Another process may have migrated since the version was read.
	if v, err = version(tx); err != nil {
		return err
	}
	if v > want {
		return fmt.Errorf("%w (schema %d, this version reads up to %d)", ErrNewerSchema, v, want)
	}
	for i := v; i < want; i++ {
		if _, err := tx.Exec(migrations[i]); err != nil {
			return fmt.Errorf("upgrade job database to schema %d: %w", i+1, err)
		}
	}
	// PRAGMA takes no parameters; want is an int.
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, want)); err != nil {
		return err
	}
	return tx.Commit()
}

// check runs SQLite's quick integrity check.
func check(db *sql.DB) error {
	var res string
	if err := db.QueryRow(`PRAGMA quick_check`).Scan(&res); err != nil {
		return err
	}
	if !strings.EqualFold(res, "ok") {
		return fmt.Errorf("%w: %s", errCorrupt, res)
	}
	return nil
}
