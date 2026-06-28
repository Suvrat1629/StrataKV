package stratakv

import "bytes"

// CombinedIter merges KVTX.pending (top) and KVTX.snapshot (bot).
// pending takes priority on equal keys; FLAG_DELETED entries are skipped.
// dir must be +1 for ascending scans (caller advances with Next) or -1 for descending (Prev).
type CombinedIter struct {
	top *BIter
	bot *BIter
	dir int
}

func (ci *CombinedIter) topKey() []byte {
	if ci.top.Valid() {
		k, _ := ci.top.Deref()
		return k
	}
	return nil
}

func (ci *CombinedIter) botKey() []byte {
	if ci.bot.Valid() {
		k, _ := ci.bot.Deref()
		return k
	}
	return nil
}

// topWins returns true if top's current key should take precedence.
// Ties always go to top (pending overrides snapshot).
func (ci *CombinedIter) topWins() bool {
	tk, bk := ci.topKey(), ci.botKey()
	if tk == nil {
		return false
	}
	if bk == nil {
		return true
	}
	c := bytes.Compare(tk, bk)
	return (ci.dir > 0 && c <= 0) || (ci.dir < 0 && c >= 0)
}

func (ci *CombinedIter) advanceTop() {
	if ci.dir > 0 {
		ci.top.Next()
	} else {
		ci.top.Prev()
	}
}

func (ci *CombinedIter) advanceBot() {
	if ci.dir > 0 {
		ci.bot.Next()
	} else {
		ci.bot.Prev()
	}
}

// skipDeleted advances past any FLAG_DELETED entries at the current merged position.
func (ci *CombinedIter) skipDeleted() {
	for ci.topWins() {
		_, tv := ci.top.Deref()
		if tv[0] != FLAG_DELETED {
			return
		}
		tk, bk := ci.topKey(), ci.botKey()
		ci.advanceTop()
		if bk != nil && bytes.Equal(tk, bk) {
			ci.advanceBot()
		}
	}
}

func (ci *CombinedIter) Valid() bool {
	return ci.top.Valid() || ci.bot.Valid()
}

func (ci *CombinedIter) Deref() ([]byte, []byte) {
	if ci.topWins() {
		k, v := ci.top.Deref()
		return k, v[1:] // strip FLAG_UPDATED prefix
	}
	return ci.bot.Deref()
}

func (ci *CombinedIter) Next() {
	tk, bk := ci.topKey(), ci.botKey()
	if ci.topWins() {
		ci.top.Next()
		if bk != nil && bytes.Equal(tk, bk) {
			ci.bot.Next()
		}
	} else {
		ci.bot.Next()
	}
	ci.skipDeleted()
}

func (ci *CombinedIter) Prev() {
	tk, bk := ci.topKey(), ci.botKey()
	if ci.topWins() {
		ci.top.Prev()
		if bk != nil && bytes.Equal(tk, bk) {
			ci.bot.Prev()
		}
	} else {
		ci.bot.Prev()
	}
	ci.skipDeleted()
}

// CMP constants for range scans
const (
	CMP_GE = +3 // >=
	CMP_GT = +2 // >
	CMP_LT = -2 // <
	CMP_LE = -3 // <=
)

type BIter struct {
	tree *BTree
	path []BNode  // from root down to leaf
	pos  []uint16 // index into each level's node
}

// --- BTree seek ---

// SeekLE positions the iterator at the largest key <= the given key.
func (tree *BTree) SeekLE(key []byte) *BIter {
	iter := &BIter{tree: tree}
	for ptr := tree.root; ptr != 0; {
		node := BNode(tree.get(ptr))
		idx := nodeLookupLE(node, key)
		iter.path = append(iter.path, node)
		iter.pos = append(iter.pos, idx)
		if node.btype() == BNODE_NODE {
			ptr = node.getPtr(idx)
		} else {
			break
		}
	}
	return iter
}

// Seek positions the iterator according to the comparison operator.
// For CMP_GE/CMP_GT it lands on the first key satisfying the condition;
// for CMP_LT/CMP_LE it lands on the last key satisfying it.
func (tree *BTree) Seek(key []byte, cmp int) *BIter {
	iter := tree.SeekLE(key)
	if cmp != CMP_LE && iter.Valid() {
		cur, _ := iter.Deref()
		if !cmpOK(cur, cmp, key) {
			if cmp > 0 {
				iter.Next()
			} else {
				iter.Prev()
			}
		}
	}
	return iter
}

func cmpOK(key []byte, cmp int, ref []byte) bool {
	r := bytes.Compare(key, ref)
	switch cmp {
	case CMP_GE:
		return r >= 0
	case CMP_GT:
		return r > 0
	case CMP_LT:
		return r < 0
	case CMP_LE:
		return r <= 0
	default:
		panic("bad cmp")
	}
}

// --- Iterator movement ---

func (iter *BIter) Next() {
	iterNext(iter, len(iter.path)-1)
}

func (iter *BIter) Prev() {
	iterPrev(iter, len(iter.path)-1)
}

// iterNext advances the iterator at the given level. Returns false when the
// tree is exhausted, in which case the caller must not update the child path.
func iterNext(iter *BIter, level int) bool {
	if iter.pos[level]+1 < iter.path[level].nkeys() {
		iter.pos[level]++
	} else if level > 0 {
		if !iterNext(iter, level-1) {
			return false // propagate: don't overwrite the past-end marker
		}
	} else {
		iter.pos[len(iter.pos)-1]++ // mark past-last so Valid() returns false
		return false
	}
	if level+1 < len(iter.pos) {
		node := iter.path[level]
		kid := BNode(iter.tree.get(node.getPtr(iter.pos[level])))
		iter.path[level+1] = kid
		iter.pos[level+1] = 0
	}
	return true
}

// iterPrev retreats the iterator at the given level. Returns false when
// already at the beginning, in which case the caller must not update the child path.
func iterPrev(iter *BIter, level int) bool {
	if iter.pos[level] > 0 {
		iter.pos[level]--
	} else if level > 0 {
		if !iterPrev(iter, level-1) {
			return false // propagate: we're at the very beginning
		}
	} else {
		return false // already at the start, nothing to do
	}
	if level+1 < len(iter.pos) {
		node := iter.path[level]
		kid := BNode(iter.tree.get(node.getPtr(iter.pos[level])))
		iter.path[level+1] = kid
		iter.pos[level+1] = kid.nkeys() - 1
	}
	return true
}

// --- Iterator state ---

func (iter *BIter) Valid() bool {
	if len(iter.path) == 0 {
		return false
	}
	last := len(iter.path) - 1
	return iter.pos[last] < iter.path[last].nkeys()
}

func (iter *BIter) Deref() ([]byte, []byte) {
	assert(iter.Valid())
	last := len(iter.path) - 1
	node := iter.path[last]
	pos := iter.pos[last]
	return node.getKey(pos), node.getVal(pos)
}
