package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/vfs"
)

// httpError is an unexpected HTTP status.
type httpError struct {
	code   int
	status string
}

func (e httpError) Error() string { return "HTTP " + e.status }

// maxRenewals bounds URL renewals within one attempt.
const maxRenewals = 3

// download fetches the job's DownloadSource into t.dstPath through a partial file,
// resuming with a Range request when the server supports it and renewing an expired URL.
func (j *job) download(ctx context.Context, dst vfs.FS, t *task) error {
	j.r.mu.Lock()
	src := *j.spec.Download
	j.r.mu.Unlock()
	srcEntry := vfs.Entry{Type: vfs.TypeFile, Size: max(src.Size, 0)}
	t.src = srcEntry

	final := t.dstPath
	res := resolution{action: actWrite, path: final}
	renamer, canRename := vfs.As[vfs.Renamer](dst)
	if rp, ok := replayed(t); ok {
		res = rp
		_, ferr := dst.Stat(ctx, rp.path)
		_, perr := dst.Stat(ctx, rp.path+j.r.opts.PartialSuffix)
		if ferr == nil && canRename && errors.Is(perr, vfs.ErrNotExist) {
			return nil // the earlier run renamed the finished file into place
		}
		if ferr == nil {
			res.action = actOverwrite
		}
	} else if de, err := dst.Stat(ctx, final); err == nil {
		c := &taskConns{dst: dst}
		if res, err = j.resolveDownloadConflict(ctx, c, t, de); err != nil {
			return err
		}
	} else if !errors.Is(err, vfs.ErrNotExist) {
		return err
	}
	if res.action == actSkip {
		return errSkip
	}
	final = res.path

	target := final
	var offset int64
	if canRename {
		target = final + j.r.opts.PartialSuffix
		if pe, err := dst.Stat(ctx, target); err == nil && pe.Type == vfs.TypeFile && src.Ranged && dst.Info().Caps.CreateOffset {
			offset = pe.Size
		}
		j.trackPartial(t, target, true)
	}
	partial := ""
	if canRename {
		partial = target
	}
	if err := j.recordStart(t, res, partial); err != nil {
		return err
	}

	resp, err := j.fetch(ctx, &src, offset)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if offset > 0 && resp.StatusCode == http.StatusOK {
		offset = 0 // the server sent everything
	}
	if size := contentSize(resp, offset); size >= 0 && size != t.size {
		j.r.mu.Lock()
		j.progress.BytesTotal += size - t.size
		t.size = size
		j.r.mu.Unlock()
	}
	j.setBytes(t, offset)
	w, err := dst.Create(ctx, target, vfs.CreateOptions{Offset: offset, Size: t.size, Extra: j.spec.Options, Secrets: j.spec.Secrets})
	if err != nil {
		return err
	}
	if _, err := io.CopyBuffer(countWriter{w: w, j: j, t: t}, resp.Body, make([]byte, 256<<10)); err != nil {
		if canRename && ctx.Err() == nil {
			w.Close() // keep the partial for a retry; the copy error is the one to report
		} else {
			w.Abort() //nolint:errcheck // the copy error is the one worth reporting
		}
		return scrubURL(err)
	}
	if err := w.Close(); err != nil {
		return err
	}
	if !canRename {
		return nil
	}
	if res.action == actOverwrite {
		err = vfs.RenameReplace(ctx, dst, target, final)
	} else {
		err = renamer.Rename(ctx, target, final, vfs.RenameOptions{})
	}
	if err != nil {
		return err
	}
	j.trackPartial(t, target, false)
	return nil
}

func (j *job) resolveDownloadConflict(ctx context.Context, c *taskConns, t *task, de vfs.Entry) (resolution, error) {
	if j.spec.Conflict == ConflictContinue {
		return resolution{}, fmt.Errorf("continue %s: not supported for downloads: %w", de.Path, vfs.ErrNotSupported)
	}
	return j.resolveConflict(ctx, c, t, de)
}

// fetch requests src from offset, renewing the URL when the server says it expired. The
// renewed source replaces the job's, so retries use it too.
func (j *job) fetch(ctx context.Context, src *action.DownloadSource, offset int64) (*http.Response, error) {
	for renewals := 0; ; renewals++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL.Reveal(), nil)
		if err != nil {
			return nil, errors.New("invalid download URL")
		}
		for k, v := range src.Headers {
			req.Header.Set(k, v.Reveal())
		}
		if offset > 0 {
			req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
		}
		resp, err := j.r.opts.HTTPClient.Do(req)
		if err != nil {
			return nil, scrubURL(err)
		}
		switch {
		case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent && rangeStart(resp) == offset:
			return resp, nil
		case expired(resp.StatusCode) && src.RenewToken != "" && renewals < maxRenewals:
			resp.Body.Close()
			if err := j.renew(ctx, src); err != nil {
				return nil, err
			}
			continue
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNotFound, http.StatusGone:
			return nil, fmt.Errorf("download: %w (%w)", vfs.ErrNotExist, httpError{resp.StatusCode, resp.Status})
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, fmt.Errorf("download: %w (%w)", vfs.ErrPermission, httpError{resp.StatusCode, resp.Status})
		case http.StatusPartialContent:
			return nil, fmt.Errorf("download: server returned the wrong range: %w", httpError{resp.StatusCode, resp.Status})
		}
		return nil, fmt.Errorf("download: %w", httpError{resp.StatusCode, resp.Status})
	}
}

func expired(code int) bool {
	return code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusGone
}

// renew asks the issuing backend for a fresh source.
func (j *job) renew(ctx context.Context, src *action.DownloadSource) error {
	if j.spec.DownloadSite == "" {
		return errors.New("download URL expired and no site can renew it")
	}
	fsys, release, err := j.r.opts.Conns.Acquire(ctx, j.spec.DownloadSite)
	if err != nil {
		return err
	}
	defer release()
	rn, ok := vfs.As[action.DownloadRenewer](fsys)
	if !ok {
		return fmt.Errorf("download URL expired: %w", vfs.ErrNotSupported)
	}
	fresh, err := rn.RenewDownload(ctx, src.RenewToken)
	if err != nil {
		return fmt.Errorf("renew download: %w", err)
	}
	j.log.Info("download URL renewed")
	j.r.mu.Lock()
	*j.spec.Download = fresh
	j.r.mu.Unlock()
	*src = fresh
	return nil
}

// rangeStart returns the first byte of a 206 response's Content-Range, or -1.
func rangeStart(resp *http.Response) int64 {
	cr := resp.Header.Get("Content-Range") // "bytes 100-199/200"
	rest, ok := strings.CutPrefix(cr, "bytes ")
	if !ok {
		return -1
	}
	start, _, ok := strings.Cut(rest, "-")
	if !ok {
		return -1
	}
	n, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// contentSize returns the full size of the resource, or -1 when unknown.
func contentSize(resp *http.Response, offset int64) int64 {
	if resp.StatusCode == http.StatusPartialContent {
		cr := resp.Header.Get("Content-Range")
		if _, total, ok := strings.Cut(cr, "/"); ok && total != "*" {
			if n, err := strconv.ParseInt(total, 10, 64); err == nil {
				return n
			}
		}
		if resp.ContentLength >= 0 {
			return offset + resp.ContentLength
		}
		return -1
	}
	return resp.ContentLength
}

// scrubURL drops the request URL from net/http errors: signed URLs are secrets.
func scrubURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("download: %s: %w", ue.Op, ue.Err)
	}
	return err
}
