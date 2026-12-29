package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// syncPath can wrap a Sync for one operation without changing engine state.
type syncPath func(path string, sync func() error) error

func (sync syncPath) file(f *os.File) error {
	if sync == nil {
		return f.Sync()
	}
	return sync(f.Name(), f.Sync)
}

func syncDirectory(path string) error {
	return syncDirectoryWith(path, nil)
}

func syncDirectoryWith(path string, sync syncPath) error {
	// os.File.Sync on a directory is not supported on Windows.
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := sync.file(d); err != nil {
		return fmt.Errorf("sync directory %s: %w", path, err)
	}
	return nil
}

func writeDurableFile(path string, data []byte) error {
	return writeDurableFileWith(path, data, nil)
}

func writeDurableFileWith(path string, data []byte, sync syncPath) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		if err = sync.file(f); err != nil {
			err = fmt.Errorf("sync file %s: %w", tmp, err)
		}
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDirectoryWith(filepath.Dir(path), sync)
}
