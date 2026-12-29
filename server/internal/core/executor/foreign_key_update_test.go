package executor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"vaultdb/internal/core/storage"
)

func TestForeignKeyUpdateValidatesFinalParentKeys(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	executeSQL(t, s, "CREATE TABLE parents (id INT PRIMARY KEY, code INT UNIQUE, note TEXT)")
	executeSQL(t, s, "CREATE TABLE children (id INT, parent_code INT)")
	executeSQL(t, s, "INSERT INTO parents VALUES (1, 5, 'a'), (2, 7, 'b'), (3, 10, 'c')")
	executeSQL(t, s, "INSERT INTO children VALUES (1, 5)")
	executeSQL(t, s, "ALTER TABLE children ADD CONSTRAINT fk_code FOREIGN KEY (parent_code) REFERENCES parents (code)")

	executeSQL(t, s, "UPDATE parents SET code=CASE WHEN code=5 THEN 7 ELSE 5 END WHERE id IN (1,2)")
	executeSQL(t, s, "UPDATE parents SET note='unchanged key' WHERE id=2")
	executeSQLExpectError(t, s, "UPDATE parents SET code=6 WHERE id=2")
	expectIsolationRows(t, s, "SELECT id,code FROM parents ORDER BY id", [][]string{{"1", "7"}, {"2", "5"}, {"3", "10"}})
}

type failingForeignKeyRead struct {
	storage.StorageEngine
	table     string
	schema    bool
	readError error
}

func (s failingForeignKeyRead) GetTableSchema(db, table string) (*storage.TableSchema, error) {
	if s.schema && table == s.table {
		return nil, s.readError
	}
	return s.StorageEngine.GetTableSchema(db, table)
}

func (s failingForeignKeyRead) ReadCurrentRows(db, table string) ([]storage.Row, error) {
	if !s.schema && table == s.table {
		return nil, s.readError
	}
	return s.StorageEngine.ReadCurrentRows(db, table)
}

func TestForeignKeyUpdateReadErrorsAbortWholeWrite(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	executeSQL(t, s, "CREATE TABLE parents (id INT PRIMARY KEY)")
	executeSQL(t, s, "CREATE TABLE children (id INT PRIMARY KEY, parent_id INT)")
	executeSQL(t, s, "INSERT INTO parents VALUES (1), (2)")
	executeSQL(t, s, "INSERT INTO children VALUES (1, 1)")
	executeSQL(t, s, "ALTER TABLE children ADD CONSTRAINT fk_parent FOREIGN KEY (parent_id) REFERENCES parents (id)")
	executeSQL(t, s, "CREATE TABLE other (id INT)")
	db := s.CurrentDatabase()

	for _, tc := range []struct {
		query      string
		dependency string
	}{
		{"UPDATE children SET parent_id=2 WHERE id=1", "parents"},
		{"UPDATE parents SET id=3 WHERE id=1", "children"},
	} {
		for _, failSchema := range []bool{false, true} {
			stmt, err := s.Parse(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			readError := errors.New("injected dependency read error")
			err = storage.AtomicWrite(s.Storage(), 0, false, nil, func(store storage.StorageEngine) error {
				if _, err := store.InsertRows(db, "other", []storage.Row{{int64(10)}}); err != nil {
					return err
				}
				ctx := &ExecutionContext{
					Storage: failingForeignKeyRead{store, tc.dependency, failSchema, readError},
					Session: s, TxManager: s.TxManager, Ctx: context.Background(),
				}
				cmd, err := CommandFactory(stmt)
				if err != nil {
					return err
				}
				_, err = cmd.Execute(ctx)
				return err
			})
			if !errors.Is(err, readError) || !strings.Contains(err.Error(), tc.dependency) {
				t.Fatalf("%s (schema=%v): expected dependency read error, got %v", tc.query, failSchema, err)
			}
			expectIsolationRows(t, s, "SELECT COUNT(*) FROM other", [][]string{{"0"}})
			expectIsolationRows(t, s, "SELECT parent_id FROM children", [][]string{{"1"}})
			expectIsolationRows(t, s, "SELECT id FROM parents ORDER BY id", [][]string{{"1"}, {"2"}})
		}
	}
}

func TestForeignKeyUpdateUsesWholeSelfReferencingBatch(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	executeSQL(t, s, "CREATE TABLE nodes (id INT PRIMARY KEY, code INT UNIQUE, parent_code INT)")
	executeSQL(t, s, "ALTER TABLE nodes ADD CONSTRAINT self_fk FOREIGN KEY (parent_code) REFERENCES nodes (code)")
	executeSQL(t, s, "INSERT INTO nodes VALUES (2, 20, 10), (1, 10, NULL)")
	executeSQL(t, s, "UPDATE nodes SET code=code+100, parent_code=CASE WHEN parent_code IS NULL THEN NULL ELSE parent_code+100 END")
	expectIsolationRows(t, s, "SELECT id,code,parent_code FROM nodes ORDER BY id", [][]string{{"1", "110", ""}, {"2", "120", "110"}})
	executeSQLExpectError(t, s, "UPDATE nodes SET code=111 WHERE id=1")
	expectIsolationRows(t, s, "SELECT id,code FROM nodes ORDER BY id", [][]string{{"1", "110"}, {"2", "120"}})
	executeSQL(t, s, "INSERT INTO nodes VALUES (3, 30, 30)")
	executeSQL(t, s, "UPDATE nodes SET code=31,parent_code=31 WHERE id=3")
	executeSQL(t, s, "INSERT INTO nodes VALUES (5, 50, 40), (4, 40, NULL) ON CONFLICT (id) DO NOTHING")
}

func TestForeignKeyInsertSelectAndUpsertValidateActualChanges(t *testing.T) {
	s := setupSession(t)
	defer s.Close()
	executeSQL(t, s, "CREATE TABLE parents (id INT PRIMARY KEY)")
	executeSQL(t, s, "CREATE TABLE children (id INT PRIMARY KEY, parent_id INT)")
	executeSQL(t, s, "INSERT INTO parents VALUES (1)")
	executeSQL(t, s, "ALTER TABLE children ADD CONSTRAINT fk_parent FOREIGN KEY (parent_id) REFERENCES parents (id)")
	executeSQL(t, s, "INSERT INTO children SELECT 1, 1")
	executeSQLExpectError(t, s, "INSERT INTO children SELECT 2, 99")
	executeSQL(t, s, "INSERT INTO children VALUES (2,NULL)")
	executeSQL(t, s, "INSERT INTO children VALUES (1,99) ON CONFLICT (id) DO NOTHING")
	executeSQLExpectError(t, s, "INSERT INTO children VALUES (1,99) ON CONFLICT (id) DO UPDATE SET parent_id=99")
	executeSQLExpectError(t, s, "INSERT INTO parents VALUES (1) ON CONFLICT (id) DO UPDATE SET id=2")
	expectIsolationRows(t, s, "SELECT id,parent_id FROM children ORDER BY id", [][]string{{"1", "1"}, {"2", ""}})
	expectIsolationRows(t, s, "SELECT id FROM parents", [][]string{{"1"}})
}
