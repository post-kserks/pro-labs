package parser

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode"

	"vaultdb/internal/core/lexer"
)

// defaultGlobalCache is the package-level cache used by ParseCached.
var defaultGlobalCache = NewStatementCache(defaultStatementCacheCapacity)

// Parse parses one SQL statement terminated by ';'.
func Parse(sql string) (Statement, error) {
	stmt, err := parse(sql)
	if err != nil {
		slog.Debug("parse error", "input", sql, "error", err)
		return nil, fmt.Errorf("invalid query syntax")
	}
	return stmt, nil
}

// ParseCached parses SQL with a cache lookup first. Uses the package-level cache.
func ParseCached(sql string) (Statement, error) {
	return ParseCachedWith(sql, defaultGlobalCache)
}

// ParseCachedWith parses SQL using the provided StatementCache.
func ParseCachedWith(sql string, cache *StatementCache) (Statement, error) {
	if stmt, ok := cache.Get(sql); ok {
		return stmt, nil
	}
	stmt, err := Parse(sql)
	if err != nil {
		return nil, err
	}
	cache.Put(sql, stmt)
	return stmt, nil
}

// ParseExpression parses a standalone SQL expression (no statement wrapper).
func ParseExpression(expr string) (Expression, error) {
	return parseExpressionText(expr, false)
}

// ParseCompleteExpression rejects trailing tokens after a standalone expression.
func ParseCompleteExpression(expr string) (Expression, error) {
	return parseExpressionText(expr, true)
}

func parseExpressionText(expr string, complete bool) (Expression, error) {
	if strings.TrimSpace(expr) == "" {
		return nil, fmt.Errorf("empty expression")
	}
	l := lexer.New(expr)
	tokens := make([]lexer.Token, 0, 64)
	for {
		tok := l.NextToken()
		if tok.Type == lexer.TOKEN_ILLEGAL {
			return nil, fmt.Errorf("syntax error at line %d, col %d: illegal token '%s'", tok.Line, tok.Col, tok.Literal)
		}
		tokens = append(tokens, tok)
		if tok.Type == lexer.TOKEN_EOF {
			break
		}
	}
	p := &sqlParser{tokens: tokens}
	parsed, err := p.parseExpression()
	if err != nil {
		return nil, err
	}
	if next := p.current(); complete && next.Type != lexer.TOKEN_EOF {
		return nil, fmt.Errorf("unexpected token %q after expression", next.Literal)
	}
	return parsed, nil
}

// FormatExpression converts a parsed expression back to a SQL string.
func FormatExpression(expr Expression) string {
	var sb strings.Builder
	writeExpression(&sb, expr)
	return sb.String()
}

// writeExpression emits recursively into a single buffer instead of materializing
// intermediate SQL strings at each AST node. In particular, left-associated
// AND/OR and arithmetic chains now copy only the final output.
func writeExpression(sb *strings.Builder, expr Expression) {
	switch e := expr.(type) {
	case nil:
		return
	case *BinaryExpr:
		writeExpression(sb, e.Left)
		sb.WriteByte(' ')
		sb.WriteString(e.Operator)
		sb.WriteByte(' ')
		writeExpression(sb, e.Right)
	case *AndExpr:
		sb.WriteByte('(')
		writeExpression(sb, e.Left)
		sb.WriteString(" AND ")
		writeExpression(sb, e.Right)
		sb.WriteByte(')')
	case *OrExpr:
		sb.WriteByte('(')
		writeExpression(sb, e.Left)
		sb.WriteString(" OR ")
		writeExpression(sb, e.Right)
		sb.WriteByte(')')
	case *NotExpr:
		sb.WriteString("NOT ")
		writeExpression(sb, e.Expr)
	case *ColumnRef:
		if e.Table != "" {
			sb.WriteString(e.Table)
			sb.WriteByte('.')
		}
		sb.WriteString(e.Name)
	case Value:
		writeValueSQL(sb, e)
	case *Value:
		writeValueSQL(sb, *e)
	case *InExpr:
		writeExpression(sb, e.Left)
		sb.WriteByte(' ')
		if e.Not {
			sb.WriteString("NOT ")
		}
		sb.WriteString("IN (")
		writeExpressionList(sb, e.Right)
		sb.WriteByte(')')
	case *ParamRef:
		sb.WriteByte('$')
		writeSQLInt(sb, int64(e.Index))
	case *FunctionCall:
		sb.WriteString(e.Name)
		sb.WriteByte('(')
		writeExpressionList(sb, e.Args)
		sb.WriteByte(')')
	case *AggregateExpr:
		sb.WriteString(e.Name)
		sb.WriteByte('(')
		if e.Distinct {
			sb.WriteString("DISTINCT ")
		}
		writeExpressionList(sb, e.Args)
		sb.WriteByte(')')
	case *CastExpr:
		sb.WriteString("CAST(")
		writeExpression(sb, e.Expr)
		sb.WriteString(" AS ")
		sb.WriteString(e.TargetType)
		sb.WriteByte(')')
	case *CaseExpr:
		sb.WriteString("CASE")
		if e.Base != nil {
			sb.WriteByte(' ')
			writeExpression(sb, e.Base)
		}
		for _, w := range e.Whens {
			sb.WriteString(" WHEN ")
			writeExpression(sb, w.Condition)
			sb.WriteString(" THEN ")
			writeExpression(sb, w.Result)
		}
		if e.Else != nil {
			sb.WriteString(" ELSE ")
			writeExpression(sb, e.Else)
		}
		sb.WriteString(" END")
	case *SubqueryExpr:
		sb.WriteByte('(')
		if e.Query != nil {
			sb.WriteString(e.Query.StatementType())
		} else {
			sb.WriteString("SUBQUERY")
		}
		sb.WriteByte(')')
	case *ExistsExpr:
		if e.Not {
			sb.WriteString("NOT ")
		}
		sb.WriteString("EXISTS (")
		if e.Select != nil {
			sb.WriteString(e.Select.StatementType())
		} else {
			sb.WriteString("SUBQUERY")
		}
		sb.WriteByte(')')
	case *BetweenExpr:
		writeExpression(sb, e.Expr)
		sb.WriteByte(' ')
		if e.Not {
			sb.WriteString("NOT ")
		}
		sb.WriteString("BETWEEN ")
		writeExpression(sb, e.Lower)
		sb.WriteString(" AND ")
		writeExpression(sb, e.Upper)
	case *JsonPathExpr:
		writeExpression(sb, e.Left)
		sb.WriteString(e.Op)
		sb.WriteByte('\'')
		sb.WriteString(e.Path)
		sb.WriteByte('\'')
	case *JSONAccess:
		writeExpression(sb, e.Expr)
		sb.WriteByte(' ')
		sb.WriteString(e.Operator)
		sb.WriteByte(' ')
		writeExpression(sb, e.Argument)
	case *WindowExpr:
		sb.WriteString(strings.ToUpper(e.Function))
		sb.WriteString("() OVER (")
		if len(e.PartitionBy) > 0 {
			sb.WriteString("PARTITION BY ")
			writeExpressionList(sb, e.PartitionBy)
		}
		if len(e.OrderBy) > 0 {
			if len(e.PartitionBy) > 0 {
				sb.WriteByte(' ')
			}
			sb.WriteString("ORDER BY ")
			for i := range e.OrderBy {
				if i > 0 {
					sb.WriteString(", ")
				}
				writeOrderByClause(sb, &e.OrderBy[i])
			}
		}
		sb.WriteByte(')')
	case *OrderByClause:
		writeOrderByClause(sb, e)
	case *WindowFunctionExpr:
		sb.WriteString(e.FuncName)
		sb.WriteByte('(')
		writeExpressionList(sb, e.Args)
		sb.WriteByte(')')
		if len(e.Over.PartitionBy) > 0 || len(e.Over.OrderBy) > 0 {
			sb.WriteString(" OVER (")
			if len(e.Over.PartitionBy) > 0 {
				sb.WriteString("PARTITION BY ")
				writeExpressionList(sb, e.Over.PartitionBy)
			}
			if len(e.Over.OrderBy) > 0 {
				if len(e.Over.PartitionBy) > 0 {
					sb.WriteByte(' ')
				}
				sb.WriteString("ORDER BY ")
				for i, o := range e.Over.OrderBy {
					if i > 0 {
						sb.WriteString(", ")
					}
					writeExpression(sb, o.Expr)
					if o.Direction != "" {
						sb.WriteByte(' ')
						sb.WriteString(o.Direction)
					}
				}
			}
			sb.WriteByte(')')
		}
	case *ComparisonSubqueryExpr:
		writeExpression(sb, e.Left)
		sb.WriteByte(' ')
		sb.WriteString(e.Operator)
		sb.WriteByte(' ')
		sb.WriteString(e.Quantifier)
		sb.WriteString(" (SUBQUERY)")
	default:
		sb.WriteString("<expr>")
	}
}

func writeExpressionList(sb *strings.Builder, exprs []Expression) {
	for i, expr := range exprs {
		if i > 0 {
			sb.WriteString(", ")
		}
		writeExpression(sb, expr)
	}
}

func writeOrderByClause(sb *strings.Builder, o *OrderByClause) {
	writeExpression(sb, o.Expr)
	dir := o.Direction
	if dir == "" {
		if o.Asc {
			dir = "ASC"
		} else {
			dir = "DESC"
		}
	}
	sb.WriteByte(' ')
	sb.WriteString(dir)
}

func writeSQLInt(sb *strings.Builder, n int64) {
	var buf [32]byte
	sb.Write(strconv.AppendInt(buf[:0], n, 10))
}

func writeValueSQL(sb *strings.Builder, v Value) {
	switch v.Type {
	case "string":
		sb.WriteByte('\'')
		sb.WriteString(v.StrVal)
		sb.WriteByte('\'')
	case "int":
		writeSQLInt(sb, v.IntVal)
	case "float":
		var buf [32]byte
		sb.Write(strconv.AppendFloat(buf[:0], v.FltVal, 'f', -1, 64))
	case "bool":
		if v.BoolVal {
			sb.WriteString("TRUE")
		} else {
			sb.WriteString("FALSE")
		}
	case "null":
		sb.WriteString("NULL")
	default:
		sb.WriteString(v.StrVal)
	}
}

// FormatSelectStatement converts a SelectStatement back to a SQL string.
func FormatSelectStatement(sel *SelectStatement) string {
	var sb strings.Builder
	writeSelectStatement(&sb, sel)
	return sb.String()
}

func writeSelectStatement(sb *strings.Builder, sel *SelectStatement) {
	if sel == nil {
		return
	}
	sb.WriteString("SELECT ")
	if sel.Distinct {
		sb.WriteString("DISTINCT ")
	}
	if len(sel.Columns) == 0 {
		sb.WriteByte('*')
	} else {
		for i, col := range sel.Columns {
			if i > 0 {
				sb.WriteString(", ")
			}
			writeExpression(sb, col.Expr)
			if col.Alias != "" {
				sb.WriteString(" AS ")
				sb.WriteString(col.Alias)
			}
		}
	}
	if sel.TableName != "" {
		sb.WriteString(" FROM ")
		sb.WriteString(sel.TableName)
		if sel.Alias != "" {
			sb.WriteString(" AS ")
			sb.WriteString(sel.Alias)
		}
	} else if sel.FromSubquery != nil {
		sb.WriteString(" FROM (")
		writeSelectStatement(sb, sel.FromSubquery)
		sb.WriteByte(')')
		if sel.FromAlias != "" {
			sb.WriteString(" AS ")
			sb.WriteString(sel.FromAlias)
		}
	}
	for _, j := range sel.Joins {
		sb.WriteByte(' ')
		sb.WriteString(j.Type)
		sb.WriteString(" JOIN ")
		sb.WriteString(j.TableName)
		if j.Alias != "" {
			sb.WriteString(" AS ")
			sb.WriteString(j.Alias)
		}
		if j.Condition != nil {
			sb.WriteString(" ON ")
			writeExpression(sb, j.Condition)
		}
	}
	if sel.Where != nil {
		sb.WriteString(" WHERE ")
		writeExpression(sb, sel.Where)
	}
	if len(sel.GroupBy) > 0 {
		sb.WriteString(" GROUP BY ")
		writeExpressionList(sb, sel.GroupBy)
	}
	if sel.Having != nil {
		sb.WriteString(" HAVING ")
		writeExpression(sb, sel.Having)
	}
	if len(sel.OrderBy) > 0 {
		sb.WriteString(" ORDER BY ")
		for i, o := range sel.OrderBy {
			if i > 0 {
				sb.WriteString(", ")
			}
			writeExpression(sb, o.Expr)
			if o.Direction != "" {
				sb.WriteByte(' ')
				sb.WriteString(o.Direction)
			}
		}
	}
	if sel.HasLimit {
		sb.WriteString(" LIMIT ")
		writeSQLInt(sb, int64(sel.Limit))
	} else if sel.LimitExpr != nil {
		sb.WriteString(" LIMIT ")
		writeExpression(sb, sel.LimitExpr)
	}
	if sel.HasOffset {
		sb.WriteString(" OFFSET ")
		writeSQLInt(sb, int64(sel.Offset))
	} else if sel.OffsetExpr != nil {
		sb.WriteString(" OFFSET ")
		writeExpression(sb, sel.OffsetExpr)
	}
}

// FormatStatement converts any Statement back to a string representation if possible.
func FormatStatement(stmt Statement) string {
	if stmt == nil {
		return ""
	}
	if sel, ok := stmt.(*SelectStatement); ok {
		return FormatSelectStatement(sel)
	}
	if begin, ok := stmt.(*BeginStatement); ok {
		if begin.Isolation != "" {
			return "BEGIN ISOLATION LEVEL " + string(begin.Isolation)
		}
		return "BEGIN"
	}
	return fmt.Sprintf("%v", stmt)
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func parse(sql string) (Statement, error) {
	const maxInputSize = 10 * 1024 * 1024 // 10MB
	if len(sql) > maxInputSize {
		return nil, fmt.Errorf("query too large (%d bytes, max 10MB)", len(sql))
	}
	if strings.TrimSpace(sql) == "" {
		return nil, fmt.Errorf("syntax error: empty query")
	}
	sql = strings.TrimRightFunc(sql, unicode.IsSpace)
	if !strings.HasSuffix(sql, ";") {
		sql = sql + ";"
	}

	l := lexer.New(sql)
	tokens := make([]lexer.Token, 0, 64)
	for {
		tok := l.NextToken()
		if tok.Type == lexer.TOKEN_ILLEGAL {
			return nil, fmt.Errorf("syntax error at line %d, col %d: illegal token '%s'", tok.Line, tok.Col, tok.Literal)
		}
		tokens = append(tokens, tok)
		if tok.Type == lexer.TOKEN_EOF {
			break
		}
	}

	p := &sqlParser{tokens: tokens, source: sql}
	stmt, err := p.parseStatement()
	if err != nil {
		return nil, err
	}

	if p.current().Type != lexer.TOKEN_SEMICOLON {
		if p.current().Type == lexer.TOKEN_EOF {
			return nil, fmt.Errorf("syntax error: unexpected end of input, expected ';'")
		}
		return nil, p.expectedError("';'", p.current())
	}
	p.advance()

	if p.current().Type != lexer.TOKEN_EOF {
		return nil, p.syntaxError(p.current(), "unexpected token after ';'")
	}

	return stmt, nil
}

const defaultMaxParserDepth = 32

type sqlParser struct {
	tokens   []lexer.Token
	source   string
	pos      int
	depth    int
	maxDepth int
}

func (p *sqlParser) checkDepth() error {
	p.depth++
	if p.maxDepth <= 0 {
		p.maxDepth = defaultMaxParserDepth
	}
	if p.depth > p.maxDepth {
		return fmt.Errorf("query too deeply nested (max depth %d)", p.maxDepth)
	}
	return nil
}

func (p *sqlParser) exitDepth() {
	if p.depth > 0 {
		p.depth--
	}
}

func (p *sqlParser) parseStatement() (Statement, error) {
	var stmt Statement
	var err error

	switch p.current().Type {
	case lexer.TOKEN_CREATE:
		if p.peek().Type == lexer.TOKEN_MIGRATION {
			stmt, err = p.parseMigration("CREATE")
		} else if p.peek().Type == lexer.TOKEN_POLICY {
			stmt, err = p.parseCreatePolicy()
		} else {
			stmt, err = p.parseCreate()
		}
	case lexer.TOKEN_ALTER:
		stmt, err = p.parseAlterTable()
	case lexer.TOKEN_DROP:
		stmt, err = p.parseDrop()
	case lexer.TOKEN_USE:
		stmt, err = p.parseUse()
	case lexer.TOKEN_SHOW:
		stmt, err = p.parseShow()
	case lexer.TOKEN_DESCRIBE:
		stmt, err = p.parseDescribe()
	case lexer.TOKEN_EXPLAIN:
		stmt, err = p.parseExplain()
	case lexer.TOKEN_ANALYZE:
		stmt, err = p.parseAnalyze()
	case lexer.TOKEN_SET:
		stmt, err = p.parseSet()
	case lexer.TOKEN_HISTORY:
		stmt, err = p.parseHistory()
	case lexer.TOKEN_SELECT:
		stmt, err = p.parseSelect()
	case lexer.TOKEN_WITH:
		stmt, err = p.parseCTE()
	case lexer.TOKEN_INSERT:
		stmt, err = p.parseInsert()
	case lexer.TOKEN_UPDATE:
		stmt, err = p.parseUpdate()
	case lexer.TOKEN_DELETE:
		stmt, err = p.parseDelete()
	case lexer.TOKEN_MERGE:
		stmt, err = p.parseMerge()
	case lexer.TOKEN_TRUNCATE:
		stmt, err = p.parseTruncate()
	case lexer.TOKEN_COPY:
		stmt, err = p.parseCopy()
	case lexer.TOKEN_VACUUM:
		stmt, err = p.parseVacuum()
	case lexer.TOKEN_BEGIN:
		stmt, err = p.parseBegin()
	case lexer.TOKEN_COMMIT:
		stmt, err = p.parseCommit()
	case lexer.TOKEN_ROLLBACK:
		if p.peek().Type == lexer.TOKEN_TO {
			stmt, err = p.parseRollbackToSavepoint()
		} else if p.peek().Type == lexer.TOKEN_MIGRATION {
			stmt, err = p.parseMigration("ROLLBACK")
		} else {
			stmt, err = p.parseRollback()
		}
	case lexer.TOKEN_SAVEPOINT:
		stmt, err = p.parseSavepoint()
	case lexer.TOKEN_RELEASE:
		stmt, err = p.parseReleaseSavepoint()
	case lexer.TOKEN_PREPARE:
		stmt, err = p.parsePrepare()
	case lexer.TOKEN_EXECUTE:
		stmt, err = p.parseExecute()
	case lexer.TOKEN_DEALLOCATE:
		stmt, err = p.parseDeallocate()
	case lexer.TOKEN_CALL:
		stmt, err = p.parseCall()
	case lexer.TOKEN_ENABLE:
		stmt, err = p.parseEnableRls()
	case lexer.TOKEN_VERIFY:
		stmt, err = p.parseVerifyAuditLog()
	case lexer.TOKEN_GRANT:
		stmt, err = p.parseGrant()
	case lexer.TOKEN_REVOKE:
		stmt, err = p.parseRevoke()
	case lexer.TOKEN_APPLY:
		stmt, err = p.parseMigration("APPLY")
	case lexer.TOKEN_PREVIEW:
		stmt, err = p.parseMigration("PREVIEW")
	default:
		// Handle non-keyword statements that start with identifiers
		if p.current().Type == lexer.TOKEN_IDENT && strings.EqualFold(p.current().Literal, "ARCHIVE") {
			stmt, err = p.parseArchiveAuditLog()
		} else if p.current().Type == lexer.TOKEN_IDENT && strings.EqualFold(p.current().Literal, "KILL") {
			stmt, err = p.parseKill()
		} else {
			return nil, p.expectedError("a statement", p.current())
		}
	}

	if err != nil {
		return nil, err
	}

	// Check for set operations after SELECT
	if _, ok := stmt.(*SelectStatement); ok {
		return p.parseSetOperation(stmt)
	}

	return stmt, nil
}
