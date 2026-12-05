package table

import (
	"bytes"
	"errors"
	"testing"

	"stratakv/btree"
)

func TestTableRoundTrip(t *testing.T) {
	path := t.TempDir() + "/t.db"
	db := &DB{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tdef := &TableDef{
		Name:    "users",
		Cols:    []string{"id", "name"},
		Types:   []uint32{TYPE_INT64, TYPE_BYTES},
		Indexes: [][]string{{"id"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}

	rec := (&Record{}).AddInt64("id", 1).AddStr("name", []byte("alice"))
	if _, err := db.Insert("users", *rec); err != nil {
		t.Fatal(err)
	}

	got := (&Record{}).AddInt64("id", 1)
	ok, err := db.Get("users", got)
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if string(got.Get("name").Str) != "alice" {
		t.Fatalf("got name=%q", got.Get("name").Str)
	}

	// duplicate insert must be rejected
	if _, err := db.Insert("users", *rec); err == nil {
		t.Fatal("second Insert on same PK should fail")
	}

	// update and re-read
	upd := (&Record{}).AddInt64("id", 1).AddStr("name", []byte("bob"))
	if _, err := db.Update("users", *upd); err != nil {
		t.Fatal(err)
	}
	got2 := (&Record{}).AddInt64("id", 1)
	ok, err = db.Get("users", got2)
	if err != nil || !ok {
		t.Fatalf("Get after Update: ok=%v err=%v", ok, err)
	}
	if string(got2.Get("name").Str) != "bob" {
		t.Fatalf("after Update got name=%q", got2.Get("name").Str)
	}

	// close and reopen — data must survive
	db.Close()
	db = &DB{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	got3 := (&Record{}).AddInt64("id", 1)
	ok, err = db.Get("users", got3)
	if err != nil || !ok {
		t.Fatalf("Get after reopen: ok=%v err=%v", ok, err)
	}
	if string(got3.Get("name").Str) != "bob" {
		t.Fatalf("after reopen got name=%q", got3.Get("name").Str)
	}
}

func TestSecondaryIndex(t *testing.T) {
	path := t.TempDir() + "/t.db"
	db := &DB{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tdef := &TableDef{
		Name:    "users",
		Cols:    []string{"id", "name", "age"},
		Types:   []uint32{TYPE_INT64, TYPE_BYTES, TYPE_INT64},
		Indexes: [][]string{{"id"}, {"name"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}

	for i, name := range []string{"alice", "bob", "carol"} {
		rec := (&Record{}).
			AddInt64("id", int64(i+1)).
			AddStr("name", []byte(name)).
			AddInt64("age", int64(20+i))
		if _, err := db.Insert("users", *rec); err != nil {
			t.Fatalf("Insert %s: %v", name, err)
		}
	}

	scanByName := func(name string) []Record {
		t.Helper()
		v := Value{Type: TYPE_BYTES, Str: []byte(name)}
		sc := &Scanner{
			Cmp1: btree.CMP_GE,
			Cmp2: btree.CMP_LE,
			Key1: Record{Cols: []string{"name"}, Vals: []Value{v}},
			Key2: Record{Cols: []string{"name"}, Vals: []Value{v}},
		}
		if err := db.Scan("users", sc); err != nil {
			t.Fatalf("Scan(%q): %v", name, err)
		}
		defer sc.Close()
		var recs []Record
		for ; sc.Valid(); sc.Next() {
			var rec Record
			sc.Deref(&rec)
			recs = append(recs, rec)
		}
		return recs
	}

	// find alice via secondary index
	rows := scanByName("alice")
	if len(rows) != 1 || rows[0].Get("id").I64 != 1 {
		t.Fatalf("scan alice: got %v", rows)
	}

	// update alice's name → "dave": old secondary entry must vanish, new must appear
	upd := (&Record{}).AddInt64("id", 1).AddStr("name", []byte("dave")).AddInt64("age", 20)
	if _, err := db.Update("users", *upd); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if rows := scanByName("alice"); len(rows) != 0 {
		t.Fatalf("old secondary entry 'alice' still present after rename")
	}
	rows = scanByName("dave")
	if len(rows) != 1 || rows[0].Get("id").I64 != 1 {
		t.Fatalf("new secondary entry 'dave' missing after rename, got %v", rows)
	}

	// delete bob: secondary entry for "bob" must be gone
	del := (&Record{}).AddInt64("id", 2)
	if deleted, err := db.Delete("users", *del); err != nil || !deleted {
		t.Fatalf("Delete bob: deleted=%v err=%v", deleted, err)
	}
	if rows := scanByName("bob"); len(rows) != 0 {
		t.Fatalf("secondary entry 'bob' still present after delete")
	}

	// carol must still be reachable
	rows = scanByName("carol")
	if len(rows) != 1 || rows[0].Get("id").I64 != 3 {
		t.Fatalf("carol missing after unrelated delete, got %v", rows)
	}
}

func TestCompositeSecondaryIndex(t *testing.T) {
	path := t.TempDir() + "/t.db"
	db := &DB{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tdef := &TableDef{
		Name:    "items",
		Cols:    []string{"k1", "k2", "score"},
		Types:   []uint32{TYPE_INT64, TYPE_INT64, TYPE_INT64},
		Indexes: [][]string{{"k1", "k2"}, {"score", "k2"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}

	rows := []struct{ k1, k2, score int64 }{
		{1, 10, 5},
		{2, 10, 15},
		{3, 20, 15},
		{4, 20, 25},
	}
	for _, r := range rows {
		rec := (&Record{}).AddInt64("k1", r.k1).AddInt64("k2", r.k2).AddInt64("score", r.score)
		if _, err := db.Insert("items", *rec); err != nil {
			t.Fatalf("Insert (%d,%d): %v", r.k1, r.k2, err)
		}
	}

	v := func(score int64) Value { return Value{Type: TYPE_INT64, I64: score} }
	sc := &Scanner{
		Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE,
		Key1: Record{Cols: []string{"score"}, Vals: []Value{v(10)}},
		Key2: Record{Cols: []string{"score"}, Vals: []Value{v(20)}},
	}
	if err := db.Scan("items", sc); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer sc.Close()
	var got []int64
	for ; sc.Valid(); sc.Next() {
		var rec Record
		sc.Deref(&rec)
		got = append(got, rec.Get("k1").I64)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 rows in [10,20], got %v", got)
	}

	upd := (&Record{}).AddInt64("k1", 2).AddInt64("k2", 10).AddInt64("score", 30)
	if _, err := db.Update("items", *upd); err != nil {
		t.Fatalf("Update: %v", err)
	}
	sc2 := &Scanner{
		Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE,
		Key1: Record{Cols: []string{"score"}, Vals: []Value{v(10)}},
		Key2: Record{Cols: []string{"score"}, Vals: []Value{v(20)}},
	}
	if err := db.Scan("items", sc2); err != nil {
		t.Fatalf("Scan after update: %v", err)
	}
	defer sc2.Close()
	var got2 []int64
	for ; sc2.Valid(); sc2.Next() {
		var rec Record
		sc2.Deref(&rec)
		got2 = append(got2, rec.Get("k1").I64)
	}
	if len(got2) != 1 || got2[0] != 3 {
		t.Fatalf("after update expected only k1=3 in range, got %v", got2)
	}
}

func TestTransactionAbort(t *testing.T) {
	path := t.TempDir() + "/t.db"
	db := &DB{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tdef := &TableDef{
		Name:    "users",
		Cols:    []string{"id", "name"},
		Types:   []uint32{TYPE_INT64, TYPE_BYTES},
		Indexes: [][]string{{"id"}, {"name"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}

	rec := (&Record{}).AddInt64("id", 1).AddStr("name", []byte("alice"))
	if _, err := db.Insert("users", *rec); err != nil {
		t.Fatal(err)
	}

	var tx DBTX
	db.Begin(&tx)
	upd := (&Record{}).AddInt64("id", 1).AddStr("name", []byte("bob"))
	if _, err := tx.Set("users", *upd, btree.MODE_UPDATE_ONLY); err != nil {
		db.Abort(&tx)
		t.Fatal(err)
	}
	db.Abort(&tx)

	got := (&Record{}).AddInt64("id", 1)
	ok, err := db.Get("users", got)
	if err != nil || !ok {
		t.Fatalf("Get after abort: ok=%v err=%v", ok, err)
	}
	if string(got.Get("name").Str) != "alice" {
		t.Fatalf("after abort: got name=%q, want alice", got.Get("name").Str)
	}

	scanByName := func(name string) int {
		v := Value{Type: TYPE_BYTES, Str: []byte(name)}
		sc := &Scanner{
			Cmp1: btree.CMP_GE, Cmp2: btree.CMP_LE,
			Key1: Record{Cols: []string{"name"}, Vals: []Value{v}},
			Key2: Record{Cols: []string{"name"}, Vals: []Value{v}},
		}
		if err := db.Scan("users", sc); err != nil {
			t.Fatalf("Scan(%q): %v", name, err)
		}
		defer sc.Close()
		n := 0
		for ; sc.Valid(); sc.Next() {
			n++
		}
		return n
	}

	if n := scanByName("alice"); n != 1 {
		t.Fatalf("secondary index 'alice' after abort: got %d rows, want 1", n)
	}
	if n := scanByName("bob"); n != 0 {
		t.Fatalf("secondary index 'bob' present after abort: got %d rows, want 0", n)
	}
}

func TestOversizedEntriesRejected(t *testing.T) {
	db := &DB{Path: t.TempDir() + "/t.db"}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tdef := &TableDef{
		Name:    "docs",
		Cols:    []string{"id", "body", "tag"},
		Types:   []uint32{TYPE_BYTES, TYPE_BYTES, TYPE_BYTES},
		Indexes: [][]string{{"id"}, {"tag"}},
	}
	if err := db.TableNew(tdef); err != nil {
		t.Fatal(err)
	}
	big := func(n int) []byte { return bytes.Repeat([]byte("x"), n) }
	row := func(id, body, tag []byte) Record {
		return *(&Record{}).AddStr("id", id).AddStr("body", body).AddStr("tag", tag)
	}

	cases := []struct {
		name string
		rec  Record
		want error
	}{
		{"value too large", row([]byte("a"), big(5000), []byte("t")), ErrValueTooLarge},
		{"primary key too large", row(big(1200), []byte("b"), []byte("t")), ErrKeyTooLarge},
		{"index key too large", row([]byte("c"), []byte("b"), big(1200)), ErrKeyTooLarge},
	}
	for _, c := range cases {
		if _, err := db.Insert("docs", c.rec); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, err, c.want)
		}
	}

	// the database is still usable, and nothing from the rejected rows was written
	if _, err := db.Insert("docs", row([]byte("ok"), big(2000), []byte("t"))); err != nil {
		t.Fatalf("valid insert after rejections: %v", err)
	}
	for _, id := range []string{"a", "c"} {
		ok, err := db.Get("docs", (&Record{}).AddStr("id", []byte(id)))
		if err != nil || ok {
			t.Errorf("row %q: ok=%v err=%v, want absent", id, ok, err)
		}
	}
}
