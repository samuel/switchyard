package sftp

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"time"
)

// SFTP version 3 packet types (draft-ietf-secsh-filexfer-02).
const (
	fxpInit          = 1
	fxpVersion       = 2
	fxpOpen          = 3
	fxpClose         = 4
	fxpRead          = 5
	fxpWrite         = 6
	fxpLstat         = 7
	fxpFstat         = 8
	fxpSetstat       = 9
	fxpFsetstat      = 10
	fxpOpendir       = 11
	fxpReaddir       = 12
	fxpRemove        = 13
	fxpMkdir         = 14
	fxpRmdir         = 15
	fxpRealpath      = 16
	fxpStat          = 17
	fxpRename        = 18
	fxpReadlink      = 19
	fxpSymlink       = 20
	fxpStatus        = 101
	fxpHandle        = 102
	fxpData          = 103
	fxpName          = 104
	fxpAttrs         = 105
	fxpExtended      = 200
	fxpExtendedReply = 201
)

// Open flags.
const (
	fxfRead  = 0x01
	fxfWrite = 0x02
	fxfCreat = 0x08
	fxfTrunc = 0x10
	fxfExcl  = 0x20
)

// Attribute flags.
const (
	attrSize        = 0x01
	attrUIDGID      = 0x02
	attrPermissions = 0x04
	attrACModTime   = 0x08
	attrExtended    = 0x80000000
)

// Status codes.
const (
	fxOK               = 0
	fxEOF              = 1
	fxNoSuchFile       = 2
	fxPermissionDenied = 3
	fxFailure          = 4
	fxBadMessage       = 5
	fxNoConnection     = 6
	fxConnectionLost   = 7
	fxOpUnsupported    = 8
)

// POSIX file type bits in the permissions attribute.
const (
	sIFMT   = 0o170000
	sIFIFO  = 0o010000
	sIFCHR  = 0o020000
	sIFDIR  = 0o040000
	sIFBLK  = 0o060000
	sIFREG  = 0o100000
	sIFLNK  = 0o120000
	sIFSOCK = 0o140000
	sISUID  = 0o4000
	sISGID  = 0o2000
	sISVTX  = 0o1000
)

// attrs is the version 3 ATTRS structure. flags says which fields are present.
type attrs struct {
	flags    uint32
	size     uint64
	uid, gid uint32
	perm     uint32
	atime    uint32
	mtime    uint32
}

func (a *attrs) setSize(n int64) {
	a.flags |= attrSize
	a.size = uint64(n) //nolint:gosec // sizes are never negative
}

func (a *attrs) setPerm(m fs.FileMode) {
	a.flags |= attrPermissions
	a.perm = fromMode(m)
}

// setTimes sets both times; version 3 can't set one without the other. Times outside
// the 32-bit range are clamped.
func (a *attrs) setTimes(atime, mtime time.Time) {
	a.flags |= attrACModTime
	a.atime, a.mtime = unixTime(atime), unixTime(mtime)
}

func unixTime(t time.Time) uint32 {
	return uint32(min(max(t.Unix(), 0), 1<<32-1)) //nolint:gosec // clamped to the uint32 range
}

// mode converts permissions to an fs.FileMode with type bits.
func (a attrs) mode() fs.FileMode {
	m := fs.FileMode(a.perm & 0o777)
	if a.perm&sISUID != 0 {
		m |= fs.ModeSetuid
	}
	if a.perm&sISGID != 0 {
		m |= fs.ModeSetgid
	}
	if a.perm&sISVTX != 0 {
		m |= fs.ModeSticky
	}
	switch a.perm & sIFMT {
	case sIFDIR:
		m |= fs.ModeDir
	case sIFLNK:
		m |= fs.ModeSymlink
	case sIFCHR:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case sIFBLK:
		m |= fs.ModeDevice
	case sIFIFO:
		m |= fs.ModeNamedPipe
	case sIFSOCK:
		m |= fs.ModeSocket
	}
	return m
}

// fromMode converts permission bits, without type bits, to the protocol's form.
func fromMode(m fs.FileMode) uint32 {
	p := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		p |= sISUID
	}
	if m&fs.ModeSetgid != 0 {
		p |= sISGID
	}
	if m&fs.ModeSticky != 0 {
		p |= sISVTX
	}
	return p
}

// buffer builds a packet payload.
type buffer []byte

func (b buffer) uint32(v uint32) buffer { return binary.BigEndian.AppendUint32(b, v) }
func (b buffer) uint64(v uint64) buffer { return binary.BigEndian.AppendUint64(b, v) }
func (b buffer) int64(v int64) buffer   { return b.uint64(uint64(v)) } //nolint:gosec // offsets are never negative

func (b buffer) string(s string) buffer {
	return append(b.uint32(uint32(len(s))), s...) //nolint:gosec // packets are far below 4 GiB
}

func (b buffer) bytes(s []byte) buffer {
	return append(b.uint32(uint32(len(s))), s...) //nolint:gosec // packets are far below 4 GiB
}

func (b buffer) attrs(a attrs) buffer {
	b = b.uint32(a.flags &^ attrExtended)
	if a.flags&attrSize != 0 {
		b = b.uint64(a.size)
	}
	if a.flags&attrUIDGID != 0 {
		b = b.uint32(a.uid).uint32(a.gid)
	}
	if a.flags&attrPermissions != 0 {
		b = b.uint32(a.perm)
	}
	if a.flags&attrACModTime != 0 {
		b = b.uint32(a.atime).uint32(a.mtime)
	}
	return b
}

var errShortPacket = errors.New("sftp: malformed packet")

// decoder reads a packet payload. The first error sticks; reads after it return zero
// values.
type decoder struct {
	b   []byte
	err error
}

func (d *decoder) take(n int) []byte {
	if d.err != nil {
		return nil
	}
	if n < 0 || len(d.b) < n {
		d.err = errShortPacket
		return nil
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v
}

func (d *decoder) uint32() uint32 {
	if v := d.take(4); v != nil {
		return binary.BigEndian.Uint32(v)
	}
	return 0
}

func (d *decoder) uint64() uint64 {
	if v := d.take(8); v != nil {
		return binary.BigEndian.Uint64(v)
	}
	return 0
}

func (d *decoder) bytes() []byte {
	n := d.uint32()
	if d.err != nil {
		return nil
	}
	if uint64(n) > uint64(len(d.b)) {
		d.err = errShortPacket
		return nil
	}
	return d.take(int(n))
}

func (d *decoder) string() string { return string(d.bytes()) }

func (d *decoder) attrs() attrs {
	a := attrs{flags: d.uint32()}
	if a.flags&attrSize != 0 {
		a.size = d.uint64()
	}
	if a.flags&attrUIDGID != 0 {
		a.uid, a.gid = d.uint32(), d.uint32()
	}
	if a.flags&attrPermissions != 0 {
		a.perm = d.uint32()
	}
	if a.flags&attrACModTime != 0 {
		a.atime, a.mtime = d.uint32(), d.uint32()
	}
	if a.flags&attrExtended != 0 {
		n := d.uint32()
		for i := uint32(0); i < n && d.err == nil; i++ {
			d.bytes()
			d.bytes()
		}
	}
	return a
}
