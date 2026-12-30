package scalar

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"vaultdb/internal/core/parser"
)

// ToFloat converts a value to float64.
func ToFloat(value interface{}) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case float64:
		if math.IsNaN(v) {
			return 0, false
		}
		return v, true
	case string:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f, true
		}
		return 0, false
	default:
		return 0, false
	}
}

// ParserValueToRaw converts parser.Value to a raw Go value.
func ParserValueToRaw(value parser.Value) interface{} {
	switch value.Type {
	case "int":
		return value.IntVal
	case "float":
		return value.FltVal
	case "string":
		return value.StrVal
	case "bool":
		return value.BoolVal
	case "null":
		return nil
	default:
		return nil
	}
}

// ValueToString converts any value to its string representation.
func ValueToString(value interface{}) string {
	if value == nil {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// ParseTimestamp attempts to parse a string as a timestamp in various formats.
func ParseTimestamp(s string) (time.Time, error) {
	formats := []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
		"01/02/2006 15:04:05",
		"01/02/2006",
	}
	for _, layout := range formats {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse timestamp %q", s)
}

// IsIntervalString checks if a string is a SQL interval.
func IsIntervalString(s string) bool {
	s = strings.TrimSpace(s)
	s = strings.ToUpper(s)
	return strings.Contains(s, "INTERVAL") || strings.HasSuffix(s, "DAYS") ||
		strings.HasSuffix(s, "HOURS") || strings.HasSuffix(s, "MINUTES") ||
		strings.HasSuffix(s, "SECONDS") || strings.HasSuffix(s, "MONTHS") ||
		strings.HasSuffix(s, "YEARS")
}

// EvalDateInterval computes date interval arithmetic.
func EvalDateInterval(dateStr, intervalStr, op string) (interface{}, error) {
	t, err := ParseTimestamp(dateStr)
	if err != nil {
		return nil, fmt.Errorf("date interval: %w", err)
	}
	intervalStr = strings.TrimSpace(intervalStr)
	intervalStr = strings.TrimPrefix(strings.ToUpper(intervalStr), "INTERVAL")
	intervalStr = strings.TrimSpace(intervalStr)
	intervalStr = strings.Trim(intervalStr, "'\"")

	amount := 1
	parts := strings.Fields(intervalStr)
	if len(parts) >= 2 {
		if n, err := strconv.Atoi(parts[0]); err == nil {
			amount = n
		}
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("empty interval")
	}
	unit := strings.TrimSuffix(strings.ToUpper(parts[len(parts)-1]), "S")

	switch op {
	case "+":
		switch unit {
		case "DAY":
			t = t.AddDate(0, 0, amount)
		case "HOUR":
			t = t.Add(time.Duration(amount) * time.Hour)
		case "MINUTE":
			t = t.Add(time.Duration(amount) * time.Minute)
		case "SECOND":
			t = t.Add(time.Duration(amount) * time.Second)
		case "MONTH":
			t = t.AddDate(0, amount, 0)
		case "YEAR":
			t = t.AddDate(amount, 0, 0)
		case "WEEK":
			t = t.AddDate(0, 0, amount*7)
		default:
			return nil, fmt.Errorf("unknown interval unit: %s", unit)
		}
	case "-":
		switch unit {
		case "DAY":
			t = t.AddDate(0, 0, -amount)
		case "HOUR":
			t = t.Add(-time.Duration(amount) * time.Hour)
		case "MINUTE":
			t = t.Add(-time.Duration(amount) * time.Minute)
		case "SECOND":
			t = t.Add(-time.Duration(amount) * time.Second)
		case "MONTH":
			t = t.AddDate(0, -amount, 0)
		case "YEAR":
			t = t.AddDate(-amount, 0, 0)
		case "WEEK":
			t = t.AddDate(0, 0, -amount*7)
		default:
			return nil, fmt.Errorf("unknown interval unit: %s", unit)
		}
	}
	return t.Format(time.RFC3339), nil
}

// FnAbs computes absolute value.
func FnAbs(args []interface{}, _ interface{}) (interface{}, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("ABS requires 1 argument")
	}
	v, ok := ToFloat(args[0])
	if !ok {
		return nil, fmt.Errorf("ABS requires numeric argument")
	}
	return math.Abs(v), nil
}

// ToInt64 converts a value to int64.
func ToInt64(value interface{}) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		if v > float64(math.MaxInt64) || v < float64(math.MinInt64) {
			return 0, false
		}
		return int64(v), true
	default:
		return 0, false
	}
}

func Cast(val interface{}, targetType string) (interface{}, error) {
	if val == nil {
		return nil, nil
	}

	switch strings.ToUpper(targetType) {
	case "INT":
		if i, ok := ToInt64(val); ok {
			return i, nil
		}
		if f, ok := ToFloat(val); ok {
			return int64(f), nil
		}
		if s, ok := val.(string); ok {
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				return i, nil
			}
		}
	case "FLOAT":
		if f, ok := ToFloat(val); ok {
			return f, nil
		}
		if s, ok := val.(string); ok {
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return f, nil
			}
		}
	case "TEXT", "VARCHAR":
		return ValueToString(val), nil
	case "BOOL":
		if b, ok := val.(bool); ok {
			return b, nil
		}
		s := strings.ToUpper(ValueToString(val))
		if s == "TRUE" || s == "1" {
			return true, nil
		}
		if s == "FALSE" || s == "0" {
			return false, nil
		}
	}

	return nil, fmt.Errorf("cannot cast %T to %s", val, targetType)
}

func Length(args []interface{}) (interface{}, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("LENGTH requires 1 argument")
	}
	s := ValueToString(args[0])
	return int64(len([]rune(s))), nil
}
