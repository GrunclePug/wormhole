package transfer

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
)

// packDirectory writes the contents of dir to w as a zip file. Like the
// reference client, it follows symbolic links, because the format it shares
// with other clients has no way to send them.
func packDirectory(w io.Writer, dir string) (numBytes, numFiles int64, err error) {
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
				if _, err := zw.CreateHeader(zipHeader(st, name+"/")); err != nil {
					return err
				}
				if err := walk(file, name, append(parents[:len(parents):len(parents)], st)); err != nil {
					return err
				}
			case st.Mode().IsRegular():
				n, err := packFile(zw, st, file, name)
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

func packFile(zw *zip.Writer, st os.FileInfo, file, name string) (int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	w, err := zw.CreateHeader(zipHeader(st, name))
	if err != nil {
		return 0, err
	}
	return io.Copy(w, f)
}

func zipHeader(st os.FileInfo, name string) *zip.FileHeader {
	h := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: st.ModTime()}
	h.SetMode(st.Mode())
	return h
}

// unpackDirectory extracts a zip file into dest, which must not exist yet. The
// archive comes from the peer, so nothing in it is trusted: entries can't leave
// dest, only files and directories are created, none is written twice, and the
// total may not exceed maxBytes, the size the user agreed to. If anything is
// wrong, dest is removed again.
func unpackDirectory(r io.ReaderAt, size int64, dest string, maxBytes int64) (err error) {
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

	left := maxBytes
	for _, f := range zr.File {
		n, err := unpackEntry(root, f, left)
		if err != nil {
			return fmt.Errorf("unpacking %q: %w", f.Name, err)
		}
		left -= n
	}
	return nil
}

func unpackEntry(root *os.Root, f *zip.File, maxBytes int64) (int64, error) {
	name := path.Clean(f.Name)
	if !filepath.IsLocal(name) {
		return 0, errors.New("the path leads out of the directory")
	}
	mode := f.Mode()
	if mode.IsDir() {
		// Always leave the owner in, so that the contents can be written.
		if err := root.MkdirAll(path.Dir(name), 0o777); err != nil {
			return 0, err
		}
		err := root.Mkdir(name, dirPerm(mode))
		if errors.Is(err, fs.ErrExist) {
			err = nil
		}
		return 0, err
	}
	if !mode.IsRegular() {
		return 0, errors.New("not a file or a directory")
	}

	if err := root.MkdirAll(path.Dir(name), 0o777); err != nil {
		return 0, err
	}
	perm := mode.Perm()
	if perm == 0 {
		perm = 0o666
	}
	in, err := f.Open()
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return 0, err
	}
	// The header may lie about the size, so count what really comes out.
	n, err := io.Copy(out, io.LimitReader(in, maxBytes+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	if n > maxBytes {
		return n, errors.New("the contents are larger than the sender said")
	}
	return n, nil
}

func dirPerm(mode fs.FileMode) fs.FileMode {
	if mode.Perm() == 0 {
		return 0o777
	}
	return mode.Perm() | 0o700
}
