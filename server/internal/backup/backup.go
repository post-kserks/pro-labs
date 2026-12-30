package backup

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Backup copies an offline data directory. Publish a new archive only after
// all writers close successfully, leaving any previous backup intact on error.
func Backup(dataDir, backupPath string) error {
	// The archive (including its temporary file) must not be within a
	// directory being walked, otherwise it may recursively consume itself.
	parent, err := filepath.EvalSymlinks(filepath.Dir(backupPath))
	if err != nil {
		return err
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return err
	}
	for _, dir := range []string{"pagedb", "wal"} {
		src, err := filepath.EvalSymlinks(filepath.Join(dataDir, dir))
		if err != nil {
			return fmt.Errorf("resolve backup source %s: %w", dir, err)
		}
		src, err = filepath.Abs(src)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, parent)
		if err != nil {
			return err
		}
		if filepath.IsLocal(rel) {
			return fmt.Errorf("backup archive must be outside source directory: %s", src)
		}
	}
	f, err := os.CreateTemp(filepath.Dir(backupPath), ".vaultdb-backup-")
	if err != nil {
		return fmt.Errorf("create temporary backup file: %w", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	var walkErr error
	for _, dir := range []string{"pagedb", "wal"} {
		root := filepath.Join(dataDir, dir)
		if err := addDirToTar(tw, root, dir); err != nil {
			walkErr = fmt.Errorf("add %s to tar: %w", dir, err)
			break
		}
	}
	tarErr := tw.Close()
	gzipErr := gw.Close()
	if walkErr != nil {
		return walkErr
	}
	if tarErr != nil {
		return fmt.Errorf("finish tar: %w", tarErr)
	}
	if gzipErr != nil {
		return fmt.Errorf("finish gzip: %w", gzipErr)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("sync backup: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close backup: %w", err)
	}
	if err = os.Rename(f.Name(), backupPath); err != nil {
		return fmt.Errorf("publish backup: %w", err)
	}
	return nil
}

func addDirToTar(tw *tar.Writer, rootDir, prefix string) error {
	return filepath.Walk(rootDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == rootDir && !info.IsDir() {
			return fmt.Errorf("backup root is not a directory: %s", path)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported backup source type: %s", path)
		}
		if info.Size() > maxArchiveEntrySize && info.Mode().IsRegular() {
			return fmt.Errorf("backup entry exceeds size limit (%d bytes): %s", maxArchiveEntrySize, path)
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(filepath.Join(prefix, rel))
		if err = tw.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		if n != header.Size {
			return fmt.Errorf("backup source size changed: %s", path)
		}
		return closeErr
	})
}
