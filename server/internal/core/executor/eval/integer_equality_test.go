package eval

import (
	"math"
	"testing"
)

func TestIntegerEqualityIsExact(t *testing.T) {
	for _, low := range []int64{math.MinInt64, -(1 << 53) - 1, 1 << 53, math.MaxInt64 - 1} {
		high := low + 1
		if !ValuesEqual(low, low) || ValuesEqual(low, high) || ValuesEqual(high, low) || CompareOrdering(low, high) >= 0 {
			t.Fatalf("inconsistent equality: %d %d", low, high)
		}
	}
}
