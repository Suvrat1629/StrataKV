package kv

import (
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"stratakv/btree"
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

// kvCheck asserts the KV matches ref exactly.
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

func TestKVFreeListMaxSeqAfterReopen(t *testing.T) {
	path := t.TempDir() + "/test.db"

	db := kvOpen(t, path)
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

func TestKVFreeListReuse(t *testing.T) {
	path := t.TempDir() + "/test.db"
	db := kvOpen(t, path)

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

	if headAfterReinserts <= headAfterDels {
		t.Errorf("headSeq stuck at %d — no freelist pages consumed during re-inserts",
			headAfterDels)
	}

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

func TestKVTXReadYourWrites(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	for _, pair := range [][2]string{{"a", "v-a"}, {"c", "v-c"}, {"e", "v-e"}} {
		if err := db.Set([]byte(pair[0]), []byte(pair[1])); err != nil {
			t.Fatal(err)
		}
	}

	var tx KVTX
	db.Begin(&tx)

	req := &btree.UpdateReq{Key: []byte("a"), Val: []byte("new-a"), Mode: btree.MODE_UPDATE_ONLY}
	if !tx.Update(req) {
		t.Fatal("Update(a) returned false")
	}
	delReq := &btree.DeleteReq{Key: []byte("c")}
	if !tx.Del(delReq) {
		t.Fatal("Del(c) returned false")
	}
	tx.Update(&btree.UpdateReq{Key: []byte("b"), Val: []byte("v-b"), Mode: btree.MODE_UPSERT})
	tx.Update(&btree.UpdateReq{Key: []byte("d"), Val: []byte("v-d"), Mode: btree.MODE_UPSERT})

	if v, ok := tx.Get([]byte("a")); !ok || string(v) != "new-a" {
		t.Errorf("Get(a): got %q ok=%v, want new-a", v, ok)
	}
	if _, ok := tx.Get([]byte("c")); ok {
		t.Error("Get(c) should miss after Del")
	}
	if v, ok := tx.Get([]byte("b")); !ok || string(v) != "v-b" {
		t.Errorf("Get(b): got %q ok=%v, want v-b", v, ok)
	}

	iter := tx.Seek([]byte("a"), btree.CMP_GE)
	var keys []string
	for ; iter.Valid(); iter.Next() {
		k, _ := iter.Deref()
		keys = append(keys, string(k))
	}
	want := []string{"a", "b", "d", "e"}
	if len(keys) != len(want) {
		t.Fatalf("scan keys = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Errorf("scan[%d] = %q, want %q", i, keys[i], want[i])
		}
	}

	if err := db.Commit(&tx); err != nil {
		t.Fatal(err)
	}
	check := map[string]string{"a": "new-a", "b": "v-b", "d": "v-d", "e": "v-e"}
	kvCheck(t, db, check)
	if _, ok := db.Get([]byte("c")); ok {
		t.Error("c should be deleted after commit")
	}
}

func TestKVTXConflict(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	if err := db.Set([]byte("a"), []byte("v1")); err != nil {
		t.Fatal(err)
	}

	var tx1 KVTX
	db.Begin(&tx1)
	if _, ok := tx1.Get([]byte("a")); !ok {
		t.Fatal("tx1: Get(a) should find the key")
	}

	var tx2 KVTX
	db.Begin(&tx2)
	tx2.Update(&btree.UpdateReq{Key: []byte("a"), Val: []byte("v2"), Mode: btree.MODE_UPSERT})
	if err := db.Commit(&tx2); err != nil {
		t.Fatalf("tx2 commit: %v", err)
	}

	if err := db.Commit(&tx1); err == nil {
		t.Fatal("tx1 commit: expected serialization failure, got nil")
	}

	v, ok := db.Get([]byte("a"))
	if !ok || string(v) != "v2" {
		t.Fatalf("after conflict: Get(a) = %q %v, want v2 true", v, ok)
	}
}

func TestKVTXNoConflict(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	if err := db.Set([]byte("a"), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("b"), []byte("w1")); err != nil {
		t.Fatal(err)
	}

	var tx1 KVTX
	db.Begin(&tx1)
	if _, ok := tx1.Get([]byte("a")); !ok {
		t.Fatal("tx1: Get(a) should find the key")
	}

	var tx2 KVTX
	db.Begin(&tx2)
	tx2.Update(&btree.UpdateReq{Key: []byte("b"), Val: []byte("w2"), Mode: btree.MODE_UPSERT})
	if err := db.Commit(&tx2); err != nil {
		t.Fatalf("tx2 commit: %v", err)
	}

	if err := db.Commit(&tx1); err != nil {
		t.Fatalf("tx1 commit: %v", err)
	}
}

func TestKVTXHistoryTrimmed(t *testing.T) {
	db := kvOpen(t, t.TempDir()+"/test.db")
	defer db.Close()

	for i := range 5 {
		var tx KVTX
		db.Begin(&tx)
		tx.Update(&btree.UpdateReq{
			Key:  fmt.Appendf(nil, "k%d", i),
			Val:  []byte("v"),
			Mode: btree.MODE_UPSERT,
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

		if op%100 == 99 {
			kvCheck(t, db, ref)
			db = kvReopen(t, db)
			kvCheck(t, db, ref)
		}
	}

	kvCheck(t, db, ref)
	db.Close()
}

func TestKVOpenLocked(t *testing.T) {
	path := t.TempDir() + "/lock.db"
	db1 := kvOpen(t, path)

	db2 := &KV{Path: path}
	err := db2.Open()
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("second Open: got %v, want ErrLocked", err)
	}

	// closing the first handle releases the lock
	db1.Close()
	db3 := kvOpen(t, path)
	db3.Close()
}
