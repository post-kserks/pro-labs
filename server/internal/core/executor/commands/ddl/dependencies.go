package ddl

import (
	"fmt"
	"strings"

	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
)

// Resolve constraints against the complete table, including definitions that
// follow the referencing column. Never publish a partially validated schema.
func bindTableConstraints(store storage.StorageEngine, schema *storage.TableSchema, defs []parser.AlterAddConstraint) error {
	if len(defs) > 0 && schema.PartitionBy != nil {
		return fmt.Errorf("table constraints on partitioned tables are unsupported")
	}
	names := map[string]bool{}
	hasPrimary := false
	for i, col := range schema.Columns {
		if col.PrimaryKey {
			if hasPrimary {
				return fmt.Errorf("multiple primary keys on %q", schema.Name)
			}
			hasPrimary = true
			schema.Columns[i].NotNull = true
		}
	}
	for i, def := range defs {
		name := def.Name
		if name == "" {
			name = fmt.Sprintf("%s_%s_%d", schema.Name, strings.ToLower(def.Type), i+1)
		}
		if names[strings.ToLower(name)] {
			return fmt.Errorf("duplicate constraint %q", name)
		}
		names[strings.ToLower(name)] = true
		spec := storage.TableConstraint{Name: name, Type: def.Type, Columns: append([]string(nil), def.Columns...), RefTable: def.RefTable, RefCols: append([]string(nil), def.RefCols...), Expr: def.CheckExpr, OnDeleteCascade: def.OnDeleteCascade}
		pos, err := distinctConstraintColumns(schema, spec.Columns, name)
		if err != nil {
			return err
		}
		switch spec.Type {
		case "PRIMARY_KEY":
			if hasPrimary {
				return fmt.Errorf("multiple primary keys on %q", schema.Name)
			}
			hasPrimary = true
			for _, p := range pos {
				schema.Columns[p].PrimaryKey = true
				schema.Columns[p].NotNull = true
			}
			continue
		case "CHECK":
			if err := validateAddedCheck(spec, schema, nil); err != nil {
				return err
			}
		case "UNIQUE", "FOREIGN_KEY":
		default:
			return fmt.Errorf("unsupported constraint %q", def.Type)
		}
		schema.Constraints = append(schema.Constraints, spec)
	}
	for i := range schema.Constraints {
		fk := &schema.Constraints[i]
		if fk.Type != "FOREIGN_KEY" {
			continue
		}
		ref := schema
		self := strings.EqualFold(fk.RefTable, schema.Name)
		if self {
			fk.RefTable = schema.Name
		} else {
			var err error
			ref, err = store.GetTableSchema(schema.Database, fk.RefTable)
			if err != nil {
				return fmt.Errorf("foreign key %q: %w", fk.Name, err)
			}
		}
		if err := types.ValidateForeignKeyRows(*fk, schema, nil, ref, nil); err != nil {
			return err
		}
		if err := requireReferenceKey(store, ref, fk.RefCols, self, ""); err != nil {
			return err
		}
	}
	return nil
}

func distinctConstraintColumns(schema *storage.TableSchema, columns []string, name string) ([]int, error) {
	positions, err := storage.UniqueColumnPositions(schema, columns)
	if err != nil {
		return nil, err
	}
	used := make(map[int]bool, len(positions))
	for _, position := range positions {
		if used[position] {
			return nil, fmt.Errorf("duplicate column in constraint %q", name)
		}
		used[position] = true
	}
	return positions, nil
}

func requireReferenceKey(store storage.StorageEngine, parent *storage.TableSchema, columns []string, creating bool, excluded string) error {
	if parent.PartitionBy != nil {
		return fmt.Errorf("foreign key to partitioned table %q is unsupported", parent.Name)
	}
	matches := func(key []string) bool {
		if len(key) != len(columns) || len(key) == 0 {
			return false
		}
		expected := map[string]bool{}
		for _, col := range key {
			expected[strings.ToLower(col)] = true
		}
		for _, col := range columns {
			if !expected[strings.ToLower(col)] {
				return false
			}
			delete(expected, strings.ToLower(col))
		}
		return true
	}
	var pk []string
	for _, col := range parent.Columns {
		if col.PrimaryKey {
			pk = append(pk, col.Name)
		}
		if col.Unique && matches([]string{col.Name}) {
			return nil
		}
	}
	if matches(pk) {
		return nil
	}
	for _, c := range parent.Constraints {
		if c.Type == "UNIQUE" && matches(c.Columns) {
			return nil
		}
	}
	if !creating {
		names, err := store.ListIndexes(parent.Database, parent.Name)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == excluded {
				continue
			}
			idx, ok := store.GetIndex(parent.Database, parent.Name, name)
			if ok && idx.IsUnique() && matches(strings.Split(idx.Column(), ",")) {
				return nil
			}
		}
	}
	return fmt.Errorf("foreign key requires a primary or unique key on %s(%s)", parent.Name, strings.Join(columns, ","))
}

// A single-table schema swap cannot rewrite dependencies in another table.
// Reject the statement before changing either schema.
func checkColumnDependencies(store storage.StorageEngine, db, table, column string, rename bool) error {
	if err := types.CheckReferencedTable(store, db, table, column, rename); err != nil {
		return err
	}
	schema, err := store.GetTableSchema(db, table)
	if err != nil {
		return err
	}
	probe := *schema
	probe.Columns = nil
	dropsPrimary, keepsPrimary := false, false
	for _, col := range schema.Columns {
		if !strings.EqualFold(col.Name, column) {
			probe.Columns = append(probe.Columns, col)
			keepsPrimary = keepsPrimary || col.PrimaryKey
		} else if !rename {
			dropsPrimary = col.PrimaryKey
		}
	}
	if dropsPrimary && keepsPrimary {
		return fmt.Errorf("column %q required by composite primary key", column)
	}
	for _, spec := range schema.Constraints {
		if spec.Type == "CHECK" {
			if err := validateAddedCheck(spec, &probe, nil); err != nil {
				return fmt.Errorf("column %q required by CHECK: %w", column, err)
			}
		}
		if !rename {
			for _, name := range spec.Columns {
				if strings.EqualFold(name, column) {
					return fmt.Errorf("column %q required by constraint %q", column, spec.Name)
				}
			}
		}
	}
	return nil
}

// An FK backed only by a standalone unique index must retain a candidate
// key when that index is dropped. A redundant index may be removed.
func checkIndexDependencies(store storage.StorageEngine, db, indexName string) error {
	tables, err := store.ListTables(db)
	if err != nil {
		return err
	}
	for _, parent := range tables {
		idx, ok := store.GetIndex(db, parent.Name, indexName)
		if !ok || !idx.IsUnique() {
			continue
		}
		schema, err := store.GetTableSchema(db, parent.Name)
		if err != nil {
			return err
		}
		for _, info := range tables {
			child, err := store.GetTableSchema(db, info.Name)
			if err != nil {
				return err
			}
			for _, fk := range child.Constraints {
				if fk.Type == "FOREIGN_KEY" && strings.EqualFold(fk.RefTable, parent.Name) {
					if err := requireReferenceKey(store, schema, fk.RefCols, false, indexName); err != nil {
						return fmt.Errorf("cannot drop index %q used by foreign key %q: %w", indexName, fk.Name, err)
					}
				}
			}
		}
	}
	return nil
}
