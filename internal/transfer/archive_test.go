package transfer

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type entry struct {
	name, contents string
	mode           fs.FileMode
}

// zipOf builds an archive from whatever entries a peer might think of.
func zipOf(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		h.SetMode(e.mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.contents)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDirectory(t *testing.T) {
	src, dst := filepath.Join(t.TempDir(), "project"), t.TempDir()
	write(t, filepath.Join(src, "a.txt"), "a")
	write(t, filepath.Join(src, "sub/deep/run.sh"), "#!/bin/sh")
	write(t, filepath.Join(src, "private/key"), "secret")
	write(t, filepath.Join(src, "empty-file"), "")
	os.MkdirAll(filepath.Join(src, "empty-dir"), 0o755)
	os.Chmod(filepath.Join(src, "sub/deep/run.sh"), 0o755)
	os.Chmod(filepath.Join(src, "private/key"), 0o600)
	os.Chmod(filepath.Join(src, "private"), 0o700)
	write(t, filepath.Join(filepath.Dir(src), "outside"), "linked")
	if err := os.Symlink("../outside", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}

	if sendErr, recvErr := exchange(t, sendPath(t, src+"/"), receiveOptions(dst)); sendErr != nil || recvErr != nil {
		t.Fatalf("%v, %v", sendErr, recvErr)
	}
	got := filepath.Join(dst, "project")
	check(t, filepath.Join(got, "a.txt"), "a")
	check(t, filepath.Join(got, "link"), "linked") // used to be stored under the wrong size
	check(t, filepath.Join(got, "empty-file"), "")
	for path, want := range map[string]fs.FileMode{"sub/deep/run.sh": 0o755, "private/key": 0o600, "private": 0o700, "empty-dir": 0o755} {
		if st, err := os.Stat(filepath.Join(got, path)); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v, %v; want %v", path, st.Mode(), err, want)
		}
	}
}

func TestDirectoryIsNeverMergedIntoAnother(t *testing.T) {
	src, dst := filepath.Join(t.TempDir(), "d"), t.TempDir()
	write(t, filepath.Join(src, "f"), "new")
	write(t, filepath.Join(dst, "d/f"), "old")
	if _, recvErr := exchange(t, sendPath(t, src), receiveOptions(dst)); recvErr == nil {
		t.Fatal("accepted")
	}
	check(t, filepath.Join(dst, "d/f"), "old")
}

func TestPackRejectsWhatCannotBeSent(t *testing.T) {
	t.Run("loop", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "sub/f"), "x")
		os.Symlink("..", filepath.Join(dir, "sub/up"))
		if _, err := OpenPath(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "links back") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("broken link", func(t *testing.T) {
		dir := t.TempDir()
		os.Symlink("nowhere", filepath.Join(dir, "l"))
		if _, err := OpenPath(t.Context(), dir); err == nil {
			t.Fatal("no error")
		}
	})
	t.Run("device", func(t *testing.T) {
		if _, err := OpenPath(t.Context(), "/dev/null"); err == nil {
			t.Fatal("no error")
		}
	})
}

func TestUnpackHostileArchives(t *testing.T) {
	const maxBytes, maxFiles = 100, 2
	var manyDirs []entry
	for i := range maxDirs/100 + 1 {
		manyDirs = append(manyDirs, entry{fmt.Sprintf("%d/%s", i, strings.Repeat("d/", 100)), "", fs.ModeDir | 0o755})
	}
	tests := map[string][]entry{
		"parent":              {{"../evil", "x", 0o644}},
		"parent further down": {{"a/../../evil", "x", 0o644}},
		"absolute":            {{"/tmp/evil-wormhole-test", "x", 0o644}},
		"parent directory":    {{"../evil/", "", fs.ModeDir | 0o755}},
		"symlink":             {{"l", "/etc", fs.ModeSymlink | 0o777}},
		"device":              {{"d", "", fs.ModeDevice | 0o666}},
		"same name twice":     {{"f", "one", 0o644}, {"f", "two", 0o644}},
		"file as directory":   {{"f", "one", 0o644}, {"f/g", "two", 0o644}},
		"directory as file":   {{"f", "one", 0o600}, {"f/", "", fs.ModeDir | 0o755}},
		"bomb":                {{"big", strings.Repeat("0", 1<<20), 0o644}},
		"bomb in pieces":      {{"a", strings.Repeat("0", 60), 0o644}, {"b", strings.Repeat("0", 60), 0o644}},
		"good, then bad":      {{"ok", "fine", 0o644}, {"../evil", "x", 0o644}},
		"too many files":      {{"a", "", 0o644}, {"b", "", 0o644}, {"c", "", 0o644}},
		"too deep":            {{strings.Repeat("d/", 1000) + "f", "x", 0o644}},
		"too many dirs":       manyDirs,
	}
	for name, entries := range tests {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "dest")
			data := zipOf(t, entries...)
			if err := unpackDirectory(t.Context(), bytes.NewReader(data), int64(len(data)), dest, maxBytes, maxFiles); err == nil {
				t.Error("unpacked without complaint")
			}
			if got := list(t, parent); got != "" {
				t.Errorf("left behind: %s", got)
			}
		})
	}
	if _, err := os.Lstat("/tmp/evil-wormhole-test"); err == nil {
		t.Error("wrote outside of the destination")
	}
}

// TestPathThroughALink: link/.. is the directory above the link's target.
func TestPathThroughALink(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "src/wrong"), "")
	write(t, filepath.Join(dir, "a/src/right"), "")
	write(t, filepath.Join(dir, "a/b/x"), "")
	if err := os.Symlink("a/b", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/link/../src": "src: right", "/link/..": "a: b/x src/right", "/link": "link: x", "/link/": "link: x"} {
		src, err := OpenPath(t.Context(), dir+path)
		if err != nil {
			t.Error(err)
			continue
		}
		zr, err := zip.NewReader(src.file, src.size)
		if err != nil {
			t.Fatal(err)
		}
		got := src.offer.Directory.Dirname + ":"
		for _, f := range zr.File {
			if !strings.HasSuffix(f.Name, "/") {
				got += " " + f.Name
			}
		}
		if got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
		src.Close()
	}
}

func TestUnpackObeysUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o027))
	dest := filepath.Join(t.TempDir(), "dest")
	data := zipOf(t, entry{"d/", "", 0o777 | fs.ModeDir}, entry{"d/f", "x", 0o666}, entry{"e/f", "x", 0o777})
	if err := unpackDirectory(t.Context(), bytes.NewReader(data), int64(len(data)), dest, 2, 3); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]fs.FileMode{".": 0o750, "d": 0o750, "d/f": 0o640, "e": 0o750, "e/f": 0o750} {
		if st, err := os.Stat(filepath.Join(dest, name)); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: %v, %v, want %v", name, st.Mode(), err, want)
		}
	}
}

func TestUnpackDropsSpecialPermissions(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dest")
	data := zipOf(t, entry{"tool", "x", 0o755 | fs.ModeSetuid | fs.ModeSetgid})
	if err := unpackDirectory(t.Context(), bytes.NewReader(data), int64(len(data)), dest, math.MaxInt64, 1); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dest, "tool"))
	if err != nil || st.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		t.Fatalf("mode %v, %v", st.Mode(), err)
	}
	check(t, filepath.Join(dest, "tool"), "x") // a limit of MaxInt64 + 1 would be none at all
}

// TestCorruptArchive: only a file that is read to its end has its checksum
// checked, even if it is as large as the limit allows.
func TestCorruptArchive(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateRaw(&zip.FileHeader{Name: "f", Method: zip.Store, CRC32: 1, CompressedSize64: 3, UncompressedSize64: 3})
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("abc"))
	zw.Close()
	dest := filepath.Join(t.TempDir(), "dest")
	if err := unpackDirectory(t.Context(), bytes.NewReader(buf.Bytes()), int64(buf.Len()), dest, 3, 1); !errors.Is(err, zip.ErrChecksum) {
		t.Fatalf("got %v", err)
	}
}

func TestCancelPackingAndUnpacking(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	src, dest := t.TempDir(), filepath.Join(t.TempDir(), "dest")
	write(t, filepath.Join(src, "f"), "x")
	if _, err := OpenPath(ctx, src); !errors.Is(err, context.Canceled) {
		t.Errorf("packing: %v", err)
	}
	data := zipOf(t, entry{"f", "x", 0o644})
	if err := unpackDirectory(ctx, bytes.NewReader(data), int64(len(data)), dest, 1, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("unpacking: %v", err)
	}
	if exists(dest) {
		t.Error("left the directory behind")
	}
}

// TestReadOnlyDirectory: the reference client can't unpack a directory without
// write permission unless it comes after its contents.
func TestReadOnlyDirectory(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "ro/sub/f"), "x")
	os.Chmod(filepath.Join(src, "ro"), 0o555)
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "ro"), 0o755) })
	var buf bytes.Buffer
	if _, _, err := packDirectory(t.Context(), &buf, src); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, " "); got != "ro/sub/f ro/sub/ ro/" {
		t.Errorf("order: %s", got)
	}
	dest := filepath.Join(t.TempDir(), "dest")
	if err := unpackDirectory(t.Context(), bytes.NewReader(buf.Bytes()), int64(buf.Len()), dest, 1, 1); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(dest, "ro")); err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("%v, %v", st.Mode(), err)
	}
}
