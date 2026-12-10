package sftp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"

	"samuelks.com/switchyard/internal/vfs"
)

const (
	defaultChunk = 32 << 10  // read and write size every server accepts
	maxChunk     = 256 << 10 // largest read or write sent, whatever the server allows
	maxPacket    = 1 << 20   // largest packet accepted from the server
	inFlight     = 4 << 20   // bytes of reads or writes outstanding per file
)

// statusError is a STATUS response other than OK. It matches the vfs sentinel its code
// corresponds to; FAILURE matches none, so callers look at the paths involved to tell
// what went wrong.
type statusError struct {
	code uint32
	msg  string
}

func (e *statusError) Error() string {
	if e.msg != "" {
		return "sftp: " + e.msg
	}
	names := map[uint32]string{
		fxEOF: "end of file", fxNoSuchFile: "no such file", fxPermissionDenied: "permission denied",
		fxFailure: "failure", fxBadMessage: "bad message", fxNoConnection: "no connection",
		fxConnectionLost: "connection lost", fxOpUnsupported: "operation unsupported",
	}
	if n, ok := names[e.code]; ok {
		return "sftp: " + n
	}
	return fmt.Sprintf("sftp: status %d", e.code)
}

func (e *statusError) Is(target error) bool {
	switch e.code {
	case fxNoSuchFile:
		return target == vfs.ErrNotExist
	case fxPermissionDenied:
		return target == vfs.ErrPermission
	case fxBadMessage:
		return target == vfs.ErrInvalid
	case fxNoConnection, fxConnectionLost:
		return target == vfs.ErrConnection
	case fxOpUnsupported:
		return target == vfs.ErrNotSupported
	}
	return false
}

// isFailure reports whether err is the generic FAILURE status, which OpenSSH sends for
// most errno values (EEXIST, ENOTEMPTY, ENOTDIR, ...).
func isFailure(err error) bool {
	se, ok := errors.AsType[*statusError](err)
	return ok && se.code == fxFailure
}

// client speaks SFTP version 3 over one session. Requests are pipelined: any number of
// goroutines may send requests, and a single receive loop hands each response to its
// caller. A request whose context ends is forgotten; its late response is dropped.
type client struct {
	rw   io.ReadWriteCloser
	exts map[string]string
	// Read and write sizes, from limits@openssh.com when the server has it.
	maxRead, maxWrite int
	stopped           chan struct{} // the receive loop has returned

	wmu sync.Mutex // serializes packet writes

	mu      sync.Mutex
	next    uint32
	pending map[uint32]chan response
	closing bool
	err     error         // why the client stopped
	done    chan struct{} // closed when the client stops
}

type response struct {
	typ byte
	d   decoder // the payload after the request ID
}

// newClient starts a client on rw, which it owns from then on.
func newClient(ctx context.Context, rw io.ReadWriteCloser) (*client, error) {
	c := &client{
		rw:       rw,
		maxRead:  defaultChunk,
		maxWrite: defaultChunk,
		pending:  make(map[uint32]chan response),
		done:     make(chan struct{}),
		stopped:  make(chan struct{}),
	}
	stop := context.AfterFunc(ctx, func() { rw.Close() })
	err := c.handshake()
	if !stop() || err != nil {
		rw.Close()
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, vfs.Mark(fmt.Errorf("sftp: start session: %w", err), vfs.ErrConnection)
	}
	go c.loop()
	if _, ok := c.exts["limits@openssh.com"]; ok {
		if err := c.limits(ctx); err != nil {
			c.close()
			return nil, err
		}
	}
	return c, nil
}

func (c *client) handshake() error {
	if _, err := c.rw.Write(frame(buffer{0, 0, 0, 0, fxpInit}.uint32(3))); err != nil {
		return err
	}
	typ, payload, err := readPacket(c.rw)
	if err != nil {
		return err
	}
	if typ != fxpVersion {
		return fmt.Errorf("unexpected packet type %d", typ)
	}
	d := decoder{b: payload}
	if v := d.uint32(); v < 3 {
		return fmt.Errorf("server speaks SFTP version %d, want 3", v)
	}
	c.exts = make(map[string]string)
	for len(d.b) > 0 && d.err == nil {
		name, data := d.string(), d.string()
		c.exts[name] = data
	}
	return d.err
}

func (c *client) limits(ctx context.Context) error {
	r, err := c.extended(ctx, "limits@openssh.com", nil)
	if err != nil {
		return err
	}
	r.uint64() // max packet length
	read, write := r.uint64(), r.uint64()
	if r.err != nil {
		return r.err
	}
	if read > 0 {
		c.maxRead = int(min(read, maxChunk)) //nolint:gosec // capped at maxChunk
	}
	if write > 0 {
		c.maxWrite = int(min(write, maxChunk)) //nolint:gosec // capped at maxChunk
	}
	return nil
}

func (c *client) has(ext string) bool {
	_, ok := c.exts[ext]
	return ok
}

// frame fills in the length of a packet built after a 4-byte placeholder.
func frame(b buffer) []byte {
	binary.BigEndian.PutUint32(b, uint32(len(b)-4)) //nolint:gosec // packets are far below 4 GiB
	return b
}

func readPacket(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:4])
	if n < 1 || n > maxPacket {
		return 0, nil, fmt.Errorf("sftp: packet length %d out of range", n)
	}
	payload := make([]byte, n-1)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[4], payload, nil
}

func (c *client) loop() {
	defer close(c.stopped)
	for {
		typ, payload, err := readPacket(c.rw)
		if err != nil {
			c.stop(err)
			return
		}
		d := decoder{b: payload}
		id := d.uint32()
		if d.err != nil {
			c.stop(d.err)
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ok {
			ch <- response{typ: typ, d: d}
		}
	}
}

// stop records why the client stopped and wakes every waiting request.
func (c *client) stop(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	if c.closing {
		c.err = vfs.ErrClosed
	} else {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		c.err = vfs.Mark(fmt.Errorf("sftp: connection lost: %w", err), vfs.ErrConnection)
	}
	close(c.done)
}

// alive reports whether the client can still send requests.
func (c *client) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// close shuts the session down and waits for the receive loop.
func (c *client) close() {
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	c.rw.Close()
	<-c.stopped
	c.stop(vfs.ErrClosed)
}

// call is a request waiting for its response.
type call struct {
	id uint32
	ch chan response
}

// begin starts a request packet of type typ: a length placeholder, the type, and a new
// request ID.
func (c *client) begin(typ byte) (uint32, buffer) {
	c.mu.Lock()
	c.next++
	id := c.next
	c.mu.Unlock()
	return id, buffer{0, 0, 0, 0, typ}.uint32(id)
}

// send sends a request built with begin.
func (c *client) send(ctx context.Context, id uint32, b buffer) (*call, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cl := &call{id: id, ch: make(chan response, 1)}
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	c.pending[id] = cl.ch
	c.mu.Unlock()
	c.wmu.Lock()
	_, err := c.rw.Write(frame(b))
	c.wmu.Unlock()
	if err != nil {
		c.forget(cl)
		c.stop(err)
		c.mu.Lock()
		err = c.err
		c.mu.Unlock()
		return nil, err
	}
	return cl, nil
}

// wait waits for cl's response.
func (c *client) wait(ctx context.Context, cl *call) (response, error) {
	select {
	case r := <-cl.ch:
		return r, nil
	case <-ctx.Done():
		c.forget(cl)
		return response{}, ctx.Err()
	case <-c.done:
		select {
		case r := <-cl.ch:
			return r, nil
		default:
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return response{}, c.err
	}
}

// forget drops cl; a response that arrives later is discarded.
func (c *client) forget(cl *call) {
	c.mu.Lock()
	delete(c.pending, cl.id)
	c.mu.Unlock()
}

func (c *client) do(ctx context.Context, id uint32, b buffer) (response, error) {
	cl, err := c.send(ctx, id, b)
	if err != nil {
		return response{}, err
	}
	return c.wait(ctx, cl)
}

// Response decoding.

func (r response) statusErr() error {
	code, msg := r.d.uint32(), r.d.string()
	if r.d.err != nil {
		return r.d.err
	}
	if code == fxOK {
		return nil
	}
	return &statusError{code: code, msg: msg}
}

func (r response) unexpected() error {
	return fmt.Errorf("sftp: unexpected response type %d", r.typ)
}

func (r response) status() error {
	if r.typ != fxpStatus {
		return r.unexpected()
	}
	return r.statusErr()
}

func (r response) handle() (string, error) {
	switch r.typ {
	case fxpHandle:
		h := r.d.string()
		return h, r.d.err
	case fxpStatus:
		return "", r.failure()
	}
	return "", r.unexpected()
}

func (r response) attrs() (attrs, error) {
	switch r.typ {
	case fxpAttrs:
		a := r.d.attrs()
		return a, r.d.err
	case fxpStatus:
		return attrs{}, r.failure()
	}
	return attrs{}, r.unexpected()
}

// nameEntry is one entry of a NAME response.
type nameEntry struct {
	name, long string
	attrs      attrs
}

func (r response) names() ([]nameEntry, error) {
	switch r.typ {
	case fxpName:
		n := r.d.uint32()
		out := make([]nameEntry, 0, min(n, 1024))
		for i := uint32(0); i < n && r.d.err == nil; i++ {
			e := nameEntry{name: r.d.string(), long: r.d.string()}
			e.attrs = r.d.attrs()
			out = append(out, e)
		}
		return out, r.d.err
	case fxpStatus:
		err := r.statusErr()
		if se, ok := errors.AsType[*statusError](err); ok && se.code == fxEOF {
			return nil, io.EOF
		}
		if err == nil {
			err = r.unexpected()
		}
		return nil, err
	}
	return nil, r.unexpected()
}

func (r response) data() ([]byte, error) {
	switch r.typ {
	case fxpData:
		b := r.d.bytes()
		return b, r.d.err
	case fxpStatus:
		err := r.statusErr()
		if se, ok := errors.AsType[*statusError](err); ok && se.code == fxEOF {
			return nil, io.EOF
		}
		if err == nil {
			err = r.unexpected()
		}
		return nil, err
	}
	return nil, r.unexpected()
}

// failure decodes a STATUS where another response was expected; OK there is an error.
func (r response) failure() error {
	if err := r.statusErr(); err != nil {
		return err
	}
	return r.unexpected()
}

// Requests.

func (c *client) pathReq(ctx context.Context, typ byte, p string) (response, error) {
	id, b := c.begin(typ)
	return c.do(ctx, id, b.string(p))
}

func (c *client) handleReq(ctx context.Context, typ byte, h string) (response, error) {
	id, b := c.begin(typ)
	return c.do(ctx, id, b.string(h))
}

func (c *client) stat(ctx context.Context, p string) (attrs, error) {
	r, err := c.pathReq(ctx, fxpStat, p)
	if err != nil {
		return attrs{}, err
	}
	return r.attrs()
}

func (c *client) lstat(ctx context.Context, p string) (attrs, error) {
	r, err := c.pathReq(ctx, fxpLstat, p)
	if err != nil {
		return attrs{}, err
	}
	return r.attrs()
}

func (c *client) fstat(ctx context.Context, h string) (attrs, error) {
	r, err := c.handleReq(ctx, fxpFstat, h)
	if err != nil {
		return attrs{}, err
	}
	return r.attrs()
}

func (c *client) setstat(ctx context.Context, p string, a attrs) error {
	id, b := c.begin(fxpSetstat)
	r, err := c.do(ctx, id, b.string(p).attrs(a))
	if err != nil {
		return err
	}
	return r.status()
}

func (c *client) fsetstat(ctx context.Context, h string, a attrs) error {
	id, b := c.begin(fxpFsetstat)
	r, err := c.do(ctx, id, b.string(h).attrs(a))
	if err != nil {
		return err
	}
	return r.status()
}

func (c *client) open(ctx context.Context, p string, flags uint32, a attrs) (string, error) {
	id, b := c.begin(fxpOpen)
	r, err := c.do(ctx, id, b.string(p).uint32(flags).attrs(a))
	if err != nil {
		return "", err
	}
	return r.handle()
}

func (c *client) closeHandle(ctx context.Context, h string) error {
	r, err := c.handleReq(ctx, fxpClose, h)
	if err != nil {
		return err
	}
	return r.status()
}

// closeLater closes h without waiting for the answer, for handles whose close result
// doesn't matter (readers, directories, abandoned writes).
func (c *client) closeLater(h string) {
	id, b := c.begin(fxpClose)
	if cl, err := c.send(context.Background(), id, b.string(h)); err == nil {
		c.forget(cl)
	}
}

func (c *client) sendRead(ctx context.Context, h string, off int64, n int) (*call, error) {
	id, b := c.begin(fxpRead)
	return c.send(ctx, id, b.string(h).int64(off).uint32(uint32(n))) //nolint:gosec // n is at most maxChunk
}

func (c *client) sendWrite(ctx context.Context, h string, off int64, data []byte) (*call, error) {
	id, b := c.begin(fxpWrite)
	b = append(b, make([]byte, 0, len(h)+16+len(data))...)
	return c.send(ctx, id, b.string(h).int64(off).bytes(data))
}

func (c *client) opendir(ctx context.Context, p string) (string, error) {
	r, err := c.pathReq(ctx, fxpOpendir, p)
	if err != nil {
		return "", err
	}
	return r.handle()
}

// readdir returns the next batch of entries, or io.EOF at the end.
func (c *client) readdir(ctx context.Context, h string) ([]nameEntry, error) {
	r, err := c.handleReq(ctx, fxpReaddir, h)
	if err != nil {
		return nil, err
	}
	return r.names()
}

func (c *client) pathStatus(ctx context.Context, typ byte, p string) error {
	r, err := c.pathReq(ctx, typ, p)
	if err != nil {
		return err
	}
	return r.status()
}

func (c *client) remove(ctx context.Context, p string) error {
	return c.pathStatus(ctx, fxpRemove, p)
}

func (c *client) rmdir(ctx context.Context, p string) error {
	return c.pathStatus(ctx, fxpRmdir, p)
}

func (c *client) mkdir(ctx context.Context, p string) error {
	id, b := c.begin(fxpMkdir)
	r, err := c.do(ctx, id, b.string(p).attrs(attrs{}))
	if err != nil {
		return err
	}
	return r.status()
}

// oneName decodes a NAME response with a single entry.
func oneName(r response) (string, error) {
	names, err := r.names()
	if errors.Is(err, io.EOF) || err == nil && len(names) != 1 {
		return "", errShortPacket
	}
	if err != nil {
		return "", err
	}
	return names[0].name, nil
}

func (c *client) realpath(ctx context.Context, p string) (string, error) {
	r, err := c.pathReq(ctx, fxpRealpath, p)
	if err != nil {
		return "", err
	}
	return oneName(r)
}

func (c *client) readlink(ctx context.Context, p string) (string, error) {
	r, err := c.pathReq(ctx, fxpReadlink, p)
	if err != nil {
		return "", err
	}
	return oneName(r)
}

func (c *client) twoPaths(ctx context.Context, typ byte, a, b string) error {
	id, buf := c.begin(typ)
	r, err := c.do(ctx, id, buf.string(a).string(b))
	if err != nil {
		return err
	}
	return r.status()
}

// rename renames without replacing an existing destination (on OpenSSH and most
// servers).
func (c *client) rename(ctx context.Context, from, to string) error {
	return c.twoPaths(ctx, fxpRename, from, to)
}

// symlink creates link pointing at target. OpenSSH, and every server written to work
// with its client, takes the target first, the reverse of the draft.
func (c *client) symlink(ctx context.Context, target, link string) error {
	return c.twoPaths(ctx, fxpSymlink, target, link)
}

// extended sends an extended request and returns the reply's payload; a STATUS reply
// of OK gives an empty payload.
func (c *client) extended(ctx context.Context, name string, payload buffer) (*decoder, error) {
	id, b := c.begin(fxpExtended)
	b = append(b.string(name), payload...)
	r, err := c.do(ctx, id, b)
	if err != nil {
		return nil, err
	}
	switch r.typ {
	case fxpExtendedReply:
		return &r.d, nil
	case fxpStatus:
		return &decoder{}, r.statusErr()
	}
	return nil, r.unexpected()
}

func (c *client) posixRename(ctx context.Context, from, to string) error {
	_, err := c.extended(ctx, "posix-rename@openssh.com", buffer{}.string(from).string(to))
	return err
}

func (c *client) hardlink(ctx context.Context, from, to string) error {
	_, err := c.extended(ctx, "hardlink@openssh.com", buffer{}.string(from).string(to))
	return err
}

func (c *client) fsync(ctx context.Context, h string) error {
	_, err := c.extended(ctx, "fsync@openssh.com", buffer{}.string(h))
	return err
}

// copyData copies from the read handle's offset to its end into the write handle.
func (c *client) copyData(ctx context.Context, rh, wh string) error {
	_, err := c.extended(ctx, "copy-data", buffer{}.string(rh).uint64(0).uint64(0).string(wh).uint64(0))
	return err
}

// checkFile asks the server for the checksum of file p with algo, by its protocol name.
func (c *client) checkFile(ctx context.Context, p, algo string) ([]byte, error) {
	r, err := c.extended(ctx, "check-file-name", buffer{}.string(p).string(algo).uint64(0).uint64(0).uint32(0))
	if err != nil {
		return nil, err
	}
	used := r.string()
	sum := r.b
	if r.err != nil {
		return nil, r.err
	}
	if used != algo {
		return nil, fmt.Errorf("server hashed with %s, not %s: %w", used, algo, vfs.ErrNotSupported)
	}
	return sum, nil
}

// statvfs asks statvfs@openssh.com for the space of the volume holding p.
func (c *client) statvfs(ctx context.Context, p string) (vfs.Usage, error) {
	r, err := c.extended(ctx, "statvfs@openssh.com", buffer{}.string(p))
	if err != nil {
		return vfs.Usage{}, err
	}
	r.uint64() // f_bsize
	frsize, blocks, bfree, bavail := r.uint64(), r.uint64(), r.uint64(), r.uint64()
	if r.err != nil {
		return vfs.Usage{}, r.err
	}
	size := func(n uint64) int64 {
		if frsize == 0 || n > math.MaxInt64/frsize {
			return -1
		}
		return int64(n * frsize) //nolint:gosec // checked above
	}
	return vfs.Usage{Total: size(blocks), Free: size(bfree), Avail: size(bavail)}, nil
}

// idNames asks users-groups-by-id@openssh.com for user and group names; unknown IDs
// get "".
func (c *client) idNames(ctx context.Context, uids, gids []uint32) ([]string, []string, error) {
	ids := func(v []uint32) []byte {
		var b buffer
		for _, id := range v {
			b = b.uint32(id)
		}
		return b
	}
	r, err := c.extended(ctx, "users-groups-by-id@openssh.com", buffer{}.bytes(ids(uids)).bytes(ids(gids)))
	if err != nil {
		return nil, nil, err
	}
	list := func(b []byte, n int) []string {
		d := decoder{b: b}
		out := make([]string, n)
		for i := range out {
			out[i] = d.string()
		}
		if d.err != nil {
			return make([]string, n)
		}
		return out
	}
	users, groups := r.bytes(), r.bytes()
	if r.err != nil {
		return nil, nil, r.err
	}
	return list(users, len(uids)), list(groups, len(gids)), nil
}

// parseLong extracts the link count, owner, and group from an "ls -l" style long name,
// or reports false if it doesn't look like one.
func parseLong(long string) (links, owner, group string, ok bool) {
	f := strings.Fields(long)
	if len(f) < 8 || len(f[0]) < 10 || !strings.ContainsAny(f[0][:1], "-dlcbps") {
		return "", "", "", false
	}
	return f[1], f[2], f[3], true
}
