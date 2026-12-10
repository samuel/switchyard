//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/rpc/pb"
)

// daemons runs daemons the CLI spawns as goroutines of the test.
type daemons struct {
	h      *harness
	run    string // runtime directory, short enough for a socket
	fail   error  // spawning fails with this
	wg     sync.WaitGroup
	cancel []context.CancelFunc

	mu          sync.Mutex
	clientMajor int32 // protocol major of commands
	daemonMajor int32 // protocol major of daemons spawned from now on
	spawned     int
}

// useDaemon makes commands spawn in-process daemons sharing the harness's sites and job
// database. Commands still need --daemon to use them.
func (h *harness) useDaemon() *daemons {
	h.t.Helper()
	run, err := os.MkdirTemp("/tmp", "sy-")
	if err != nil {
		h.t.Fatal(err)
	}
	d := &daemons{h: h, run: run}
	prev := h.tweak
	h.tweak = func(e *env) {
		if prev != nil {
			prev(e)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		e.runDir = func() (string, error) { return run, nil }
		e.protoMajor = d.clientMajor
		e.spawnDaemon = d.spawn
	}
	h.t.Cleanup(func() {
		for _, c := range d.cancel {
			c()
		}
		d.wg.Wait()
		os.RemoveAll(run)
	})
	return d
}

func (d *daemons) spawn(args []string) error {
	if d.fail != nil {
		return d.fail
	}
	e := d.h.env("", false)
	d.mu.Lock()
	e.protoMajor = d.daemonMajor
	d.spawned++
	d.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	d.cancel = append(d.cancel, cancel)
	d.wg.Go(func() {
		if code := runEnv(ctx, "yard", args, e); code != 0 {
			d.h.t.Logf("daemon exited with %d", code)
		}
	})
	return nil
}

func (d *daemons) set(client, daemon int32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clientMajor, d.daemonMajor = client, daemon
}

type statusOut struct {
	Running    bool   `json:"running"`
	Protocol   string `json:"protocol"`
	Pid        int    `json:"pid"`
	ActiveJobs int    `json:"active_jobs"`
}

func (h *harness) daemonStatus() statusOut {
	h.t.Helper()
	r := h.exec(h.t.Context(), "", false, "--json", "daemon", "status")
	var st statusOut
	if err := json.Unmarshal([]byte(r.stdout), &st); err != nil {
		h.t.Fatalf("status %q: %v", r.stdout, err)
	}
	return st
}

func (h *harness) must(r result) result {
	h.t.Helper()
	if r.code != 0 {
		h.t.Fatalf("exit %d\nstdout: %s\nstderr: %s", r.code, r.stdout, r.stderr)
	}
	return r
}

// TestDaemonDetachAttach: a detached transfer outlives the command that started it, and
// another command can follow it.
func TestDaemonDetachAttach(t *testing.T) {
	h := newHarness(t)
	h.useDaemon()
	h.memFiles("big=" + strings.Repeat("x", 256<<10))
	h.latency.Store(int64(20 * time.Millisecond))
	r := h.must(h.exec(t.Context(), "", false, "--daemon=required", "cp", "--detach", "m:/big", h.local("")))
	id := strings.TrimSpace(r.stdout)
	if id == "" || !strings.Contains(r.stderr, "queue attach "+id) {
		t.Fatalf("detach output %q, %q", r.stdout, r.stderr)
	}
	if got := h.readLocal("big"); got != "<missing>" {
		t.Fatal("copy finished before the command returned; make it slower")
	}
	h.latency.Store(0)
	h.must(h.exec(t.Context(), "", false, "--daemon=required", "queue", "attach", id))
	if got := h.readLocal("big"); len(got) != 256<<10 {
		t.Fatalf("copied %d bytes", len(got))
	}
	r = h.must(h.exec(t.Context(), "", false, "--daemon=required", "--json", "queue", "list", "--all"))
	if !strings.Contains(r.stdout, `"state": "completed"`) {
		t.Errorf("queue list: %s", r.stdout)
	}
}

func TestDaemonCommands(t *testing.T) {
	h := newHarness(t)
	h.useDaemon()
	if r := h.exec(t.Context(), "", false, "daemon", "status"); r.code != exitFailure || !strings.Contains(r.stdout, "Not running") {
		t.Fatalf("status before start: %+v", r)
	}
	r := h.must(h.exec(t.Context(), "", false, "daemon", "start"))
	if !strings.Contains(r.stderr, "Daemon running") {
		t.Fatalf("start: %q", r.stderr)
	}
	if st := h.daemonStatus(); !st.Running || st.Pid != os.Getpid() {
		t.Fatalf("status: %+v", st)
	}
	// A second run finds the first.
	if r := h.exec(t.Context(), "", false, "daemon", "run"); r.code != exitFailure || !strings.Contains(r.stderr, "already running") {
		t.Fatalf("second run: %+v", r)
	}
	h.must(h.exec(t.Context(), "", false, "daemon", "stop"))
	if st := h.daemonStatus(); st.Running {
		t.Fatalf("still running: %+v", st)
	}
}

func TestDaemonFallback(t *testing.T) {
	h := newHarness(t)
	d := h.useDaemon()
	d.fail = errors.New("no executable")
	h.memFiles("f=hello")
	r := h.must(h.exec(t.Context(), "", false, "--daemon=auto", "cp", "m:/f", h.local("")))
	if !strings.Contains(r.stderr, "warning: start daemon: no executable; running in-process") {
		t.Errorf("auto: %q", r.stderr)
	}
	if h.readLocal("f") != "hello" {
		t.Error("file not copied")
	}
	r = h.exec(t.Context(), "", false, "--daemon=required", "cp", "m:/f", h.local("g"))
	if r.code != exitFailure || !strings.Contains(r.stderr, "no executable") {
		t.Errorf("required: %+v", r)
	}
	if r := h.exec(t.Context(), "", false, "--daemon=required", "cp", "--detach", "m:/f", h.local("g")); r.code != exitFailure {
		t.Errorf("detach without a daemon: %+v", r)
	}
	if r := h.exec(t.Context(), "", false, "--daemon=off", "cp", "--detach", "m:/f", h.local("g")); r.code != exitUsage {
		t.Errorf("detach with the daemon off: %+v", r)
	}
	if r := h.exec(t.Context(), "", false, "--daemon=sometimes", "ls", "m:/"); r.code != exitUsage {
		t.Errorf("invalid mode: %+v", r)
	}
	// Commands that only look don't start a daemon.
	d.fail = nil
	h.must(h.exec(t.Context(), "", false, "--daemon=auto", "ls", "m:/"))
	if d.spawned != 0 {
		t.Errorf("ls started %d daemons", d.spawned)
	}
}

// startSlowJob starts a detached job that runs until the test lowers the latency.
func (h *harness) startSlowJob() {
	h.t.Helper()
	h.memFiles("slow=" + strings.Repeat("x", 8<<20))
	h.latency.Store(int64(50 * time.Millisecond))
	h.must(h.exec(h.t.Context(), "", false, "--daemon=required", "cp", "--detach", "m:/slow", h.local("")))
}

func TestDaemonCompatibility(t *testing.T) {
	t.Run("older idle daemon is replaced", func(t *testing.T) {
		h := newHarness(t)
		d := h.useDaemon()
		d.set(1, 1)
		h.must(h.exec(t.Context(), "", false, "daemon", "start"))
		d.set(2, 2)
		h.memFiles("f=hello")
		r := h.must(h.exec(t.Context(), "", false, "--daemon=auto", "cp", "m:/f", h.local("")))
		if strings.Contains(r.stderr, "warning") {
			t.Errorf("stderr: %q", r.stderr)
		}
		if st := h.daemonStatus(); st.Protocol != fmt.Sprintf("2.%d", pb.ProtocolMinor) {
			t.Errorf("daemon protocol %s, want 2.%d", st.Protocol, pb.ProtocolMinor)
		}
	})
	t.Run("older busy daemon", func(t *testing.T) {
		h := newHarness(t)
		d := h.useDaemon()
		d.set(1, 1)
		h.startSlowJob()
		d.set(2, 2)
		h.memFiles("f=hello")
		r := h.must(h.exec(t.Context(), "", false, "--daemon=auto", "cp", "m:/f", h.local("")))
		if !strings.Contains(r.stderr, "is older than this client (protocol 2) and has 1 active jobs; running in-process") {
			t.Errorf("auto: %q", r.stderr)
		}
		r = h.exec(t.Context(), "", false, "--daemon=required", "--wait-timeout=200ms", "cp", "m:/f", h.local("g"))
		if r.code != exitFailure || !strings.Contains(r.stderr, "still has active jobs") {
			t.Errorf("required: %+v", r)
		}
		h.latency.Store(0)
	})
	t.Run("older busy daemon finishes in time", func(t *testing.T) {
		h := newHarness(t)
		d := h.useDaemon()
		d.set(1, 1)
		h.startSlowJob()
		d.set(2, 2)
		h.memFiles("f=hello")
		go func() {
			time.Sleep(200 * time.Millisecond)
			h.latency.Store(0)
		}()
		h.must(h.exec(t.Context(), "", false, "--daemon=required", "--wait-timeout=20s", "cp", "m:/f", h.local("")))
		if st := h.daemonStatus(); st.Protocol != fmt.Sprintf("2.%d", pb.ProtocolMinor) {
			t.Errorf("daemon protocol %s, want 2.%d", st.Protocol, pb.ProtocolMinor)
		}
	})
	t.Run("newer daemon", func(t *testing.T) {
		h := newHarness(t)
		d := h.useDaemon()
		d.set(2, 2)
		h.must(h.exec(t.Context(), "", false, "daemon", "start"))
		d.set(1, 1)
		h.memFiles("f=hello")
		r := h.must(h.exec(t.Context(), "", false, "--daemon=auto", "cp", "m:/f", h.local("")))
		if !strings.Contains(r.stderr, "is newer than this client (protocol 1); running in-process") {
			t.Errorf("auto: %q", r.stderr)
		}
		r = h.exec(t.Context(), "", false, "--daemon=required", "cp", "m:/f", h.local("g"))
		if r.code != exitFailure || !strings.Contains(r.stderr, "is newer than this client") {
			t.Errorf("required: %+v", r)
		}
	})
}

// TestDaemonInterruptCancels: Ctrl-C while following a job in the daemon cancels it.
func TestDaemonInterruptCancels(t *testing.T) {
	h := newHarness(t)
	h.useDaemon()
	h.memFiles("slow=" + strings.Repeat("x", 1<<20))
	h.latency.Store(int64(50 * time.Millisecond))
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(300*time.Millisecond, cancel)
	r := h.exec(ctx, "", false, "--daemon=required", "cp", "m:/slow", h.local(""))
	if r.code != exitFailure || !strings.Contains(r.stderr, "canceled") {
		t.Fatalf("got %+v", r)
	}
	h.latency.Store(0)
	r = h.must(h.exec(t.Context(), "", false, "--daemon=required", "--json", "queue", "list", "--all"))
	if !strings.Contains(r.stdout, `"state": "canceled"`) {
		t.Errorf("queue list: %s", r.stdout)
	}
}

// TestDaemonPrompt: an interactive command answers its job's questions over RPC.
func TestDaemonPrompt(t *testing.T) {
	h := newHarness(t)
	h.useDaemon()
	h.memFiles("f=new")
	h.files("f=old")
	r := h.must(h.exec(t.Context(), "1\n", true, "--interactive", "--daemon=required", "cp", "m:/f", h.local("")))
	if !strings.Contains(r.stderr, "Destination exists") {
		t.Errorf("no prompt: %q", r.stderr)
	}
	if got := h.readLocal("f"); got != "new" {
		t.Errorf("file: %q\n%s", got, r.stderr)
	}
}
