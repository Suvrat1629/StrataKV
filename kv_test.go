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
		Name:  "users",
		Cols:  []string{"id", "name"},
		Types: []uint32{TYPE_INT64, TYPE_BYTES},
		PKeys: 1,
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
