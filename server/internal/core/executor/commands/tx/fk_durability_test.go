package tx_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"vaultdb/internal/core/executor"
	"vaultdb/internal/core/wal"
)

func seedForeignKeyChain(t *testing.T, db *atomicDB) {
	t.Helper()
	db.seed(t)
	for _, query := range []string{
		"CREATE TABLE parents (id INT PRIMARY KEY)",
		"CREATE TABLE children (id INT PRIMARY KEY, parent_id INT)",
		"CREATE TABLE grandchildren (id INT PRIMARY KEY, child_id INT)",
		"ALTER TABLE children ADD CONSTRAINT fk_parent FOREIGN KEY (parent_id) REFERENCES parents(id) ON DELETE CASCADE",
		"ALTER TABLE grandchildren ADD CONSTRAINT fk_child FOREIGN KEY (child_id) REFERENCES children(id) ON DELETE CASCADE",
		"INSERT INTO parents VALUES (1), (2)",
		"INSERT INTO children VALUES (10, 1), (20, 2)",
		"INSERT INTO grandchildren VALUES (100, 10), (200, 20)",
	} {
		executor.ExecuteSQL(t, db.s, query)
	}
	if err := db.engine.FinalCheckpoint(); err != nil {
		t.Fatal(err)
	}
}

func requireForeignKeyChain(t *testing.T, db *atomicDB, parents, children, grandchildren string) {
	t.Helper()
	for _, table := range []struct{ name, want string }{
		{"parents", parents},
		{"children", children},
		{"grandchildren", grandchildren},
	} {
		rows, err := db.engine.ReadCurrentRows("demo", table.name)
		if err != nil || fmt.Sprint(rows) != table.want {
			t.Errorf("%s: rows %v, error %v, want %s", table.name, rows, err, table.want)
		}
	}
}

func TestForeignKeyDurabilityRejectReferencedParentUpdate(t *testing.T) {
	dir := t.TempDir()
	db := openAtomicDB(t, dir)
	seedForeignKeyChain(t, db)

	if err := db.run("UPDATE parents SET id = 3 WHERE id = 1"); err == nil {
		t.Error("updated a parent key that still has a child reference")
	}
	for attempt := range 3 {
		if attempt > 0 {
			db = openAtomicDB(t, dir)
		}
		requireForeignKeyChain(t, db, "[[1] [2]]", "[[10 1] [20 2]]", "[[100 10] [200 20]]")
		db.close(t)
	}
}

func TestForeignKeyDurabilityCascadeRollsBackOnLaterError(t *testing.T) {
	dir := t.TempDir()
	db := openAtomicDB(t, dir)
	seedForeignKeyChain(t, db)
	for _, query := range []string{
		"BEGIN",
		"DELETE FROM parents WHERE id = 1",
		"INSERT INTO items VALUES (1, 10)",
		"INSERT INTO items VALUES (1, 20)",
	} {
		executor.ExecuteSQL(t, db.s, query)
	}
	if err := db.run("COMMIT"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "duplicate primary key") {
		t.Errorf("expected the last insert to fail on its duplicate key, got %v", err)
	}

	// Verify the transaction reached all three heap writes before its late error.
	deleted := make(map[string]uint64)
	if err := db.w.Replay(func(entry wal.Entry) error {
		if entry.OpType != wal.OpPageDelete {
			return nil
		}
		decoded, err := wal.DecodeWALPayload(entry.Payload, entry.OpType)
		if err != nil {
			return err
		}
		deleted[decoded.(wal.WALPageDeletePayload).Table] = entry.TxID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"parents", "children", "grandchildren"} {
		if deleted[table] == 0 {
			t.Errorf("cascade never reached %s before the late error", table)
		} else if deleted[table] != deleted["parents"] {
			t.Errorf("%s used WAL XID %d, want the parent XID %d", table, deleted[table], deleted["parents"])
		}
	}
	for attempt := range 3 {
		if attempt > 0 {
			db = openAtomicDB(t, dir)
		}
		requireForeignKeyChain(t, db, "[[1] [2]]", "[[10 1] [20 2]]", "[[100 10] [200 20]]")
		db.verify(t, "[]")
		db.close(t)
	}
}

func TestForeignKeyDurabilityCascadeSurvivesCrashAfterAck(t *testing.T) {
	const childDir = "VAULTDB_FK_CRASH_DIR"
	const crashExitCode = 73
	if dir := os.Getenv(childDir); dir != "" {
		db := openAtomicDB(t, dir)
		for _, query := range []string{"BEGIN", "DELETE FROM parents WHERE id = 1", "COMMIT"} {
			executor.ExecuteSQL(t, db.s, query)
		}
		os.Exit(crashExitCode)
	}

	dir := t.TempDir()
	db := openAtomicDB(t, dir)
	seedForeignKeyChain(t, db)
	db.close(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestForeignKeyDurabilityCascadeSurvivesCrashAfterAck$")
	child.Env = append(os.Environ(), childDir+"="+dir)
	output, err := child.CombinedOutput()
	if child.ProcessState == nil || child.ProcessState.ExitCode() != crashExitCode {
		t.Fatalf("child did not reach the crash after COMMIT acknowledgement: %v\n%s", err, output)
	}
	for range 2 {
		db := openAtomicDB(t, dir)
		requireForeignKeyChain(t, db, "[[2]]", "[[20 2]]", "[[200 20]]")
		db.close(t)
	}
}

func TestForeignKeyDurabilityRejectReferencedTruncate(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			dir := t.TempDir()
			db := openAtomicDB(t, dir)
			seedForeignKeyChain(t, db)
			if explicit {
				executor.ExecuteSQL(t, db.s, "BEGIN")
			}
			err := db.run("TRUNCATE TABLE parents")
			if explicit && err == nil {
				err = db.run("COMMIT")
			}
			if err == nil {
				t.Error("truncated a table with external foreign key references")
			}
			if db.s.IsInTx() {
				executor.ExecuteSQL(t, db.s, "ROLLBACK")
			}
			requireForeignKeyChain(t, db, "[[1] [2]]", "[[10 1] [20 2]]", "[[100 10] [200 20]]")
			db.close(t)
			db = openAtomicDB(t, dir)
			defer db.close(t)
			requireForeignKeyChain(t, db, "[[1] [2]]", "[[10 1] [20 2]]", "[[100 10] [200 20]]")
		})
	}
}
