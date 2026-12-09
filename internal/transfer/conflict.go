package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

type conflictAction int

const (
	actWrite     conflictAction = iota // write to path, which is free
	actOverwrite                       // replace the entry at path
	actSkip                            // leave the destination alone
	actContinue                        // append to path from offset
)

type resolution struct {
	action conflictAction
	path   string
	offset int64
}

// timeTolerance is how far apart two mtimes can be and still count as equal, covering
// backends that store whole seconds.
const timeTolerance = time.Second

// resolveConflict decides what to do about de, an existing entry at t's destination.
func (j *job) resolveConflict(ctx context.Context, c *taskConns, t *task, de vfs.Entry) (resolution, error) {
	src := t.src
	if sameEntry(t, de) {
		if j.spec.Conflict != ConflictRename {
			return resolution{}, vfs.PathError(t.op.String(), de.Path, errors.Join(vfs.ErrExist, errors.New("source and destination are the same")))
		}
	}
	policy := j.spec.Conflict
	if policy == ConflictAsk {
		var err error
		if policy, err = j.askConflict(ctx, c, t, de); err != nil {
			return resolution{}, err
		}
	}
	isDir := de.IsDir()
	exists := vfs.PathError(t.op.String(), de.Path, vfs.ErrExist)
	overwrite := func() (resolution, error) {
		if isDir {
			return resolution{}, vfs.PathError(t.op.String(), de.Path, errors.Join(vfs.ErrIsDir, errors.New("won't replace a directory")))
		}
		return resolution{action: actOverwrite, path: de.Path}, nil
	}
	switch policy {
	case ConflictOverwrite:
		return overwrite()
	case ConflictSkip:
		return resolution{action: actSkip}, nil
	case ConflictSkipSame:
		if !isDir && de.Size == src.Size && sameTime(de.ModTime, src.ModTime) {
			return resolution{action: actSkip}, nil
		}
		return overwrite()
	case ConflictNewer:
		if !src.ModTime.IsZero() && src.ModTime.After(de.ModTime.Add(timeTolerance)) {
			return overwrite()
		}
		return resolution{action: actSkip}, nil
	case ConflictRename:
		p, err := j.freeName(ctx, c.dst, t.dstPath)
		if err != nil {
			return resolution{}, err
		}
		return resolution{action: actWrite, path: p}, nil
	case ConflictContinue:
		return j.continueAt(ctx, c, t, de)
	}
	return resolution{}, exists
}

func sameTime(a, b time.Time) bool {
	d := a.Sub(b)
	return d > -timeTolerance && d < timeTolerance
}

// askConflict asks which policy to apply to this conflict.
func (j *job) askConflict(ctx context.Context, c *taskConns, t *task, de vfs.Entry) (ConflictPolicy, error) {
	choices := []string{ConflictOverwrite.String(), ConflictSkip.String(), ConflictRename.String()}
	if canContinue(c, t, de) {
		choices = append(choices, ConflictContinue.String())
	}
	ans, err := j.ask(ctx, registry.Prompt{
		Key:   "transfer.conflict",
		Kind:  registry.PromptChoice,
		Title: "Destination exists",
		Message: fmt.Sprintf("%s already exists (%s, modified %s).\nSource: %s (%s, modified %s).",
			de.Path, describeSize(de), de.ModTime.Format(time.DateTime),
			t.srcPath, describeSize(t.src), t.src.ModTime.Format(time.DateTime)),
		Choices:         choices,
		Default:         ConflictSkip.String(),
		AllowApplyToAll: true,
	})
	if errors.Is(err, registry.ErrNoAnswer) {
		return ConflictFail, nil
	}
	if err != nil {
		return 0, err
	}
	p, err := ParseConflictPolicy(ans.Choice)
	if err != nil || p == ConflictAsk {
		return 0, fmt.Errorf("conflict answer %q: %w", ans.Choice, vfs.ErrInvalid)
	}
	return p, nil
}

func describeSize(e vfs.Entry) string {
	if e.IsDir() {
		return "directory"
	}
	return strconv.FormatInt(e.Size, 10) + " bytes"
}

func canContinue(c *taskConns, t *task, de vfs.Entry) bool {
	return t.op == opCopy && de.Type == vfs.TypeFile && de.Size < t.src.Size &&
		c.src.Info().Caps.OpenOffset && c.dst.Info().Caps.CreateOffset
}

// tailCheck is how much of a smaller destination is compared with the source before
// appending to it.
const tailCheck = 64 << 10

// continueAt resolves ConflictContinue: append to a smaller destination after checking
// that its tail matches the source.
func (j *job) continueAt(ctx context.Context, c *taskConns, t *task, de vfs.Entry) (resolution, error) {
	switch {
	case t.op != opCopy || de.IsDir():
		return resolution{}, vfs.PathError(t.op.String(), de.Path, vfs.ErrExist)
	case de.Size == t.src.Size:
		return resolution{action: actSkip}, nil
	case de.Size > t.src.Size:
		return resolution{}, fmt.Errorf("continue %s: destination is larger than the source: %w", de.Path, vfs.ErrExist)
	case !canContinue(c, t, de):
		return resolution{}, fmt.Errorf("continue %s: backends can't write at an offset: %w", de.Path, vfs.ErrNotSupported)
	}
	n := min(de.Size, tailCheck)
	a, err := readRange(ctx, c.src, t.srcPath, de.Size-n, n)
	if err != nil {
		return resolution{}, err
	}
	b, err := readRange(ctx, c.dst, de.Path, de.Size-n, n)
	if err != nil {
		return resolution{}, err
	}
	if !bytes.Equal(a, b) {
		return resolution{}, fmt.Errorf("continue %s: destination is not a prefix of the source: %w", de.Path, vfs.ErrExist)
	}
	return resolution{action: actContinue, path: de.Path, offset: de.Size}, nil
}

func readRange(ctx context.Context, fsys vfs.FS, p string, off, n int64) ([]byte, error) {
	r, err := fsys.Open(ctx, p, vfs.OpenOptions{Offset: off, Length: n})
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// freeName returns the first "name (N).ext" next to p that doesn't exist and that no
// other task of the job has claimed.
func (j *job) freeName(ctx context.Context, dst vfs.FS, p string) (string, error) {
	dir, name := vfs.Split(p)
	base, ext := splitExt(name)
	for i := 1; i < 10000; i++ {
		cand := vfs.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
		j.r.mu.Lock()
		taken := j.reserved[cand]
		j.r.mu.Unlock()
		if taken {
			continue
		}
		_, err := dst.Stat(ctx, cand)
		if err == nil {
			continue
		}
		if !errors.Is(err, vfs.ErrNotExist) {
			return "", err
		}
		j.r.mu.Lock()
		taken = j.reserved[cand]
		j.reserved[cand] = true
		j.r.mu.Unlock()
		if !taken {
			return cand, nil
		}
	}
	return "", vfs.PathError("rename", p, vfs.ErrExist)
}

// splitExt splits "report.final.pdf" into "report.final" and ".pdf". A leading dot is part
// of the name, not an extension.
func splitExt(name string) (string, string) {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return name, ""
	}
	return name[:i], name[i:]
}
