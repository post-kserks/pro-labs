//go:build darwin

package storage_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/parser"
	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
	"vaultdb/internal/core/wal"
)

type countedFile struct {
	*os.File
	nw, nb, ns, nt, wait atomic.Int64
}

func (f *countedFile) Write(p []byte) (int, error) {
	n, e := f.File.Write(p)
	f.nw.Add(1)
	f.nb.Add(int64(n))
	return n, e
}
func (f *countedFile) Sync() error {
	start := time.Now()
	err := f.File.Sync()
	f.ns.Add(1)
	f.wait.Add(time.Since(start).Nanoseconds())
	return err
}
func (f *countedFile) Truncate(n int64) error { f.nt.Add(1); return f.File.Truncate(n) }

type rig struct {
	dir string
	e   *storage.PageStorageEngine
	w   *wal.WAL
	m   *txmanager.Manager
	f   *countedFile
	s   []*executor.Session
	n   int
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
func (r *rig) open() {
	var err error
	file, err := os.OpenFile(filepath.Join(r.dir, "audit.wal"), os.O_CREATE|os.O_RDWR, 0600)
	must(err)
	r.f = &countedFile{File: file}
	r.w, err = wal.OpenFile(file.Name(), r.f)
	must(err)
	r.m = txmanager.NewManager()
	r.e, err = storage.NewPageStorageEngine(r.dir, r.w, r.m)
	must(err)
	must(r.e.RecoverFromWAL())
	for i := 0; i < 8; i++ {
		s := executor.NewSessionWithConfig(executor.SessionConfig{Store: r.e, TxManager: r.m, WAL: r.w})
		s.SetCurrentDatabase("perf")
		r.s = append(r.s, s)
	}
}
func (r *rig) close() {
	for _, s := range r.s {
		s.Close()
	}
	r.s = nil
	must(r.e.Close())
}
func (r *rig) query(c int, q string) *executor.Result {
	s := r.s[c]
	st, err := s.Parse(q)
	must(err)
	out, err := s.Execute(st)
	if err != nil {
		panic(fmt.Sprintf("%.100s: %v", q, err))
	}
	return out
}
func (r *rig) load(table string, n int) {
	r.query(0, "CREATE TABLE "+table+" (id INT, v INT)")
	for off := 0; off < n; off += 10000 {
		rows := make([]storage.Row, min(10000, n-off))
		for i := range rows {
			id := int64(off + i + 1)
			rows[i] = storage.Row{id, id * 37 % 100}
		}
		written, err := r.e.InsertRows("perf", table, rows)
		must(err)
		if written != len(rows) {
			panic("seed row count")
		}
	}
}
func setup(tb testing.TB, n int) *rig {
	r := &rig{dir: tb.TempDir(), n: n}
	r.open()
	tb.Cleanup(r.close)
	must(r.e.CreateDatabase("perf"))
	r.load("dim", 100)
	start := time.Now()
	w, b, s := r.f.nw.Load(), r.f.nb.Load(), r.f.ns.Load()
	r.load("t", n)
	fmt.Printf("SEED n=%d ms=%.2f writes=%d bytes=%d syncs=%d\n", n, float64(time.Since(start))/1e6, r.f.nw.Load()-w, r.f.nb.Load()-b, r.f.ns.Load()-s)
	must(r.e.AuditCheckpoint())
	return r
}
func (r *rig) index() { r.query(0, "CREATE INDEX t_id_idx ON t(id)"); must(r.e.AuditCheckpoint()) }

type op func(worker, i int)

func (r *rig) read(sql string, num int, first string) op {
	return func(c, i int) {
		out := r.query(c, sql)
		if len(out.Rows) != num || (first != "" && out.Rows[0][0] != first) {
			panic(fmt.Sprintf("bad result %q: %d rows, first %v", sql, len(out.Rows), out.Rows[:min(1, len(out.Rows))]))
		}
	}
}
func (r *rig) point() op {
	id := r.n - 1
	return r.read(fmt.Sprintf("SELECT v FROM t WHERE id = %d", id), 1, strconv.Itoa(id*37%100))
}
func usage() (int64, int64) {
	var u syscall.Rusage
	must(syscall.Getrusage(syscall.RUSAGE_SELF, &u))
	return u.Utime.Nano() + u.Stime.Nano(), u.Maxrss
}
func size(root string) int64 {
	var n int64
	must(filepath.Walk(root, func(p string, f os.FileInfo, e error) error {
		if e == nil && !f.IsDir() {
			n += f.Size()
		}
		return e
	}))
	return n
}
func (r *rig) sample(name string, count, workers int, fn op) {
	var before, after runtime.MemStats
	times := make([]int64, count)
	var wg, ready sync.WaitGroup
	wg.Add(workers)
	ready.Add(workers)
	start := make(chan struct{})
	for c := 0; c < workers; c++ {
		go func(c int) {
			defer wg.Done()
			ready.Done()
			<-start
			for i := c; i < count; i += workers {
				a := time.Now()
				fn(c, i)
				times[i] = time.Since(a).Nanoseconds()
			}
		}(c)
	}
	ready.Wait()
	f := r.f
	w, b, s, wait, nt := f.nw.Load(), f.nb.Load(), f.ns.Load(), f.wait.Load(), f.nt.Load()
	bytes0 := size(r.dir)
	pages := r.e.AuditStats()
	runtime.GC()
	runtime.ReadMemStats(&before)
	cpu, _ := usage()
	t0 := time.Now()
	close(start)
	wg.Wait()
	dur := time.Since(t0)
	cpu2, rss := usage()
	runtime.ReadMemStats(&after)
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	p := func(q int) int64 { return times[(q*count+99)/100-1] }
	st := r.e.AuditStats()
	fmt.Printf("DATA %d,%s,%d,%d,%d,%d,%d,%.2f,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d\n", r.n, name, count, workers, dur.Nanoseconds()/int64(count), (after.TotalAlloc-before.TotalAlloc)/uint64(count), (after.Mallocs-before.Mallocs)/uint64(count), float64(count)/dur.Seconds(), p(50), p(95), p(99), (cpu2-cpu)/int64(count), after.NumGC-before.NumGC, after.PauseTotalNs-before.PauseTotalNs, before.HeapAlloc, after.HeapAlloc, rss, f.nw.Load()-w, f.nb.Load()-b, f.ns.Load()-s, f.wait.Load()-wait, f.nt.Load()-nt, size(r.dir)-bytes0, pages.Used, st.Used, st.DirtyCount)
}
func auditSize() int {
	v, _ := strconv.Atoi(os.Getenv("AUDIT_N"))
	if v < 1000 {
		return 10000
	}
	return v
}
func BenchmarkAudit(b *testing.B) {
	if os.Getenv("AUDIT_N") == "" {
		b.Skip("opt in with AUDIT_N")
	}
	n := auditSize()
	r := setup(b, n)
	q := fmt.Sprintf("SELECT v FROM t WHERE id = %d", n-1)
	run := func(name string, fn op) {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				fn(0, 0)
			}
		})
	}
	run("parse", func(c, i int) { _, err := parser.Parse(q); must(err) })
	run("cached_parse", func(c, i int) { _, err := r.s[0].Parse(q); must(err) })
	run("scan", r.point())
	r.index()
	run("index", r.point())
	run("miss", r.read("SELECT v FROM t WHERE id = 2000001", 0, ""))
	b.Run("observed", func(b *testing.B) {
		probe := &storage.AuditReader{PageStorageEngine: r.e}
		s := executor.NewSessionWithConfig(executor.SessionConfig{Store: probe, TxManager: r.m, WAL: r.w})
		s.SetCurrentDatabase("perf")
		defer s.Close()
		plain := r.s[0]
		r.s[0] = s
		defer func() { r.s[0] = plain }()
		fn := r.point()
		fn(0, 0)
		probe.Work = storage.AuditReadWork{}
		b.ReportAllocs()
		for b.Loop() {
			fn(0, 0)
		}
		b.ReportMetric(float64(probe.Work.Slots)/float64(b.N), "slots/op")
		b.ReportMetric(float64(probe.Work.Samples)/float64(b.N), "samples/op")
		if probe.Work.Slots != uint64(b.N) || probe.Work.Samples != 0 || probe.Work.Scans != 0 {
			b.Fatalf("expected one fetched slot per hot hit, work=%+v for %d queries", probe.Work, b.N)
		}
	})
	run("btree_only", func(c, i int) {
		_, ok := r.e.IndexLookup("perf", "t", "id", strconv.Itoa(n-1))
		if !ok {
			panic("no index")
		}
	})
	run("group", r.read("SELECT v, COUNT(*) AS n FROM t GROUP BY v", 100, ""))
	run("hash_join", r.read("SELECT COUNT(*) FROM t JOIN dim ON t.id = dim.id", 1, "100"))
}
func TestPerformanceAudit(t *testing.T) {
	if os.Getenv("AUDIT_N") == "" {
		t.Skip("opt in with AUDIT_N")
	}
	n := auditSize()
	r := setup(t, n)
	if dir := os.Getenv("AUDIT_PROFILE"); dir != "" {
		r.profiles(dir)
		return
	}
	rounds, heavy, writes := 120, 20, 36
	if n >= 100000 {
		rounds, heavy, writes = 32, 8, 12
	}
	if n >= 1000000 {
		rounds, heavy, writes = 4, 2, 2
	}
	if os.Getenv("AUDIT_SMOKE") != "" {
		rounds, heavy, writes = 2, 1, 2
	}
	high := rounds
	for _, mode := range []string{"scan", "index"} {
		if mode == "index" {
			r.sample("build_index", 1, 1, func(c, i int) { r.query(c, "CREATE INDEX t_id_idx ON t(id)") })
			must(r.e.AuditCheckpoint())
		}
		r.e.AuditCold()
		r.sample(mode+"_cold", 1, 1, r.point())
		hitRounds := rounds
		if mode == "index" {
			hitRounds = 400
		}
		r.sample(mode+"_warm", hitRounds, 1, r.point())
		if mode == "index" {
			r.sample("lookup_fetch", 500, 1, func(c, i int) {
				pos, ok := r.e.IndexLookup("perf", "t", "id", strconv.Itoa(n-1))
				if !ok {
					panic("index")
				}
				rows, err := r.e.ReadRowsByPositions("perf", "t", pos)
				must(err)
				if len(rows) != 1 || rows[0][0] != int64(n-1) {
					panic("position")
				}
			})
		}
		r.sample(mode+"_miss", rounds, 1, r.read("SELECT v FROM t WHERE id = 2000001", 0, ""))
		for _, bound := range []string{"20", "200"} {
			out := r.query(0, "SELECT id FROM t WHERE id < "+bound)
			if bound == "20" {
				fmt.Printf("RANGE %s %v\n", mode, out.Rows)
			}
			fmt.Printf("CHECK n=%d mode=%s bound=%s rows=%d\n", n, mode, bound, len(out.Rows))
			// The fixture contains each positive id exactly once. Count alone
			// would miss a duplicate substituted for a lost row.
			limit, err := strconv.Atoi(bound)
			must(err)
			want := min(n, limit-1)
			if len(out.Rows) != want {
				t.Fatalf("%s id < %s: got %d rows, want %d", mode, bound, len(out.Rows), want)
			}
			seen := make([]bool, want+1)
			for _, row := range out.Rows {
				id, err := strconv.Atoi(row[0])
				if err != nil || id < 1 || id > want || seen[id] {
					t.Fatalf("%s id < %s: unexpected or duplicate row %v", mode, bound, row)
				}
				seen[id] = true
			}
		}
	}
	r.sample("count", high, 1, r.read("SELECT COUNT(*) FROM t", 1, strconv.Itoa(n)))
	r.sample("count_storage", 500, 1, func(c, i int) {
		got, err := r.e.CountRows("perf", "t")
		must(err)
		if got != n {
			panic("count")
		}
	})
	r.sample("group", heavy, 1, r.read("SELECT v, COUNT(*) AS n FROM t GROUP BY v", 100, ""))
	r.sample("top10", heavy, 1, r.read("SELECT v, id FROM t ORDER BY v LIMIT 10", 10, "0"))
	r.sample("join", heavy, 1, r.read("SELECT COUNT(*) FROM t JOIN dim ON t.id = dim.id", 1, "100"))
	if n <= 10000 {

		r.sample("residual", min(3, heavy), 1, r.read("SELECT COUNT(*) FROM t JOIN dim ON t.id = dim.id AND dim.v >= 0", 1, "100"))
		r.sample("in_dim", min(3, heavy), 1, r.read("SELECT COUNT(*) FROM t WHERE id IN (SELECT id FROM dim)", 1, "100"))
	}
	for _, clients := range []int{1, 4, 8} {
		r.sample("read_parallel", 400, clients, r.point())
	}
	r.mutations(writes)
}
func (r *rig) mutations(writes int) {
	next := atomic.Int64{}
	next.Store(int64(r.n))
	insert := func(c, i int) {
		id := next.Add(1)
		out := r.query(c, fmt.Sprintf("INSERT INTO t VALUES (%d,7)", id))
		if out.Affected != 1 {
			panic("insert affected")
		}
	}
	r.sample("insert", 120, 1, insert)
	r.sample("insert_parallel", 120, 4, insert)
	r.sample("tx10", min(writes, 6), 1, func(c, i int) {
		r.query(c, "BEGIN")
		for j := 0; j < 10; j++ {
			id := next.Add(1)
			r.query(c, fmt.Sprintf("INSERT INTO t VALUES (%d,7)", id))
		}
		r.query(c, "COMMIT")
	})
	r.sample("bulk100", min(writes, 6), 1, func(c, i int) {
		vals := make([]string, 100)
		for j := range vals {
			vals[j] = fmt.Sprintf("(%d,7)", next.Add(1))
		}
		out := r.query(c, "INSERT INTO t VALUES "+strings.Join(vals, ","))
		if out.Affected != 100 {
			panic("bulk affected")
		}
	})
	r.sample("update", writes, 1, func(c, i int) {
		out := r.query(c, fmt.Sprintf("UPDATE t SET v = 101 WHERE id = %d", i+1))
		if out.Affected != 1 {
			panic("update affected")
		}
	})
	r.sample("delete", writes, 1, func(c, i int) {
		out := r.query(c, fmt.Sprintf("DELETE FROM t WHERE id = %d", i+1))
		if out.Affected != 1 {
			panic("delete affected")
		}
	})
	check := r.read("SELECT COUNT(*) FROM t", 1, strconv.Itoa(int(next.Load())-writes))
	check(0, 0)
	r.sample("checkpoint", 1, 1, func(c, i int) { must(r.e.AuditCheckpoint()) })
	r.sample("vacuum", 1, 1, func(c, i int) { _, err := r.e.Vacuum("perf", "t"); must(err) })
	check(0, 0)
	r.close()
	t0 := time.Now()
	r.open()
	fmt.Printf("OPEN n=%d ns=%d used=%d\n", r.n, time.Since(t0).Nanoseconds(), r.e.AuditStats().Used)
	check(0, 0)
}

func (r *rig) profiles(dir string) {
	r.index()
	r.point()(0, 0)
	save := func(name, kind string) {
		f, err := os.Create(filepath.Join(dir, name+".pb"))
		must(err)
		must(pprof.Lookup(kind).WriteTo(f, 0))
		must(f.Close())
	}
	capture := func(name string, work func()) {
		runtime.GC()
		save(name+"_base", "allocs")
		f, err := os.Create(filepath.Join(dir, name+"_cpu.pb"))
		must(err)
		must(pprof.StartCPUProfile(f))
		work()
		pprof.StopCPUProfile()
		must(f.Close())
		runtime.GC()
		save(name+"_alloc", "allocs")
		save(name+"_live", "heap")
	}
	// Keep the baseline reproducible but allow a longer CPU sampling
	// interval when a hot point read no longer gathers statistics.
	points := 3500
	if raw := os.Getenv("AUDIT_POINT_SAMPLES"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			panic("AUDIT_POINT_SAMPLES must be a positive integer")
		}
		points = n
	}
	fmt.Printf("PROFILE point executions=%d\n", points)
	capture("point", func() {
		fn := r.point()
		for i := 0; i < points; i++ {
			fn(0, i)
		}
	})
	capture("group_sort", func() {
		top := r.read("SELECT v, id FROM t ORDER BY v LIMIT 10", 10, "0")
		group := r.read("SELECT v, COUNT(*) AS n FROM t GROUP BY v", 100, "")
		for i := 0; i < 14; i++ {
			group(0, i)
			top(0, i)
		}
	})
	capture("update", func() {
		for i := 1; i <= 18; i++ {
			if r.query(0, fmt.Sprintf("UPDATE t SET v=102 WHERE id=%d", i)).Affected != 1 {
				panic("update")
			}
		}
	})
	runtime.SetBlockProfileRate(1)
	prev := runtime.SetMutexProfileFraction(1)
	r.sample("profile_parallel", 2400, 8, r.point())
	runtime.SetBlockProfileRate(0)
	runtime.SetMutexProfileFraction(prev)
	save("parallel_block", "block")
	save("parallel_mutex", "mutex")
}

// Additional contrasts are run in a fresh process for each N, since ANALYZE
// changes a process-wide registry. No diagnostic toggles in the production code.
func TestPerformanceContrasts(t *testing.T) {
	if os.Getenv("AUDIT_N") == "" {
		t.Skip("opt in with AUDIT_N")
	}
	n := auditSize()
	r := setup(t, n)
	r.index()
	r.point()(0, 0)
	r.sample("pre_analyze", 400, 1, r.point())
	r.sample("analyze", 1, 1, func(c, i int) { r.query(c, "ANALYZE t") })
	r.point()(0, 0)
	r.sample("post_analyze", 400, 1, r.point())
	r.query(0, "BEGIN")
	r.point()(0, 0)
	r.sample("tx_read", 12, 1, r.point())
	r.query(0, "ROLLBACK")
	r.sample("post_tx", 400, 1, r.point())
	r.sample("limit10", 12, 1, r.read("SELECT id FROM t LIMIT 10", 10, "1"))
	r.sample("direct_dim", 10, 1, r.read("SELECT id FROM dim", 100, "1"))
	r.sample("cte_dim", 3, 1, r.read("WITH q AS (SELECT id FROM dim) SELECT * FROM q", 100, "1"))
	r.load("plain", n)
	must(r.e.AuditCheckpoint())
	for _, table := range []string{"plain", "t"} {
		r.sample("change_"+table, 8, 1, func(c, i int) {
			out := r.query(c, fmt.Sprintf("UPDATE %s SET v = 101 WHERE id = %d", table, i+1))
			if out.Affected != 1 {
				panic("update")
			}
		})
		r.sample("remove_"+table, 8, 1, func(c, i int) {
			out := r.query(c, fmt.Sprintf("DELETE FROM %s WHERE id = %d", table, i+1))
			if out.Affected != 1 {
				panic("delete")
			}
		})
	}
	// Compare an ordinary and a unique B-tree on the same table.
	add := func(label string, offset int) {
		r.sample(label, 12, 1, func(c, i int) {
			out := r.query(c, fmt.Sprintf("INSERT INTO t VALUES (%d,7)", n+offset+i))
			if out.Affected != 1 {
				panic("insert")
			}
		})
	}
	add("normal_btree", 1)
	r.query(0, "DROP INDEX t_id_idx")
	r.query(0, "CREATE UNIQUE INDEX uq_id ON t(id)")
	must(r.e.AuditCheckpoint())
	add("unique_btree", 13)
	_, err := r.s[0].Execute(mustParse("INSERT INTO t VALUES (9,7)"))
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "duplicate") {
		t.Fatalf("expected duplicate key, got %v", err)
	}
	r.read("SELECT COUNT(*) FROM t", 1, strconv.Itoa(n+16))(0, 0)
}

func mustParse(q string) parser.Statement { st, err := parser.Parse(q); must(err); return st }

// A separate process-level I/O pass. Each stop lets the parent sample macOS
// counters before the next operation. The handshake is not a timing sample.
func TestPerformanceIO(t *testing.T) {
	if os.Getenv("AUDIT_IO") != "1" || os.Getenv("AUDIT_N") == "" {
		t.Skip("requires Darwin IO probe")
	}
	boundary := func(label string) {
		fmt.Println("BOUNDARY", label)
		var ack string
		if _, err := fmt.Scanln(&ack); err != nil || ack != "continue" {
			t.Fatal("probe closed")
		}
	}
	n := auditSize()
	boundary("start")
	r := setup(t, n)
	boundary("seed_checkpoint")
	r.e.AuditCold()
	r.point()(0, 0)
	boundary("cold_scan")
	r.point()(0, 0)
	boundary("warm_scan")
	r.index()
	boundary("index_checkpoint")
	r.e.AuditCold()
	r.point()(0, 0)
	boundary("cold_point")
	r.point()(0, 0)
	boundary("warm_point")
	for i := 1; i <= 120; i++ {
		if r.query(0, fmt.Sprintf("INSERT INTO t VALUES (%d,7)", n+i)).Affected != 1 {
			t.Fatal("insert")
		}
	}
	boundary("120_commits")
	must(r.e.AuditCheckpoint())
	boundary("after_120_checkpoint")
	vals := make([]string, 120)
	for i := range vals {
		vals[i] = fmt.Sprintf("(%d,7)", n+i+121)
	}
	if r.query(0, "INSERT INTO t VALUES "+strings.Join(vals, ",")).Affected != 120 {
		t.Fatal("batch")
	}
	boundary("one_commit_120")
	must(r.e.AuditCheckpoint())
	boundary("after_bulk_checkpoint")
	if r.query(0, "UPDATE t SET v=102 WHERE id=2").Affected != 1 {
		t.Fatal("update")
	}
	if r.query(0, "DELETE FROM t WHERE id=3").Affected != 1 {
		t.Fatal("delete")
	}
	boundary("update_delete")
	must(r.e.AuditCheckpoint())
	boundary("after_dml_checkpoint")
	_, err := r.e.Vacuum("perf", "t")
	must(err)
	boundary("vacuum")
	r.close()
	r.open()
	boundary("reopen")
	r.read("SELECT COUNT(*) FROM t", 1, strconv.Itoa(n+239))(0, 0)
}

// TestPerformanceMixed separates reader and writer latency in a closed-loop run.
func TestPerformanceMixed(t *testing.T) {
	if os.Getenv("AUDIT_N") == "" {
		t.Skip("opt in with AUDIT_N")
	}
	n := auditSize()
	r := setup(t, n)
	r.index()
	r.query(0, "ANALYZE t")
	point := r.point()
	for c := 0; c < 4; c++ {
		point(c, 0)
	}
	r.sample("read_analyzed", 1200, 1, point)
	r.sample("read_analyzed", 1200, 4, point)
	const rounds = 120
	var elapsed [4][rounds]int64
	r.sample("mixed", 4*rounds, 4, func(c, i int) {
		before := time.Now()
		if c == 0 {
			if r.query(0, fmt.Sprintf("INSERT INTO t VALUES (%d,7)", n+i/4+1)).Affected != 1 {
				panic("mixed insert")
			}
		} else {
			point(c, i)
		}
		elapsed[c][i/4] = time.Since(before).Nanoseconds()
	})
	for _, kind := range []string{"read", "write"} {
		var d []int64
		for c := range elapsed {
			if (c == 0) == (kind == "write") {
				d = append(d, elapsed[c][:]...)
			}
		}
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		q := func(p int) int64 { return d[(p*len(d)+99)/100-1] }
		fmt.Printf("MIX %s n=%d p50_ns=%d p95_ns=%d p99_ns=%d\n", kind, len(d), q(50), q(95), q(99))
	}
	r.read("SELECT COUNT(*) FROM t", 1, strconv.Itoa(n+rounds))(0, 0)
}
