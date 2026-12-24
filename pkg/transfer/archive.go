package transfer

import (
	"archive/tar"
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrZipSlip = errors.New("archive: illegal file path (zip slip directory traversal attempt)")
)

// PackDirectoryZip compresses a directory into a temporary zip file using Deflate compression,
// matching the python-wormhole "zipfile/deflated" directory mode.
func PackDirectoryZip(srcDir string) (tempFile *os.File, zipSize int64, numBytes int64, numFiles int, err error) {
	srcDir = filepath.Clean(srcDir)

	tmp, err := os.CreateTemp("", "wormhole-dir-*.zip")
	if err != nil {
		return nil, 0, 0, 0, fmt.Errorf("creating temp zip file: %w", err)
	}

	zw := zip.NewWriter(tmp)

	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		relPath, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}

		// Use forward slashes in zip headers
		zipRelPath := filepath.ToSlash(relPath)
		if info.IsDir() {
			zipRelPath += "/"
		}

		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return fmt.Errorf("creating zip file info header for %s: %w", relPath, err)
		}
		header.Name = zipRelPath
		header.Method = zip.Deflate

		// Preserve permissions
		header.ExternalAttrs = uint32(info.Mode().Perm()) << 16

		w, err := zw.CreateHeader(header)
		if err != nil {
			return fmt.Errorf("creating zip header for %s: %w", relPath, err)
		}

		if !info.IsDir() {
			numFiles++
			numBytes += info.Size()

			f, err := os.Open(path)
			if err != nil {
				return fmt.Errorf("reading file %s: %w", path, err)
			}
			_, copyErr := io.Copy(w, f)
			_ = f.Close()
			if copyErr != nil {
				return fmt.Errorf("writing zip contents for %s: %w", relPath, copyErr)
			}
		}
		return nil
	})

	if err != nil {
		_ = zw.Close()
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return nil, 0, 0, 0, err
	}

	if err := zw.Close(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return nil, 0, 0, 0, fmt.Errorf("closing zip writer: %w", err)
	}

	st, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return nil, 0, 0, 0, err
	}

	zipSize = st.Size()
	// Rewind file to beginning for reading
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return nil, 0, 0, 0, err
	}

	return tmp, zipSize, numBytes, numFiles, nil
}

// UnpackDirectoryZip extracts a zip archive into destDir with directory traversal protections.
func UnpackDirectoryZip(r io.ReaderAt, size int64, destDir string) error {
	destDir = filepath.Clean(destDir)
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return fmt.Errorf("creating dest dir %s: %w", destDir, err)
	}

	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("reading zip archive: %w", err)
	}

	for _, f := range zr.File {
		targetPath := filepath.Join(destDir, filepath.FromSlash(f.Name))
		targetPath = filepath.Clean(targetPath)

		// Guard against Zip Slip
		if !strings.HasPrefix(targetPath, destDir+string(os.PathSeparator)) && targetPath != destDir {
			return fmt.Errorf("%w: %s", ErrZipSlip, f.Name)
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, f.Mode().Perm()); err != nil {
				return fmt.Errorf("creating directory %s: %w", targetPath, err)
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			return fmt.Errorf("creating parent dir for %s: %w", targetPath, err)
		}

		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("opening file in zip %s: %w", f.Name, err)
		}

		perm := f.Mode().Perm()
		if perm == 0 {
			perm = 0644
		}
		outFile, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
		if err != nil {
			_ = rc.Close()
			return fmt.Errorf("creating destination file %s: %w", targetPath, err)
		}

		_, copyErr := io.Copy(outFile, rc)
		_ = rc.Close()
		_ = outFile.Close()
		if copyErr != nil {
			return fmt.Errorf("extracting file %s: %w", targetPath, copyErr)
		}

		// Restore file permissions from ExternalAttrs if available
		if f.ExternalAttrs != 0 {
			permAttr := os.FileMode((f.ExternalAttrs >> 16) & 0777)
			if permAttr != 0 {
				_ = os.Chmod(targetPath, permAttr)
			}
		}
	}

	return nil
}

// PackDirectoryTar streams a directory into a tar.Writer.
func PackDirectoryTar(srcDir string, w io.Writer) (numBytes int64, numFiles int, err error) {
	srcDir = filepath.Clean(srcDir)
	tw := tar.NewWriter(w)
	defer tw.Close()

	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relPath, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}

		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(relPath)

		if err := tw.WriteHeader(header); err != nil {
			return err
		}

		if !info.IsDir() {
			numFiles++
			numBytes += info.Size()
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			_ = f.Close()
			if copyErr != nil {
				return copyErr
			}
		}
		return nil
	})

	return numBytes, numFiles, err
}

// UnpackDirectoryTar untars a tar stream into destDir.
func UnpackDirectoryTar(r io.Reader, destDir string) error {
	destDir = filepath.Clean(destDir)
	tr := tar.NewReader(r)

	for {
		header, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}

		targetPath := filepath.Join(destDir, filepath.FromSlash(header.Name))
		targetPath = filepath.Clean(targetPath)

		if !strings.HasPrefix(targetPath, destDir+string(os.PathSeparator)) && targetPath != destDir {
			return fmt.Errorf("%w: %s", ErrZipSlip, header.Name)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return err
			}
			outFile, err := os.OpenFile(targetPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, header.FileInfo().Mode())
			if err != nil {
				return err
			}
			if _, err := io.Copy(outFile, tr); err != nil {
				_ = outFile.Close()
				return err
			}
			_ = outFile.Close()
		}
	}
	return nil
}
