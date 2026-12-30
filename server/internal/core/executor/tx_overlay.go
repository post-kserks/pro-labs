package executor

// Transactional overlay, serialization of buffered operations on spill,
// freezing of volatile functions, and serialization of autocommit writes with commits.
//
// Consistency invariant (why overlay at read time and re-evaluation at COMMIT
// yield the same result):
//   1. Accessed table versions are checked against the transaction's storage
//      snapshot before COMMIT. Nested reads while replaying an operation see
//      only the earlier buffered operations.
//   2. Bug #3: the only remaining source of divergence is volatile functions
//      (NOW, CURRENT_*, UUID). They are "frozen" into literals at buffering time
//      (freeze*), so overlay and commit-apply use identical values.

import (
	"encoding/json"
	"fmt"
	"strings"

	"vaultdb/internal/core/executor/commands/dml"
	"vaultdb/internal/core/executor/types"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

func init() {
	// Register codec that restores typed Payload on spill.
	txmanager.EncodePendingOp = encodePendingOp
	txmanager.DecodePendingOp = decodePendingOp
}

// applyTxOverlay applies buffered operations of the active transaction on top of
// the base (committed) rows of a table — this is read-your-own-writes
// (Bug #1). Outside a transaction, returns base unchanged. Also captures the
// OCC version snapshot at read time (Bug #2a).
//
// Applied ONLY on current-read paths (ReadCurrentRows); for AS OF /
// time-travel, overlay is not applied — only committed history should be there.
func applyTxOverlay(ctx *ExecutionContext, db, table string, base []storage.Row) ([]storage.Row, error) {
	if ctx == nil || ctx.InCommitApply || ctx.Session == nil || !ctx.Session.IsInTx() {
		return base, nil
	}
	tx := ctx.Session.GetActiveTx()
	if tx == nil {
		return base, nil
	}

	// OCC: version snapshot on first access (read) — Bug #2a.
	if ctx.TxManager != nil && tx.Isolation != txmanager.ReadCommitted {
		ctx.TxManager.RecordAccess(tx, db, table)
	}
	tx.SetHasDependentReads(true)

	ops, err := tx.ReadOps()
	if err != nil {
		return nil, err
	}
	if ctx.OverlayOpLimit != nil && *ctx.OverlayOpLimit < len(ops) {
		ops = ops[:*ctx.OverlayOpLimit]
	}

	relevant := false
	for _, op := range ops {
		if opAffectsOverlayTable(op, db, table) {
			relevant = true
			break
		}
	}
	if !relevant {
		return base, nil
	}

	schema, err := ctx.Storage.GetTableSchema(db, table)
	if err != nil {
		return nil, err
	}

	result := make([]storage.Row, len(base))
	copy(result, base)

	for i := range ops {
		op := ops[i]
		if !opAffectsOverlayTable(op, db, table) {
			continue
		}
		opCtx := *ctx
		opCtx.OverlayOpLimit = &i
		switch op.Type {
		case "insert":
			s, ok := op.Payload.(*parser.InsertStatement)
			if !ok {
				return nil, fmt.Errorf("tx overlay: invalid insert payload type %T", op.Payload)
			}
			cmd := &dml.InsertCommand{}
			cmd.SetStmt(s)
			result, err = cmd.OverlayRows(&opCtx, schema, result)
			if err != nil {
				return nil, err
			}
		case "update":
			s, ok := op.Payload.(*parser.UpdateStatement)
			if !ok {
				return nil, fmt.Errorf("tx overlay: invalid update payload type %T", op.Payload)
			}
			matches, err := types.PrepareMutationPredicate(&opCtx, db, table, schema, s.Where, "UPDATE")
			if err != nil {
				return nil, err
			}
			for idx := range result {
				oldRow := result[idx]
				match, err := matches(oldRow)
				if err != nil {
					return nil, err
				}
				if match {
					updates := make(map[string]storage.Value, len(s.Assignments))
					for _, assignment := range s.Assignments {
						value, err := evalOperand(assignment.Value, oldRow, schema, &opCtx)
						if err != nil {
							return nil, fmt.Errorf("tx overlay: column '%s': %w", assignment.Column, err)
						}
						updates[assignment.Column] = value
					}
					result[idx] = applyUpdatesToRow(oldRow, schema, updates)
				}
			}
		case "delete":
			if op.DeletePositions != nil {
				if ctx.TxManager != nil {
					if err := ctx.TxManager.CheckBufferedWriteSnapshot(tx); err != nil {
						return nil, err
					}
				}
				result, err = deleteOverlayRows(result, op.DeletePositions[table])
				if err != nil {
					return nil, err
				}
				continue
			}
			s, ok := op.Payload.(*parser.DeleteStatement)
			if !ok {
				return nil, fmt.Errorf("tx overlay: invalid delete payload type %T", op.Payload)
			}
			matches, err := types.PrepareMutationPredicate(&opCtx, db, table, schema, s.Where, "DELETE")
			if err != nil {
				return nil, err
			}
			kept := result[:0]
			for _, row := range result {
				match, err := matches(row)
				if err != nil {
					return nil, err
				}
				if !match {
					kept = append(kept, row)
				}
			}
			result = kept
		case "truncate":
			result = result[:0]
		}
	}
	return result, nil
}

func opAffectsOverlayTable(op txmanager.PendingOp, db, table string) bool {
	if op.DB != db {
		return false
	}
	if op.Type == "delete" && op.DeletePositions != nil {
		return len(op.DeletePositions[table]) != 0
	}
	return op.Table == table
}

func deleteOverlayRows(rows []storage.Row, positions []int) ([]storage.Row, error) {
	kept := rows[:0]
	start := 0
	for _, pos := range positions {
		if pos < start || pos >= len(rows) {
			return nil, fmt.Errorf("tx overlay: invalid delete position %d", pos)
		}
		kept = append(kept, rows[start:pos]...)
		start = pos + 1
	}
	return append(kept, rows[start:]...), nil
}

// applyUpdatesToRow returns a copy of row with assignments applied.
func applyUpdatesToRow(row storage.Row, schema *storage.TableSchema, updates map[string]storage.Value) storage.Row {
	nr := make(storage.Row, len(row))
	copy(nr, row)
	for col, val := range updates {
		for ci, sc := range schema.Columns {
			if strings.EqualFold(sc.Name, col) && ci < len(nr) {
				nr[ci] = val
				break
			}
		}
	}
	return nr
}

// mutateUnderTableLock executes fn under per-table commit lock, so that
// autocommit writes (storage mutation + version bump in notifyMutation)
// serialize with transaction commits (Bug #2b).
//
// Deadlock guard: during applyOps inside Commit, locks are already held, so when
// ctx.InCommitApply=true we do NOT acquire them again (sync.Mutex is not reentrant).
func mutateUnderTableLock(ctx *ExecutionContext, db, table string, fn func() error) error {
	if ctx == nil || ctx.InCommitApply || ctx.TxManager == nil {
		return fn()
	}
	unlock := ctx.TxManager.LockTables([]string{txmanager.TableKey(db, table)})
	defer unlock()
	return fn()
}

// volatileFuncs — functions whose value changes on each call and which
// need to be "frozen" during buffering (Bug #3).
var volatileFuncs = map[string]bool{
	"NOW":               true,
	"CURRENT_TIMESTAMP": true,
	"CURRENT_DATE":      true,
	"CURRENT_TIME":      true,
	"UUID":              true,
}

// rawToParserValue converts a computed Go value back to an AST literal.
func rawToParserValue(v interface{}) parser.Value {
	switch x := v.(type) {
	case nil:
		return parser.Value{Type: "null"}
	case int:
		return parser.Value{Type: "int", IntVal: int64(x)}
	case int64:
		return parser.Value{Type: "int", IntVal: x}
	case float64:
		return parser.Value{Type: "float", FltVal: x}
	case bool:
		return parser.Value{Type: "bool", BoolVal: x}
	case string:
		return parser.Value{Type: "string", StrVal: x}
	default:
		return parser.Value{Type: "string", StrVal: fmt.Sprintf("%v", x)}
	}
}

// freezeVolatileExpr replaces volatile function calls with computed literals,
// recursively traversing the expression. Other nodes are reconstructed without changing semantics.
func freezeVolatileExpr(e parser.Expression, ctx *ExecutionContext) (parser.Expression, error) {
	switch v := e.(type) {
	case *parser.FunctionCall:
		if volatileFuncs[strings.ToUpper(v.Name)] {
			val, err := evalFunctionCall(v, nil, nil, ctx)
			if err != nil {
				return nil, err
			}
			pv := rawToParserValue(val)
			return &pv, nil
		}
		args := make([]parser.Expression, len(v.Args))
		for i, a := range v.Args {
			fa, err := freezeVolatileExpr(a, ctx)
			if err != nil {
				return nil, err
			}
			args[i] = fa
		}
		return &parser.FunctionCall{Name: v.Name, Args: args}, nil
	case *parser.BinaryExpr:
		l, err := freezeVolatileExpr(v.Left, ctx)
		if err != nil {
			return nil, err
		}
		r, err := freezeVolatileExpr(v.Right, ctx)
		if err != nil {
			return nil, err
		}
		return &parser.BinaryExpr{Left: l, Operator: v.Operator, Right: r}, nil
	case *parser.AndExpr:
		l, err := freezeVolatileExpr(v.Left, ctx)
		if err != nil {
			return nil, err
		}
		r, err := freezeVolatileExpr(v.Right, ctx)
		if err != nil {
			return nil, err
		}
		return &parser.AndExpr{Left: l, Right: r}, nil
	case *parser.OrExpr:
		l, err := freezeVolatileExpr(v.Left, ctx)
		if err != nil {
			return nil, err
		}
		r, err := freezeVolatileExpr(v.Right, ctx)
		if err != nil {
			return nil, err
		}
		return &parser.OrExpr{Left: l, Right: r}, nil
	case *parser.NotExpr:
		inner, err := freezeVolatileExpr(v.Expr, ctx)
		if err != nil {
			return nil, err
		}
		return &parser.NotExpr{Expr: inner}, nil
	case *parser.InExpr:
		l, err := freezeVolatileExpr(v.Left, ctx)
		if err != nil {
			return nil, err
		}
		list := make([]parser.Expression, len(v.Right))
		for i, r := range v.Right {
			fr, err := freezeVolatileExpr(r, ctx)
			if err != nil {
				return nil, err
			}
			list[i] = fr
		}
		return &parser.InExpr{Left: l, Right: list, Not: v.Not}, nil
	default:
		return e, nil
	}
}

// freezeInsert captures volatile values and the rows selected by INSERT ... SELECT
// while the original statement's snapshot is still active.
func freezeInsert(s *parser.InsertStatement, ctx *ExecutionContext) (*parser.InsertStatement, error) {
	cp := *s
	if s.OnConflict != nil {
		conflict := *s.OnConflict
		conflict.Assignments = make([]parser.Assignment, len(s.OnConflict.Assignments))
		for i, assignment := range s.OnConflict.Assignments {
			value, err := freezeVolatileExpr(assignment.Value, ctx)
			if err != nil {
				return nil, err
			}
			conflict.Assignments[i] = parser.Assignment{Column: assignment.Column, Value: value}
		}
		cp.OnConflict = &conflict
	}
	if s.SelectQuery != nil {
		db, err := requireCurrentDB(ctx)
		if err != nil {
			return nil, err
		}
		schema, err := ctx.Storage.GetTableSchema(db, s.TableName)
		if err != nil {
			return nil, err
		}
		cmd := &dml.InsertCommand{}
		cmd.SetStmt(s)
		rows, err := cmd.BuildRowsFromSelect(ctx, schema)
		if err != nil {
			return nil, err
		}
		cp.SelectQuery = nil
		cp.Columns = nil
		cp.Rows = make([][]parser.Expression, len(rows))
		for i, row := range rows {
			values := make([]parser.Expression, len(row))
			for j, value := range row {
				values[j] = rawToParserValue(value)
			}
			cp.Rows[i] = values
		}
		return &cp, nil
	}
	cp.Rows = make([][]parser.Expression, len(s.Rows))
	for i, row := range s.Rows {
		nr := make([]parser.Expression, len(row))
		for j, ex := range row {
			fe, err := freezeVolatileExpr(ex, ctx)
			if err != nil {
				return nil, err
			}
			nr[j] = fe
		}
		cp.Rows[i] = nr
	}
	return &cp, nil
}

// freezeUpdate returns a copy of UPDATE with frozen volatile functions in
// assignments and WHERE.
func freezeUpdate(s *parser.UpdateStatement, ctx *ExecutionContext) (*parser.UpdateStatement, error) {
	cp := *s
	cp.Assignments = make([]parser.Assignment, len(s.Assignments))
	for i, a := range s.Assignments {
		fv, err := freezeVolatileExpr(a.Value, ctx)
		if err != nil {
			return nil, err
		}
		cp.Assignments[i] = parser.Assignment{Column: a.Column, Value: fv}
	}
	if s.Where != nil {
		fw, err := freezeVolatileExpr(s.Where, ctx)
		if err != nil {
			return nil, err
		}
		cp.Where = fw
	}
	return &cp, nil
}

// freezeDelete returns a copy of DELETE with frozen volatile WHERE.
func freezeDelete(s *parser.DeleteStatement, ctx *ExecutionContext) (*parser.DeleteStatement, error) {
	if s.Where == nil {
		return s, nil
	}
	cp := *s
	fw, err := freezeVolatileExpr(s.Where, ctx)
	if err != nil {
		return nil, err
	}
	cp.Where = fw
	return &cp, nil
}

// --- PendingOp serialization for spill ----------------------------------
//
// JSON cannot restore interface fields (parser.Expression inside
// statements), so we use an explicit wire format with type tags. Any
// unsupported node/form produces an error — operations are NOT silently lost.

type wireExpr struct {
	K     string      `json:"k"`
	Type  string      `json:"t,omitempty"`
	I     int64       `json:"i,omitempty"`
	F     float64     `json:"f,omitempty"`
	S     string      `json:"s,omitempty"`
	B     bool        `json:"b,omitempty"`
	Name  string      `json:"n,omitempty"`
	Table string      `json:"table,omitempty"`
	Op    string      `json:"o,omitempty"`
	Left  *wireExpr   `json:"l,omitempty"`
	Right *wireExpr   `json:"r,omitempty"`
	Args  []*wireExpr `json:"a,omitempty"`
	List  []*wireExpr `json:"li,omitempty"`
	Not   bool        `json:"not,omitempty"`
	Idx   int         `json:"ix,omitempty"`
}

type wireAssign struct {
	Column string    `json:"c"`
	Value  *wireExpr `json:"v"`
}

type wireOp struct {
	Type     string        `json:"type"`
	DB       string        `json:"db"`
	Table    string        `json:"table"`
	Pos      int           `json:"pos,omitempty"`
	Insert   *wireInsert   `json:"insert,omitempty"`
	Update   *wireUpdate   `json:"update,omitempty"`
	Delete   *wireDelete   `json:"delete,omitempty"`
	Truncate *wireTruncate `json:"truncate,omitempty"`
}

type wireInsert struct {
	TableName  string        `json:"table"`
	Columns    []string      `json:"columns,omitempty"`
	Rows       [][]*wireExpr `json:"rows"`
	OnConflict *wireConflict `json:"on_conflict,omitempty"`
	OrReplace  bool          `json:"or_replace,omitempty"`
}

type wireConflict struct {
	Columns     []string     `json:"columns,omitempty"`
	Action      string       `json:"action"`
	Assignments []wireAssign `json:"assignments,omitempty"`
}

type wireUpdate struct {
	TableName   string       `json:"table"`
	Assignments []wireAssign `json:"assignments"`
	Where       *wireExpr    `json:"where,omitempty"`
}

type wireDelete struct {
	TableName string           `json:"table"`
	Where     *wireExpr        `json:"where,omitempty"`
	Positions map[string][]int `json:"positions"`
}

type wireTruncate struct {
	TableName string `json:"table"`
}

func encodeExpr(e parser.Expression) (*wireExpr, error) {
	if e == nil {
		return nil, nil
	}
	switch v := e.(type) {
	case parser.Value:
		return &wireExpr{K: "val", Type: v.Type, I: v.IntVal, F: v.FltVal, S: v.StrVal, B: v.BoolVal}, nil
	case *parser.Value:
		return &wireExpr{K: "val", Type: v.Type, I: v.IntVal, F: v.FltVal, S: v.StrVal, B: v.BoolVal}, nil
	case *parser.ColumnRef:
		return &wireExpr{K: "col", Name: v.Name, Table: v.Table}, nil
	case *parser.BinaryExpr:
		l, err := encodeExpr(v.Left)
		if err != nil {
			return nil, err
		}
		r, err := encodeExpr(v.Right)
		if err != nil {
			return nil, err
		}
		return &wireExpr{K: "bin", Op: v.Operator, Left: l, Right: r}, nil
	case *parser.AndExpr:
		l, err := encodeExpr(v.Left)
		if err != nil {
			return nil, err
		}
		r, err := encodeExpr(v.Right)
		if err != nil {
			return nil, err
		}
		return &wireExpr{K: "and", Left: l, Right: r}, nil
	case *parser.OrExpr:
		l, err := encodeExpr(v.Left)
		if err != nil {
			return nil, err
		}
		r, err := encodeExpr(v.Right)
		if err != nil {
			return nil, err
		}
		return &wireExpr{K: "or", Left: l, Right: r}, nil
	case *parser.NotExpr:
		l, err := encodeExpr(v.Expr)
		if err != nil {
			return nil, err
		}
		return &wireExpr{K: "not", Left: l}, nil
	case *parser.FunctionCall:
		args := make([]*wireExpr, len(v.Args))
		for i, a := range v.Args {
			wa, err := encodeExpr(a)
			if err != nil {
				return nil, err
			}
			args[i] = wa
		}
		return &wireExpr{K: "fn", Name: v.Name, Args: args}, nil
	case *parser.InExpr:
		l, err := encodeExpr(v.Left)
		if err != nil {
			return nil, err
		}
		list := make([]*wireExpr, len(v.Right))
		for i, r := range v.Right {
			wr, err := encodeExpr(r)
			if err != nil {
				return nil, err
			}
			list[i] = wr
		}
		return &wireExpr{K: "in", Left: l, List: list, Not: v.Not}, nil
	case *parser.ParamRef:
		return &wireExpr{K: "param", Idx: v.Index}, nil
	default:
		return nil, fmt.Errorf("spill: unsupported expression type %T", e)
	}
}

func decodeExpr(w *wireExpr) (parser.Expression, error) {
	if w == nil {
		return nil, nil
	}
	switch w.K {
	case "val":
		return &parser.Value{Type: w.Type, IntVal: w.I, FltVal: w.F, StrVal: w.S, BoolVal: w.B}, nil
	case "col":
		return &parser.ColumnRef{Name: w.Name, Table: w.Table}, nil
	case "bin":
		l, err := decodeExpr(w.Left)
		if err != nil {
			return nil, err
		}
		r, err := decodeExpr(w.Right)
		if err != nil {
			return nil, err
		}
		return &parser.BinaryExpr{Left: l, Operator: w.Op, Right: r}, nil
	case "and":
		l, err := decodeExpr(w.Left)
		if err != nil {
			return nil, err
		}
		r, err := decodeExpr(w.Right)
		if err != nil {
			return nil, err
		}
		return &parser.AndExpr{Left: l, Right: r}, nil
	case "or":
		l, err := decodeExpr(w.Left)
		if err != nil {
			return nil, err
		}
		r, err := decodeExpr(w.Right)
		if err != nil {
			return nil, err
		}
		return &parser.OrExpr{Left: l, Right: r}, nil
	case "not":
		l, err := decodeExpr(w.Left)
		if err != nil {
			return nil, err
		}
		return &parser.NotExpr{Expr: l}, nil
	case "fn":
		args := make([]parser.Expression, len(w.Args))
		for i, a := range w.Args {
			da, err := decodeExpr(a)
			if err != nil {
				return nil, err
			}
			args[i] = da
		}
		return &parser.FunctionCall{Name: w.Name, Args: args}, nil
	case "in":
		l, err := decodeExpr(w.Left)
		if err != nil {
			return nil, err
		}
		list := make([]parser.Expression, len(w.List))
		for i, r := range w.List {
			dr, err := decodeExpr(r)
			if err != nil {
				return nil, err
			}
			list[i] = dr
		}
		return &parser.InExpr{Left: l, Right: list, Not: w.Not}, nil
	case "param":
		return &parser.ParamRef{Index: w.Idx}, nil
	default:
		return nil, fmt.Errorf("spill: unknown expr kind %q", w.K)
	}
}

func encodePendingOp(op txmanager.PendingOp) ([]byte, error) {
	w := wireOp{Type: op.Type, DB: op.DB, Table: op.Table, Pos: op.Pos}
	switch op.Type {
	case "insert":
		s, ok := op.Payload.(*parser.InsertStatement)
		if !ok {
			return nil, fmt.Errorf("spill: invalid insert payload type %T", op.Payload)
		}
		if s.SelectQuery != nil || len(s.Returning) > 0 {
			return nil, fmt.Errorf("spill: INSERT with unbuffered SELECT or RETURNING is not supported")
		}
		wi := &wireInsert{TableName: s.TableName, Columns: s.Columns, OrReplace: s.OrReplace}
		if s.OnConflict != nil {
			wi.OnConflict = &wireConflict{Columns: s.OnConflict.Columns, Action: s.OnConflict.Action}
			for _, assignment := range s.OnConflict.Assignments {
				value, err := encodeExpr(assignment.Value)
				if err != nil {
					return nil, err
				}
				wi.OnConflict.Assignments = append(wi.OnConflict.Assignments, wireAssign{Column: assignment.Column, Value: value})
			}
		}
		wi.Rows = make([][]*wireExpr, len(s.Rows))
		for i, row := range s.Rows {
			wr := make([]*wireExpr, len(row))
			for j, ex := range row {
				we, err := encodeExpr(ex)
				if err != nil {
					return nil, err
				}
				wr[j] = we
			}
			wi.Rows[i] = wr
		}
		w.Insert = wi
	case "update":
		s, ok := op.Payload.(*parser.UpdateStatement)
		if !ok {
			return nil, fmt.Errorf("spill: invalid update payload type %T", op.Payload)
		}
		if s.FromTable != "" || s.FromSubquery != nil || len(s.Returning) > 0 {
			return nil, fmt.Errorf("spill: UPDATE with FROM/RETURNING is not supported")
		}
		wu := &wireUpdate{TableName: s.TableName}
		wu.Assignments = make([]wireAssign, len(s.Assignments))
		for i, a := range s.Assignments {
			we, err := encodeExpr(a.Value)
			if err != nil {
				return nil, err
			}
			wu.Assignments[i] = wireAssign{Column: a.Column, Value: we}
		}
		ww, err := encodeExpr(s.Where)
		if err != nil {
			return nil, err
		}
		wu.Where = ww
		w.Update = wu
	case "delete":
		s, ok := op.Payload.(*parser.DeleteStatement)
		if !ok {
			return nil, fmt.Errorf("spill: invalid delete payload type %T", op.Payload)
		}
		if len(s.Returning) > 0 {
			return nil, fmt.Errorf("spill: DELETE with RETURNING is not supported")
		}
		ww, err := encodeExpr(s.Where)
		if err != nil {
			return nil, err
		}
		w.Delete = &wireDelete{TableName: s.TableName, Where: ww, Positions: op.DeletePositions}
	case "truncate":
		s, ok := op.Payload.(*parser.TruncateStatement)
		if !ok {
			return nil, fmt.Errorf("spill: invalid truncate payload type %T", op.Payload)
		}
		w.Truncate = &wireTruncate{TableName: s.TableName}
	default:
		return nil, fmt.Errorf("spill: unknown op type %q", op.Type)
	}
	// json.Marshal does not insert newlines — safe for line-by-line spill.
	return json.Marshal(w)
}

func decodePendingOp(data []byte) (txmanager.PendingOp, error) {
	var w wireOp
	if err := json.Unmarshal(data, &w); err != nil {
		return txmanager.PendingOp{}, err
	}
	op := txmanager.PendingOp{Type: w.Type, DB: w.DB, Table: w.Table, Pos: w.Pos}
	switch w.Type {
	case "insert":
		if w.Insert == nil {
			return op, fmt.Errorf("spill: missing insert body")
		}
		s := &parser.InsertStatement{TableName: w.Insert.TableName, Columns: w.Insert.Columns, OrReplace: w.Insert.OrReplace}
		if conflict := w.Insert.OnConflict; conflict != nil {
			s.OnConflict = &parser.OnConflictClause{Columns: conflict.Columns, Action: conflict.Action}
			for _, assignment := range conflict.Assignments {
				value, err := decodeExpr(assignment.Value)
				if err != nil {
					return op, err
				}
				s.OnConflict.Assignments = append(s.OnConflict.Assignments, parser.Assignment{Column: assignment.Column, Value: value})
			}
		}
		s.Rows = make([][]parser.Expression, len(w.Insert.Rows))
		for i, row := range w.Insert.Rows {
			nr := make([]parser.Expression, len(row))
			for j, we := range row {
				de, err := decodeExpr(we)
				if err != nil {
					return op, err
				}
				nr[j] = de
			}
			s.Rows[i] = nr
		}
		op.Payload = s
	case "update":
		if w.Update == nil {
			return op, fmt.Errorf("spill: missing update body")
		}
		s := &parser.UpdateStatement{TableName: w.Update.TableName}
		s.Assignments = make([]parser.Assignment, len(w.Update.Assignments))
		for i, a := range w.Update.Assignments {
			dv, err := decodeExpr(a.Value)
			if err != nil {
				return op, err
			}
			s.Assignments[i] = parser.Assignment{Column: a.Column, Value: dv}
		}
		dw, err := decodeExpr(w.Update.Where)
		if err != nil {
			return op, err
		}
		s.Where = dw
		op.Payload = s
	case "delete":
		if w.Delete == nil {
			return op, fmt.Errorf("spill: missing delete body")
		}
		s := &parser.DeleteStatement{TableName: w.Delete.TableName}
		dw, err := decodeExpr(w.Delete.Where)
		if err != nil {
			return op, err
		}
		s.Where = dw
		op.Payload = s
		op.DeletePositions = w.Delete.Positions
	case "truncate":
		if w.Truncate == nil {
			return op, fmt.Errorf("spill: missing truncate body")
		}
		op.Payload = &parser.TruncateStatement{TableName: w.Truncate.TableName}
	default:
		return op, fmt.Errorf("spill: unknown op type %q", w.Type)
	}
	return op, nil
}
