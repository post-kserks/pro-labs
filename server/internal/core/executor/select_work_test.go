package executor

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"vaultdb/internal/core/executor/parallel"
	"vaultdb/internal/core/storage"
)

// Each probe belongs to one session. It observes storage calls made by SQL,
// including nested queries, without changing the engine shared by its peers.
type selectWorkProbe struct {
	*storage.PageStorageEngine
	samples, innerScans atomic.Int64
}

func (p *selectWorkProbe) ReadSampleRows(db, table string, n int) ([]storage.Row, error) {
	p.samples.Add(1)
	return p.PageStorageEngine.ReadSampleRows(db, table, n)
}
func (p *selectWorkProbe) ReadCurrentRows(db, table string) ([]storage.Row, error) {
	if table == "work_inner" {
		p.innerScans.Add(1)
	}
	return p.PageStorageEngine.ReadCurrentRows(db, table)
}

func TestSelectNoPostReadSampling(t *testing.T) {
	owner := setupSession(t)
	executeSQL(t, owner, "CREATE TABLE work_outer (id INT, v INT)")
	executeSQL(t, owner, "INSERT INTO work_outer VALUES (1,11),(2,22),(3,33)")
	executeSQL(t, owner, "CREATE TABLE work_inner (k INT)")
	executeSQL(t, owner, "INSERT INTO work_inner VALUES (2),(3)")
	probe := &selectWorkProbe{PageStorageEngine: owner.executor.storage.PageEngine()}
	s := NewSession(probe, nil, owner.TxManager, nil)
	s.SetCurrentDatabase(owner.CurrentDatabase())
	t.Cleanup(s.Close)
	const hit = "SELECT v FROM work_outer WHERE id = 2"
	remediationRows(t, s, hit, "[[22]]")
	executeSQL(t, owner, "CREATE INDEX work_id ON work_outer(id)")
	for range 4 {
		remediationRows(t, s, hit, "[[22]]")
	}
	if got := probe.samples.Load(); got != 0 {
		t.Errorf("SELECT sampled the table %d times after reading candidates", got)
	}
	remediationRows(t, s, "SELECT id FROM work_outer WHERE id IN (SELECT k FROM work_inner) ORDER BY id", "[[2] [3]]")
	// Three candidate rows. Re-evaluating the same predicate on matches used
	// to add two subqueries. Future decorrelation may reduce this further.
	if got := probe.innerScans.Load(); got > 3 {
		t.Errorf("executed subquery %d times for three rows", got)
	}
	// Enabling parallel evaluation must not turn a failing WHERE into
	// an empty result or duplicate an uncompiled subquery.
	s.executor.SetParallelConfig(parallel.ParallelConfig{Enabled: true, NumWorkers: 2, MinRows: 1})
	remediationRows(t, s, "SELECT id FROM work_outer WHERE v > 21", "[[2] [3]]")
	executeSQLExpectError(t, s, "SELECT id FROM work_outer WHERE id = 2 AND v / 0 = 0")
	executeSQLExpectError(t, s, "SELECT id FROM work_outer WHERE v / 0 = 1")
	executeSQLExpectError(t, s, "SELECT id FROM work_outer WHERE missing = 1")
	s.executor.SetParallelConfig(parallel.ParallelConfig{})
	executeSQL(t, owner, "ANALYZE work_outer")
	remediationRows(t, s, hit, "[[22]]")
	executeSQL(t, owner, "UPDATE work_outer SET v=44 WHERE id=2")
	remediationRows(t, s, hit, "[[44]]")
	executeSQL(t, s, "BEGIN")
	executeSQL(t, s, "UPDATE work_outer SET v=55 WHERE id=2")
	remediationRows(t, s, hit, "[[55]]")
	executeSQL(t, s, "ROLLBACK")
	remediationRows(t, s, hit, "[[44]]")
}

func TestSelectWorkAcrossAnalyzeAndDDL(t *testing.T) {
	a := setupSession(t)
	b := remediationPeer(t, a)
	executeSQL(t, a, "CREATE TABLE pf_reads (id INT, v INT)")
	executeSQL(t, a, "INSERT INTO pf_reads VALUES (1,NULL),(2,2),(3,1)")
	const hit = "SELECT v FROM pf_reads WHERE id = 2"
	for _, indexed := range []bool{false, true} {
		if indexed {
			executeSQL(t, a, "CREATE INDEX pf_reads_v ON pf_reads(v)")
		}
		for _, predicate := range []string{"v < 2", "v != 2", "v = 2", "v >= 2", "v > 0", "v <= 0"} {
			q := "SELECT id FROM pf_reads WHERE " + predicate
			a.executor.SetParallelConfig(parallel.ParallelConfig{})
			want := executeSQL(t, a, q)
			a.executor.SetParallelConfig(parallel.ParallelConfig{Enabled: true, MinRows: 1, NumWorkers: 2})
			remediationRows(t, a, q, fmt.Sprint(want.Rows))
		}
	}
	executeSQL(t, a, "CREATE INDEX pf_reads_id ON pf_reads(id)")
	analyze, err := b.Parse("ANALYZE pf_reads")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		<-start
		for range 8 {
			if _, err := b.Execute(analyze); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	close(start)
	for range 8 {
		remediationRows(t, a, hit, "[[2]]")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent ANALYZE did not complete")
	}
	executeSQL(t, b, "ALTER TABLE pf_reads ADD COLUMN extra INT DEFAULT 9")
	remediationRows(t, a, hit, "[[2]]")
	executeSQL(t, b, "ENABLE RLS ON pf_reads")
	executeSQL(t, b, "CREATE POLICY pf_visible ON pf_reads FOR ALL TO public USING (id = 3)")
	for _, role := range []string{"reader", "analyst"} {
		a.SetRole(role)
		remediationRows(t, a, hit, "[]")
		remediationRows(t, a, "SELECT v FROM pf_reads WHERE id = 3", "[[1]]")
	}
}
