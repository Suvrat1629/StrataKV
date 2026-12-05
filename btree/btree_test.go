package btree

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
	"unsafe"
)

type C struct {
	tree  BTree
	ref   map[string]string // reference data
	pages map[uint64]BNode  // in-mem pages
}

func newC() *C {
	pages := map[uint64]BNode{}
	return &C{
		tree: BTree{
			get: func(ptr uint64) []byte {
				node, ok := pages[ptr]
				assert(ok)
				return node
			},
			new: func(node []byte) uint64 {
				assert(BNode(node).nbytes() <= BTREE_PAGE_SIZE)
				ptr := uint64(uintptr(unsafe.Pointer(&node[0])))
				assert(pages[ptr] == nil)
				pages[ptr] = node
				return ptr
			},
			del: func(ptr uint64) {
				assert(pages[ptr] != nil)
				delete(pages, ptr)
			},
		},
		ref:   map[string]string{},
		pages: pages,
	}
}

func (c *C) add(key, val string) {
	c.tree.Insert([]byte(key), []byte(val))
	c.ref[key] = val
}

func (c *C) del(key string) bool {
	delete(c.ref, key)
	return c.tree.Delete(&DeleteReq{Key: []byte(key)})
}

func (c *C) get(key string) (string, bool) {
	val, ok := c.tree.Get([]byte(key))
	return string(val), ok
}

func nodeVerify(t *testing.T, c *C, node BNode) {
	nkeys := node.nkeys()
	if nkeys < 1 {
		t.Fatalf("node has %d keys", nkeys)
	}
	if node.nbytes() > BTREE_PAGE_SIZE {
		t.Fatalf("node exceeds page size: %d", node.nbytes())
	}

	for i := uint16(1); i < nkeys; i++ {
		if bytes.Compare(node.getKey(i-1), node.getKey(i)) >= 0 {
			t.Fatalf("keys not sorted at idx %d", i)
		}
	}

	if node.btype() == BNODE_LEAF {
		return
	}

	for i := uint16(0); i < nkeys; i++ {
		kid := BNode(c.tree.get(node.getPtr(i)))
		if !bytes.Equal(kid.getKey(0), node.getKey(i)) {
			t.Fatalf("seperator key mismatch at idx %d", i)
		}
		nodeVerify(t, c, kid)
	}
}

func (c *C) verify(t *testing.T) {
	if c.tree.root == 0 {
		if len(c.ref) != 0 {
			t.Fatalf("empty tree but ref has %d keys", len(c.ref))
		}
		return
	}
	nodeVerify(t, c, BNode(c.tree.get(c.tree.root)))
}

func (c *C) verifyGet(t *testing.T) {
	for k, want := range c.ref {
		got, ok := c.get(k)
		if !ok {
			t.Fatalf("Get(%q): not found, expected %q", k, want)
		}
		if got != want {
			t.Fatalf("Get(%q): got %q, want %q", k, got, want)
		}
	}
}

func nodeDump(c *C, node BNode, out map[string]string) {
	nkeys := node.nkeys()
	if node.btype() == BNODE_LEAF {
		for i := uint16(0); i < nkeys; i++ {
			key := node.getKey(i)
			if len(key) == 0 {
				continue
			}
			out[string(key)] = string(node.getVal(i))
		}
		return
	}
	for i := uint16(0); i < nkeys; i++ {
		nodeDump(c, BNode(c.tree.get(node.getPtr(i))), out)
	}
}

func (c *C) verifyData(t *testing.T) {
	got := map[string]string{}
	if c.tree.root != 0 {
		nodeDump(c, BNode(c.tree.get(c.tree.root)), got)
	}
	if len(got) != len(c.ref) {
		t.Fatalf("count mismatch: tree=%d ref=%d", len(got), len(c.ref))
	}
	for k, v := range c.ref {
		if got[k] != v {
			t.Fatalf("value mismatch for %q: tree=%q ref=%q", k, got[k], v)
		}
	}
}

func TestBasicInsertUpdate(t *testing.T) {
	c := newC()
	c.add("k1", "v1")
	c.add("k2", "v2")
	c.add("k3", "v3")
	c.verify(t)
	c.verifyData(t)

	c.add("k2", "v2-updated") // leafUpdate path
	c.verify(t)
	c.verifyData(t)
}

func TestManyInsertsForceSplit(t *testing.T) {
	c := newC()
	for i := 0; i < 200; i++ {
		key := fmt.Sprintf("key-%04d", i)
		val := fmt.Sprintf("value-%0500d", i) // fat values force splits
		c.add(key, val)
		c.verify(t)
	}
	c.verifyData(t)
}

func TestDeleteAll(t *testing.T) {
	c := newC()
	keys := []string{}
	for i := 0; i < 200; i++ {
		k := fmt.Sprintf("key-%04d", i)
		keys = append(keys, k)
		c.add(k, fmt.Sprintf("value-%0500d", i))
	}
	c.verify(t)

	rng := rand.New(rand.NewSource(1)) // deterministic shuffle
	rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

	for _, k := range keys {
		if !c.del(k) {
			t.Fatalf("delete reported missing key %q", k)
		}
		c.verify(t)
		c.verifyData(t)
	}
}

func TestDeleteMissing(t *testing.T) {
	c := newC()
	c.add("a", "1")
	if c.del("nonexistent") {
		t.Fatal("deleting a missing key should return false")
	}
	c.verify(t)
}

func TestGet(t *testing.T) {
	c := newC()

	if _, ok := c.get("anything"); ok {
		t.Fatalf("Get on empty tree should miss")
	}

	for i := 0; i < 200; i++ {
		c.add(fmt.Sprintf("key-%04d", i), fmt.Sprintf("value-%0500d", i))
	}
	c.verify(t)
	c.verifyGet(t)

	for _, miss := range []string{"", "key", "key-0000-x", "zzzz", "key-9999"} {
		if _, ok := c.get(miss); ok {
			t.Fatalf("Get(%q) should miss but hit", miss)
		}
	}

	c.add("key-0100", "updated-value")
	if got, _ := c.get("key-0100"); got != "updated-value" {
		t.Fatalf("after update Get got %q", got)
	}

	c.del("key-0100")
	if _, ok := c.get("key-0100"); ok {
		t.Fatalf("Get after delete should miss")
	}
	c.verifyGet(t)
}

func TestSplitThreeWay(t *testing.T) {
	c := newC()
	c.add("b", string(bytes.Repeat([]byte("x"), 1500)))
	c.add("d", string(bytes.Repeat([]byte("x"), 2500)))
	c.add("c", string(bytes.Repeat([]byte("x"), 3000)))
	c.verify(t)
	c.verifyGet(t)
	c.verifyData(t)
}

func TestNodeSplit3ProducesThree(t *testing.T) {
	sizes := []int{1500, 3000, 2500}
	old := BNode(make([]byte, 2*BTREE_PAGE_SIZE))
	old.setHeader(BNODE_LEAF, uint16(len(sizes)))
	for i, n := range sizes {
		nodeAppendKV(old, uint16(i), 0, []byte{byte('a' + i)}, bytes.Repeat([]byte("x"), n))
	}
	if old.nbytes() <= BTREE_PAGE_SIZE || old.nbytes() > 2*BTREE_PAGE_SIZE {
		t.Fatalf("setup size %d not between one and two pages", old.nbytes())
	}
	n, parts := nodeSplit3(old)
	if n != 3 {
		t.Fatalf("got %d nodes, want 3", n)
	}
	total := uint16(0)
	for i := uint16(0); i < n; i++ {
		if parts[i].nbytes() > BTREE_PAGE_SIZE {
			t.Fatalf("part %d is %d bytes", i, parts[i].nbytes())
		}
		total += parts[i].nkeys()
	}
	if total != uint16(len(sizes)) {
		t.Fatalf("keys lost: %d of %d", total, len(sizes))
	}
}

func TestNodeSplit3TwoWay(t *testing.T) {
	old := BNode(make([]byte, 2*BTREE_PAGE_SIZE))
	old.setHeader(BNODE_LEAF, 5)
	for i := 0; i < 5; i++ {
		nodeAppendKV(old, uint16(i), 0, []byte{byte('a' + i)}, bytes.Repeat([]byte("x"), 900))
	}
	n, parts := nodeSplit3(old)
	if n != 2 {
		t.Fatalf("got %d nodes, want 2", n)
	}
	if parts[0].nkeys()+parts[1].nkeys() != 5 {
		t.Fatalf("keys lost")
	}
	for i := 0; i < 2; i++ {
		if parts[i].nbytes() > BTREE_PAGE_SIZE {
			t.Fatalf("part %d is %d bytes", i, parts[i].nbytes())
		}
	}
}

func TestLargeEntriesAllOrders(t *testing.T) {
	sizes := []int{1, 700, 1500, 2500, 3000}
	var perm func(a []int, k int, fn func([]int))
	perm = func(a []int, k int, fn func([]int)) {
		if k == len(a) {
			fn(a)
			return
		}
		for i := k; i < len(a); i++ {
			a[k], a[i] = a[i], a[k]
			perm(a, k+1, fn)
			a[k], a[i] = a[i], a[k]
		}
	}
	perm(append([]int(nil), sizes...), 0, func(order []int) {
		c := newC()
		for i, n := range order {
			c.add(fmt.Sprintf("k%d", i), string(bytes.Repeat([]byte("v"), n)))
			c.verify(t)
		}
		c.verifyGet(t)
		c.verifyData(t)
	})
}

func TestRandomLargeValuesAgainstMap(t *testing.T) {
	for seed := int64(0); seed < 20; seed++ {
		rng := rand.New(rand.NewSource(seed))
		c := newC()
		for i := 0; i < 600; i++ {
			key := fmt.Sprintf("k%03d", rng.Intn(150))
			switch rng.Intn(4) {
			case 0:
				c.del(key)
			default:
				var n int
				switch rng.Intn(3) {
				case 0:
					n = rng.Intn(50)
				case 1:
					n = rng.Intn(1500)
				default:
					n = 1500 + rng.Intn(BTREE_MAX_VALUE_SIZE-1500+1)
				}
				c.add(key, string(bytes.Repeat([]byte{byte('a' + rng.Intn(26))}, n)))
			}
			c.verify(t)
		}
		c.verifyGet(t)
		c.verifyData(t)
		for k := range c.ref {
			c.del(k)
		}
		c.verify(t)
		c.verifyData(t)
	}
}

func TestMaxSizeEntries(t *testing.T) {
	c := newC()
	for i := 0; i < 60; i++ {
		key := fmt.Sprintf("%0*d", BTREE_MAX_KEY_SIZE, rand.Intn(1000))
		c.add(key, string(bytes.Repeat([]byte("z"), BTREE_MAX_VALUE_SIZE)))
		c.verify(t)
	}
	c.verifyGet(t)
	c.verifyData(t)
}
