package backup

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxArchiveEntrySize matches the existing extraction limit, but exceeding it
// must fail rather than silently truncating the restored file.
const maxArchiveEntrySize int64 = 1 << 30

// Restore extracts into a private sibling directory and publishes only a
// fully decoded archive. An existing destination must be an empty directory.
// The caller must control the destination's parent directory.
func Restore(backupPath, dataDir string) error {
	f, err := os.Open(backupPath)
	if err != nil {
		return fmt.Errorf("open backup file: %w", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("gzip reader: %w", err)
	}
	defer gr.Close()

	dest, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	if err = checkEmptyDestination(dest); err != nil {
		return err
	}
	parent := filepath.Dir(dest)
	if err = os.MkdirAll(parent, 0750); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".vaultdb-restore-")
	if err != nil {
		return fmt.Errorf("create restore staging directory: %w", err)
	}
	defer os.RemoveAll(stage)

	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	extractErr := extractArchive(root, gr)
	closeErr := root.Close()
	if extractErr != nil {
		return extractErr
	}
	if closeErr != nil {
		return closeErr
	}
	// Re-check the target. Go Rename cannot replace an existing directory
	// portably (including on macOS), so remove only an empty destination
	// after verification. The parent must not be changed concurrently.
	if err = checkEmptyDestination(dest); err != nil {
		return err
	}
	var removed os.FileInfo
	if info, statErr := os.Lstat(dest); statErr == nil {
		if !info.IsDir() {
			return fmt.Errorf("restore destination changed: %s", dest)
		}
		if err = os.Remove(dest); err != nil {
			return fmt.Errorf("remove empty restore destination: %w", err)
		}
		removed = info
	} else if !os.IsNotExist(statErr) {
		return statErr
	}
	if err = os.Rename(stage, dest); err != nil {
		publishErr := fmt.Errorf("publish restored directory: %w", err)
		if removed != nil {
			if recreateErr := os.Mkdir(dest, removed.Mode().Perm()); recreateErr != nil {
				return errors.Join(publishErr, fmt.Errorf("recreate empty destination: %w", recreateErr))
			}
		}
		return publishErr
	}
	return nil
}

func checkEmptyDestination(dest string) error {
	fi, err := os.Lstat(dest)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("restore destination must be an empty directory, not a link or file: %s", dest)
	}
	f, err := os.Open(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	if err != nil && err != io.EOF {
		return err
	}
	if len(names) != 0 {
		return fmt.Errorf("restore destination is not empty: %s", dest)
	}
	return nil
}

func extractArchive(root *os.Root, gr *gzip.Reader) error {
	tr := tar.NewReader(gr)
	seen := make(map[string]struct{})
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar entry: %w", err)
		}
		name := filepath.FromSlash(header.Name)
		if !filepath.IsLocal(name) || filepath.Clean(name) == "." {
			return fmt.Errorf("illegal archive path: %q", header.Name)
		}
		for _, part := range strings.Split(name, string(filepath.Separator)) {
			if part == ".." {
				return fmt.Errorf("illegal archive path: %q", header.Name)
			}
		}
		name = filepath.Clean(name)
		if _, ok := seen[name]; ok {
			return fmt.Errorf("duplicate archive entry: %s", header.Name)
		}
		seen[name] = struct{}{}
		switch header.Typeflag {
		case tar.TypeDir:
			if err = root.MkdirAll(name, 0750); err != nil {
				return err
			}
		case tar.TypeReg:
			if header.Size < 0 || header.Size > maxArchiveEntrySize {
				return fmt.Errorf("archive entry exceeds size limit (%d bytes): %s", maxArchiveEntrySize, header.Name)
			}
			if err = root.MkdirAll(filepath.Dir(name), 0750); err != nil {
				return err
			}
			safeMode := os.FileMode(header.Mode) & 0600
			if safeMode == 0 {
				safeMode = 0600
			}
			// Only create new files in private staging; never open a pre-existing
			// link or truncate a path, even if names collide on this filesystem.
			out, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, safeMode)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(out, tr)
			var syncErr error
			if copyErr == nil && n == header.Size {
				syncErr = out.Sync()
			}
			closeErr := out.Close()
			if copyErr != nil {
				return fmt.Errorf("extract %s: %w", header.Name, copyErr)
			}
			if n != header.Size {
				return fmt.Errorf("incomplete archive entry %s: %d of %d bytes", header.Name, n, header.Size)
			}
			if syncErr != nil {
				return syncErr
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			return fmt.Errorf("unsupported entry type %v for %s", header.Typeflag, header.Name)
		}
	}
	// tar EOF can occur before gzip's trailer. Drain to EOF to validate the
	// gzip checksum and reject non-padding data after the tar terminator.
	var tail [4096]byte
	for {
		n, err := gr.Read(tail[:])
		for _, b := range tail[:n] {
			if b != 0 {
				return fmt.Errorf("unexpected data after tar archive")
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("verify gzip trailer: %w", err)
		}
	}
}
