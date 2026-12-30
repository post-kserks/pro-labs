//go:build distributed_acceptance

package tx2pc

import (
	"context"
	"testing"
)

// R3 requires retry-safe delivery of a decision. A separate acceptance run
// intentionally remains red until the real protocol provides this guarantee.
func TestR3RepeatedCommitIsIdempotent(t *testing.T) {
	c := NewTwoPhaseCoordinator()
	ctx := context.Background()
	if err := c.Prepare(ctx, "tx"); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(ctx, "tx"); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(ctx, "tx"); err != nil {
		t.Fatalf("R3: repeated COMMIT must acknowledge the existing decision: %v", err)
	}
}
