package vfstest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"samuelks.com/switchyard/internal/vfs"
)

var streamTests = []test{
	{name: "CanceledContext", fn: testCanceledContext},
	{name: "CancelMidRead", fn: testCancelMidRead},
	{name: "CancelMidList", fn: testCancelMidList},
	{name: "CancelBeforeClose", fn: testCancelBeforeClose},
	{name: "WriterCloseAbort", fn: testWriterCloseAbort},
	{name: "ReaderClose", fn: testReaderClose},
	{name: "ListEarlyBreak", fn: testListEarlyBreak},
	{name: "Concurrent", fn: testConcurrent},
}

func testCanceledContext(t *testing.T, h *harness) {
	h.write(h.path("f"), []byte("x"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := h.fs.Stat(ctx, h.dir)
	wantErr(t, "stat", err, context.Canceled)
	for _, err := range h.fs.List(ctx, h.dir) {
		wantErr(t, "list", err, context.Canceled)
	}
	if r, err := h.fs.Open(ctx, h.path("f"), vfs.OpenOptions{}); err == nil {
		_, err = io.ReadAll(r)
		r.Close()
		wantErr(t, "read", err, context.Canceled)
	} else {
		wantErr(t, "open", err, context.Canceled)
	}
	if w, err := h.fs.Create(ctx, h.path("g"), vfs.CreateOptions{}); err == nil {
		wantErr(t, "close", w.Close(), context.Canceled)
	} else {
		wantErr(t, "create", err, context.Canceled)
	}
	wantErr(t, "mkdir", h.fs.Mkdir(ctx, h.path("d")), context.Canceled)
	wantErr(t, "remove", h.fs.Remove(ctx, h.path("f")), context.Canceled)
	h.wantNotExist(h.path("g"))
	h.wantNotExist(h.path("d"))
	h.wantContent(h.path("f"), []byte("x"))
}

func testCancelMidRead(t *testing.T, h *harness) {
	const size = 4 << 20
	p := h.path("big")
	h.write(p, pattern(size))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := h.fs.Open(ctx, p, vfs.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Read(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	cancel()
	n, err := readAllCtx(r, size)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("read after cancel: got %v after %d bytes, want context.Canceled", err, n)
	}
}

func testCancelMidList(t *testing.T, h *harness) {
	for i := range 5 {
		h.write(h.path(fmt.Sprintf("f%d", i)), nil)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var entries int
	var gotErr error
	for _, err := range h.fs.List(ctx, h.dir) {
		if gotErr != nil {
			t.Errorf("list yielded after error %v", gotErr)
			break
		}
		if err != nil {
			gotErr = err
			continue
		}
		entries++
		if entries == 1 {
			cancel()
		}
	}
	if entries != 1 {
		t.Errorf("listed %d entries after cancel, want the error next", entries-1)
	}
	wantErr(t, "list after cancel", gotErr, context.Canceled)
}

func testCancelBeforeClose(t *testing.T, h *harness) {
	p := h.path("f")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, err := h.fs.Create(ctx, p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	cancel()
	wantErr(t, "close after cancel", w.Close(), context.Canceled)
	if err := w.Abort(); err != nil {
		t.Errorf("abort after failed close: %v", err)
	}
	h.wantNotExist(p)
}

func testWriterCloseAbort(t *testing.T, h *harness) {
	ctx := t.Context()
	p := h.path("committed")
	w, err := h.fs.Create(ctx, p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("second close: %v", err)
	}
	if err := w.Abort(); err != nil {
		t.Errorf("abort after close: %v", err)
	}
	if _, err := w.Write([]byte("y")); err == nil {
		t.Error("write after close succeeded")
	}
	h.wantContent(p, []byte("x"))

	p = h.path("aborted")
	w, err = h.fs.Create(ctx, p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("close after abort: %v", err)
	}
	if err := w.Abort(); err != nil {
		t.Errorf("second abort: %v", err)
	}
	h.wantNotExist(p)
}

func testReaderClose(t *testing.T, h *harness) {
	p := h.path("f")
	h.write(p, pattern(100<<10))
	// Closing before EOF, and reading after close.
	r, err := h.fs.Open(t.Context(), p, vfs.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 10)); err == nil {
		t.Error("read after close succeeded")
	}
}

func testListEarlyBreak(t *testing.T, h *harness) {
	for i := range 20 {
		h.write(h.path(fmt.Sprintf("f%02d", i)), nil)
	}
	for range 3 {
		for _, err := range h.fs.List(t.Context(), h.dir) {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if got := h.list(h.dir); len(got) != 20 {
		t.Errorf("listed %d entries after early breaks, want 20", len(got))
	}
}

func testConcurrent(t *testing.T, h *harness) {
	const workers, rounds = 8, 10
	ctx := t.Context()
	errs := make(chan error, workers*rounds)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			dir := h.path(fmt.Sprintf("w%d", w))
			if err := h.fs.Mkdir(ctx, dir); err != nil {
				errs <- err
				return
			}
			for i := range rounds {
				p := vfs.Join(dir, fmt.Sprintf("f%d", i))
				data := pattern(1000 + w*100 + i)
				if err := h.tryWrite(p, data, vfs.CreateOptions{}); err != nil {
					errs <- err
					continue
				}
				if e, err := h.fs.Stat(ctx, p); err != nil || e.Size != int64(len(data)) {
					errs <- fmt.Errorf("stat %s: %+v, %w", p, e, err)
				}
				if got, err := h.tryRead(p, vfs.OpenOptions{}); err != nil || len(got) != len(data) {
					errs <- fmt.Errorf("read %s: %d bytes, %w", p, len(got), err)
				}
				for _, err := range h.fs.List(ctx, h.dir) {
					if err != nil {
						errs <- err
					}
				}
			}
		})
	}
	// Two iterators held open across the writers.
	wg.Go(func() {
		for _, err := range h.fs.List(ctx, h.dir) {
			if err != nil {
				errs <- err
				return
			}
			for _, err := range h.fs.List(ctx, h.dir) {
				if err != nil {
					errs <- err
				}
			}
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := h.list(h.dir); len(got) != workers {
		t.Errorf("listed %d worker directories, want %d", len(got), workers)
	}
}

// readAllCtx reads until EOF or an error, at most limit bytes.
func readAllCtx(r io.Reader, limit int) (int, error) {
	buf := make([]byte, 1024)
	total := 0
	for total < limit {
		n, err := r.Read(buf)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, errors.New("read limit reached without an error")
}
