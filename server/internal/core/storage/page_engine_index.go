package storage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"vaultdb/internal/core/index"
	"vaultdb/internal/core/storage/page"
)

// ── Indexes ─────────────────────────────────────────────────────────────────

func (e *PageStorageEngine) getOrCreateIndexManager(db, table string) *index.IndexManager {
	key := db + "/" + table
	e.indexesMu.Lock()
	defer e.indexesMu.Unlock()
	mgr, ok := e.indexes[key]
	if !ok {
		mgr = index.NewManager()
		e.indexes[key] = mgr
	}
	return mgr
}

func (e *PageStorageEngine) indexMetadataPath(dbName, tableName string) string {
	return filepath.Join(e.rootDir, dbName, tableName, ".indexes.json")
}

type indexMetadata struct {
	Name   string `json:"name"`
	Column string `json:"column"`
	ColIdx int    `json:"col_idx"`
	Type   string `json:"type"`
	Unique bool   `json:"unique,omitempty"`
}

func (e *PageStorageEngine) saveIndexesMetadata(dbName, tableName string, mgr *index.IndexManager) error {
	return writeIndexDefinitions(e.indexMetadataPath(dbName, tableName), mgr)
}

func writeIndexDefinitions(path string, mgr *index.IndexManager) error {
	indexes := mgr.All()
	meta := make([]indexMetadata, 0, len(indexes))
	for _, idx := range indexes {
		meta = append(meta, indexMetadata{
			Name: idx.Name(), Column: idx.Column(), ColIdx: idx.ColIndex(),
			Type: idx.Type(), Unique: idx.IsUnique(),
		})
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return writeDurableFile(path, data)
}

func readIndexDefinitions(path string) ([]indexMetadata, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var defs []indexMetadata
	if err := json.Unmarshal(data, &defs); err != nil {
		return nil, err
	}
	return defs, nil
}

func (e *PageStorageEngine) loadIndexes(dbName, tableName string) error {
	defs, err := readIndexDefinitions(e.indexMetadataPath(dbName, tableName))
	if err != nil || len(defs) == 0 {
		return err
	}
	t, err := e.getTableForRead(dbName, tableName)
	if err != nil {
		return err
	}
	defer t.mu.RUnlock()
	rows, complete, err := e.indexRowsWithCoverage(t)
	if err != nil {
		return err
	}
	mgr, err := e.buildIndexesWithCoverage(t.schema, rows, defs, complete)
	if err != nil {
		return err
	}
	e.indexesMu.Lock()
	e.indexes[dbName+"/"+tableName] = mgr
	e.indexesMu.Unlock()
	return nil
}

func (e *PageStorageEngine) buildIndexes(schema *TableSchema, rows []Row, defs []indexMetadata) (*index.IndexManager, error) {
	return e.buildIndexesWithCoverage(schema, rows, defs, false)
}

func (e *PageStorageEngine) buildIndexesWithCoverage(schema *TableSchema, rows []Row, defs []indexMetadata, complete bool) (*index.IndexManager, error) {
	indexable := e.rowsToIndexable(rows)
	mgr := index.NewManager()
	seen := make(map[string]bool, len(defs))
	for _, d := range defs {
		if d.Name == "" || seen[d.Name] {
			return nil, fmt.Errorf("invalid or duplicate index name %q on %s", d.Name, schema.Name)
		}
		seen[d.Name] = true
		switch d.Type {
		case "", "hash", "btree", "gin", "gin_jsonb", "gist", "composite":
		default:
			return nil, fmt.Errorf("index %q: unsupported type %q", d.Name, d.Type)
		}
		var idx index.Index
		columns := []string{d.Column}
		if d.Type == "composite" {
			// Existing metadata stores the complete comma-separated column list.
			columns = strings.Split(d.Column, ",")
		}
		positions, err := UniqueColumnPositions(schema, columns)
		if err != nil {
			return nil, fmt.Errorf("index %q: %w", d.Name, err)
		}
		if d.Unique {
			if err := ValidateUniqueRows("index "+d.Name, positions, nil, nil, rows); err != nil {
				return nil, err
			}
		}
		if d.Type == "composite" {
			idx = index.NewCompositeIndex(d.Name, columns, positions)
		} else {
			idx = index.NewByType(d.Name, d.Column, positions[0], d.Type)
		}
		idx.SetUnique(d.Unique)
		rebuildIndex(idx, schema, indexable, complete)
		mgr.Add(idx)
	}
	return mgr, nil
}

// Rebind column offsets before publishing a rewritten heap. Do not remove
// indexes from the live schema while the copy can still fail.
func (e *PageStorageEngine) rewrittenIndexes(t *pageTable, schema *TableSchema, rows []Row) (*index.IndexManager, error) {
	var defs []indexMetadata
	for _, idx := range e.getOrCreateIndexManager(t.schema.Database, t.schema.Name).All() {
		columns := strings.Split(idx.Column(), ",")
		if _, err := UniqueColumnPositions(schema, columns); err != nil {
			if _, oldErr := UniqueColumnPositions(t.schema, columns); oldErr != nil {
				return nil, oldErr
			}
			continue // ALTER dropped a column used by this index.
		}
		defs = append(defs, indexMetadata{Name: idx.Name(), Column: idx.Column(), Type: idx.Type(), Unique: idx.IsUnique()})
	}
	return e.buildIndexes(schema, rows, defs)
}

func (e *PageStorageEngine) renamedColumnIndexes(t *pageTable, schema *TableSchema, rename func([]string) []string) (*index.IndexManager, error) {
	defs, err := readIndexDefinitions(e.indexMetadataPath(schema.Database, schema.Name))
	if err != nil || len(defs) == 0 {
		return nil, err
	}
	for i := range defs {
		def := &defs[i]
		columns := []string{def.Column}
		if def.Type == "composite" {
			columns = strings.Split(def.Column, ",")
		}
		def.Column = strings.Join(rename(columns), ",")
	}
	rows, err := e.indexRows(t)
	if err != nil {
		return nil, err
	}
	return e.buildIndexes(schema, rows, defs)
}

func (e *PageStorageEngine) indexRows(t *pageTable) ([]Row, error) {
	rows, _, err := e.indexRowsWithCoverage(t)
	return rows, err
}

func (e *PageStorageEngine) indexRowsWithCoverage(t *pageTable) ([]Row, bool, error) {
	var rows []Row
	complete := true
	boundary := e.txCounter.Load()
	err := e.scanTuples(t, func(_ page.PageID, _ *page.Page, _ uint16, created, deleted uint64, row Row) (bool, error) {
		createdCommitted := e.txMgr == nil || created&xminCommittedFlag != 0 || e.txMgr.IsCommitted(created&TxIDMask)
		deletedCommitted := deleted != 0 && (e.txMgr == nil || e.txMgr.IsCommitted(deleted&TxIDMask))
		indexed := createdCommitted && !deletedCommitted
		if indexed != e.visibleAt(created, deleted, boundary) || indexed != (deleted == 0) {
			complete = false
		}
		if indexed {
			rows = append(rows, row)
		}
		return false, nil
	})
	return rows, complete, err
}

func rebuildIndex(idx index.Index, schema *TableSchema, rows []index.IndexableRow, complete bool) {
	if btree, ok := idx.(*index.BTreeIndex); ok && complete {
		col := idx.ColIndex()
		if col >= 0 && col < len(schema.Columns) && exactIndexColumn(rows, col, schema.Columns[col].Type) {
			btree.RebuildComplete(rows)
			return
		}
	}
	idx.Rebuild(rows)
}

func exactIndexColumn(rows []index.IndexableRow, col int, colType string) bool {
	if colType != "INT" && colType != "TEXT" && colType != "VARCHAR" {
		return false
	}
	for _, row := range rows {
		if col >= len(row.Data) {
			return false
		}
		switch row.Data[col].(type) {
		case nil:
			// A NULL compares unequal to every supported lookup literal.
		case int64:
			if colType != "INT" {
				return false
			}
		case string:
			if colType == "INT" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// UniqueColumnPositions resolves the columns of a key against the table schema.
func UniqueColumnPositions(schema *TableSchema, columns []string) ([]int, error) {
	positions := make([]int, 0, len(columns))
	for _, column := range columns {
		pos := -1
		for i, col := range schema.Columns {
			if strings.EqualFold(col.Name, column) {
				pos = i
				break
			}
		}
		if pos < 0 {
			return nil, fmt.Errorf("column '%s' not found in table '%s'", column, schema.Name)
		}
		positions = append(positions, pos)
	}
	return positions, nil
}

// UniqueRowKey returns the encoded key or the empty string for a key containing NULL.
func UniqueRowKey(row Row, columns []int) string {
	var key strings.Builder
	for _, pos := range columns {
		if pos >= len(row) || row[pos] == nil {
			return ""
		}
		value := row[pos]
		if f, ok := value.(float64); ok && f == 0 {
			value = float64(0)
		}
		part := fmt.Sprintf("%T:%v", value, value)
		key.WriteString(strconv.Itoa(len(part)))
		key.WriteByte(':')
		key.WriteString(part)
	}
	return key.String()
}

// ValidateUniqueRows checks an incoming batch after excluding the rows it replaces.
func ValidateUniqueRows(label string, columns []int, current, replaced, incoming []Row) error {
	keys := make(map[string]int, len(current)+len(incoming))
	for _, row := range current {
		if key := UniqueRowKey(row, columns); key != "" {
			keys[key]++
		}
	}
	for _, row := range replaced {
		if key := UniqueRowKey(row, columns); keys[key] > 0 {
			keys[key]--
		}
	}
	for _, row := range incoming {
		key := UniqueRowKey(row, columns)
		if key == "" {
			continue
		}
		if keys[key] > 0 {
			if label == "primary key" {
				return fmt.Errorf("duplicate primary key value")
			}
			return fmt.Errorf("duplicate value for %s", label)
		}
		keys[key]++
	}
	return nil
}

func (e *PageStorageEngine) rowsToIndexable(rows []Row) []index.IndexableRow {
	result := make([]index.IndexableRow, len(rows))
	for i, row := range rows {
		data := make([]interface{}, len(row))
		for j, v := range row {
			data[j] = v
		}
		result[i] = index.IndexableRow{Data: data}
	}
	return result
}

func (e *PageStorageEngine) CreateIndexUnique(dbName, tableName, indexName, column, indexType string) error {
	return e.createIndex(dbName, tableName, indexName, []string{column}, indexType, true)
}

func (e *PageStorageEngine) CreateIndexMultiUnique(dbName, tableName, indexName string, columns []string) error {
	return e.createIndex(dbName, tableName, indexName, columns, "composite", true)
}

func (e *PageStorageEngine) CreateIndex(dbName, tableName, indexName, column, indexType string) error {
	return e.createIndex(dbName, tableName, indexName, []string{column}, indexType, false)
}

func (e *PageStorageEngine) CreateIndexMulti(dbName, tableName, indexName string, columns []string) error {
	return e.createIndex(dbName, tableName, indexName, columns, "composite", false)
}

func (e *PageStorageEngine) createIndex(dbName, tableName, indexName string, columns []string, indexType string, unique bool) error {
	if len(columns) == 0 {
		return fmt.Errorf("index %q must have at least one column", indexName)
	}
	t, err := e.getTableForWrite(dbName, tableName)
	if err != nil {
		return err
	}
	defer t.mu.Unlock()

	colIndices, err := UniqueColumnPositions(t.schema, columns)
	if err != nil {
		return err
	}
	mgr := e.getOrCreateIndexManager(dbName, tableName)
	if mgr.Has(indexName) {
		return fmt.Errorf("index %q already exists on table %q", indexName, tableName)
	}
	column, colIdx := columns[0], colIndices[0]
	if _, ok := mgr.FindForColumn(column); ok && len(columns) == 1 && !unique {
		return fmt.Errorf("index already exists for column '%s' in table '%s'", column, tableName)
	}
	rows, complete, err := e.indexRowsWithCoverage(t)
	if err != nil {
		return err
	}
	if unique {
		if err := ValidateUniqueRows("unique index "+indexName, colIndices, nil, nil, rows); err != nil {
			return err
		}
	}

	var idx index.Index
	switch strings.ToUpper(indexType) {
	case "COMPOSITE":
		idx = index.NewCompositeIndex(indexName, columns, colIndices)
	case "GIN":
		idx = index.NewGINIndex(indexName, column, colIdx)
	case "GIST":
		idx = index.NewGiSTIndex(indexName, column, colIdx)
	case "HASH":
		idx = index.New(indexName, column, colIdx)
	case "BTREE", "":
		// Default: fall back to name-prefix convention when indexType is empty
		if indexType == "" {
			if strings.HasPrefix(indexName, "gin_") {
				idx = index.NewGINIndex(indexName, column, colIdx)
			} else if strings.HasPrefix(indexName, "gin_jsonb_") {
				idx = index.NewGINJSONBIndex(indexName, column, colIdx)
			} else if strings.HasPrefix(indexName, "gist_") {
				idx = index.NewGiSTIndex(indexName, column, colIdx)
			} else {
				idx = index.NewBTreeIndex(indexName, column, colIdx)
			}
		} else {
			idx = index.NewBTreeIndex(indexName, column, colIdx)
		}
	default:
		return fmt.Errorf("unsupported index type: %s", indexType)
	}

	idx.SetUnique(unique)
	rebuildIndex(idx, t.schema, e.rowsToIndexable(rows), complete)
	mgr.Add(idx)
	if err := e.saveIndexesMetadata(dbName, tableName, mgr); err != nil {
		mgr.Remove(indexName)
		return err
	}
	return nil
}

func (e *PageStorageEngine) DropIndex(dbName, indexName string) error {
	e.indexesMu.Lock()
	for key, mgr := range e.indexes {
		if !strings.HasPrefix(key, dbName+"/") {
			continue
		}
		if mgr.Has(indexName) {
			tableName := strings.TrimPrefix(key, dbName+"/")
			mgr.Remove(indexName)
			err := e.saveIndexesMetadata(dbName, tableName, mgr)
			e.indexesMu.Unlock()
			return err
		}
	}
	e.indexesMu.Unlock()
	return fmt.Errorf("index '%s' not found", indexName)
}

func (e *PageStorageEngine) ListIndexes(dbName, tableName string) ([]string, error) {
	mgr := e.getOrCreateIndexManager(dbName, tableName)
	indexes := mgr.All()
	names := make([]string, len(indexes))
	for i, idx := range indexes {
		names[i] = idx.Name()
	}
	return names, nil
}

func (e *PageStorageEngine) FindIndexForColumn(dbName, tableName, column string) (string, bool) {
	mgr := e.getOrCreateIndexManager(dbName, tableName)
	idx, ok := mgr.FindForColumn(column)
	if !ok {
		return "", false
	}
	return idx.Name(), true
}

// GetIndex returns the index object for the given index name.
func (e *PageStorageEngine) GetIndex(dbName, tableName, indexName string) (index.Index, bool) {
	e.indexesMu.RLock()
	key := dbName + "/" + tableName
	mgr, ok := e.indexes[key]
	e.indexesMu.RUnlock()
	if !ok {
		return nil, false
	}
	idxs := mgr.All()
	for _, idx := range idxs {
		if idx.Name() == indexName {
			return idx, true
		}
	}
	return nil, false
}

// findIndexForColumn returns the Index object for the given column, or nil if none exists.
// Unlike FindIndexForColumn, it does not create an IndexManager if none exists.
func (e *PageStorageEngine) findIndexForColumn(dbName, tableName, column string) (index.Index, bool) {
	e.indexesMu.RLock()
	key := dbName + "/" + tableName
	mgr, ok := e.indexes[key]
	e.indexesMu.RUnlock()
	if !ok {
		return nil, false
	}
	return mgr.FindForColumn(column)
}

func (e *PageStorageEngine) IndexLookup(dbName, tableName, column, value string) ([]int, bool) {
	mgr := e.getOrCreateIndexManager(dbName, tableName)
	idx, ok := mgr.FindForColumn(column)
	if !ok {
		return nil, false
	}
	return idx.Lookup(value)
}

// ExactIndexKey is one column = literal term in a conjunction.
type ExactIndexKey struct {
	Column string
	Value  Value
}

// ReadRowsByExactIndex selects candidates for a current read. A true result
// with no rows proves an empty result. Every term needs a complete index so
// skipped rows cannot hide a type or column error in another term.
func ReadRowsByExactIndex(s StorageEngine, db, table string, keys []ExactIndexKey) ([]Row, bool) {
	if _, writing := s.(*writeBatch); writing {
		return nil, false
	}
	e := s.PageEngine()
	if e == nil {
		return nil, false
	}
	e.checkpointMu.RLock()
	defer e.checkpointMu.RUnlock()
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	positions, applicable := e.lookupExactPositions(db, table, keys)
	if !applicable || len(positions) == 0 {
		return nil, applicable
	}
	rows, err := s.ReadRowsByPositions(db, table, positions)
	return rows, err == nil && len(rows) == len(positions)
}

func (e *PageStorageEngine) lookupExactPositions(db, table string, keys []ExactIndexKey) ([]int, bool) {
	t, err := e.getTableForRead(db, table)
	if err != nil {
		return nil, false
	}
	defer t.mu.RUnlock()
	if t.schema.PartitionBy != nil || t.schema.RLSEnabled {
		return nil, false
	}

	var best *index.BTreeIndex
	var bestKey string
	var bestCount int
	for _, term := range keys {
		idx, found := e.findIndexForColumn(db, table, term.Column)
		tree, isBTree := idx.(*index.BTreeIndex)
		if !found || !isBTree {
			return nil, false
		}
		col := tree.ColIndex()
		if col < 0 || col >= len(t.schema.Columns) || !strings.EqualFold(t.schema.Columns[col].Name, term.Column) {
			return nil, false
		}
		var key string
		switch v := term.Value.(type) {
		case int64:
			if t.schema.Columns[col].Type != "INT" {
				return nil, false
			}
			key = strconv.FormatInt(v, 10)
		case string:
			typ := t.schema.Columns[col].Type
			if typ != "TEXT" && typ != "VARCHAR" {
				return nil, false
			}
			key = v
		default:
			return nil, false
		}
		count, applicable := tree.CompleteLookupCount(key, t.rowCount.Load())
		if !applicable {
			return nil, false
		}
		if best == nil || count < bestCount {
			best, bestKey, bestCount = tree, key, count
		}
	}
	if best == nil {
		return nil, false
	}
	if bestCount == 0 {
		return nil, true
	}
	positions, found := best.Lookup(bestKey)
	if !found || len(positions) != bestCount {
		return nil, false
	}
	sort.Ints(positions)
	return positions, true
}

func (e *PageStorageEngine) IndexRangeLookup(dbName, tableName, column, low, high string) ([]int, bool) {
	mgr := e.getOrCreateIndexManager(dbName, tableName)
	idxs, ok := mgr.FindForColumnMultiple(column)
	if !ok || len(idxs) == 0 {
		return nil, false
	}
	for _, idx := range idxs {
		if btree, ok := idx.(*index.BTreeIndex); ok {
			return btree.Range(low, high), true
		}
	}
	return nil, false
}

func (e *PageStorageEngine) IndexFTSLookup(dbName, tableName, column, query string) ([]int, bool) {
	mgr := e.getOrCreateIndexManager(dbName, tableName)
	idxs, ok := mgr.FindForColumnMultiple(column)
	if !ok || len(idxs) == 0 {
		return nil, false
	}
	for _, idx := range idxs {
		if gin, ok := idx.(*index.GINIndex); ok {
			return gin.Search(query), true
		}
	}
	return nil, false
}

func (e *PageStorageEngine) updateIndexesOnInsert(indexes []index.Index, rows []Row, startPos int, trackCoverage bool) {
	for _, idx := range indexes {
		colIdx := idx.ColIndex()
		for i, row := range rows {
			if colIdx < len(row) {
				if tree, ok := idx.(*index.BTreeIndex); ok && trackCoverage {
					tree.AppendRow(index.ValueToIndexKey(row[colIdx]), startPos+i)
				} else {
					idx.Insert(fmt.Sprintf("%v", row[colIdx]), startPos+i)
				}
			}
		}
	}
}

func (e *PageStorageEngine) updateIndexesOnDelete(dbName, tableName string, rowPositions []int) {
	mgr := e.getOrCreateIndexManager(dbName, tableName)
	for _, idx := range mgr.All() {
		for _, pos := range rowPositions {
			idx.Delete(pos)
		}
	}
}

func (e *PageStorageEngine) updateIndexesOnUpdate(dbName, tableName string, indices []int, newRows []Row) {
	mgr := e.getOrCreateIndexManager(dbName, tableName)
	for _, idx := range mgr.All() {
		colIdx := idx.ColIndex()
		for i, row := range newRows {
			if i < len(indices) && colIdx < len(row) {
				pos := indices[i]
				key := fmt.Sprintf("%v", row[colIdx])
				idx.Insert(key, pos)
			}
		}
	}
}
