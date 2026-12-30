package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type archiveEntry struct {
	name string
	kind byte
	data string
}

func safetyArchive(t *testing.T, entries ...archiveEntry) string {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: e.kind, Mode: 0600, Size: int64(len(e.data))}); err != nil {
			t.Fatal(err)
		}
		if e.data != "" {
			if _, err := tw.Write([]byte(e.data)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := os.WriteFile(p, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}
func TestRestoreSafetyExistingLinks(t *testing.T) {
	for _, kind := range []string{"ancestor", "leaf", "hardlink", "root"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			dest := filepath.Join(base, "restore")
			outside := filepath.Join(base, "outside")
			if err := os.MkdirAll(outside, 0700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(outside, "data")
			if err := os.WriteFile(sentinel, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			name := "pagedb/data"
			switch kind {
			case "root":
				if err := os.Symlink(outside, dest); err != nil {
					t.Fatal(err)
				}
				name = "data"
			case "ancestor":
				if err := os.Mkdir(dest, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(dest, "pagedb")); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.MkdirAll(filepath.Join(dest, "pagedb"), 0700); err != nil {
					t.Fatal(err)
				}
				leaf := filepath.Join(dest, "pagedb", "data")
				var err error
				if kind == "leaf" {
					err = os.Symlink(sentinel, leaf)
				} else {
					err = os.Link(sentinel, leaf)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			p := safetyArchive(t, archiveEntry{name, tar.TypeReg, "replacement"})
			if err := Restore(p, dest); err == nil {
				t.Error("restore accepted pre-existing link")
			}
			b, err := os.ReadFile(sentinel)
			if err != nil || string(b) != "original" {
				t.Fatalf("outside data changed: %q, %v", b, err)
			}
		})
	}
}
func TestRestoreSafetyInvalidArchiveAtomic(t *testing.T) {
	for _, kind := range []string{"traversal", "absolute", "duplicate", "unsupported", "bad-crc", "truncated"} {
		t.Run(kind, func(t *testing.T) {
			entries := []archiveEntry{{"pagedb/data", tar.TypeReg, "good"}}
			switch kind {
			case "traversal":
				entries = append(entries, archiveEntry{"../outside", tar.TypeReg, "bad"})
			case "absolute":
				entries = append(entries, archiveEntry{"/absolute", tar.TypeReg, "bad"})
			case "duplicate":
				entries = append(entries, archiveEntry{"pagedb/data", tar.TypeReg, "bad"})
			case "unsupported":
				entries = append(entries, archiveEntry{"wal/link", tar.TypeSymlink, ""})
			}
			p := safetyArchive(t, entries...)
			if kind == "bad-crc" || kind == "truncated" {
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				if kind == "bad-crc" {
					b[len(b)-8] ^= 0xff
				} else {
					b = b[:len(b)-4]
				}
				if err = os.WriteFile(p, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			dest := t.TempDir()
			if err := Restore(p, dest); err == nil {
				t.Error("invalid archive accepted")
			}
			files, err := os.ReadDir(dest)
			if err != nil || len(files) != 0 {
				t.Fatalf("partial restore exposed: %v, %v", files, err)
			}
		})
	}
}
func TestRestoreSafetyOversizedHeader(t *testing.T) {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "pagedb/data", Typeflag: tar.TypeReg, Mode: 0600, Size: (1 << 30) + 1}); err != nil {
		t.Fatal(err)
	}
	// Deliberately omit the body: a huge entry must be rejected before allocating or copying it.
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "huge.tar.gz")
	if err := os.WriteFile(p, b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if err := Restore(p, dest); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("want explicit size limit error, got %v", err)
	}
	files, err := os.ReadDir(dest)
	if err != nil || len(files) != 0 {
		t.Fatalf("partial restore: %v, %v", files, err)
	}
}
func TestBackupSafetyPreservesPreviousArchive(t *testing.T) {
	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "pagedb"), 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "previous.tar.gz")
	if err := os.WriteFile(p, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Backup(src, p); err == nil {
		t.Fatal("missing wal accepted")
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != "previous" {
		t.Fatalf("previous backup lost: %q, %v", b, err)
	}
}

func TestRestoreSafetyNewDestinationAndEmptyDirs(t *testing.T) {
	src := t.TempDir()
	for _, dir := range []string{"pagedb", "wal"} {
		if err := os.Mkdir(filepath.Join(src, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(t.TempDir(), "empty.tar.gz")
	if err := Backup(src, p); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	dest := filepath.Join(parent, "db")
	if err := Restore(p, dest); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"pagedb", "wal"} {
		fi, err := os.Stat(filepath.Join(dest, dir))
		if err != nil || !fi.IsDir() {
			t.Fatalf("missing empty dir %s: %v", dir, err)
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 1 || entries[0].Name() != "db" {
		t.Fatalf("staging leaked: %v %v", entries, err)
	}
}
func TestBackupSafetyRejectsOversizeAndSymlinks(t *testing.T) {
	for _, kind := range []string{"oversize", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			src := t.TempDir()
			for _, dir := range []string{"pagedb", "wal"} {
				if err := os.Mkdir(filepath.Join(src, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			p := filepath.Join(t.TempDir(), "backup.tar.gz")
			path := filepath.Join(src, "pagedb", "data")
			if kind == "oversize" {
				f, err := os.Create(path)
				if err != nil {
					t.Fatal(err)
				}
				if err = f.Truncate((1 << 30) + 1); err != nil {
					t.Fatal(err)
				}
				if err = f.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Symlink(filepath.Join(src, "wal"), path); err != nil {
					t.Fatal(err)
				}
			}
			if err := Backup(src, p); err == nil {
				t.Fatal("unsafe source accepted")
			}
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Fatalf("invalid backup published: %v", err)
			}
		})
	}
}

func TestBackupSafetyRejectsArchiveInsideSource(t *testing.T) {
	src := t.TempDir()
	for _, dir := range []string{"pagedb", "wal"} {
		if err := os.Mkdir(filepath.Join(src, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	dest := filepath.Join(src, "pagedb", "backup.tar.gz")
	if err := Backup(src, dest); err == nil {
		t.Fatal("archive inside source accepted")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("invalid backup published: %v", err)
	}
}
