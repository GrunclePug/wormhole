package transfer

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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
		if _, err := OpenPath(dir); err == nil || !strings.Contains(err.Error(), "links back") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("broken link", func(t *testing.T) {
		dir := t.TempDir()
		os.Symlink("nowhere", filepath.Join(dir, "l"))
		if _, err := OpenPath(dir); err == nil {
			t.Fatal("no error")
		}
	})
	t.Run("device", func(t *testing.T) {
		if _, err := OpenPath("/dev/null"); err == nil {
			t.Fatal("no error")
		}
	})
}

func TestUnpackHostileArchives(t *testing.T) {
	const limit = 100
	tests := map[string][]entry{
		"parent":              {{"../evil", "x", 0o644}},
		"parent further down": {{"a/../../evil", "x", 0o644}},
		"absolute":            {{"/tmp/evil-wormhole-test", "x", 0o644}},
		"parent directory":    {{"../evil/", "", fs.ModeDir | 0o755}},
		"symlink":             {{"l", "/etc", fs.ModeSymlink | 0o777}},
		"through a symlink":   {{"l", "..", fs.ModeSymlink | 0o777}, {"l/evil", "x", 0o644}},
		"device":              {{"d", "", fs.ModeDevice | 0o666}},
		"same name twice":     {{"f", "one", 0o644}, {"f", "two", 0o644}},
		"file as directory":   {{"f", "one", 0o644}, {"f/g", "two", 0o644}},
		"bomb":                {{"big", strings.Repeat("0", 1<<20), 0o644}},
		"bomb in pieces":      {{"a", strings.Repeat("0", 60), 0o644}, {"b", strings.Repeat("0", 60), 0o644}},
		"good, then bad":      {{"ok", "fine", 0o644}, {"../evil", "x", 0o644}},
	}
	for name, entries := range tests {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "dest")
			data := zipOf(t, entries...)
			if err := unpackDirectory(bytes.NewReader(data), int64(len(data)), dest, limit); err == nil {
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

func TestUnpackDropsSpecialPermissions(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dest")
	data := zipOf(t, entry{"tool", "x", 0o755 | fs.ModeSetuid | fs.ModeSetgid})
	if err := unpackDirectory(bytes.NewReader(data), int64(len(data)), dest, 10); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dest, "tool"))
	if err != nil || st.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
		t.Fatalf("mode %v, %v", st.Mode(), err)
	}
}
