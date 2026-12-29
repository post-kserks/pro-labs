package parser

import (
	"strings"

	"vaultdb/internal/core/lexer"
)

// CREATE and ALTER must preserve the same columns and referential actions.
func (p *sqlParser) parseTableConstraint(name string) (*AlterAddConstraint, error) {
	kind := strings.ToUpper(p.current().Literal)
	switch kind {
	case "FOREIGN", "PRIMARY":
		p.advance()
		if err := p.consume(lexer.TOKEN_KEY, "KEY"); err != nil {
			return nil, err
		}
		kind += "_KEY"
	case "CHECK", "UNIQUE":
		p.advance()
	default:
		return nil, p.expectedError("PRIMARY KEY, UNIQUE, CHECK, or FOREIGN KEY", p.current())
	}
	if err := p.consume(lexer.TOKEN_LPAREN, "'('"); err != nil {
		return nil, err
	}
	def := &AlterAddConstraint{Name: name, Type: kind}
	if kind == "CHECK" {
		expr, err := p.parseExpression()
		if err != nil {
			return nil, err
		}
		def.CheckExpr = FormatExpression(expr)
	} else {
		columns, err := p.parseColumnList()
		if err != nil {
			return nil, err
		}
		def.Columns = columns
	}
	if err := p.consume(lexer.TOKEN_RPAREN, "')'"); err != nil {
		return nil, err
	}
	if kind == "FOREIGN_KEY" {
		return p.parseReference(name, def.Columns)
	}
	return def, nil
}

func (p *sqlParser) parseReference(name string, columns []string) (*AlterAddConstraint, error) {
	if err := p.consume(lexer.TOKEN_REFERENCES, "REFERENCES"); err != nil {
		return nil, err
	}
	table, err := p.consumeIdent("referenced table")
	if err != nil {
		return nil, err
	}
	if err := p.consume(lexer.TOKEN_LPAREN, "'('"); err != nil {
		return nil, err
	}
	ref, err := p.parseColumnList()
	if err != nil {
		return nil, err
	}
	if err := p.consume(lexer.TOKEN_RPAREN, "')'"); err != nil {
		return nil, err
	}
	def := &AlterAddConstraint{Name: name, Type: "FOREIGN_KEY", Columns: columns, RefTable: table, RefCols: ref}
	if p.current().Type == lexer.TOKEN_ON {
		p.advance()
		if err := p.consume(lexer.TOKEN_DELETE, "DELETE"); err != nil {
			return nil, err
		}
		switch strings.ToUpper(p.current().Literal) {
		case "CASCADE":
			def.OnDeleteCascade = true
		case "RESTRICT":
		default:
			return nil, p.expectedError("CASCADE or RESTRICT", p.current())
		}
		p.advance()
	}
	return def, nil
}
