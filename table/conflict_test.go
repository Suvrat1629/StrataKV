package table

import (
	"testing"

	"stratakv/btree"
)

// scanConflictDB returns items(id PK, age indexed) holding (1, 10) and (2, 20)
func scanConflictDB(t *testing.T) *DB {
	t.Helper()
	db := &DB{Path: t.TempDir() + "/c.db"}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	tdef := &TableDef{
		Name:    "items",
		Cols:    []string{"id", "age"},
		Types:   []uint32{TYPE_INT64, TYPE_INT64},
		Indexes: [][]string{{"id"}, {"age"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2]int64{{1, 10}, {2, 20}} {
		if _, err := db.Insert("items", *(&Record{}).AddInt64("id", r[0]).AddInt64("age", r[1])); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func item(id, age int64) Record {
	return *(&Record{}).AddInt64("id", id).AddInt64("age", age)
}

func key(col string, v int64) Record { return *(&Record{}).AddInt64(col, v) }

// scanThenConflict has T1 scan, T2 insert and commit, then T1 commit; it returns T1's error.
func scanThenConflict(t *testing.T, db *DB, sc *Scanner, concurrent Record) error {
	t.Helper()
	var t1, t2 DBTX
	db.Begin(&t1)
	if err := t1.Scan("items", sc); err != nil {
		t.Fatal(err)
	}
	db.Begin(&t2)
	if _, err := t2.Set("items", concurrent, btree.MODE_INSERT_ONLY); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(&t2); err != nil {
		t.Fatalf("T2 commit: %v", err)
	}
	if _, err := t1.Set("items", item(900, 900), btree.MODE_UPSERT); err != nil {
		t.Fatal(err)
	}
	return db.Commit(&t1)
}

// a concurrent insert inside the scanned range must fail the scanner's commit
func TestScanRegistersReadRange(t *testing.T) {
	cases := []struct {
		name       string
		sc         Scanner
		concurrent Record
		conflict   bool
	}{
		{"full table scan, insert anywhere",
			Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE},
			item(50, 50), true},
		{"open upper bound (id > 0), insert above",
			Scanner{Cmp1: btree.CMP_GT, Cmp2: btree.CMP_LE, Key1: key("id", 0)},
			item(50, 50), true},
		{"open lower bound (id <= 100), insert below",
			Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE, Key2: key("id", 100)},
			item(-5, 50), true},
		{"bounded range, insert inside",
			Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE, Key1: key("id", 0), Key2: key("id", 100)},
			item(50, 50), true},
		{"bounded range, insert on the inclusive upper bound",
			Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE, Key1: key("id", 0), Key2: key("id", 100)},
			item(100, 50), true},
		{"bounded range, insert outside",
			Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE, Key1: key("id", 0), Key2: key("id", 100)},
			item(500, 50), false},
		{"id > 100, insert below the range",
			Scanner{Cmp1: btree.CMP_GT, Cmp2: btree.CMP_LE, Key1: key("id", 100)},
			item(50, 50), false},
		{"secondary index age <= 30, insert with age exactly 30",
			Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE, Key1: key("age", 0), Key2: key("age", 30)},
			item(77, 30), true},
		{"secondary index age <= 30, insert with age 31",
			Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE, Key1: key("age", 0), Key2: key("age", 30)},
			item(78, 31), false},
		{"descending scan (id <= 100 down to 0), insert inside",
			Scanner{Cmp1: btree.CMP_LE, Cmp2: btree.CMP_GE, Key1: key("id", 100), Key2: key("id", 0)},
			item(50, 50), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := scanConflictDB(t)
			sc := c.sc
			err := scanThenConflict(t, db, &sc, c.concurrent)
			if c.conflict && err == nil {
				t.Fatal("commit succeeded; want serialization failure")
			}
			if !c.conflict && err != nil {
				t.Fatalf("commit failed: %v; want success", err)
			}
		})
	}
}

// both transactions scan everything and write different rows; the second commit must fail
func TestScanPreventsWriteSkew(t *testing.T) {
	db := scanConflictDB(t)
	var t1, t2 DBTX
	db.Begin(&t1)
	db.Begin(&t2)
	for _, tx := range []*DBTX{&t1, &t2} {
		sc := &Scanner{Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE}
		if err := tx.Scan("items", sc); err != nil {
			t.Fatal(err)
		}
		for ; sc.Valid(); sc.Next() {
		}
	}
	if _, err := t1.Set("items", item(1, 11), btree.MODE_UPDATE_ONLY); err != nil {
		t.Fatal(err)
	}
	if _, err := t2.Set("items", item(2, 21), btree.MODE_UPDATE_ONLY); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(&t1); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	if err := db.Commit(&t2); err == nil {
		t.Fatal("second commit succeeded; write skew was not detected")
	}
}
