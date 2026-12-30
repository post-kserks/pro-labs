package eval

import (
	"math"

	"vaultdb/internal/core/scalar"
)

// CompareValues shares SQL comparison semantics with recovery.
func CompareValues(left, right interface{}, op string) (bool, error) {
	return scalar.CompareValues(left, right, op)
}

func EvalArithmetic(left, right interface{}, op string) (interface{}, error) {
	return scalar.EvalArithmetic(left, right, op)
}

// CompareOrdering returns -1 if a < b, 1 if a > b, 0 if a == b.
func CompareOrdering(a, b interface{}) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}

	// Numeric Fast-Path
	switch av := a.(type) {
	case int64:
		switch bv := b.(type) {
		case int64:
			if av < bv {
				return -1
			}
			if av > bv {
				return 1
			}
			return 0
		case int:
			b64 := int64(bv)
			if av < b64 {
				return -1
			}
			if av > b64 {
				return 1
			}
			return 0
		case float64:
			if math.IsNaN(bv) {
				break
			}
			af := float64(av)
			if af < bv {
				return -1
			}
			if af > bv {
				return 1
			}
			return 0
		}
	case int:
		switch bv := b.(type) {
		case int:
			if av < bv {
				return -1
			}
			if av > bv {
				return 1
			}
			return 0
		case int64:
			a64 := int64(av)
			if a64 < bv {
				return -1
			}
			if a64 > bv {
				return 1
			}
			return 0
		case float64:
			if math.IsNaN(bv) {
				break
			}
			af := float64(av)
			if af < bv {
				return -1
			}
			if af > bv {
				return 1
			}
			return 0
		}
	case float64:
		if !math.IsNaN(av) {
			switch bv := b.(type) {
			case float64:
				if !math.IsNaN(bv) {
					if av < bv {
						return -1
					}
					if av > bv {
						return 1
					}
					return 0
				}
			case int64:
				bf := float64(bv)
				if av < bf {
					return -1
				}
				if av > bf {
					return 1
				}
				return 0
			case int:
				bf := float64(bv)
				if av < bf {
					return -1
				}
				if av > bf {
					return 1
				}
				return 0
			}
		}
	}

	if af, aok := ToFloat(a); aok {
		if bf, bok := ToFloat(b); bok {
			if af < bf {
				return -1
			}
			if af > bf {
				return 1
			}
			return 0
		}
	}

	switch av := a.(type) {
	case string:
		if bv, ok := b.(string); ok {
			if av < bv {
				return -1
			}
			if av > bv {
				return 1
			}
			return 0
		}
	case bool:
		if bv, ok := b.(bool); ok {
			if av == bv {
				return 0
			}
			if !av {
				return -1
			}
			return 1
		}
	}

	return 0
}
