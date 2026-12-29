package types

import (
	"slices"

	"vaultdb/internal/core/storage"
)

type CTERelation struct {
	Schema storage.TableSchema
	Rows   []storage.Row
}

type cteScope struct {
	db        string
	relations map[string]*CTERelation
	parent    *cteScope
}

// WithCTEScope creates a child context so local relations live for one WITH.
func (ctx *ExecutionContext) WithCTEScope(db string) *ExecutionContext {
	child := *ctx
	child.cteScope = &cteScope{
		db:        db,
		relations: make(map[string]*CTERelation),
		parent:    ctx.cteScope,
	}
	return &child
}

func (ctx *ExecutionContext) AddCTERelation(relation *CTERelation) {
	ctx.cteScope.relations[relation.Schema.Name] = relation
}

func (ctx *ExecutionContext) CTERelation(db, name string) *CTERelation {
	for scope := ctx.cteScope; scope != nil; scope = scope.parent {
		if scope.db == db {
			if relation := scope.relations[name]; relation != nil {
				return relation
			}
		}
	}
	return nil
}

// WithoutCTEs is used when running persisted SQL with its own name scope.
func (ctx *ExecutionContext) WithoutCTEs() *ExecutionContext {
	if ctx.cteScope == nil {
		return ctx
	}
	child := *ctx
	child.cteScope = nil
	return &child
}

func (ctx *ExecutionContext) RelationExists(db, name string) bool {
	return ctx.CTERelation(db, name) != nil || ctx.Storage.TableExists(db, name)
}

func (ctx *ExecutionContext) RelationSchema(db, name string) (*storage.TableSchema, error) {
	if relation := ctx.CTERelation(db, name); relation != nil {
		return &relation.Schema, nil
	}
	return ctx.Storage.GetTableSchema(db, name)
}

func (ctx *ExecutionContext) ReadCurrentRelationRows(db, name string) ([]storage.Row, error) {
	if relation := ctx.CTERelation(db, name); relation != nil {
		// ORDER BY and other SELECT operators may reorder the input.
		return slices.Clone(relation.Rows), nil
	}
	return ctx.Storage.ReadCurrentRows(db, name)
}
