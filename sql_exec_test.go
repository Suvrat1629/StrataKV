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

func TestExecutePartialUpdate(t *testing.T) {
	db := openTestDB(t)

	mustExecute(t, db, "CREATE TABLE products (id INT64, name BYTES, price INT64, stock INT64)")
	mustExecute(t, db, "INSERT INTO products VALUES (42, 'widget', 100, 500)")

	// Update only price — name and stock must survive unchanged.
	r := mustExecute(t, db, "UPDATE products SET price = 250 WHERE id = 42")
	if r.Affected != 1 {
		t.Fatalf("UPDATE affected: got %d, want 1", r.Affected)
	}

	r = mustExecute(t, db, "SELECT * FROM products WHERE id = 42")
	if len(r.Rows) != 1 {
		t.Fatalf("SELECT after UPDATE: want 1 row, got %d", len(r.Rows))
	}
	row := r.Rows[0]
	if string(row.Get("name").Str) != "widget" {
		t.Errorf("name: got %q, want %q (should be unchanged)", row.Get("name").Str, "widget")
	}
	if row.Get("price").I64 != 250 {
		t.Errorf("price: got %d, want 250 (should be updated)", row.Get("price").I64)
	}
	if row.Get("stock").I64 != 500 {
		t.Errorf("stock: got %d, want 500 (should be unchanged)", row.Get("stock").I64)
	}

	// Update on a missing PK must return Affected=0, not an error.
	r = mustExecute(t, db, "UPDATE products SET price = 999 WHERE id = 999")
	if r.Affected != 0 {
		t.Fatalf("UPDATE missing key: got Affected=%d, want 0", r.Affected)
	}
}

func TestExecuteOrderBy(t *testing.T) {
	db := openTestDB(t)
	mustExecute(t, db, "CREATE TABLE scores (id INT64, name BYTES, score INT64)")
	mustExecute(t, db, "INSERT INTO scores VALUES (1, 'charlie', 70)")
	mustExecute(t, db, "INSERT INTO scores VALUES (2, 'alice', 90)")
	mustExecute(t, db, "INSERT INTO scores VALUES (3, 'bob', 80)")

	t.Run("ORDER BY pk ASC", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM scores WHERE id >= 1 AND id <= 3 ORDER BY id ASC")
		if len(r.Rows) != 3 {
			t.Fatalf("want 3 rows, got %d", len(r.Rows))
		}
		for i, want := range []int64{1, 2, 3} {
			if got := r.Rows[i].Get("id").I64; got != want {
				t.Errorf("row[%d] id: got %d, want %d", i, got, want)
			}
		}
	})

	t.Run("ORDER BY pk DESC", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM scores WHERE id >= 1 AND id <= 3 ORDER BY id DESC")
		if len(r.Rows) != 3 {
			t.Fatalf("want 3 rows, got %d", len(r.Rows))
		}
		for i, want := range []int64{3, 2, 1} {
			if got := r.Rows[i].Get("id").I64; got != want {
				t.Errorf("row[%d] id: got %d, want %d", i, got, want)
			}
		}
	})

	t.Run("ORDER BY non-pk column ASC", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM scores WHERE id >= 1 AND id <= 3 ORDER BY score ASC")
		if len(r.Rows) != 3 {
			t.Fatalf("want 3 rows, got %d", len(r.Rows))
		}
		wantScores := []int64{70, 80, 90} // charlie, bob, alice
		for i, want := range wantScores {
			if got := r.Rows[i].Get("score").I64; got != want {
				t.Errorf("row[%d] score: got %d, want %d", i, got, want)
			}
		}
	})
}

func TestExecuteProjection(t *testing.T) {
	db := openTestDB(t)
	mustExecute(t, db, "CREATE TABLE people (id INT64, name BYTES, age INT64)")
	mustExecute(t, db, "INSERT INTO people VALUES (1, 'alice', 30)")
	mustExecute(t, db, "INSERT INTO people VALUES (2, 'bob', 25)")

	t.Run("single column", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT name FROM people WHERE id = 1")
		if len(r.Rows) != 1 {
			t.Fatalf("want 1 row, got %d", len(r.Rows))
		}
		row := r.Rows[0]
		if row.Get("name") == nil || string(row.Get("name").Str) != "alice" {
			t.Errorf("name: got %v", row.Get("name"))
		}
		if row.Get("id") != nil {
			t.Errorf("id should be absent after projection, got %v", row.Get("id"))
		}
		if row.Get("age") != nil {
			t.Errorf("age should be absent after projection, got %v", row.Get("age"))
		}
	})

	t.Run("two columns", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT id, age FROM people WHERE id = 2")
		if len(r.Rows) != 1 {
			t.Fatalf("want 1 row, got %d", len(r.Rows))
		}
		row := r.Rows[0]
		if row.Get("id").I64 != 2 {
			t.Errorf("id: got %d, want 2", row.Get("id").I64)
		}
		if row.Get("age").I64 != 25 {
			t.Errorf("age: got %d, want 25", row.Get("age").I64)
		}
		if row.Get("name") != nil {
			t.Errorf("name should be absent after projection, got %v", row.Get("name"))
		}
	})

	t.Run("star returns all columns", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM people WHERE id = 1")
		if len(r.Rows) != 1 {
			t.Fatalf("want 1 row, got %d", len(r.Rows))
		}
		row := r.Rows[0]
		if row.Get("id") == nil || row.Get("name") == nil || row.Get("age") == nil {
			t.Errorf("SELECT * should return all columns; got cols %v", row.Cols)
		}
	})
}

func TestExecuteSecondaryIndex(t *testing.T) {
	db := openTestDB(t)
	mustExecute(t, db, "CREATE TABLE employees (id INT64, email BYTES INDEXED, dept INT64)")
	mustExecute(t, db, "INSERT INTO employees VALUES (1, 'alice@co.com', 10)")
	mustExecute(t, db, "INSERT INTO employees VALUES (2, 'bob@co.com', 20)")
	mustExecute(t, db, "INSERT INTO employees VALUES (3, 'carol@co.com', 10)")

	t.Run("exact match via secondary index", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM employees WHERE email = 'bob@co.com'")
		if len(r.Rows) != 1 {
			t.Fatalf("want 1 row, got %d", len(r.Rows))
		}
		row := r.Rows[0]
		if row.Get("id").I64 != 2 {
			t.Errorf("id: got %d, want 2", row.Get("id").I64)
		}
		if string(row.Get("email").Str) != "bob@co.com" {
			t.Errorf("email: got %q, want %q", row.Get("email").Str, "bob@co.com")
		}
		if row.Get("dept").I64 != 20 {
			t.Errorf("dept: got %d, want 20", row.Get("dept").I64)
		}
	})

	t.Run("no match returns empty", func(t *testing.T) {
		r := mustExecute(t, db, "SELECT * FROM employees WHERE email = 'nobody@co.com'")
		if len(r.Rows) != 0 {
			t.Fatalf("want 0 rows, got %d", len(r.Rows))
		}
	})

	t.Run("secondary index range scan", func(t *testing.T) {
		// dept=10 employees: alice and carol; both in dept 10.
		r := mustExecute(t, db, "SELECT id FROM employees WHERE email >= 'alice@co.com' AND email <= 'bob@co.com'")
		if len(r.Rows) != 2 {
			t.Fatalf("want 2 rows, got %d", len(r.Rows))
		}
	})
}

func TestExecutePrimaryKey(t *testing.T) {
	t.Run("inline single-column PK", func(t *testing.T) {
		db := openTestDB(t)
		mustExecute(t, db, "CREATE TABLE t (id INT64 PRIMARY KEY, name BYTES)")
		mustExecute(t, db, "INSERT INTO t VALUES (7, 'alice')")

		r := mustExecute(t, db, "SELECT * FROM t WHERE id = 7")
		if len(r.Rows) != 1 {
			t.Fatalf("want 1 row, got %d", len(r.Rows))
		}
		if r.Rows[0].Get("id").I64 != 7 || string(r.Rows[0].Get("name").Str) != "alice" {
			t.Errorf("unexpected row: %+v", r.Rows[0])
		}
	})

	t.Run("table-level composite PK", func(t *testing.T) {
		db := openTestDB(t)
		// a and b form the composite PK; they must be the leading columns.
		mustExecute(t, db, "CREATE TABLE events (a INT64, b INT64, name BYTES, PRIMARY KEY (a, b))")
		mustExecute(t, db, "INSERT INTO events VALUES (1, 10, 'alpha')")
		mustExecute(t, db, "INSERT INTO events VALUES (1, 20, 'beta')")
		mustExecute(t, db, "INSERT INTO events VALUES (2, 10, 'gamma')")

		// Scan by first PK column — returns all rows where a=1.
		r := mustExecute(t, db, "SELECT * FROM events WHERE a = 1")
		if len(r.Rows) != 2 {
			t.Fatalf("want 2 rows for a=1, got %d", len(r.Rows))
		}
		// Rows come back in PK order (a=1,b=10 then a=1,b=20).
		if r.Rows[0].Get("b").I64 != 10 || string(r.Rows[0].Get("name").Str) != "alpha" {
			t.Errorf("row[0] unexpected: %+v", r.Rows[0])
		}
		if r.Rows[1].Get("b").I64 != 20 || string(r.Rows[1].Get("name").Str) != "beta" {
			t.Errorf("row[1] unexpected: %+v", r.Rows[1])
		}

		// a=2 should return only gamma.
		r = mustExecute(t, db, "SELECT * FROM events WHERE a = 2")
		if len(r.Rows) != 1 || string(r.Rows[0].Get("name").Str) != "gamma" {
			t.Fatalf("want 1 row 'gamma', got %v", r.Rows)
		}
	})

	t.Run("no PK specified uses first-column fallback", func(t *testing.T) {
		db := openTestDB(t)
		mustExecute(t, db, "CREATE TABLE fallback (id INT64, val BYTES)")
		mustExecute(t, db, "INSERT INTO fallback VALUES (42, 'hello')")

		r := mustExecute(t, db, "SELECT * FROM fallback WHERE id = 42")
		if len(r.Rows) != 1 || string(r.Rows[0].Get("val").Str) != "hello" {
			t.Fatalf("first-column fallback failed: %v", r.Rows)
		}
	})

	t.Run("composite PK with non-leading columns is rejected", func(t *testing.T) {
		db := openTestDB(t)
		// 'name' is declared first but 'id' is named as PK — invalid.
		_, err := Execute(db, "CREATE TABLE bad (name BYTES, id INT64, PRIMARY KEY (id))")
		if err == nil {
			t.Fatal("expected error for non-leading PK columns, got nil")
		}
	})

	t.Run("inline PK with INDEXED secondary on another column", func(t *testing.T) {
		db := openTestDB(t)
		mustExecute(t, db, "CREATE TABLE products (id INT64 PRIMARY KEY, sku BYTES INDEXED, qty INT64)")
		mustExecute(t, db, "INSERT INTO products VALUES (1, 'ABC', 100)")
		mustExecute(t, db, "INSERT INTO products VALUES (2, 'XYZ', 50)")

		// Point lookup by PK.
		r := mustExecute(t, db, "SELECT * FROM products WHERE id = 2")
		if len(r.Rows) != 1 || string(r.Rows[0].Get("sku").Str) != "XYZ" {
			t.Fatalf("pk lookup failed: %v", r.Rows)
		}
		// Lookup via secondary index on sku.
		r = mustExecute(t, db, "SELECT * FROM products WHERE sku = 'ABC'")
		if len(r.Rows) != 1 || r.Rows[0].Get("id").I64 != 1 {
			t.Fatalf("secondary index lookup failed: %v", r.Rows)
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
