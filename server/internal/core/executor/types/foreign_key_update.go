package types

import (
	"fmt"
	"strings"

	"vaultdb/internal/core/storage"
)

// EnforceForeignKeysOnUpdate validates outgoing and incoming references against
// the final values of the statement. Storage supplies stable live-row positions
// before applying any page changes.
func EnforceForeignKeysOnUpdate(ctx *ExecutionContext, db, table string, indices []int, newRows []storage.Row) error {
	if len(indices) != len(newRows) {
		return fmt.Errorf("cannot validate foreign keys: update row count differs from position count")
	}
	if len(newRows) == 0 {
		return nil
	}
	return validateForeignKeysAfterUpdate(ctx, db, table, newRows, func() ([]storage.Row, []storage.Row, error) {
		before, err := ctx.Storage.ReadCurrentRows(db, table)
		if err != nil {
			return nil, nil, fmt.Errorf("foreign key validation: read %s: %w", table, err)
		}
		after := append([]storage.Row(nil), before...)
		for i, pos := range indices {
			if pos < 0 || pos >= len(after) {
				return nil, nil, fmt.Errorf("cannot validate foreign keys: invalid update position %d", pos)
			}
			after[pos] = newRows[i]
		}
		return before, after, nil
	})
}

// EnforceForeignKeysOnUpsert validates the completed insert/update batch
// before any UPSERT row is written.
func EnforceForeignKeysOnUpsert(ctx *ExecutionContext, db, table string, before, after []storage.Row) error {
	return validateForeignKeysAfterUpdate(ctx, db, table, after, func() ([]storage.Row, []storage.Row, error) {
		return before, after, nil
	})
}

func validateForeignKeysAfterUpdate(ctx *ExecutionContext, db, table string, updated []storage.Row, readView func() ([]storage.Row, []storage.Row, error)) error {
	if db == "" {
		return nil
	}
	schema, err := ctx.Storage.GetTableSchema(db, table)
	if err != nil {
		return fmt.Errorf("foreign key validation: schema %s: %w", table, err)
	}

	var before, after []storage.Row
	viewLoaded := false
	loadView := func() error {
		if viewLoaded {
			return nil
		}
		var err error
		before, after, err = readView()
		viewLoaded = err == nil
		return err
	}

	for _, fk := range schema.Constraints {
		if fk.Type != "FOREIGN_KEY" {
			continue
		}
		if strings.EqualFold(fk.RefTable, table) {
			if err := loadView(); err != nil {
				return err
			}
			if err := ValidateForeignKeyRows(fk, schema, after, schema, after); err != nil {
				return err
			}
			continue
		}
		parentSchema, parentRows, err := readForeignKeyParent(ctx.Storage, db, fk)
		if err != nil {
			return err
		}
		if err := ValidateForeignKeyRows(fk, schema, updated, parentSchema, parentRows); err != nil {
			return err
		}
	}

	tables, err := ctx.Storage.ListTables(db)
	if err != nil {
		return fmt.Errorf("foreign key validation: list tables in %s: %w", db, err)
	}
	for _, info := range tables {
		if strings.EqualFold(info.Name, table) {
			continue
		}
		child, err := ctx.Storage.GetTableSchema(db, info.Name)
		if err != nil {
			return fmt.Errorf("foreign key validation: schema %s: %w", info.Name, err)
		}
		for _, fk := range child.Constraints {
			if fk.Type != "FOREIGN_KEY" || !strings.EqualFold(fk.RefTable, table) {
				continue
			}
			if err := ValidateForeignKeyRows(fk, child, nil, schema, nil); err != nil {
				return err
			}
			if err := loadView(); err != nil {
				return err
			}
			if err := validateRemovedParentKeys(ctx.Storage, db, info.Name, child, schema, fk, before, after); err != nil {
				return err
			}
		}
	}
	return nil
}

func readForeignKeyParent(store storage.StorageEngine, db string, fk storage.TableConstraint) (*storage.TableSchema, []storage.Row, error) {
	schema, err := store.GetTableSchema(db, fk.RefTable)
	if err != nil {
		return nil, nil, fmt.Errorf("foreign key constraint %q: schema %q: %w", fk.Name, fk.RefTable, err)
	}
	rows, err := store.ReadCurrentRows(db, fk.RefTable)
	if err != nil {
		return nil, nil, fmt.Errorf("foreign key constraint %q: read %q: %w", fk.Name, fk.RefTable, err)
	}
	return schema, rows, nil
}

func validateRemovedParentKeys(store storage.StorageEngine, db, childTable string, child, parent *storage.TableSchema, fk storage.TableConstraint, before, after []storage.Row) error {
	removed := BuildRefIndex(before, parent, fk.RefCols)
	for key := range BuildRefIndex(after, parent, fk.RefCols) {
		delete(removed, key)
	}
	if len(removed) == 0 {
		return nil
	}
	children, err := store.ReadCurrentRows(db, childTable)
	if err != nil {
		return fmt.Errorf("foreign key constraint %q: read %q: %w", fk.Name, childTable, err)
	}
	for _, row := range children {
		if removed[BuildFKKey(row, child, fk.Columns)] {
			return fmt.Errorf("foreign key constraint %q violated: table %q still references the updated key", fk.Name, childTable)
		}
	}
	return nil
}
