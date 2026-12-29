package types

import (
	"fmt"
	"strings"

	"vaultdb/internal/core/storage"
)

// CheckReferencedTable prevents a change that would break a stored FK.
// With no column the operation affects the entire table. Self references
// survive TRUNCATE (no rows remain) and DROP TABLE (no constraint remains).
func CheckReferencedTable(store storage.StorageEngine, db, table, column string, allowSelf bool) error {
	tables, err := store.ListTables(db)
	if err != nil {
		return err
	}
	for _, info := range tables {
		if allowSelf && strings.EqualFold(info.Name, table) {
			continue
		}
		schema, err := store.GetTableSchema(db, info.Name)
		if err != nil {
			return fmt.Errorf("check dependencies of %s: %w", table, err)
		}
		for _, fk := range schema.Constraints {
			if fk.Type != "FOREIGN_KEY" || !strings.EqualFold(fk.RefTable, table) {
				continue
			}
			matches := column == ""
			for _, name := range fk.RefCols {
				matches = matches || strings.EqualFold(column, name)
			}
			if matches {
				return fmt.Errorf("table %q is referenced by foreign key %q on %q", table, fk.Name, info.Name)
			}
		}
	}
	return nil
}
