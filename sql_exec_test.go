package stratakv

import (
	"testing"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db := &DB{Path: t.TempDir() + "/t.db"}
	if err := db.Open(); err != nil {
		t.Fatalf("DB.Open: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

func mustExecute(t *testing.T, db *DB, sql string) *Result {
	t.Helper()
	r, err := Execute(db, sql)
	if err != nil {
		t.Fatalf("Execute(%q): %v", sql, err)
	}
	return r
}

func TestExecuteEndToEnd(t *testing.T) {
	db := openTestDB(t)

	// Schema: id is the PK (first column); name and age are value columns.
	mustExecute(t, db, "CREATE TABLE users (id INT64, name BYTES, age INT64)")

	mustExecute(t, db, "INSERT INTO users VALUES (1, 'alice', 25)")
	mustExecute(t, db, "INSERT INTO users VALUES (2, 'bob', 30)")
	mustExecute(t, db, "INSERT INTO users VALUES (3, 'carol', 35)")
	mustExecute(t, db, "INSERT INTO users VALUES (4, 'dave', 40)")
	mustExecute(t, db, "INSERT INTO users VALUES (5, 'eve', 45)")

	t.Run("point lookup pk=2", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM users WHERE id = 2")
		if len(r.Rows) != 1 {
			t.Fatalf("want 1 row, got %d", len(r.Rows))
		}
		row := r.Rows[0]
		if row.Get("id").I64 != 2 {
			t.Errorf("id: got %d, want 2", row.Get("id").I64)
		}
		if string(row.Get("name").Str) != "bob" {
			t.Errorf("name: got %q, want %q", row.Get("name").Str, "bob")
		}
		if row.Get("age").I64 != 30 {
			t.Errorf("age: got %d, want 30", row.Get("age").I64)
		}
	})

	t.Run("point lookup pk=5", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM users WHERE id = 5")
		if len(r.Rows) != 1 || r.Rows[0].Get("id").I64 != 5 {
			t.Fatalf("want row id=5, got %v", r.Rows)
		}
	})

	t.Run("point lookup missing key", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM users WHERE id = 99")
		if len(r.Rows) != 0 {
			t.Fatalf("want 0 rows for missing key, got %d", len(r.Rows))
		}
	})

	t.Run("range scan id>=2 AND id<=4", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM users WHERE id >= 2 AND id <= 4")
		if len(r.Rows) != 3 {
			t.Fatalf("want 3 rows, got %d: %v", len(r.Rows), r.Rows)
		}
		for i, wantID := range []int64{2, 3, 4} {
			if got := r.Rows[i].Get("id").I64; got != wantID {
				t.Errorf("row[%d]: got id=%d, want %d", i, got, wantID)
			}
		}
	})

	t.Run("range scan id>=4", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM users WHERE id >= 4")
		if len(r.Rows) != 2 {
			t.Fatalf("want 2 rows (id=4,5), got %d", len(r.Rows))
		}
		if r.Rows[0].Get("id").I64 != 4 || r.Rows[1].Get("id").I64 != 5 {
			t.Errorf("unexpected ids: %d %d", r.Rows[0].Get("id").I64, r.Rows[1].Get("id").I64)
		}
	})

	t.Run("update then point lookup", func(t *testing.T) {
		r := mustExecute(t, db, "UPDATE users SET name = 'robert', age = 31 WHERE id = 2")
		if r.Affected != 1 {
			t.Fatalf("UPDATE affected: got %d, want 1", r.Affected)
		}
		r = mustExecute(t, db, "SELECT * FROM users WHERE id = 2")
		if len(r.Rows) != 1 {
			t.Fatalf("after UPDATE: want 1 row, got %d", len(r.Rows))
		}
		if string(r.Rows[0].Get("name").Str) != "robert" {
			t.Errorf("name after UPDATE: got %q, want %q", r.Rows[0].Get("name").Str, "robert")
		}
		if r.Rows[0].Get("age").I64 != 31 {
			t.Errorf("age after UPDATE: got %d, want 31", r.Rows[0].Get("age").I64)
		}
	})

	t.Run("delete then lookup", func(t *testing.T) {
		r := mustExecute(t, db, "DELETE FROM users WHERE id = 3")
		if r.Affected != 1 {
			t.Fatalf("DELETE affected: got %d, want 1", r.Affected)
		}
		r = mustExecute(t, db, "SELECT * FROM users WHERE id = 3")
		if len(r.Rows) != 0 {
			t.Fatalf("after DELETE: want 0 rows, got %d", len(r.Rows))
		}
	})

	t.Run("full scan row count", func(t *testing.T) {
		// After the update and delete above: ids 1, 2(updated), 4, 5 remain.
		r := mustExecute(t, db, "SELECT * FROM users WHERE id >= 1 AND id <= 5")
		if len(r.Rows) != 4 {
			t.Fatalf("want 4 rows after delete, got %d: %v", len(r.Rows), r.Rows)
		}
	})
}

func TestExecuteCreateError(t *testing.T) {
	db := openTestDB(t)
	mustExecute(t, db, "CREATE TABLE items (id INT64, label BYTES)")

	_, err := Execute(db, "CREATE TABLE items (id INT64, label BYTES)")
	if err == nil {
		t.Fatal("expected error for duplicate CREATE TABLE, got nil")
	}
}

func TestExecuteInsertError(t *testing.T) {
	db := openTestDB(t)
	mustExecute(t, db, "CREATE TABLE items (id INT64, label BYTES)")
	mustExecute(t, db, "INSERT INTO items VALUES (1, 'a')")

	_, err := Execute(db, "INSERT INTO items VALUES (1, 'b')")
	if err == nil {
		t.Fatal("expected error for duplicate INSERT, got nil")
	}
}
