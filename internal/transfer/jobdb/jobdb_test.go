package jobdb

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

func open(t *testing.T, path string) *DB {
	t.Helper()
	d, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func closeDB(t *testing.T, d *DB) {
	t.Helper()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

func record(id string, seq uint64, state transfer.State) transfer.JobRecord {
	return transfer.JobRecord{
		ID: transfer.JobID(id), Seq: seq, State: state,
		Spec: transfer.Spec{Kind: transfer.KindCopy, Sources: []vfs.Location{{Site: "m", Path: "/a"}}, Dest: vfs.Location{Site: "n", Path: "/"}},
	}
}

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	d := open(t, path)
	defer closeDB(t, d)
	seq, err := d.NextSeq()
	if err != nil || seq != 1 {
		t.Fatalf("seq %d, %v", seq, err)
	}
	if seq, _ = d.NextSeq(); seq != 2 {
		t.Fatalf("seq %d", seq)
	}
	rec := record("1", 1, transfer.StateInterrupted)
	rec.Answers = map[string]registry.Answer{"conflict": {Choice: "skip", ApplyToAll: true}}
	if err := d.SaveJob(rec); err != nil {
		t.Fatal(err)
	}
	rec.State = transfer.StateFailed
	if err := d.SaveJob(rec); err != nil {
		t.Fatal(err)
	}
	k := transfer.TaskKey{Op: "copy", SrcSite: "m", SrcPath: "/a/f", DstPath: "/a/f"}
	for _, tr := range []transfer.TaskRecord{
		{Key: k, State: transfer.RecordRunning, Action: "write", Resolved: "/a/f", Partial: "/a/f.part"},
		{Key: k, State: transfer.RecordDone, Action: "write", Resolved: "/a/f"},
	} {
		if err := d.SaveTask("1", tr); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := d.LoadJobs()
	if err != nil || len(jobs) != 1 || jobs[0].State != transfer.StateFailed || jobs[0].Answers["conflict"].Choice != "skip" {
		t.Fatalf("jobs %+v, %v", jobs, err)
	}
	tasks, err := d.LoadTasks("1")
	if err != nil || len(tasks) != 1 || tasks[0].State != transfer.RecordDone || tasks[0].Partial != "" {
		t.Fatalf("tasks %+v, %v", tasks, err)
	}
	if err := d.DeleteTasks("1"); err != nil {
		t.Fatal(err)
	}
	if tasks, _ := d.LoadTasks("1"); len(tasks) != 0 {
		t.Errorf("tasks not deleted: %+v", tasks)
	}
}

func TestOwners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	a, b := open(t, path), open(t, path)
	defer closeDB(t, b)
	if err := a.SaveJob(record("1", 1, transfer.StateRunning)); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := b.LoadJobs(); len(jobs) != 0 {
		t.Fatalf("took over a live process's jobs: %+v", jobs)
	}
	closeDB(t, a)
	jobs, err := b.LoadJobs()
	if err != nil || len(jobs) != 1 {
		t.Fatalf("didn't take over an exited process's jobs: %+v, %v", jobs, err)
	}
	c := open(t, path)
	defer closeDB(t, c)
	if jobs, _ := c.LoadJobs(); len(jobs) != 0 {
		t.Errorf("two processes own a job: %+v", jobs)
	}
	if seq, _ := c.NextSeq(); seq != 1 {
		t.Errorf("seq %d", seq)
	}
	if seq, _ := b.NextSeq(); seq != 2 {
		t.Errorf("processes share sequence numbers: %d", seq)
	}
}

func TestPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	d := open(t, path)
	old := record("1", 1, transfer.StateCompleted)
	old.Finished = time.Now().Add(-30 * 24 * time.Hour)
	failed := record("2", 2, transfer.StateFailed)
	failed.Finished = old.Finished
	recent := record("3", 3, transfer.StateCompleted)
	recent.Finished = time.Now()
	for _, r := range []transfer.JobRecord{old, failed, recent} {
		if err := d.SaveJob(r); err != nil {
			t.Fatal(err)
		}
	}
	closeDB(t, d)
	d = open(t, path)
	defer closeDB(t, d)
	jobs, _ := d.LoadJobs()
	var ids []string
	for _, j := range jobs {
		ids = append(ids, string(j.ID))
	}
	if strings.Join(ids, ",") != "2,3" {
		t.Errorf("kept %v", ids)
	}
}

func TestUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	d := open(t, path)
	if err := d.SaveJob(record("1", 1, transfer.StateInterrupted)); err != nil {
		t.Fatal(err)
	}
	closeDB(t, d)

	saved := migrations
	defer func() { migrations = saved }()
	migrations = append(slices.Clone(saved), `ALTER TABLE jobs ADD COLUMN note TEXT NOT NULL DEFAULT ''`)
	d = open(t, path)
	defer closeDB(t, d)
	if v, _ := version(d.db); v != len(migrations) {
		t.Errorf("version %d", v)
	}
	if jobs, _ := d.LoadJobs(); len(jobs) != 1 {
		t.Errorf("lost jobs: %+v", jobs)
	}
	bak, err := sql.Open("sqlite", filepath.Join(filepath.Dir(path), "jobs.db.bak-1"))
	if err != nil {
		t.Fatal(err)
	}
	defer bak.Close() // test cleanup
	var n int
	if err := bak.QueryRow(`SELECT count(*) FROM jobs`).Scan(&n); err != nil || n != 1 {
		t.Errorf("backup: %d jobs, %v", n, err)
	}
	if v, _ := version(bak); v != 1 {
		t.Errorf("backup version %d", v)
	}
}

func TestNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	closeDB(t, open(t, path))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	db.Close() //nolint:gosec // test setup
	if _, err := Open(path, Options{}); !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("got %v, want ErrNewerSchema", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("a newer database must be left alone: %v", err)
	}
}

func TestBroken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.db")
	if err := os.WriteFile(path, bytes.Repeat([]byte("not a database "), 512), 0o600); err != nil {
		t.Fatal(err)
	}
	d := open(t, path)
	defer closeDB(t, d)
	if jobs, err := d.LoadJobs(); err != nil || len(jobs) != 0 {
		t.Errorf("jobs %+v, %v", jobs, err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "jobs.db.broken-*"))
	if len(matches) != 1 {
		t.Errorf("broken database not kept aside: %v", matches)
	}
}

func TestNoSecrets(t *testing.T) {
	const (
		token = "hunter2-token"
		url   = "https://example.com/signed?sig=hunter2-sig"
	)
	path := filepath.Join(t.TempDir(), "jobs.db")
	d := open(t, path)
	r := transfer.New(transfer.Options{Store: d, Conns: noConns{}, Workers: 1})
	spec := transfer.Spec{
		Kind:    transfer.KindDownload,
		Dest:    vfs.Location{Site: "m", Path: "/"},
		Secrets: map[string]secret.Value{"password": secret.New(token)},
		Download: &action.DownloadSource{
			URL: secret.New(url), Headers: map[string]secret.Value{"Authorization": secret.New(token)},
			Name: "f", Size: -1,
		},
	}
	id, err := r.Submit(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	closeDB(t, d)
	for _, name := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("hunter2")) {
			t.Errorf("%s holds a secret", filepath.Base(name))
		}
	}
	d = open(t, path)
	defer closeDB(t, d)
	jobs, _ := d.LoadJobs()
	if len(jobs) != 1 || jobs[0].ID != id || strings.Join(jobs[0].SecretKeys, ",") != "password" {
		t.Errorf("jobs %+v", jobs)
	}
}

// noConns fails every connection, so a job stops right away.
type noConns struct{}

func (noConns) Acquire(_ context.Context, site string) (vfs.FS, func(), error) {
	return nil, nil, errors.New("no sites in this test: " + site)
}
