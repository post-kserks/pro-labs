package types

import (
	"fmt"
	"sort"

	"vaultdb/internal/core/storage"
)

// CascadeDelete contains sorted row positions in the view before the DELETE.
type CascadeDelete struct {
	Table     string
	Positions []int
}

type deleteDependency struct {
	child      string
	constraint storage.TableConstraint
	childByKey map[string][]int
}

type deleteCandidate struct {
	table string
	row   storage.Row
}

type restrictedDelete struct {
	child      string
	position   int
	constraint string
}

// PlanCascadeDeletes resolves all rows affected by a DELETE in the caller's
// write or transaction view. It performs no writes.
func PlanCascadeDeletes(ctx *ExecutionContext, db, root string, indices []int, rows []storage.Row, readRows func(string, string) ([]storage.Row, error), checkRestrict bool) ([]CascadeDelete, error) {
	if len(indices) != len(rows) {
		return nil, fmt.Errorf("delete %q: got %d row positions for %d rows", root, len(indices), len(rows))
	}
	if len(rows) == 0 {
		return nil, nil
	}
	tables, err := ctx.Storage.ListTables(db)
	if err != nil {
		return nil, err
	}
	schemas := make(map[string]*storage.TableSchema, len(tables))
	incoming := make(map[string][]*deleteDependency)
	for _, table := range tables {
		schema, err := ctx.Storage.GetTableSchema(db, table.Name)
		if err != nil {
			return nil, fmt.Errorf("plan delete %q: read schema for %q: %w", root, table.Name, err)
		}
		schemas[table.Name] = schema
		for _, fk := range schema.Constraints {
			if fk.Type == "FOREIGN_KEY" {
				incoming[fk.RefTable] = append(incoming[fk.RefTable], &deleteDependency{child: table.Name, constraint: fk})
			}
		}
	}
	planned := make(map[string]map[int]bool)
	pending := make([]deleteCandidate, 0, len(rows))
	schedule := func(table string, position int, row storage.Row) {
		positions := planned[table]
		if positions[position] {
			return
		}
		if positions == nil {
			positions = make(map[int]bool)
			planned[table] = positions
		}
		positions[position] = true
		pending = append(pending, deleteCandidate{table: table, row: row})
	}
	for i, index := range indices {
		schedule(root, index, rows[i])
	}

	rowsByTable := make(map[string][]storage.Row)
	var restrictions []restrictedDelete
	for i := 0; i < len(pending); i++ {
		parent := pending[i]
		for _, dep := range incoming[parent.table] {
			fk := dep.constraint
			childSchema := schemas[dep.child]
			parentSchema := schemas[parent.table]
			if dep.childByKey == nil {
				if err := ValidateForeignKeyRows(fk, childSchema, nil, parentSchema, nil); err != nil {
					return nil, err
				}
				childRows, loaded := rowsByTable[dep.child]
				if !loaded {
					childRows, err = readRows(db, dep.child)
					if err != nil {
						return nil, fmt.Errorf("foreign key constraint %q: read rows in %q: %w", fk.Name, dep.child, err)
					}
					rowsByTable[dep.child] = childRows
				}
				dep.childByKey = make(map[string][]int)
				for pos, row := range childRows {
					if key := BuildFKKey(row, childSchema, fk.Columns); key != "" {
						dep.childByKey[key] = append(dep.childByKey[key], pos)
					}
				}
			}
			key := BuildFKKey(parent.row, parentSchema, fk.RefCols)
			for _, pos := range dep.childByKey[key] {
				if fk.OnDeleteCascade {
					schedule(dep.child, pos, rowsByTable[dep.child][pos])
				} else if checkRestrict {
					restrictions = append(restrictions, restrictedDelete{child: dep.child, position: pos, constraint: fk.Name})
				}
			}
		}
	}

	// A referenced row can be removed if the same statement also removes
	// each referencing row, including those reached by other cascade paths.
	for _, ref := range restrictions {
		if !planned[ref.child][ref.position] {
			return nil, fmt.Errorf("foreign key constraint %q violated: row in %q references deleted parent row (index %d)", ref.constraint, ref.child, ref.position)
		}
	}

	var plan []CascadeDelete
	for table, positions := range planned {
		targets := make([]int, 0, len(positions))
		for pos := range positions {
			targets = append(targets, pos)
		}
		sort.Ints(targets)
		plan = append(plan, CascadeDelete{Table: table, Positions: targets})
	}
	sort.Slice(plan, func(i, j int) bool { return plan[i].Table < plan[j].Table })
	return plan, nil
}
