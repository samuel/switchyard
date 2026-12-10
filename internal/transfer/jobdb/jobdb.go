// Package jobdb stores transfer jobs in SQLite so interrupted jobs can resume.
//
// Several processes may share a database. Each holds a lock file named after its owner
// token for as long as it has the database open; a job belongs to the process that
// saved it, and once that process exits (its lock is free) the next process to load jobs
// takes the job over.
package jobdb

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"samuelks.com/switchyard/internal/transfer"
)

// ErrNewerSchema is returned by Open for a database written by a newer version.
var ErrNewerSchema = errors.New("job database was written by a newer version")

// Options configures Open.
type Options struct {
	// Retain is how long finished jobs (completed or canceled) are kept; 0 means a week.
	Retain time.Duration
	Logger *slog.Logger
}

// DB is a transfer.Store backed by SQLite.
type DB struct {
	db    *sql.DB
	owner string
	lock  *os.File
	dir   string
	log   *slog.Logger
}

var _ transfer.Store = (*DB)(nil)

// Open opens or creates the database at path. A database that can't be read is moved
// aside to path.broken-<time> and a new one is created. A database from a newer version
// fails with ErrNewerSchema and is left alone.
func Open(path string, opts Options) (*DB, error) {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	if opts.Retain == 0 {
		opts.Retain = 7 * 24 * time.Hour
	}
	dir := filepath.Join(filepath.Dir(path), filepath.Base(path)+".owners")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openSQL(path)
	if err == nil {
		err = migrate(db, path, log)
		if err != nil {
			db.Close() //nolint:gosec // the migration error is what matters
		}
	}
	if broken(err) {
		aside := fmt.Sprintf("%s.broken-%s", path, time.Now().UTC().Format("20060102T150405Z"))
		log.Warn("job database is unreadable; starting a new one", "path", path, "moved_to", aside, "err", err)
		if rerr := moveAside(path, aside); rerr != nil {
			return nil, fmt.Errorf("move broken job database: %w", rerr)
		}
		if db, err = openSQL(path); err == nil {
			if err = migrate(db, path, log); err != nil {
				db.Close() //nolint:gosec // the migration error is what matters
			}
		}
	}
	if err != nil {
		return nil, err
	}
	d := &DB{db: db, dir: dir, log: log}
	if err := d.claimOwner(); err != nil {
		db.Close() //nolint:gosec // the lock error is what matters
		return nil, err
	}
	cutoff := time.Now().Add(-opts.Retain).UnixNano()
	if _, err := db.Exec(`DELETE FROM jobs WHERE state IN (?, ?) AND finished < ?`,
		int(transfer.StateCompleted), int(transfer.StateCanceled), cutoff); err != nil {
		log.Warn("pruning finished jobs", "err", err)
	}
	return d, nil
}

func openSQL(path string) (*sql.DB, error) {
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close() //nolint:gosec // the ping error is what matters
		return nil, err
	}
	return db, nil
}

// broken reports whether err means the database file is damaged.
func broken(err error) bool {
	if se, ok := errors.AsType[*sqlite.Error](err); ok {
		switch se.Code() & 0xff {
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return true
		}
	}
	return errors.Is(err, errCorrupt)
}

var errCorrupt = errors.New("integrity check failed")

// moveAside renames the database and its WAL files.
func moveAside(path, aside string) error {
	if err := os.Rename(path, aside); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Rename(path+suffix, aside+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// claimOwner picks an owner token and holds its lock file.
func (d *DB) claimOwner() error {
	b := make([]byte, 12)
	rand.Read(b) // crypto/rand.Read never fails
	d.owner = hex.EncodeToString(b)
	f, err := os.OpenFile(filepath.Join(d.dir, d.owner+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	ok, err := tryLock(f)
	if err == nil && !ok {
		err = errors.New("owner lock is taken")
	}
	if err != nil {
		f.Close() //nolint:gosec // the lock error is what matters
		return fmt.Errorf("lock job database: %w", err)
	}
	d.lock = f
	return nil
}

// Close closes the database and releases the owner lock. Jobs keep their saved state;
// another process takes them over when it next loads jobs.
func (d *DB) Close() error {
	err := d.db.Close()
	name := d.lock.Name()
	if cerr := d.lock.Close(); err == nil {
		err = cerr
	}
	if rerr := os.Remove(name); err == nil && !errors.Is(rerr, os.ErrNotExist) {
		err = rerr
	}
	return err
}

// NextSeq implements transfer.Store.
func (d *DB) NextSeq() (uint64, error) {
	var seq uint64
	err := d.db.QueryRow(`UPDATE meta SET value = value + 1 WHERE key = 'seq' RETURNING value`).Scan(&seq)
	return seq, err
}

// LoadJobs implements transfer.Store. It first takes over the jobs of processes that
// have exited.
func (d *DB) LoadJobs() ([]transfer.JobRecord, error) {
	if err := d.adopt(); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(`SELECT data FROM jobs WHERE owner = ? ORDER BY seq`, d.owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close() // read-only; rows.Err reports failures
	var recs []transfer.JobRecord
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var rec transfer.JobRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			d.log.Warn("skipping unreadable job", "err", err)
			continue
		}
		recs = append(recs, rec)
	}
	return recs, rows.Err()
}

// adopt takes over the jobs of owners whose lock is free.
func (d *DB) adopt() error {
	rows, err := d.db.Query(`SELECT DISTINCT owner FROM jobs WHERE owner != ?`, d.owner)
	if err != nil {
		return err
	}
	var owners []string
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			rows.Close() //nolint:gosec // the scan error is what matters
			return err
		}
		owners = append(owners, o)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, o := range owners {
		if err := d.adoptFrom(o); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) adoptFrom(owner string) error {
	name := filepath.Join(d.dir, owner+".lock")
	if _, err := hex.DecodeString(owner); err != nil || filepath.Base(name) != owner+".lock" {
		return fmt.Errorf("bad owner %q in job database", owner)
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close() // only held for the lock
	ok, err := tryLock(f)
	if err != nil || !ok {
		return err // a live process owns these jobs
	}
	if _, err := d.db.Exec(`UPDATE jobs SET owner = ? WHERE owner = ?`, d.owner, owner); err != nil {
		return err
	}
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.log.Warn("removing owner lock", "err", err)
	}
	return nil
}

// SaveJob implements transfer.Store.
func (d *DB) SaveJob(rec transfer.JobRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	var finished int64
	if !rec.Finished.IsZero() {
		finished = rec.Finished.UnixNano()
	}
	_, err = d.db.Exec(`INSERT INTO jobs (id, seq, owner, state, finished, data) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET owner = excluded.owner, state = excluded.state,
		finished = excluded.finished, data = excluded.data`,
		string(rec.ID), rec.Seq, d.owner, int(rec.State), finished, data)
	return err
}

// LoadTasks implements transfer.Store.
func (d *DB) LoadTasks(id transfer.JobID) ([]transfer.TaskRecord, error) {
	rows, err := d.db.Query(`SELECT op, src_site, src_path, dst_path, state, action, resolved, partial, err
		FROM tasks WHERE job = ?`, string(id))
	if err != nil {
		return nil, err
	}
	defer rows.Close() // read-only; rows.Err reports failures
	var recs []transfer.TaskRecord
	for rows.Next() {
		var r transfer.TaskRecord
		var state int
		if err := rows.Scan(&r.Key.Op, &r.Key.SrcSite, &r.Key.SrcPath, &r.Key.DstPath, &state,
			&r.Action, &r.Resolved, &r.Partial, &r.Err); err != nil {
			return nil, err
		}
		r.State = transfer.TaskRecordState(state)
		recs = append(recs, r)
	}
	return recs, rows.Err()
}

// SaveTask implements transfer.Store.
func (d *DB) SaveTask(id transfer.JobID, r transfer.TaskRecord) error {
	_, err := d.db.Exec(`INSERT INTO tasks (job, op, src_site, src_path, dst_path, state, action, resolved, partial, err)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (job, op, src_site, src_path, dst_path) DO UPDATE SET state = excluded.state,
		action = excluded.action, resolved = excluded.resolved, partial = excluded.partial, err = excluded.err`,
		string(id), r.Key.Op, r.Key.SrcSite, r.Key.SrcPath, r.Key.DstPath, int(r.State),
		r.Action, r.Resolved, r.Partial, r.Err)
	return err
}

// DeleteTasks implements transfer.Store.
func (d *DB) DeleteTasks(id transfer.JobID) error {
	_, err := d.db.Exec(`DELETE FROM tasks WHERE job = ?`, string(id))
	return err
}
