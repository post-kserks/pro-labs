package executor

import (
	"strconv"
	"strings"

	"vaultdb/internal/core/lexer"
)

// BindParameterCount returns the largest positional parameter index in parsed
// SQL. The SQL lexer distinguishes parameters from string literals.
func BindParameterCount(sql string) int {
	if !strings.Contains(sql, "$") {
		return 0
	}

	count := 0
	tokens := lexer.New(sql)
	for token := tokens.NextToken(); token.Type != lexer.TOKEN_EOF; token = tokens.NextToken() {
		if token.Type == lexer.TOKEN_PARAM {
			if index, err := strconv.Atoi(token.Literal); err == nil {
				count = max(count, index)
			}
		}
	}
	return count
}
