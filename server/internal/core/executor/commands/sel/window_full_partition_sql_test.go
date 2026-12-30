package sel_test

import (
	"reflect"
	"testing"

	"vaultdb/internal/core/executor"
)

func TestPF24SQLFullPartitionAndFrames(t *testing.T) {
	s := executor.SetupSession(t)
	t.Cleanup(s.Close)
	executor.ExecuteSQL(t, s, "CREATE TABLE win_pf24 (id INT, grp INT, ord INT, v FLOAT)")
	executor.ExecuteSQL(t, s, "INSERT INTO win_pf24 VALUES (1,1,7,1.25),(2,2,4,9),(3,1,7,NULL),(4,1,8,2.50),(5,3,9,NULL),(6,2,4,3)")
	// Include duplicate ORDER BY keys and interleaved partitions, verify the
	// output order is explicit ORDER BY id, not the window sort order.
	for _, over := range []string{"PARTITION BY grp", "PARTITION BY grp ORDER BY ord DESC ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING"} {
		t.Run(over, func(t *testing.T) {
			q := "SELECT id, COUNT(v) OVER (" + over + ") AS n, COUNT(*) OVER (" + over + ") AS alln, SUM(v) OVER (" + over + ") AS total, AVG(v) OVER (" + over + ") AS mean, MIN(v) OVER (" + over + ") AS mn, MAX(v) OVER (" + over + ") AS mx FROM win_pf24 ORDER BY id"
			got := executor.ExecuteSQL(t, s, q).Rows
			want := [][]string{{"1", "2", "3", "3.75", "1.875", "1.25", "2.5"}, {"2", "2", "2", "12", "6", "3", "9"}, {"3", "2", "3", "3.75", "1.875", "1.25", "2.5"}, {"4", "2", "3", "3.75", "1.875", "1.25", "2.5"}, {"5", "0", "1", "", "", "", ""}, {"6", "2", "2", "12", "6", "3", "9"}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("window rows %v want %v", got, want)
			}
		})
	}
	got := executor.ExecuteSQL(t, s, "SELECT id, MIN(id) OVER (PARTITION BY grp ORDER BY id ROWS BETWEEN 1 PRECEDING AND CURRENT ROW) FROM win_pf24 ORDER BY id").Rows
	want := [][]string{{"1", "1"}, {"2", "2"}, {"3", "1"}, {"4", "3"}, {"5", "5"}, {"6", "2"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bounded frame rows %v want %v", got, want)
	}
	got = executor.ExecuteSQL(t, s, "SELECT id, COUNT(*) OVER (PARTITION BY grp) FROM win_pf24 WHERE id<0").Rows
	if len(got) != 0 {
		t.Fatalf("empty relation returned %v", got)
	}
}
