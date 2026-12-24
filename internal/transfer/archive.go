package transfer

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// packDirectory writes the contents of dir to w as a zip file. Like the
// reference client, it follows symbolic links, because the format it shares
// with other clients has no way to send them.
func packDirectory(ctx context.Context, w io.Writer, dir string) (numBytes, numFiles int64, err error) {
	root, err := os.Stat(dir)
	if err != nil {
		return 0, 0, err
	}
	zw := zip.NewWriter(w)

	// parents holds the directories above the current one, to catch links that
	// lead back up.
	var walk func(dir, rel string, parents []os.FileInfo) error
	walk = func(dir, rel string, parents []os.FileInfo) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			file, name := filepath.Join(dir, e.Name()), path.Join(rel, e.Name())
			st, err := os.Stat(file)
			if err != nil {
				return err
			}
			switch {
			case st.IsDir():
				for _, p := range parents {
					if os.SameFile(p, st) {
						return fmt.Errorf("%s links back to a directory that contains it", file)
					}
				}
				if err := walk(file, name, append(parents[:len(parents):len(parents)], st)); err != nil {
					return err
				}
				// The reference client applies permissions as it goes, so one
				// that takes away writing has to come after the contents.
				if _, err := zw.CreateHeader(zipHeader(st, name+"/")); err != nil {
					return err
				}
			case st.Mode().IsRegular():
				n, err := packFile(ctx, zw, st, file, name)
				if err != nil {
					return err
				}
				numBytes += n
				numFiles++
			default:
				return fmt.Errorf("%s is neither a file nor a directory", file)
			}
		}
		return nil
	}
	if err := walk(dir, "", []os.FileInfo{root}); err != nil {
		return 0, 0, err
	}
	return numBytes, numFiles, zw.Close()
}

func packFile(ctx context.Context, zw *zip.Writer, st os.FileInfo, file, name string) (int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	w, err := zw.CreateHeader(zipHeader(st, name))
	if err != nil {
		return 0, err
	}
	return io.Copy(w, ctxReader{ctx, f})
}

func zipHeader(st os.FileInfo, name string) *zip.FileHeader {
	h := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: st.ModTime()}
	h.SetMode(st.Mode())
	return h
}

const (
	// No real directory is nested this deep, or consists of mostly directories.
	maxDepth    = 256
	maxDirs     = 10_000
	maxDirsEach = 10 // for every file
)

// unpacker extracts an archive that comes from the peer, so nothing in it is
// trusted. Entries can't leave root, only files and directories are created,
// and no file is written twice. The user has agreed to a number and total size
// of files, which it may not exceed.
type unpacker struct {
	ctx     context.Context
	root    *os.Root
	dirMask fs.FileMode // what the user's umask leaves of a directory's mode

	bytes, files, dirs int64 // still allowed
}

// unpackDirectory extracts a zip file into dest, which must not exist yet. If
// anything is wrong, it removes dest again.
func unpackDirectory(ctx context.Context, r io.ReaderAt, size int64, dest string, numBytes, numFiles int64) (err error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dest, 0o777); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dest)
		}
	}()
	// Whatever a name says, a Root doesn't open anything outside of it.
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	st, err := root.Stat(".")
	if err != nil {
		return err
	}

	u := &unpacker{ctx: ctx, root: root, dirMask: st.Mode().Perm(), bytes: numBytes, files: numFiles, dirs: maxDirs}
	if numFiles < math.MaxInt64/maxDirsEach-maxDirs {
		u.dirs += numFiles * maxDirsEach
	}
	for _, f := range zr.File {
		if err := u.entry(f); err != nil {
			return fmt.Errorf("unpacking %q: %w", f.Name, err)
		}
	}
	return nil
}

func (u *unpacker) entry(f *zip.File) error {
	name := path.Clean(f.Name)
	mode := f.Mode()
	switch {
	case !filepath.IsLocal(name):
		return errors.New("the path leads out of the directory")
	case strings.Count(name, "/") >= maxDepth:
		return errors.New("too many nested directories")
	case mode.IsDir():
		if err := u.mkdirAll(name); err != nil {
			return err
		}
		if mode.Perm() == 0 {
			return nil // made by a program that doesn't record it
		}
		// Always leave the owner in, so that the contents can be written.
		return u.root.Chmod(name, mode.Perm()&u.dirMask|0o700)
	case !mode.IsRegular():
		return errors.New("not a file or a directory")
	}
	if err := u.mkdirAll(path.Dir(name)); err != nil {
		return err
	}
	return u.file(f, name, mode.Perm())
}

// mkdirAll is like Root.MkdirAll, but counts what it creates.
func (u *unpacker) mkdirAll(name string) error {
	if name == "." {
		return nil
	}
	for i := 0; i <= len(name); i++ {
		if i < len(name) && name[i] != '/' {
			continue
		}
		err := u.root.Mkdir(name[:i], 0o777)
		switch {
		case errors.Is(err, fs.ErrExist):
			if st, err := u.root.Lstat(name[:i]); err != nil {
				return err
			} else if !st.IsDir() {
				return errors.New("there is a file of that name already")
			}
		case err != nil:
			return err
		default:
			if u.dirs--; u.dirs < 0 {
				return errors.New("too many directories")
			}
		}
	}
	return nil
}

func (u *unpacker) file(f *zip.File, name string, perm fs.FileMode) error {
	if u.files--; u.files < 0 {
		return errors.New("there are more files than the sender said")
	}
	if perm == 0 {
		perm = 0o666
	}
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := u.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	// The header may lie about the size, so count what really comes out. Read
	// one byte more than allowed, since only the end reveals a bad checksum.
	limit := u.bytes
	if limit < math.MaxInt64 {
		limit++
	}
	n, err := io.Copy(out, io.LimitReader(ctxReader{u.ctx, in}, limit))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if u.bytes -= n; u.bytes < 0 {
		return errors.New("the contents are larger than the sender said")
	}
	return nil
}
