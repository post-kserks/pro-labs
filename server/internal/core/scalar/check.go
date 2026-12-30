package scalar

import (
	"fmt"

	"vaultdb/internal/core/parser"
)

// Check evaluates predicates with the caller's row-local operand resolver.
// Recovery must never execute user functions or access an SQL session.
func Check(expr parser.Expression, operand func(parser.Expression) (interface{}, error)) (bool, error) {
	return check(expr, operand, false)
}

// CheckOperand matches evalOperand for predicates nested in a comparison.
// Unlike a top-level CHECK list, nested IN propagates comparison errors.
func CheckOperand(expr parser.Expression, operand func(parser.Expression) (interface{}, error)) (bool, error) {
	return check(expr, operand, true)
}

func check(expr parser.Expression, operand func(parser.Expression) (interface{}, error), strictIn bool) (bool, error) {
	switch e := expr.(type) {
	case *parser.BinaryExpr:
		left, err := operand(e.Left)
		if err != nil {
			return false, err
		}
		right, err := operand(e.Right)
		if err != nil {
			return false, err
		}
		switch e.Operator {
		case "IS":
			return left == nil, nil
		case "IS NOT":
			return left != nil, nil
		}
		return CompareValues(left, right, e.Operator)
	case *parser.AndExpr:
		left, err := check(e.Left, operand, strictIn)
		if err != nil {
			return false, err
		}
		right, err := check(e.Right, operand, strictIn)
		if err != nil {
			return false, err
		}
		return left && right, nil
	case *parser.OrExpr:
		left, err := check(e.Left, operand, strictIn)
		if err != nil {
			return false, err
		}
		right, err := check(e.Right, operand, strictIn)
		if err != nil {
			return false, err
		}
		return left || right, nil
	case *parser.NotExpr:
		val, err := check(e.Expr, operand, strictIn)
		if err != nil {
			return false, err
		}
		return !val, nil
	case *parser.InExpr:
		leftVal, err := operand(e.Left)
		if err != nil {
			return false, err
		}
		for _, right := range e.Right {
			rightVal, err := operand(right)
			if err != nil {
				return false, err
			}
			cmp, err := CompareValues(leftVal, rightVal, "=")
			if err != nil {
				if strictIn {
					return false, err
				}
				continue
			}
			if cmp {
				if e.Not {
					return false, nil
				}
				return true, nil
			}
		}
		if e.Not {
			return true, nil
		}
		return false, nil
	case *parser.BetweenExpr:
		return Between(e, operand)
	case *parser.FunctionCall:
		val, err := operand(e)
		if err != nil {
			return false, err
		}
		if b, ok := val.(bool); ok {
			return b, nil
		}
		return false, fmt.Errorf("CHECK function must return bool, got %T", val)
	default:
		return false, fmt.Errorf("unsupported CHECK expression type: %T", expr)
	}
}

func Between(e *parser.BetweenExpr, operand func(parser.Expression) (interface{}, error)) (bool, error) {
	val, err := operand(e.Expr)
	if err != nil {
		return false, err
	}
	lower, err := operand(e.Lower)
	if err != nil {
		return false, err
	}
	upper, err := operand(e.Upper)
	if err != nil {
		return false, err
	}

	cmpLower, err := CompareValues(val, lower, ">=")
	if err != nil {
		return false, err
	}
	cmpUpper, err := CompareValues(val, upper, "<=")
	if err != nil {
		return false, err
	}

	result := cmpLower && cmpUpper
	if e.Not {
		result = !result
	}
	return result, nil
}
