package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

func TestHelp(t *testing.T) {
	h := newHarness(t)
	h.run("--help")
	h.run("cp", "--help")
	r := h.run()
	if r.code != exitOK || !strings.Contains(r.stdout, "Usage:\n  yard") {
		t.Errorf("no-argument run: %+v", r)
	}
	h.check("help")
}

func TestVersion(t *testing.T) {
	h := newHarness(t)
	r := h.exec(t.Context(), "", false, "--version")
	if r.code != exitOK || !strings.HasPrefix(r.stdout, "yard version ") {
		t.Errorf("version: %+v", r)
	}
}

func TestUsageErrors(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{
		{"--bogus"},
		{"nosuch"},
		{"--log-level=loud", "ls"},
		{"stat"},
		{"cp", "a"},
		{"cp", "--on-conflict=sometimes", "a", "b"},
		{"cp", "--on-conflict=ask", "a", "b"},
		{"cp", "--symlinks=sideways", "a", "b"},
		{"rm", "--trash-fallback=ask", "a"},
		{"rm", "--trash-fallback=never", "a"},
		{"ls", "sftp://host/x?y"},
	} {
		if r := h.run(args...); r.code != exitUsage {
			t.Errorf("%q: exit %d, want %d", args, r.code, exitUsage)
		}
	}
	h.check("usage")
}

func TestBrowse(t *testing.T) {
	h := newHarness(t)
	h.files("dir/a.txt=alpha", "dir/.hidden=h", "dir/sub/b.txt=beta", "top.txt=top")
	h.memFiles("d/f.txt=hello", "d/empty/", "d/bad\nname=x")
	h.run("ls")
	h.run("ls", "dir")
	h.run("ls", "-a", "dir")
	h.run("ls", "-R", "dir")
	h.run("ls", "top.txt", "dir", "missing")
	h.run("ls", "-l", "m:/d")
	h.run("ls", "-lR", "m:/")
	h.run("--json", "ls", "m:/d")
	h.run("stat", "m:/d/f.txt")
	h.run("--json", "stat", "m:/d")
	h.run("cat", "dir/a.txt", "m:/d/f.txt")
	h.run("cat", "dir")
	h.run("mkdir", "dir")
	h.run("mkdir", "-p", "dir", "new/a/b", "m:/x/y")
	h.run("mkdir", "top.txt/sub")
	h.run("ls", "-R", "new", "m:/x")
	h.check("browse")
}

func TestCopy(t *testing.T) {
	h := newHarness(t)
	h.files("src/a.txt=alpha", "src/sub/b.txt=beta", "one.txt=one", "two.txt=two", "dst/")
	h.run("cp", "one.txt", "copy.txt")
	h.run("cp", "src", "dst")
	h.run("cp", "-r", "src", "dst")
	h.run("ls", "-R", "dst")
	h.run("cp", "-r", "src", "dst")
	h.run("cp", "-r", "--on-conflict=skip", "src", "dst")
	h.run("cp", "--on-conflict=rename", "one.txt", "copy.txt")
	h.run("cp", "--on-conflict=overwrite", "two.txt", "copy.txt")
	h.run("cat", "copy.txt", "copy (1).txt")
	h.run("cp", "one.txt", "two.txt", "copy.txt")
	h.run("cp", "one.txt", "two.txt", "nodir")
	h.run("cp", "one.txt", "nodir/")
	h.run("--json", "cp", "-r", "src", "m:/")
	h.run("ls", "-R", "m:/")
	h.run("put", "m:/src/a.txt", "m:/x")
	h.run("get", "one.txt", "m:/")
	h.run("get", "-r", "m:/src", "fetched")
	h.run("put", "one.txt", "m:/src")
	h.run("ls", "-R", "fetched", "m:/src")
	h.check("copy")
}

func TestSync(t *testing.T) {
	h := newHarness(t)
	h.files("src/same=same", "src/changed=v22", "src/new=new", "src/sub/f=f", "empty/")
	h.memFiles("dst/same=same", "dst/changed=v1", "dst/extra=x", "dst/olddir/y=y", "dst/sub/f=f")
	h.run("sync", "--dry-run", "src", "m:/dst")
	h.run("sync", "--dry-run", "--mirror", "src", "m:/dst")
	h.run("--json", "sync", "--dry-run", "--mirror", "src", "m:/dst")
	h.run("sync", "--mirror", "--max-delete=1", "src", "m:/dst")
	h.run("sync", "src", "m:/dst")
	h.run("ls", "-R", "m:/dst")
	h.run("sync", "--dry-run", "src", "m:/dst")
	h.run("sync", "--mirror", "--permanent", "src", "m:/dst")
	h.run("ls", "-R", "m:/dst")
	h.run("sync", "--mirror", "empty", "m:/dst")
	h.run("sync", "--mirror", "--allow-empty-source", "--dry-run", "empty", "m:/dst")
	h.run("sync", "src", "m:/dst/new/x")
	h.run("sync", "--max-delete=1", "src", "m:/dst")
	h.run("sync", "--compare=bogus", "src", "m:/dst")
	h.run("queue", "bogus")
	h.run("queue", "resume")
	h.check("sync")
}

func TestCopyPartialFailure(t *testing.T) {
	h := newHarness(t)
	h.memFiles("s/a=1", "s/b=2", "s/c=3")
	h.extra["flaky"] = func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
		fsys := h.store.NewFS()
		fsys.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
			if (op == "create" || op == "copy") && strings.HasPrefix(vfs.Base(p), "b") {
				return vfs.ErrPermission
			}
			return nil
		}})
		return fsys, nil
	}
	h.writeConfig("[sites.m]\ntype = \"mem\"\n[sites.flaky]\ntype = \"flaky\"\n")
	h.run("mkdir", "m:/d")
	h.run("cp", "-r", "m:/s", "flaky:/d")
	h.run("ls", "m:/d/s")
	h.run("--json", "cp", "m:/s/b", "flaky:/d/b2")
	h.check("partial")
}

func TestMove(t *testing.T) {
	h := newHarness(t)
	h.files("a.txt=alpha", "dir/b.txt=beta")
	h.run("mv", "a.txt", "renamed.txt")
	h.run("mv", "dir", "m:/")
	h.run("ls", "-R", ".", "m:/")
	h.run("mv", "m:/dir", "back")
	h.run("ls", "-R", ".", "m:/")
	h.check("move")
}

func TestRemove(t *testing.T) {
	h := newHarness(t)
	h.files("a.txt=alpha", "dir/b.txt=beta", "gone/c.txt=c")
	h.memFiles("x=1", "y=2", "z=3")
	h.run("rm", "dir")
	h.run("rm", "a.txt", "-r", "dir")
	h.note("trash contents: %s", strings.Join(listDir(t, filepath.Join(h.dir, "trash", "files")), " "))
	h.run("rm", "-r", "--permanent", "gone")
	h.run("ls", "-a")
	h.run("rm", "notrash:/x")
	h.run("rm", "--trash-fallback=permanent", "notrash:/x")
	h.run("rm", "--trash-fallback=fail", "notrash:/y")
	h.writeConfig("[sites.notrash]\ntype = \"notrash\"\n[delete]\ndefault = \"permanent\"\n")
	h.run("rm", "notrash:/y")
	h.run("ls", "notrash:/")
	h.check("remove")
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestInteractive(t *testing.T) {
	h := newHarness(t)
	// One worker keeps the prompts in order.
	h.writeConfig(`
[transfer]
concurrency = 1

[sites.m]
type = "mem"

[sites.notrash]
type = "notrash"
`)
	h.files("src/a=new a", "src/b=new b", "src/c=new c", "dst/a=old a", "dst/b=old b", "dst/c=old c")
	h.memFiles("x=1", "y=2")
	h.runInput("skip\noverwrite all\n", "cp", "src/a", "src/b", "src/c", "dst")
	h.run("cat", "dst/a", "dst/b", "dst/c")
	h.runInput("bogus\n2\n", "cp", "src/a", "dst")
	h.runInput("y\n", "rm", "notrash:/x")
	h.runInput("\n", "rm", "notrash:/y")
	h.run("ls", "m:/")
	// Without a terminal, --interactive asks nothing.
	h.record("", false, "--interactive", "cp", "src/a", "dst")
	h.check("interactive")
}

func TestActions(t *testing.T) {
	h := newHarness(t)
	h.memFiles("d/f=x", "d/sub/")
	h.run("actions", "m:/")
	h.run("--json", "actions", "m:/")
	h.run("action", "m:/d", "mem.fill", "--param", "name=made", "--param", "size=5", "--param", "pattern=seq")
	h.run("cat", "m:/d/made")
	h.run("action", "m:/d", "mem.fill")
	h.run("action", "m:/d", "mem.fill", "--param", "name=x", "--param", "size=big")
	h.run("action", "m:/d", "mem.nope")
	h.run("action", "m:/d/sub", "mem.touch")
	h.run("--json", "action", "m:/d/f", "m:/d/made", "mem.touch")
	h.run("action", "m:/d", "file:///", "mem.touch")
	h.run("actions", ".")
	h.check("actions")
}

// downloader is a mem backend with an action that downloads from url.
type downloader struct {
	*mem.FS
	url string
}

func (d downloader) Actions() []action.Spec {
	return []action.Spec{
		{ID: "dl.get", Label: "Get", Scope: action.ScopeBackend},
		{ID: "dl.wipe", Label: "Wipe", Scope: action.ScopeBackend, Destructive: true},
		{ID: "dl.login", Label: "Log in", Scope: action.ScopeBackend, Params: []vfs.ParamSpec{
			{Key: "token", Label: "Token", Kind: vfs.ParamSecret, Required: true},
		}},
	}
}

func (d downloader) Applies(string, []vfs.Entry) bool { return true }

func (d downloader) RunAction(_ context.Context, req action.Request, progress action.ProgressFunc) (action.Result, error) {
	progress.Report(action.Progress{Message: "working", Done: 1, Total: 2})
	switch req.ID {
	case "dl.get":
		return action.Result{
			Message:  "Ready",
			Download: &action.DownloadSource{URL: secret.New(d.url + "/file?sig=SECRET"), Name: "data.bin", Size: 7},
		}, nil
	case "dl.login":
		return action.Result{Message: "token length " + string(rune('0'+len(req.Secrets["token"].Reveal())))}, nil
	}
	return action.Result{Message: "Wiped", Open: &vfs.Location{Site: "dl", Path: "/"}}, nil
}

func TestActionDownload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("payload")) //nolint:errcheck // the client sees a short body
	}))
	defer srv.Close()
	h := newHarness(t)
	h.extra["dl"] = func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
		return downloader{FS: h.store.NewFS(), url: srv.URL}, nil
	}
	h.writeConfig("[sites.dl]\ntype = \"dl\"\n")
	h.files("out/")
	h.run("action", "dl:/", "dl.get", "--dest", "out")
	h.note("out/data.bin: %s", h.readLocal("out/data.bin"))
	h.run("action", "dl:/", "dl.get", "--dest", "out")
	h.run("--json", "action", "dl:/", "dl.get", "--dest", "out", "--on-conflict=rename")
	h.run("action", "dl:/", "dl.wipe")
	h.run("action", "dl:/", "dl.wipe", "--yes")
	h.runInput("n\n", "action", "dl:/", "dl.wipe")
	h.runInput("y\n", "action", "dl:/", "dl.wipe")
	h.run("action", "dl:/", "dl.login")
	h.runInput("", "action", "dl:/", "dl.login")
	h.check("download")
	if strings.Contains(h.golden.String(), "SECRET") {
		t.Error("the signed URL leaked into the output")
	}
}

func TestSites(t *testing.T) {
	h := newHarness(t)
	h.writeConfig("# My settings\n[delete]\ndefault = \"trash\"\n")
	h.files("docs/readme=hi", "docs/sub/x=1")
	h.run("sites")
	h.run("sites", "add", "docs", "file://"+filepath.ToSlash(h.local("docs")))
	h.run("sites", "add", "docs", "file:///")
	h.run("sites", "add", "a:b", "file:///")
	h.run("sites", "add", "web", "sftp://deploy@example.com/var/www")
	h.run("sites", "add", "web", "example.com")
	h.run("sites", "add", "scratch", "mem://box", "--opt", "x=1")
	h.record("hunter2\n", false, "sites", "add", "vault", "mem://vault", "--password")
	if v, err := h.secrets.Get(secret.SiteRef("vault")); err != nil || v.Reveal() != "hunter2" {
		t.Errorf("stored password: %v", err)
	}
	h.record("", false, "sites", "add", "empty", "mem://empty", "--password")
	h.run("sites", "rm", "vault")
	h.run("sites", "list")
	h.run("--json", "sites")
	h.run("ls", "docs:")
	h.run("ls", "docs:sub")
	h.run("sites", "test", "docs")
	h.run("sites", "test", "nope")
	if err := h.secrets.Set(secret.SiteRef("docs"), secret.New("pw")); err != nil {
		t.Fatal(err)
	}
	h.run("sites", "rm", "docs")
	if _, err := h.secrets.Get(secret.SiteRef("docs")); err == nil {
		t.Error("site secret not removed")
	}
	h.run("sites", "rm", "docs")
	b, err := os.ReadFile(filepath.Join(h.dir, "config", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	h.note("config.toml:\n%s", b)
	h.writeConfig("[sites.bad]\nhost = \"x\"\n")
	h.run("ls")
	h.check("sites")
}

// An interrupt stops a job, keeping its partial file; queue resume finishes it and
// queue cancel removes a stopped job's partial file.
func TestInterruptAndResume(t *testing.T) {
	h := newHarness(t)
	data := strings.Repeat("x", 4<<20)
	h.memFiles("big=" + data)
	slow := mem.NewStore()
	var latency atomic.Int64
	latency.Store(int64(20 * time.Millisecond))
	h.extra["slow"] = func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
		fsys := slow.NewFS()
		fsys.SetFaults(mem.Faults{Inject: func(string, string, int64) error {
			time.Sleep(time.Duration(latency.Load()))
			return nil
		}})
		return fsys, nil
	}
	h.writeConfig("[sites.m]\ntype = \"mem\"\n[sites.slow]\ntype = \"slow\"\n")
	interrupt := func(args ...string) result {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(150*time.Millisecond, cancel)
		return h.exec(ctx, "", false, args...)
	}
	r := interrupt("cp", "m:/big", "slow:/copy")
	if r.code != exitFailure || !strings.Contains(r.stderr, "interrupted; finish it with 'yard queue resume 1'") {
		t.Fatalf("interrupted copy: %+v", r)
	}
	r = h.exec(t.Context(), "", false, "ls", "-a", "slow:/")
	if r.code != exitOK || r.stdout != "copy.switchyard-partial\n" {
		t.Errorf("after interrupt: %q", r.stdout)
	}
	r = h.exec(t.Context(), "", false, "queue", "list")
	if r.code != exitOK || !strings.Contains(r.stdout, "1   interrupted  copy") {
		t.Errorf("queue list: %+v", r)
	}
	latency.Store(0)
	r = h.exec(t.Context(), "", false, "queue", "resume", "1")
	if r.code != exitOK {
		t.Fatalf("resume: %+v", r)
	}
	r = h.exec(t.Context(), "", false, "cat", "slow:/copy")
	if r.stdout != data {
		t.Errorf("resumed copy has %d bytes, want %d", len(r.stdout), len(data))
	}
	r = h.exec(t.Context(), "", false, "queue", "resume", "1")
	if r.code != exitFailure || !strings.Contains(r.stderr, "job 1 is completed") {
		t.Errorf("resuming a completed job: %+v", r)
	}

	latency.Store(int64(20 * time.Millisecond))
	r = interrupt("cp", "m:/big", "slow:/again")
	if r.code != exitFailure {
		t.Fatalf("interrupted copy: %+v", r)
	}
	r = h.exec(t.Context(), "", false, "queue", "cancel", "2")
	if r.code != exitOK {
		t.Fatalf("cancel: %+v", r)
	}
	latency.Store(0)
	r = h.exec(t.Context(), "", false, "ls", "-a", "slow:/")
	if r.stdout != "copy\n" {
		t.Errorf("after cancel: %q", r.stdout)
	}
	r = h.exec(t.Context(), "", false, "queue", "cancel", "9")
	if r.code != exitFailure || !strings.Contains(r.stderr, "no job 9") {
		t.Errorf("cancel unknown: %+v", r)
	}
}

func TestDisplay(t *testing.T) {
	for in, want := range map[string]string{
		"plain":        "plain",
		"tab\there":    `tab\x09here`,
		"esc\x1b[31m":  `esc\x1b[31m`,
		"bad\xffbyte":  `bad\xffbyte`,
		"日本語":          "日本語",
		"new\nline":    `new\x0aline`,
		"\u0085marker": `\xc2\x85marker`,
	} {
		if got := display(in); got != want {
			t.Errorf("display(%q) = %q, want %q", in, got, want)
		}
	}
}
