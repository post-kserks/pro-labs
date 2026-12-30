package storage_test

import (
	"os"
	"testing"
)

// BenchmarkAuditDirectory measures rebuilding the in-memory position
// directory only. Heap frames are populated before timing and stay resident.
func BenchmarkAuditDirectory(b *testing.B) {
	if os.Getenv("AUDIT_N") == "" {
		b.Skip("opt in with AUDIT_N")
	}
	n := auditSize()
	r := setup(b, n)
	r.index()
	point := r.point()
	point(0, 0)
	b.ReportAllocs()
	for b.Loop() {
		r.e.AuditDropPositions()
		point(0, 0)
	}
}
