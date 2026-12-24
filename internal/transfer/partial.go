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

	"golang.org/x/sys/unix"
)

const (
	// partialSuffix marks what is left of an interrupted transfer.
	partialSuffix = ".wormhole-part"

	maxName = 255 // bytes in a file name

	// privateMode is for a file on its way to replacing one that others may not
	// be allowed to read.
	privateMode = 0o600
)

// partialPath returns where a transfer to dest keeps what has arrived.
func partialPath(dest string) string {
	dir, base := filepath.Split(dest)
	n := min(len(base), maxName-len(partialSuffix))
	if base[:n]+partialSuffix == base {
		n-- // or it would be dest itself
	}
	for n > 0 && n < len(base) && !utf8.RuneStart(base[n]) {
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
// It is locked, so that no other transfer resumes from it. And no transfer
// removes the file of another.
type partFile struct {
	f      *os.File
	path   string    // empty once it has been stored
	size   int64     // bytes written
	hasher hash.Hash // over those bytes, once stream has passed them on
}

func createPart(dest destination) (*partFile, error) {
	const flags = os.O_RDWR | os.O_CREATE | os.O_EXCL
	mode := os.FileMode(0o666)
	if dest.replace {
		mode = privateMode
	}
	path := partialPath(dest.path)
	f, err := os.OpenFile(path, flags, mode)
	if errors.Is(err, fs.ErrExist) {
		path = hiddenPath(filepath.Dir(dest.path))
		f, err = os.OpenFile(path, flags, mode)
	}
	if err != nil {
		return nil, err
	}
	// Someone who wants to resume may just be finding out that it is empty.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	return &partFile{f: f, path: path, hasher: sha256.New()}, nil
}

// lockPartial opens the partial file at path, unless it is in use or someone
// else could have made it.
func lockPartial(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		err = fmt.Errorf("%q is in use by another transfer", path)
	}
	var st os.FileInfo
	if err == nil {
		st, err = f.Stat()
	}
	if err == nil {
		sys := st.Sys().(*syscall.Stat_t)
		switch {
		case !st.Mode().IsRegular():
			err = fmt.Errorf("%q is not a regular file", path)
		case sys.Uid != uint32(os.Geteuid()):
			err = fmt.Errorf("%q belongs to another user, who could still change it", path)
		case sys.Nlink > 1:
			err = fmt.Errorf("%q is also there under another name", path)
		case !isAt(f, path):
			// The other transfer finished with it just before we got it.
			err = fs.ErrNotExist
		}
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

// isAt tells whether f is the file that path names.
func isAt(f *os.File, path string) bool {
	st, err := f.Stat()
	if err != nil {
		return false
	}
	now, err := os.Lstat(path)
	return err == nil && os.SameFile(st, now)
}

// resumePart opens what an earlier transfer to dest left, if it could be the
// start of a file of the given size.
func resumePart(ctx context.Context, dest string, size int64) (*partFile, error) {
	path := partialPath(dest)
	f, st, err := lockPartial(path)
	if err != nil {
		return nil, err
	}
	p := &partFile{f: f, path: path, hasher: sha256.New()}
	if st.Size() == 0 || st.Size() > size {
		err = fmt.Errorf("%q doesn't fit the offered file", path)
	} else if p.size, err = io.Copy(p.hasher, ctxReader{ctx, f}); err == nil && p.size != st.Size() {
		err = fmt.Errorf("another program is changing %q", path)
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
		_ = p.f.Chmod(dest.mode) // some file systems can't
	}
	// The sender may delete its copy once we confirm.
	if err := p.f.Sync(); err != nil {
		return err
	}
	if !isAt(p.f, p.path) {
		return fmt.Errorf("another program has moved or replaced %q", p.path)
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

// close ends the use of the file. If the transfer failed and can be resumed, it
// keeps what arrived and returns where that is.
func (p *partFile) close(resumable bool) (kept string) {
	defer p.f.Close()
	if p.path == "" || !isAt(p.f, p.path) {
		return ""
	}
	if resumable && p.size > 0 {
		return p.path
	}
	_ = os.Remove(p.path)
	return ""
}

// moveNew renames a file or directory, but doesn't replace anything.
func moveNew(from, to string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if err == nil {
		return nil
	}
	if err != unix.EINVAL && err != unix.ENOSYS {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	// Some network file systems can't do that. A link doesn't replace anything
	// either.
	err = os.Link(from, to)
	if err == nil {
		_ = os.Remove(from)
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return err
	}
	// Directories have no hard links. This leaves a gap, but only between two
	// steps.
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
