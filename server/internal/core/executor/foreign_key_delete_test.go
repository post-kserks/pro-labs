package executor

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"vaultdb/internal/core/storage"
	"vaultdb/internal/core/txmanager"
)

func createCascadeChain(t *testing.T, session *Session) {
	t.Helper()
	for _, query := range []string{
		"CREATE TABLE roots (id INT PRIMARY KEY)",
		"CREATE TABLE children (id INT PRIMARY KEY, root_id INT)",
		"CREATE TABLE leaves (id INT PRIMARY KEY, left_id INT, right_id INT)",
		"ALTER TABLE children ADD CONSTRAINT fk_root FOREIGN KEY (root_id) REFERENCES roots(id) ON DELETE CASCADE",
		"ALTER TABLE leaves ADD CONSTRAINT fk_left FOREIGN KEY (left_id) REFERENCES children(id) ON DELETE CASCADE",
		"ALTER TABLE leaves ADD CONSTRAINT fk_right FOREIGN KEY (right_id) REFERENCES children(id) ON DELETE CASCADE",
		"INSERT INTO roots VALUES (1),(2)",
		"INSERT INTO children VALUES (10,1),(11,1),(20,2)",
		"INSERT INTO leaves VALUES (100,10,11),(200,20,20),(300,NULL,NULL)",
	} {
		executeSQL(t, session, query)
	}
}

func assertForeignKeyRows(t *testing.T, session *Session, table, want string) {
	t.Helper()
	rows := executeSQL(t, session, "SELECT id FROM "+table+" ORDER BY id").Rows
	if got := fmt.Sprint(rows); got != want {
		t.Fatalf("%s ids = %s, want %s", table, got, want)
	}
}

func TestForeignKeyDeleteCascadeChainAndRestrict(t *testing.T) {
	session := setupSession(t)
	createCascadeChain(t, session)
	executeSQL(t, session, "CREATE TABLE blockers (id INT, leaf_id INT)")
	executeSQL(t, session, "ALTER TABLE blockers ADD CONSTRAINT fk_block FOREIGN KEY (leaf_id) REFERENCES leaves(id)")
	executeSQL(t, session, "INSERT INTO blockers VALUES (1000,100)")

	db := session.CurrentDatabase()
	childVersion := session.TxManager.TableVersion(db, "children")
	leafVersion := session.TxManager.TableVersion(db, "leaves")
	executeSQLExpectError(t, session, "DELETE FROM roots WHERE id=1")
	assertForeignKeyRows(t, session, "roots", "[[1] [2]]")
	assertForeignKeyRows(t, session, "children", "[[10] [11] [20]]")
	assertForeignKeyRows(t, session, "leaves", "[[100] [200] [300]]")
	if session.TxManager.TableVersion(db, "children") != childVersion || session.TxManager.TableVersion(db, "leaves") != leafVersion {
		t.Fatal("rejected DELETE changed dependent table versions")
	}

	executeSQL(t, session, "DELETE FROM blockers WHERE id=1000")
	if affected := executeSQL(t, session, "DELETE FROM roots WHERE id=1").Affected; affected != 1 {
		t.Fatalf("DELETE affected %d directly selected rows, want 1", affected)
	}
	assertForeignKeyRows(t, session, "roots", "[[2]]")
	assertForeignKeyRows(t, session, "children", "[[20]]")
	assertForeignKeyRows(t, session, "leaves", "[[200] [300]]")
	if session.TxManager.TableVersion(db, "children") != childVersion+1 || session.TxManager.TableVersion(db, "leaves") != leafVersion+1 {
		t.Fatal("committed DELETE did not publish each dependent table exactly once")
	}
}

func TestForeignKeyDeleteCascadeSelfReference(t *testing.T) {
	session := setupSession(t)
	executeSQL(t, session, "CREATE TABLE nodes (id INT PRIMARY KEY, parent_id INT)")
	executeSQL(t, session, "INSERT INTO nodes VALUES (1,2),(2,1),(3,2),(4,NULL),(5,4)")
	executeSQL(t, session, "ALTER TABLE nodes ADD CONSTRAINT fk_node FOREIGN KEY (parent_id) REFERENCES nodes(id) ON DELETE CASCADE")
	executeSQL(t, session, "DELETE FROM nodes WHERE id=2")
	assertForeignKeyRows(t, session, "nodes", "[[4] [5]]")
}

func TestForeignKeyDeleteCascadeCycle(t *testing.T) {
	session := setupSession(t)
	executeSQL(t, session, "CREATE TABLE first_nodes (id INT PRIMARY KEY, second_id INT)")
	executeSQL(t, session, "CREATE TABLE second_nodes (id INT PRIMARY KEY, first_id INT)")
	executeSQL(t, session, "INSERT INTO first_nodes VALUES (1,10),(2,10),(3,20)")
	executeSQL(t, session, "INSERT INTO second_nodes VALUES (10,1),(20,3)")
	executeSQL(t, session, "ALTER TABLE first_nodes ADD CONSTRAINT fk_second FOREIGN KEY (second_id) REFERENCES second_nodes(id) ON DELETE CASCADE")
	executeSQL(t, session, "ALTER TABLE second_nodes ADD CONSTRAINT fk_first FOREIGN KEY (first_id) REFERENCES first_nodes(id) ON DELETE CASCADE")
	executeSQL(t, session, "DELETE FROM first_nodes WHERE id=1")
	assertForeignKeyRows(t, session, "first_nodes", "[[3]]")
	assertForeignKeyRows(t, session, "second_nodes", "[[20]]")
}

func TestForeignKeyDeleteCascadeRollsBackOnCommitError(t *testing.T) {
	session := setupSession(t)
	createCascadeChain(t, session)
	executeSQL(t, session, "BEGIN")
	executeSQL(t, session, "DELETE FROM roots WHERE id=1")
	executeSQL(t, session, "INSERT INTO roots VALUES (2)")
	executeSQLExpectError(t, session, "COMMIT")
	assertForeignKeyRows(t, session, "roots", "[[1] [2]]")
	assertForeignKeyRows(t, session, "children", "[[10] [11] [20]]")
	assertForeignKeyRows(t, session, "leaves", "[[100] [200] [300]]")
}

type cascadeReadFailure struct {
	*MockStorage
	err error
}

func (s *cascadeReadFailure) ReadCurrentRows(db, table string) ([]storage.Row, error) {
	if table == "leaves" && s.err != nil {
		return nil, s.err
	}
	return s.MockStorage.ReadCurrentRows(db, table)
}

func TestForeignKeyDeleteCascadeFailsOnDependentReadError(t *testing.T) {
	store := &cascadeReadFailure{MockStorage: NewMockStorage()}
	session := newTestSession(store)
	executeSQL(t, session, "CREATE DATABASE mydb")
	executeSQL(t, session, "USE mydb")
	executeSQL(t, session, "CREATE TABLE roots (id INT PRIMARY KEY)")
	executeSQL(t, session, "CREATE TABLE children (id INT PRIMARY KEY, root_id INT)")
	executeSQL(t, session, "CREATE TABLE leaves (id INT PRIMARY KEY, child_id INT)")
	executeSQL(t, session, "INSERT INTO roots VALUES (1)")
	executeSQL(t, session, "INSERT INTO children VALUES (10,1)")
	executeSQL(t, session, "INSERT INTO leaves VALUES (100,10)")
	store.tables["mydb"]["children"].Constraints = []storage.TableConstraint{{
		Name: "fk_root", Type: "FOREIGN_KEY", Columns: []string{"root_id"},
		RefTable: "roots", RefCols: []string{"id"}, OnDeleteCascade: true,
	}}
	store.tables["mydb"]["leaves"].Constraints = []storage.TableConstraint{{
		Name: "fk_child", Type: "FOREIGN_KEY", Columns: []string{"child_id"},
		RefTable: "children", RefCols: []string{"id"}, OnDeleteCascade: true,
	}}

	leafReadErr := errors.New("leaf read failed")
	store.err = leafReadErr
	stmt, err := session.Parse("DELETE FROM roots WHERE id=1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Execute(stmt); !errors.Is(err, leafReadErr) {
		t.Fatalf("DELETE error = %v, want %v", err, leafReadErr)
	}
	store.err = nil
	assertForeignKeyRows(t, session, "roots", "[[1]]")
	assertForeignKeyRows(t, session, "children", "[[10]]")
	assertForeignKeyRows(t, session, "leaves", "[[100]]")
}

func TestForeignKeyDeleteCascadeOverlaySpillSavepoint(t *testing.T) {
	for _, spill := range []bool{false, true} {
		t.Run(fmt.Sprint(spill), func(t *testing.T) {
			session := setupSession(t)
			createCascadeChain(t, session)
			if spill {
				session.TxManager.SpillDir = t.TempDir()
				session.TxManager.SpillThreshold = 1
			}
			executeSQL(t, session, "BEGIN")
			// The overlay replaces row 10 in place. At COMMIT the heap
			// appends its new version, shifting the position of row 11.
			executeSQL(t, session, "UPDATE children SET root_id=2 WHERE id=10")
			executeSQL(t, session, "SAVEPOINT keep_update")
			executeSQL(t, session, "DELETE FROM roots WHERE id=1")
			if spill {
				files, err := os.ReadDir(session.TxManager.SpillDir)
				if err != nil || len(files) != 1 {
					t.Fatalf("expected a pending transaction spill file, got %v, %v", files, err)
				}
			}
			assertForeignKeyRows(t, session, "roots", "[[2]]")
			assertForeignKeyRows(t, session, "children", "[[10] [20]]")
			assertForeignKeyRows(t, session, "leaves", "[[200] [300]]")

			executeSQL(t, session, "ROLLBACK TO SAVEPOINT keep_update")
			assertForeignKeyRows(t, session, "roots", "[[1] [2]]")
			assertForeignKeyRows(t, session, "children", "[[10] [11] [20]]")
			assertForeignKeyRows(t, session, "leaves", "[[100] [200] [300]]")

			executeSQL(t, session, "DELETE FROM roots WHERE id=1")
			executeSQL(t, session, "COMMIT")
			assertForeignKeyRows(t, session, "roots", "[[2]]")
			assertForeignKeyRows(t, session, "children", "[[10] [20]]")
			assertForeignKeyRows(t, session, "leaves", "[[200] [300]]")
		})
	}
}

func TestForeignKeyDeleteCascadeOverlayRespectsRootRLS(t *testing.T) {
	session := setupSession(t)
	executeSQL(t, session, "CREATE TABLE nodes (id INT PRIMARY KEY, parent_id INT)")
	executeSQL(t, session, "INSERT INTO nodes VALUES (1,NULL),(2,1),(3,2),(4,NULL),(5,4)")
	executeSQL(t, session, "ALTER TABLE nodes ADD CONSTRAINT fk_node FOREIGN KEY (parent_id) REFERENCES nodes(id) ON DELETE CASCADE")
	executeSQL(t, session, "ENABLE RLS ON nodes")
	executeSQL(t, session, "CREATE POLICY visible_nodes ON nodes FOR ALL TO public USING (id != 2 AND id != 4)")

	executeSQL(t, session, "BEGIN")
	executeSQL(t, session, "DELETE FROM nodes WHERE id=1")
	assertForeignKeyRows(t, session, "nodes", "[[5]]")
	executeSQL(t, session, "DELETE FROM nodes WHERE id=4")
	assertForeignKeyRows(t, session, "nodes", "[[5]]")
	executeSQL(t, session, "COMMIT")

	executeSQL(t, session, "CREATE POLICY reveal_nodes ON nodes FOR SELECT TO public USING (TRUE)")
	assertForeignKeyRows(t, session, "nodes", "[[4] [5]]")
}

func TestForeignKeyDeleteCascadeOverlayReadCommittedConflict(t *testing.T) {
	session := setupSession(t)
	createCascadeChain(t, session)
	peer := NewSession(session.executor.storage, nil, session.TxManager, nil)
	t.Cleanup(peer.Close)
	peer.SetCurrentDatabase(session.CurrentDatabase())

	executeSQL(t, session, "BEGIN ISOLATION LEVEL READ COMMITTED")
	executeSQL(t, session, "DELETE FROM roots WHERE id=1")
	assertForeignKeyRows(t, session, "leaves", "[[200] [300]]")
	executeSQL(t, peer, "DELETE FROM leaves WHERE id=100")
	assertForeignKeyRows(t, session, "heroes", "[]")
	stmt, err := session.Parse("SELECT id FROM leaves")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Execute(stmt); !errors.Is(err, txmanager.ErrTxConflict) {
		t.Fatalf("SELECT error = %v, want a transaction conflict", err)
	}
	executeSQLExpectError(t, session, "COMMIT")
	assertForeignKeyRows(t, peer, "roots", "[[1] [2]]")
	assertForeignKeyRows(t, peer, "children", "[[10] [11] [20]]")
	assertForeignKeyRows(t, peer, "leaves", "[[200] [300]]")
}
