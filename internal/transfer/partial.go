package transfer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	// partialSuffix marks what is left of an interrupted transfer.
	partialSuffix = ".wormhole-part"

	maxName = 255 // bytes in a file name
)

// partialPath returns where a transfer to dest keeps what has arrived.
func partialPath(dest string) string {
	dir, base := filepath.Split(dest)
	n := min(len(base), maxName-len(partialSuffix))
	for n < len(base) && !utf8.RuneStart(base[n]) {
		n--
	}
	return filepath.Join(dir, base[:n]+partialSuffix)
}

// hiddenPath returns an unused name in dir.
func hiddenPath(dir string) string {
	return filepath.Join(dir, ".wormhole-"+strings.ToLower(rand.Text())+".part")
}

// partFile is a file on its way in. It is where partialPath says, so that even
// a crash leaves something to resume from. If that name is taken, by a transfer
// that was interrupted or is still running, it is at a hiddenPath instead.
//
// It is locked, so that no other transfer resumes from it or removes it.
type partFile struct {
	f      *os.File
	path   string    // empty once it has been stored
	size   int64     // bytes written
	hasher hash.Hash // over those bytes, once stream has passed them on
}

func createPart(dest string) (*partFile, error) {
	const flags = os.O_RDWR | os.O_CREATE | os.O_EXCL
	path := partialPath(dest)
	f, err := os.OpenFile(path, flags, 0o666)
	if errors.Is(err, fs.ErrExist) {
		path = hiddenPath(filepath.Dir(dest))
		f, err = os.OpenFile(path, flags, 0o666)
	}
	if err != nil {
		return nil, err
	}
	// Someone who wants to resume may just be finding out that it is empty.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	return &partFile{f: f, path: path, hasher: sha256.New()}, nil
}

// lockPartial opens the partial file at path, unless it is in use.
func lockPartial(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	switch {
	case err != nil:
	case !st.Mode().IsRegular():
		err = fmt.Errorf("%q is not a regular file", path)
	case errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), syscall.EWOULDBLOCK):
		err = fmt.Errorf("%q is in use by another transfer", path)
	default:
		// The other transfer may have finished with it just before we got it.
		var now os.FileInfo
		if now, err = os.Lstat(path); err == nil && !os.SameFile(st, now) {
			err = fs.ErrNotExist
		}
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

// resumePart opens what an earlier transfer to dest left, if it could be the
// start of a file of the given size.
func resumePart(ctx context.Context, dest string, size int64) (*partFile, error) {
	path := partialPath(dest)
	f, st, err := lockPartial(path)
	if err != nil {
		return nil, err
	}
	p := &partFile{f: f, path: path, size: st.Size(), hasher: sha256.New()}
	if p.size == 0 || p.size > size {
		err = fmt.Errorf("%q doesn't fit the offered file", path)
	} else {
		_, err = io.Copy(p.hasher, ctxReader{ctx, f})
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return p, nil
}

func (p *partFile) Write(b []byte) (int, error) {
	n, err := p.f.Write(b)
	p.size += int64(n)
	return n, err
}

// store moves the finished file into place.
func (p *partFile) store(dest destination) error {
	if dest.replace {
		if st, err := os.Lstat(dest.path); err == nil {
			_ = p.f.Chmod(st.Mode().Perm())
		}
	}
	// The sender may delete its copy once we confirm.
	if err := p.f.Sync(); err != nil {
		return err
	}
	move := moveNew
	if dest.replace {
		move = os.Rename
	}
	err := move(p.path, dest.path)
	if errors.Is(err, fs.ErrExist) {
		err = fmt.Errorf("%q appeared during the transfer, so what arrived is in %q", dest.path, p.path)
		p.path = ""
	}
	if err != nil {
		return err
	}
	p.path = ""
	syncDir(filepath.Dir(dest.path))
	return nil
}

// close ends the use of the file. If the transfer to dest failed and can be
// resumed, it returns where the user finds what arrived.
func (p *partFile) close(dest string, resumable bool) (kept string) {
	defer p.f.Close()
	if p.path == "" {
		return ""
	}
	partial := partialPath(dest)
	if resumable && p.size > 0 {
		if p.path == partial {
			return partial
		}
		// Of two that were interrupted, the larger one is worth more.
		if old, st, err := lockPartial(partial); err == nil {
			defer old.Close()
			if st.Size() < p.size {
				_ = os.Remove(partial)
			}
		}
		if moveNew(p.path, partial) == nil {
			return partial
		}
	}
	_ = os.Remove(p.path)
	return ""
}

// moveNew renames a file or directory, but doesn't replace anything.
func moveNew(from, to string) error {
	err := os.Link(from, to)
	if err == nil {
		_ = os.Remove(from)
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return err
	}
	// Directories and some file systems have no hard links. This leaves a gap,
	// but only between two steps.
	if exists(to) {
		return fs.ErrExist
	}
	return os.Rename(from, to)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// syncDir makes a rename in dir survive a power failure, where possible.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// checkSpace returns an error if the file system of dir can't hold size more
// bytes.
func checkSpace(dir string, size uint64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return nil // then we'll see
	}
	if free := st.Bavail * uint64(st.Bsize); size > free {
		return fmt.Errorf("there is not enough space in %q: it has %s left, and this needs %s",
			dir, FormatBytes(int64(free)), FormatBytes(int64(min(size, math.MaxInt64))))
	}
	return nil
}

// tempFile creates a temporary file in dir that is already unlinked, so it goes
// away with the process whatever happens.
func tempFile(dir string) (*os.File, error) {
	f, err := os.CreateTemp(dir, ".wormhole-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// spoolDir is where to keep what we send. What people send can be large, and
// /tmp is often in memory.
func spoolDir() string {
	if dir := os.Getenv("TMPDIR"); dir != "" {
		return dir
	}
	if st, err := os.Stat("/var/tmp"); err == nil && st.IsDir() {
		return "/var/tmp"
	}
	return os.TempDir()
}

// ctxReader stops when ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
