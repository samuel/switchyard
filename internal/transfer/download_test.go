package transfer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/secret"
)

const issuerSite = "mem://issuer"

// fileServer serves data at /file, requiring ?sig=<valid>. It optionally honors Range
// and can cut the first response short.
type fileServer struct {
	data   string
	ranged bool

	mu       sync.Mutex
	valid    string
	cutOnce  bool // drop the connection halfway through the next full response
	requests []http.Header
	queries  []string
}

func (s *fileServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests = append(s.requests, r.Header.Clone())
	s.queries = append(s.queries, r.URL.RawQuery)
	valid := s.valid
	cut := s.cutOnce
	s.cutOnce = false
	s.mu.Unlock()

	if r.URL.Path != "/file" {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("sig") != valid {
		http.Error(w, "expired", http.StatusForbidden)
		return
	}
	body := s.data
	if rng := r.Header.Get("Range"); s.ranged && rng != "" {
		start, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-"))
		if err != nil || start > len(s.data) {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		body = s.data[start:]
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(start)+"-"+strconv.Itoa(len(s.data)-1)+"/"+strconv.Itoa(len(s.data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	if cut {
		w.Write([]byte(body[:len(body)/2])) //nolint:errcheck // the client sees the short body
		w.(http.Flusher).Flush()
		return // shorter than Content-Length: the server drops the connection
	}
	w.Write([]byte(body)) //nolint:errcheck // nothing to do if the client went away
}

func (s *fileServer) headers() []http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// renewer is a backend that issues fresh signed URLs.
type renewer struct {
	*mem.FS
	base string
	srv  *fileServer

	mu    sync.Mutex
	count int
}

func (r *renewer) RenewDownload(_ context.Context, token string) (action.DownloadSource, error) {
	if token != "tok" {
		return action.DownloadSource{}, errors.New("bad token")
	}
	r.mu.Lock()
	r.count++
	sig := "fresh" + strconv.Itoa(r.count)
	r.mu.Unlock()
	r.srv.mu.Lock()
	r.srv.valid = sig
	r.srv.mu.Unlock()
	return action.DownloadSource{
		URL: secret.New(r.base + "/file?sig=" + sig), Name: "out.bin",
		Size: int64(len(r.srv.data)), Ranged: r.srv.ranged, RenewToken: "tok",
	}, nil
}

func startServer(t *testing.T, srv *fileServer) string {
	t.Helper()
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts.URL
}

func downloadSpec(base, sig string, srv *fileServer) Spec {
	return Spec{
		Kind: KindDownload, Dest: loc(dstSite, "/d"),
		Download: &action.DownloadSource{
			URL: secret.New(base + "/file?sig=" + sig), Name: "out.bin",
			Size: int64(len(srv.data)), Ranged: srv.ranged, RenewToken: "tok",
		},
		DownloadSite: issuerSite,
	}
}

func TestDownloadResume(t *testing.T) {
	for _, ranged := range []bool{true, false} {
		t.Run("ranged="+strconv.FormatBool(ranged), func(t *testing.T) {
			e := newEnv(t)
			mkdirs(t, e.dst, "/d")
			srv := &fileServer{data: strings.Repeat("0123456789abcdef", mib/16), ranged: ranged, valid: "ok", cutOnce: true}
			base := startServer(t, srv)
			st := e.run(downloadSpec(base, "ok", srv))
			wantState(t, st, StateCompleted)
			if got := readFile(t, e.dst, "/d/out.bin"); got != srv.data {
				t.Errorf("content differs (%d bytes, want %d)", len(got), len(srv.data))
			}
			wantTree(t, e.dst, "/d", "out.bin="+srv.data)
			reqs := srv.headers()
			if len(reqs) != 2 {
				t.Fatalf("%d requests, want 2", len(reqs))
			}
			rng := reqs[1].Get("Range")
			if ranged && rng == "" {
				t.Error("retry did not resume with a Range request")
			}
			if !ranged && rng != "" {
				t.Errorf("Range %q sent to a server without range support", rng)
			}
			if st.Progress.Bytes != int64(len(srv.data)) || st.Progress.BytesTotal != int64(len(srv.data)) {
				t.Errorf("bytes %d of %d", st.Progress.Bytes, st.Progress.BytesTotal)
			}
		})
	}
}

func TestDownloadRenew(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.dst, "/d")
	srv := &fileServer{data: "payload", ranged: true, valid: "current"}
	base := startServer(t, srv)
	rn := &renewer{FS: mem.New(), base: base, srv: srv}
	e.conns.set(issuerSite, rn)
	st := e.run(downloadSpec(base, "stale", srv))
	wantState(t, st, StateCompleted)
	wantTree(t, e.dst, "/d", "out.bin=payload")
	if rn.count != 1 {
		t.Errorf("%d renewals, want 1", rn.count)
	}
}

func TestDownloadRenewUnsupported(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.dst, "/d")
	srv := &fileServer{data: "payload", valid: "current"}
	base := startServer(t, srv)
	e.conns.set(issuerSite, mem.New()) // not a DownloadRenewer
	st := e.run(downloadSpec(base, "stale", srv))
	wantState(t, st, StateFailed)
	if len(st.Errors) != 1 || !strings.Contains(st.Errors[0].Err, "unsupported") {
		t.Errorf("errors %+v", st.Errors)
	}
	wantTree(t, e.dst, "/d")
}

func TestDownloadNotFound(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.dst, "/d")
	srv := &fileServer{data: "payload", valid: "ok"}
	base := startServer(t, srv)
	spec := downloadSpec(base, "ok", srv)
	spec.Download.URL = secret.New(base + "/missing?sig=ok")
	st := e.run(spec)
	wantState(t, st, StateFailed)
	if n := len(srv.headers()); n != 1 {
		t.Errorf("%d requests: a 404 should not be retried", n)
	}
	if len(st.Errors) != 1 || st.Errors[0].Attempts != 1 {
		t.Errorf("errors %+v", st.Errors)
	}
}

// lockedBuffer is a bytes.Buffer safe for concurrent writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestNoSecretsInLogs(t *testing.T) {
	const (
		sig    = "SIGSECRET"
		header = "HDRSECRET"
		option = "OPTSECRET"
	)
	var logs lockedBuffer
	e := newEnv(t)
	e.opts.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.opts.MaxRetries = 1
	mkdirs(t, e.dst, "/d")

	srv := &fileServer{data: "payload", ranged: true, valid: "current"}
	base := startServer(t, srv)
	rn := &renewer{FS: mem.New(), base: base, srv: srv}
	e.conns.set(issuerSite, rn)

	// A download that renews and succeeds.
	ok := downloadSpec(base, sig, srv)
	ok.Download.Headers = map[string]secret.Value{"Authorization": secret.New("Bearer " + header)}
	ok.Secrets = map[string]secret.Value{"token": secret.New(option)}

	// A download whose server is gone, so net/http reports an error carrying the URL.
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	bad := downloadSpec(deadURL, sig, srv)
	bad.DestName = "bad.bin"
	bad.DownloadSite = ""
	bad.Secrets = ok.Secrets

	r := e.runner()
	okState := wait(t, r, submit(t, r, ok))
	badState := wait(t, r, submit(t, r, bad))
	r.Close()

	wantState(t, okState, StateCompleted)
	wantState(t, badState, StateFailed)
	if len(badState.Errors) == 0 {
		t.Fatal("no task error for the failed download")
	}
	var text strings.Builder
	text.WriteString(logs.String())
	for _, st := range []JobState{okState, badState} {
		text.WriteString(st.Err)
		for _, te := range st.Errors {
			text.WriteString(te.Path + te.Err)
		}
	}
	for _, s := range []string{sig, header, option} {
		if strings.Contains(text.String(), s) {
			t.Errorf("%s leaked:\n%s", s, text.String())
		}
	}
	if !strings.Contains(logs.String(), "renewed") {
		t.Errorf("logs missing the renewal:\n%s", logs.String())
	}
}
