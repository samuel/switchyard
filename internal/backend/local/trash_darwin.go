package local

import (
	"errors"
	"os"
	"runtime"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"samuelks.com/switchyard/internal/vfs"
)

// newTrash uses Finder's trash through NSFileManager unless a trash directory is set.
func newTrash(opts Options) trasher {
	if opts.TrashDir != "" {
		return newXDGTrash(opts.TrashDir)
	}
	return nsTrash{}
}

// nsTrash trashes through NSFileManager, so Finder's Put Back works.
type nsTrash struct{}

// Foundation constants.
const (
	nsTrashDirectory          = 102
	nsUserDomainMask          = 1
	nsFileNoSuchFileError     = 4
	nsFileReadNoSuchFileError = 260
	nsFileReadNoPermission    = 257
	nsFileWriteNoPermission   = 513
	nsFileWriteOutOfSpace     = 640
	nsFeatureUnsupported      = 3328
)

var (
	foundationOnce sync.Once
	errFoundation  error
	cls            struct{ pool, fileManager, str, url objc.ID }
	sel            struct {
		alloc, init, drain, defaultManager, trashItem, urlForDirectory, fileURLWithPath,
		stringWithUTF8String, path, utf8String, code, domain, localizedDescription objc.SEL
	}
)

func loadFoundation() error {
	foundationOnce.Do(func() {
		const path = "/System/Library/Frameworks/Foundation.framework/Foundation"
		if _, err := purego.Dlopen(path, purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
			errFoundation = err
			return
		}
		cls.pool = objc.ID(objc.GetClass("NSAutoreleasePool"))
		cls.fileManager = objc.ID(objc.GetClass("NSFileManager"))
		cls.str = objc.ID(objc.GetClass("NSString"))
		cls.url = objc.ID(objc.GetClass("NSURL"))
		sel.alloc = objc.RegisterName("alloc")
		sel.init = objc.RegisterName("init")
		sel.drain = objc.RegisterName("drain")
		sel.defaultManager = objc.RegisterName("defaultManager")
		sel.trashItem = objc.RegisterName("trashItemAtURL:resultingItemURL:error:")
		sel.urlForDirectory = objc.RegisterName("URLForDirectory:inDomain:appropriateForURL:create:error:")
		sel.fileURLWithPath = objc.RegisterName("fileURLWithPath:")
		sel.stringWithUTF8String = objc.RegisterName("stringWithUTF8String:")
		sel.path = objc.RegisterName("path")
		sel.utf8String = objc.RegisterName("UTF8String")
		sel.code = objc.RegisterName("code")
		sel.domain = objc.RegisterName("domain")
		sel.localizedDescription = objc.RegisterName("localizedDescription")
	})
	return errFoundation
}

// withFoundation runs fn on a locked OS thread inside an autorelease pool, which releases
// the autoreleased objects fn creates.
func withFoundation(fn func(fm objc.ID) error) error {
	if err := loadFoundation(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := cls.pool.Send(sel.alloc).Send(sel.init)
	defer pool.Send(sel.drain)
	return fn(cls.fileManager.Send(sel.defaultManager))
}

func fileURL(osp string) (objc.ID, error) {
	str := cls.str.Send(sel.stringWithUTF8String, osp)
	if str == 0 {
		return 0, vfs.ErrInvalid // not valid UTF-8
	}
	return cls.url.Send(sel.fileURLWithPath, str), nil
}

func goString(id objc.ID) string {
	if id == 0 {
		return ""
	}
	return objc.Send[string](id, sel.utf8String)
}

// nsError converts an NSError to an error marked with the matching vfs sentinel.
func nsError(e objc.ID) error {
	if e == 0 {
		return errors.New("unknown Foundation error")
	}
	code := objc.Send[int](e, sel.code)
	err := errors.New(goString(e.Send(sel.localizedDescription)))
	switch goString(e.Send(sel.domain)) {
	case "NSPOSIXErrorDomain":
		return mapErr(&os.SyscallError{Syscall: err.Error(), Err: syscall.Errno(code)}) //nolint:gosec // errno values are small and positive
	case "NSCocoaErrorDomain":
		switch code {
		case nsFileNoSuchFileError, nsFileReadNoSuchFileError:
			return vfs.Mark(err, vfs.ErrNotExist)
		case nsFileReadNoPermission, nsFileWriteNoPermission:
			return vfs.Mark(err, vfs.ErrPermission)
		case nsFileWriteOutOfSpace:
			return vfs.Mark(err, vfs.ErrQuota)
		case nsFeatureUnsupported:
			return vfs.Mark(err, vfs.ErrNotSupported)
		}
	}
	return err
}

// canTrash asks Foundation for the trash of osp's volume, creating it if the volume
// supports one.
func (nsTrash) canTrash(osp string) (bool, error) {
	err := withFoundation(func(fm objc.ID) error {
		url, err := fileURL(osp)
		if err != nil {
			return err
		}
		var nserr objc.ID
		if fm.Send(sel.urlForDirectory, nsTrashDirectory, nsUserDomainMask, url, true, &nserr) == 0 {
			return nsError(nserr)
		}
		return nil
	})
	if errors.Is(err, vfs.ErrNotSupported) {
		return false, nil
	}
	return err == nil, err
}

func (nsTrash) trash(osp string) (string, error) {
	var trashed string
	err := withFoundation(func(fm objc.ID) error {
		url, err := fileURL(osp)
		if err != nil {
			return err
		}
		var result, nserr objc.ID
		if !objc.Send[bool](fm, sel.trashItem, url, &result, &nserr) {
			return nsError(nserr)
		}
		if result != 0 {
			trashed = goString(result.Send(sel.path))
		}
		return nil
	})
	return trashed, err
}
