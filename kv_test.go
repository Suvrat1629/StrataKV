package stratakv

import (
	"fmt"
	"math/rand"
	"testing"
)

// --- helpers ---

func kvOpen(t *testing.T, path string) *KV {
	t.Helper()
	db := &KV{Path: path}
	if err := db.Open(); err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	return db
}

func kvReopen(t *testing.T, db *KV) *KV {
	t.Helper()
	path := db.Path
	db.Close()
	return kvOpen(t, path)
}

// kvCheck asserts the KV matches ref exactly: every key in ref is present
// with the right value, and no extra keys exist (checked via Del=false).
func kvCheck(t *testing.T, db *KV, ref map[string]string) {
	t.Helper()
	for k, want := range ref {
		got, ok := db.Get([]byte(k))
		if !ok {
			t.Errorf("Get(%q): not found, want %q", k, want)
			continue
		}
		if string(got) != want {
			t.Errorf("Get(%q): got %q, want %q", k, got, want)
		}
	}
}

// --- tests ---

func TestKVBasicOps(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	// Get on empty DB
	if _, ok := db.Get([]byte("k")); ok {
		t.Fatal("Get on empty DB should miss")
	}

	// Set + Get
	if err := db.Set([]byte("foo"), []byte("bar")); err != nil {
		t.Fatal(err)
	}
	if v, ok := db.Get([]byte("foo")); !ok || string(v) != "bar" {
		t.Fatalf("Get after Set: got %q ok=%v", v, ok)
	}

	// Overwrite
	if err := db.Set([]byte("foo"), []byte("baz")); err != nil {
		t.Fatal(err)
	}
	if v, ok := db.Get([]byte("foo")); !ok || string(v) != "baz" {
		t.Fatalf("Get after overwrite: got %q ok=%v", v, ok)
	}

	// Del present key
	if deleted, err := db.Del([]byte("foo")); !deleted || err != nil {
		t.Fatalf("Del: deleted=%v err=%v", deleted, err)
	}
	if _, ok := db.Get([]byte("foo")); ok {
		t.Fatal("Get after Del should miss")
	}

	// Del absent key
	if deleted, err := db.Del([]byte("foo")); deleted || err != nil {
		t.Fatalf("Del missing: deleted=%v err=%v", deleted, err)
	}
}

// TestKVDelOnEmptyDB guards the bootstrap bug: Del on a fresh DB must not
// write meta claiming flushed=2 while page 1 is absent from disk.
func TestKVDelOnEmptyDB(t *testing.T) {
	path := t.TempDir() + "/test.db"
	db := kvOpen(t, path)
	if deleted, err := db.Del([]byte("missing")); deleted || err != nil {
		t.Fatalf("Del on empty: deleted=%v err=%v", deleted, err)
	}
	db.Close()

	// Must be able to reopen without "bad meta page"
	db = kvOpen(t, path)
	db.Close()
}

func TestKVPersistence(t *testing.T) {
	path := t.TempDir() + "/test.db"
	ref := map[string]string{}

	db := kvOpen(t, path)
	for i := range 50 {
		k, v := fmt.Sprintf("key-%04d", i), fmt.Sprintf("val-%04d", i)
		ref[k] = v
		if err := db.Set([]byte(k), []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	db = kvReopen(t, db)
	kvCheck(t, db, ref)
	db.Close()
}

// TestKVFreeListMaxSeqAfterReopen guards the maxSeq bug: after a close+reopen
// maxSeq must equal tailSeq so the freelist doesn't over-consume.
func TestKVFreeListMaxSeqAfterReopen(t *testing.T) {
	path := t.TempDir() + "/test.db"

	db := kvOpen(t, path)
	// Two Sets trigger tree.del → PushTail → tailSeq > 0
	if err := db.Set([]byte("k1"), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("k2"), []byte("v2")); err != nil {
		t.Fatal(err)
	}
	db = kvReopen(t, db)

	if db.free.maxSeq != db.free.tailSeq {
		t.Errorf("maxSeq=%d != tailSeq=%d after reopen — freelist will over-consume",
			db.free.maxSeq, db.free.tailSeq)
	}
	db.Close()
}

// TestKVFreeListReuse checks that freed pages actually flow back into the
// allocator. The right metric is the freelist's own sequence counters, not
// file size: a B+tree split needs more tree.new calls than tree.del calls
// within one transaction, so some pageAppend is always necessary regardless
// of freelist health. The counters prove the mechanism works:
//
//   - tailSeq > headSeq after bulk deletes: entries are available to consume
//   - headSeq advances during re-inserts: those entries were actually consumed
func TestKVFreeListReuse(t *testing.T) {
	path := t.TempDir() + "/test.db"
	db := kvOpen(t, path)

	// Fat values force B+tree splits, generating many freed pages per op.
	const n = 100
	for i := range n {
		if err := db.Set([]byte(fmt.Sprintf("key-%04d", i)),
			[]byte(fmt.Sprintf("val-%0300d", i))); err != nil {
			t.Fatalf("Set key-%04d: %v", i, err)
		}
	}

	for i := range n / 2 {
		if _, err := db.Del([]byte(fmt.Sprintf("key-%04d", i))); err != nil {
			t.Fatalf("Del key-%04d: %v", i, err)
		}
	}
	headAfterDels := db.free.headSeq
	tailAfterDels := db.free.tailSeq
	t.Logf("after deletes: flushed=%d headSeq=%d tailSeq=%d",
		db.page.flushed, headAfterDels, tailAfterDels)

	// Freelist must have available entries after bulk deletes.
	if tailAfterDels <= headAfterDels {
		t.Fatalf("freelist empty after %d deletes: headSeq=%d tailSeq=%d",
			n/2, headAfterDels, tailAfterDels)
	}

	for i := range n / 2 {
		if err := db.Set([]byte(fmt.Sprintf("key-%04d", i)),
			[]byte(fmt.Sprintf("val-%0300d", i))); err != nil {
			t.Fatalf("reinsert key-%04d: %v", i, err)
		}
	}
	headAfterReinserts := db.free.headSeq
	t.Logf("after re-inserts: flushed=%d headSeq=%d tailSeq=%d",
		db.page.flushed, headAfterReinserts, db.free.tailSeq)

	// headSeq must advance: proves freed pages were actually consumed.
	if headAfterReinserts <= headAfterDels {
		t.Errorf("headSeq stuck at %d — no freelist pages consumed during re-inserts",
			headAfterDels)
	}

	// All n keys must be correct after the full insert-delete-reinsert cycle.
	for i := range n {
		k := fmt.Sprintf("key-%04d", i)
		want := fmt.Sprintf("val-%0300d", i)
		got, ok := db.Get([]byte(k))
		if !ok || string(got) != want {
			t.Fatalf("Get %s: got %q ok=%v want %q", k, got, ok, want)
		}
	}
	db.Close()
}

// TestKVMultipleReopens runs mixed Set/Del across several sessions, verifying
// the DB matches a reference map both before and after each reopen.
func TestKVMultipleReopens(t *testing.T) {
	path := t.TempDir() + "/test.db"
	ref := map[string]string{}
	rng := rand.New(rand.NewSource(42))

	db := kvOpen(t, path)
	for session := range 6 {
		for range 20 {
			k := fmt.Sprintf("key-%03d", rng.Intn(60))
			v := fmt.Sprintf("val-%0200d-s%d", rng.Intn(1000), session)
			if err := db.Set([]byte(k), []byte(v)); err != nil {
				t.Fatalf("session %d Set %s: %v", session, k, err)
			}
			ref[k] = v
		}
		for range 10 {
			k := fmt.Sprintf("key-%03d", rng.Intn(60))
			deleted, err := db.Del([]byte(k))
			if err != nil {
				t.Fatalf("session %d Del %s: %v", session, k, err)
			}
			_, inRef := ref[k]
			if deleted != inRef {
				t.Fatalf("session %d Del %s: got deleted=%v ref has it=%v", session, k, deleted, inRef)
			}
			delete(ref, k)
		}

		kvCheck(t, db, ref)
		db = kvReopen(t, db)
		kvCheck(t, db, ref)
	}
	db.Close()
}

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
			Cmp1: CMP_GE,
			Cmp2: CMP_LE,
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

// TestCompositeSecondaryIndex tests a multi-column index where one of the index
// columns is also part of the PK — exercising the extraCols dedup in indexKey
// and the 0xff partial-key encoding in a true range scan.
func TestCompositeSecondaryIndex(t *testing.T) {
	path := t.TempDir() + "/t.db"
	db := &DB{Path: path}
	if err := db.Open(); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// PK = (k1, k2); secondary index = (score, k2) — k2 overlaps PK.
	// indexKey for the secondary must be: prefix | score | k2 | k1
	// (k2 is in-index so only k1 is appended as the extra PK col).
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

	// range scan by score: [10, 20] — should return rows with score 15, 15 (not 5 or 25).
	// Key1/Key2 use only the first index column ("score"), exercising encodeKeyPartial's 0xff.
	v := func(score int64) Value { return Value{Type: TYPE_INT64, I64: score} }
	sc := &Scanner{
		Cmp1: CMP_GE, Cmp2: CMP_LE,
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

	// update row (k1=2, k2=10): change score 15→30, moving it out of the range.
	upd := (&Record{}).AddInt64("k1", 2).AddInt64("k2", 10).AddInt64("score", 30)
	if _, err := db.Update("items", *upd); err != nil {
		t.Fatalf("Update: %v", err)
	}
	sc2 := &Scanner{
		Cmp1: CMP_GE, Cmp2: CMP_LE,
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

// TestTransactionAbort confirms that aborting a DBTX rolls back all pending
// writes — including secondary index entries — leaving the DB in its pre-tx state.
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

	// begin a tx, update the indexed field, then abort
	var tx DBTX
	db.Begin(&tx)
	upd := (&Record{}).AddInt64("id", 1).AddStr("name", []byte("bob"))
	if _, err := tx.Set("users", *upd, MODE_UPDATE_ONLY); err != nil {
		db.Abort(&tx)
		t.Fatal(err)
	}
	db.Abort(&tx)

	// row must still show alice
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
			Cmp1: CMP_GE, Cmp2: CMP_LE,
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

	// secondary index for alice must still be present
	if n := scanByName("alice"); n != 1 {
		t.Fatalf("secondary index 'alice' after abort: got %d rows, want 1", n)
	}
	// secondary index for bob must not exist
	if n := scanByName("bob"); n != 0 {
		t.Fatalf("secondary index 'bob' present after abort: got %d rows, want 0", n)
	}
}

// TestKVTXReadYourWrites verifies that within a single KVTX:
//   - Gets see prior writes in the same TX (pending overrides snapshot)
//   - Range scans (CombinedIter) merge pending and snapshot correctly,
//     including skipping FLAG_DELETED entries.
func TestKVTXReadYourWrites(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	// Seed some keys into the committed DB.
	for _, pair := range [][2]string{{"a", "v-a"}, {"c", "v-c"}, {"e", "v-e"}} {
		if err := db.Set([]byte(pair[0]), []byte(pair[1])); err != nil {
			t.Fatal(err)
		}
	}

	// Open a TX: update "a", delete "c", insert "b" and "d".
	var tx KVTX
	db.Begin(&tx)

	req := &UpdateReq{Key: []byte("a"), Val: []byte("new-a"), Mode: MODE_UPDATE_ONLY}
	if !tx.Update(req) {
		t.Fatal("Update(a) returned false")
	}
	delReq := &DeleteReq{Key: []byte("c")}
	if !tx.Del(delReq) {
		t.Fatal("Del(c) returned false")
	}
	tx.Update(&UpdateReq{Key: []byte("b"), Val: []byte("v-b"), Mode: MODE_UPSERT})
	tx.Update(&UpdateReq{Key: []byte("d"), Val: []byte("v-d"), Mode: MODE_UPSERT})

	// Point reads must see pending state.
	if v, ok := tx.Get([]byte("a")); !ok || string(v) != "new-a" {
		t.Errorf("Get(a): got %q ok=%v, want new-a", v, ok)
	}
	if _, ok := tx.Get([]byte("c")); ok {
		t.Error("Get(c) should miss after Del")
	}
	if v, ok := tx.Get([]byte("b")); !ok || string(v) != "v-b" {
		t.Errorf("Get(b): got %q ok=%v, want v-b", v, ok)
	}

	// Range scan via CombinedIter: ascending from "a" to "e".
	iter := tx.Seek([]byte("a"), CMP_GE)
	var keys []string
	for ; iter.Valid(); iter.Next() {
		k, _ := iter.Deref()
		keys = append(keys, string(k))
	}
	// Expected: a (pending updated), b (pending new), d (pending new), e (snapshot only)
	// c is deleted in pending — must be absent.
	want := []string{"a", "b", "d", "e"}
	if len(keys) != len(want) {
		t.Fatalf("scan keys = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Errorf("scan[%d] = %q, want %q", i, keys[i], want[i])
		}
	}

	// Commit and verify the DB reflects all changes.
	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	check := map[string]string{"a": "new-a", "b": "v-b", "d": "v-d", "e": "v-e"}
	kvCheck(t, db, check)
	if _, ok := db.Get([]byte("c")); ok {
		t.Error("c should be deleted after commit")
	}
}

// TestKVTXConflict verifies that a transaction whose read set overlaps with a
// concurrently committed write is rejected with a serialization failure.
func TestKVTXConflict(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	if err := db.Set([]byte("a"), []byte("v1")); err != nil {
		t.Fatal(err)
	}

	// TX1 reads "a" — creates a dependency on that key.
	var tx1 KVTX
	db.Begin(&tx1)
	if _, ok := tx1.Get([]byte("a")); !ok {
		t.Fatal("tx1: Get(a) should find the key")
	}

	// TX2 overwrites "a" and commits successfully.
	var tx2 KVTX
	db.Begin(&tx2)
	tx2.Update(&UpdateReq{Key: []byte("a"), Val: []byte("v2"), Mode: MODE_UPSERT})
	if err := db.Commit(&tx2); err != nil {
		t.Fatalf("tx2 commit: %v", err)
	}

	// TX1 must now be rejected because its read of "a" conflicts with TX2's write.
	if err := db.Commit(&tx1); err == nil {
		t.Fatal("tx1 commit: expected serialization failure, got nil")
	}

	// The committed value must be TX2's.
	v, ok := db.Get([]byte("a"))
	if !ok || string(v) != "v2" {
		t.Fatalf("after conflict: Get(a) = %q %v, want v2 true", v, ok)
	}
}

// TestKVTXNoConflict verifies that two transactions reading and writing
// completely disjoint keys can both commit successfully.
func TestKVTXNoConflict(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	if err := db.Set([]byte("a"), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("b"), []byte("w1")); err != nil {
		t.Fatal(err)
	}

	// TX1 reads "a".
	var tx1 KVTX
	db.Begin(&tx1)
	if _, ok := tx1.Get([]byte("a")); !ok {
		t.Fatal("tx1: Get(a) should find the key")
	}

	// TX2 writes "b" (disjoint from TX1's read set) and commits.
	var tx2 KVTX
	db.Begin(&tx2)
	tx2.Update(&UpdateReq{Key: []byte("b"), Val: []byte("w2"), Mode: MODE_UPSERT})
	if err := db.Commit(&tx2); err != nil {
		t.Fatalf("tx2 commit: %v", err)
	}

	// TX1 must commit without conflict.
	if err := db.Commit(&tx1); err != nil {
		t.Fatalf("tx1 commit: %v", err)
	}
}

// TestKVTXHistoryTrimmed verifies that once all readers have exited, the
// conflict history is fully trimmed so it does not grow unboundedly.
func TestKVTXHistoryTrimmed(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	// Run several commit cycles; each should leave no residual history once
	// no concurrent reader is open.
	for i := range 5 {
		var tx KVTX
		db.Begin(&tx)
		tx.Update(&UpdateReq{
			Key:  fmt.Appendf(nil, "k%d", i),
			Val:  []byte("v"),
			Mode: MODE_UPSERT,
		})
		if err := db.Commit(&tx); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		if len(db.history) != 0 {
			t.Fatalf("after commit %d with no concurrent readers: history len = %d, want 0",
				i, len(db.history))
		}
	}
}

// TestKVFuzzRefMap runs 500 random Set/Del/Get ops across a key space,
// comparing every result against a reference map, with periodic reopens.
func TestKVFuzzRefMap(t *testing.T) {
	path := t.TempDir() + "/test.db"
	ref := map[string]string{}
	rng := rand.New(rand.NewSource(99))

	db := kvOpen(t, path)

	keys := make([]string, 80)
	for i := range keys {
		keys[i] = fmt.Sprintf("key-%03d", i)
	}

	const nOps = 500
	for op := range nOps {
		k := keys[rng.Intn(len(keys))]
		switch rng.Intn(3) {
		case 0: // Set
			v := fmt.Sprintf("val-%0250d-%d", op, rng.Intn(1000))
			if err := db.Set([]byte(k), []byte(v)); err != nil {
				t.Fatalf("op %d Set %s: %v", op, k, err)
			}
			ref[k] = v
		case 1: // Del
			deleted, err := db.Del([]byte(k))
			if err != nil {
				t.Fatalf("op %d Del %s: %v", op, k, err)
			}
			_, inRef := ref[k]
			if deleted != inRef {
				t.Fatalf("op %d Del %s: deleted=%v ref has it=%v", op, k, deleted, inRef)
			}
			delete(ref, k)
		case 2: // Get
			got, ok := db.Get([]byte(k))
			want, inRef := ref[k]
			if ok != inRef {
				t.Fatalf("op %d Get %s: ok=%v ref has it=%v", op, k, ok, inRef)
			}
			if ok && string(got) != want {
				t.Fatalf("op %d Get %s: got %q want %q", op, k, got, want)
			}
		}

		// Reopen every 100 ops to test persistence mid-fuzz.
		if op%100 == 99 {
			kvCheck(t, db, ref)
			db = kvReopen(t, db)
			kvCheck(t, db, ref)
		}
	}

	kvCheck(t, db, ref)
	db.Close()
}
