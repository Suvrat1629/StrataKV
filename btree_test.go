package stratakv

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
	"unsafe"
)

type C struct {
	tree BTree
	ref  map[string]string // reference data
	pages map[uint64]BNode // in-mem pages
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
				assert(BNode(node).nbytes()<=BTREE_PAGE_SIZE)
				ptr := uint64(uintptr(unsafe.Pointer(&node[0])))
				assert(pages[ptr]==nil)
				pages[ptr]=node
				return ptr
			},
			del: func(ptr uint64) {
				assert(pages[ptr] != nil)
				delete(pages, ptr)
			},
		},
		ref: map[string]string{},
		pages: pages,
	}
}

func (c *C) add(key, val string) {
	c.tree.Insert([]byte(key), []byte(val))
	c.ref[key] = val
}

func (c *C) del(key string) bool{
	delete(c.ref, key)
	return c.tree.Delete([]byte(key))
}

func nodeVerify(t *testing.T, c *C, node BNode) {
	nkeys := node.nkeys()
	if nkeys<1{
		t.Fatalf("node has %d keys", nkeys)
	}
	if node.nbytes() > BTREE_PAGE_SIZE {
		t.Fatalf("node exceeds page size: %d", node.nbytes())
	}

	for i := uint16(1); i<nkeys; i++{
		if bytes.Compare(node.getKey(i-1), node.getKey(i))>=0 {
			t.Fatalf("keys not sorted at idx %d", i)
		}
	}

	if node.btype() == BNODE_LEAF {
		return
	}

	for i:= uint16(0); i<nkeys; i++ {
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

func nodeDump(c *C, node BNode, out map[string]string) {
	nkeys := node.nkeys()
	if node.btype() == BNODE_LEAF {
		for i:= uint16(0); i<nkeys;i++{
			key := node.getKey(i)
			if len(key) == 0 {
				continue
			}
			out[string(key)] = string(node.getVal(i))
		}
		return
	}
	for i:=uint16(0);i<nkeys;i++{
		nodeDump(c, BNode(c.tree.get(node.getPtr(i))), out)
	}
}

func (c *C) verifyData(t *testing.T) {
	got := map[string]string{}
	if c.tree.root != 0 {
		nodeDump(c, BNode(c.tree.get(c.tree.root)), got)
	}
	if len(got) != len(c.ref){
		t.Fatalf("count mismatch: tree=%d ref=%d", len(got), len(c.ref))
	}
	for k,v := range c.ref {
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