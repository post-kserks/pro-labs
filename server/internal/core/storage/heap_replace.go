package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"vaultdb/internal/core/storage/heap"
	"vaultdb/internal/core/storage/page"
)

// A swap has two durable names. While the canonical name is absent the
// previous directory is authoritative. Recovery resolves this before cleaning
// abandoned shadow directories. Both names live in the same parent.
const previousHeap = ".heap.previous"

type heapInstallPhase string

const (
	heapPreviousRenamed  heapInstallPhase = "after_first_rename"
	heapShadowRenamed    heapInstallPhase = "after_second_rename"
	heapBeforeOldRemoval heapInstallPhase = "before_old_removal"
)

// heapInstallHooks are local to one operation. Public storage methods use
// the zero value, which performs normal filesystem operations.
type heapInstallHooks struct {
	reached           func(heapInstallPhase)
	syncDir           func(string) error
	syncRewriteSchema syncPath
}

func (h heapInstallHooks) reach(phase heapInstallPhase) {
	if h.reached != nil {
		h.reached(phase)
	}
}

func (e *PageStorageEngine) recoverHeapSwaps() (map[string]struct{}, error) {
	previous := make(map[string]struct{})
	dbs, err := os.ReadDir(e.rootDir)
	if err != nil {
		return nil, err
	}
	for _, db := range dbs {
		if !db.IsDir() {
			continue
		}
		parent := e.dbPath(db.Name())
		entries, err := os.ReadDir(parent)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name, ok := strings.CutSuffix(entry.Name(), previousHeap)
			if !ok || !entry.IsDir() || validateObjectName(name) != nil {
				continue
			}
			old := filepath.Join(parent, entry.Name())
			live := filepath.Join(parent, name)
			if _, err := os.Stat(live); os.IsNotExist(err) {
				if err := os.Rename(old, live); err != nil {
					return nil, err
				}
			} else if err != nil {
				return nil, err
			} else {
				if err := e.validatePublishedHeap(live, old); err != nil {
					// The live generation can contain later writes. Keep both copies
					// and fail opening instead of silently rolling those writes back.
					return nil, fmt.Errorf("invalid published heap %s (previous heap retained at %s): %w", live, old, err)
				}
				// Page checksum and index definition validation can pass
				// before replay or rebuilding indexes from the rows fails.
				previous[old] = struct{}{}
				continue
			}
			if err := syncDirectory(parent); err != nil {
				return nil, err
			}
		}
	}
	return previous, nil
}

func retirePreviousHeaps(previous map[string]struct{}) error {
	for old := range previous {
		parent := filepath.Dir(old)
		if err := syncDirectory(parent); err != nil {
			return err
		}
		if err := os.RemoveAll(old); err != nil {
			return fmt.Errorf("retire previous heap %s: %w", old, err)
		}
		if err := syncDirectory(parent); err != nil {
			return err
		}
	}
	return nil
}

// A row layout rewrite can shrink or grow independently of the old heap.
// Store its page count with the staged schema so a missing suffix can be
// detected before removing the backup. Old schemas omit this field.
type rewrittenHeapSchema struct {
	TableSchema
	MinPages uint32 `json:"rewrite_min_pages,omitempty"`
}

// validatePublishedHeap checks the new generation before recovery removes the
// fallback. This scan runs only for an unresolved swap, before WAL replay.
func (e *PageStorageEngine) validatePublishedHeap(live, old string) (err error) {
	data, err := os.ReadFile(filepath.Join(live, "_schema.json"))
	if err != nil {
		return err
	}
	var schema rewrittenHeapSchema
	if err := json.Unmarshal(data, &schema); err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	if schema.Name == "" {
		return errors.New("missing table name in schema")
	}
	indexPath := filepath.Join(live, ".indexes.json")
	if _, err := os.Stat(filepath.Join(old, ".indexes.json")); err == nil {
		// Rewrites may drop indexes, but publish an empty definition file
		// when none remain. An absent file would silently lose all indexes.
		if _, err := os.Stat(indexPath); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	defs, err := readIndexDefinitions(indexPath)
	if err != nil {
		return fmt.Errorf("read index definitions: %w", err)
	}
	if _, err := e.buildIndexes(&schema.TableSchema, nil, defs); err != nil {
		return fmt.Errorf("validate index definitions: %w", err)
	}

	entries, err := os.ReadDir(live)
	if err != nil {
		return err
	}
	pageSize := int64(page.PageSize)
	if e.tde != nil {
		pageSize += page.GCMTagSize // HeapFile's TDE layout appends the tag.
	}
	segments := make(map[string]int64)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".heap") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size()%pageSize != 0 {
			return fmt.Errorf("invalid heap segment %s", entry.Name())
		}
		segments[entry.Name()] = info.Size()
	}
	// Metadata changes and VACUUM preserve the page count of every segment.
	// ADD/DROP COLUMN can change the number of segments by rewriting tuples.
	if err := checkPreviousHeapSegments(old, len(schema.Columns), segments); err != nil {
		return err
	}
	hf, err := heap.OpenHeapFile(live)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, hf.Close()) }()
	hf.SetTDEEngine(e.tde)
	if hf.SegmentCount() != len(segments) {
		return errors.New("heap segments are not consecutive")
	}
	total, err := hf.PageCount()
	if err != nil {
		return err
	}
	if total < schema.MinPages {
		return fmt.Errorf("truncated rewritten heap: found %d pages, expected at least %d", total, schema.MinPages)
	}
	tableID := tableIDFromPath(live)
	var pg page.Page
	for n := uint32(0); n < total; n++ {
		if err := hf.ReadPage(pageIDAt(tableID, n), &pg); err != nil {
			return err
		}
	}
	return nil
}

func checkPreviousHeapSegments(old string, columns int, segments map[string]int64) error {
	data, err := os.ReadFile(filepath.Join(old, "_schema.json"))
	if os.IsNotExist(err) {
		return nil // An interrupted backup cleanup may already have removed it.
	}
	if err != nil {
		return err
	}
	var previous TableSchema
	if err := json.Unmarshal(data, &previous); err != nil {
		return err
	}
	if len(previous.Columns) != columns {
		return nil
	}
	entries, err := os.ReadDir(old)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".heap") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if size, ok := segments[entry.Name()]; !ok || size < info.Size() {
			return fmt.Errorf("missing or truncated heap segment %s", entry.Name())
		}
	}
	return nil
}

// installHeap publishes a closed, synced shadow while the table is locked.
// published reports whether the new generation owns the live name, including
// when syncing that name or removing the backup subsequently fails.
func (e *PageStorageEngine) installHeap(t *pageTable, live, shadow string, hooks heapInstallHooks) (published bool, err error) {
	parent, old := filepath.Dir(live), live+previousHeap
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		return false, fmt.Errorf("unresolved heap swap for %s, reopen database", live)
	}
	syncDir := hooks.syncDir
	if syncDir == nil {
		syncDir = syncDirectory
	}
	if err = syncDir(shadow); err != nil {
		return false, err
	}
	rollbackUncertain := false
	// Reopen the authoritative path on both success and failure.
	defer func() {
		h, openErr := heap.OpenHeapFile(live)
		if openErr == nil {
			h.SetTDEEngine(e.tde)
			t.heap = h
		} else {
			delete(e.tables, t.schema.Database+"/"+t.schema.Name)
		}
		err = errors.Join(err, openErr)
		if e.wal != nil && (openErr != nil || rollbackUncertain || (published && err != nil)) {
			// The WAL must not record writes to the new slot layout until
			// recovery has resolved which generation survived.
			err = fmt.Errorf("heap swap for %s requires reopening the database: %w", live, err)
			e.wal.Poison(err)
		}
		if err == nil && published {
			hooks.reach(heapBeforeOldRemoval)
			err = os.RemoveAll(old)
		}
	}()
	e.bufPool.invalidateHeap(t.tableID, t.heapKey, true)
	if err = t.heap.Close(); err != nil {
		return false, err
	}
	if err = os.Rename(live, old); err != nil {
		return false, err
	}
	hooks.reach(heapPreviousRenamed)
	if err = syncDir(parent); err == nil {
		err = os.Rename(shadow, live)
	}
	if err != nil {
		if restoreErr := os.Rename(old, live); restoreErr != nil {
			rollbackUncertain = true
			return false, errors.Join(err, restoreErr)
		}
		restoreErr := syncDir(parent)
		rollbackUncertain = restoreErr != nil
		return false, errors.Join(err, restoreErr)
	}
	hooks.reach(heapShadowRenamed)
	return true, syncDir(parent)
}
