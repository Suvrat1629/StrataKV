package kv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"sync"
	"syscall"

	"stratakv/btree"
)

// DB_SIG encodes the on-disk format version.
const DB_SIG = "StrataKV00000007"

type KV struct {
	Path string // file name
	fd   int
	tree btree.BTree
	free FreeList
	mmap struct {
		total  int      // mmap size can be larger than the file size
		chunks [][]byte // multiple mmaps, can be non-contiguous
	}
	page struct {
		flushed uint64 // database size in number of pages
		nappend uint64 // number of pages to be appended
		updates map[uint64][]byte
	}
	failed  bool
	version uint64     // monotonic commit counter; persisted in the meta page
	mutex   sync.Mutex // serializes Begin, Commit, and Abort
	ongoing []uint64
	history []CommittedTX // recent committed writes; used to detect conflicts
}

const (
	FLAG_DELETED = byte(1)
	FLAG_UPDATED = byte(2)
)

// KeyRange represents an inclusive [start, stop] key interval.
type KeyRange struct {
	start []byte
	stop  []byte
}

// CommittedTX records the keys written by a committed transaction.
type CommittedTX struct {
	version uint64
	writes  []KeyRange
}

type KVTX struct {
	db       *KV
	meta     []byte // for rollback
	version  uint64 // KV.version at Begin time; used to track this reader in KV.ongoing
	snapshot btree.BTree // read-only snapshot of the DB at TX start
	pending  btree.BTree // in-memory tree; values are prefixed by FLAG_DELETED or FLAG_UPDATED
	reads    []KeyRange
}

type FreeList struct {
	// callbacks for managing on-disk pages
	get      func(uint64) []byte // read a page
	new      func([]byte) uint64 // append a new page
	set      func(uint64) []byte // update an existing page
	headPage uint64              // list head node
	headSeq  uint64              // monotonic sequence number to idx into the list head
	tailPage uint64
	tailSeq  uint64
	// in-mem states
	maxSeq uint64 // saved `tailSeq` to prevent consuming newly added items
	maxVer uint64 // oldest ongoing reader version; pages freed at > maxVer are off-limits
	curVer uint64 // version being committed; stamped on every freed page
}

func seq2idx(seq uint64) int {
	return int(seq % FREE_LIST_CAP)
}

func (fl *FreeList) SetMaxSeq() {
	fl.maxSeq = fl.tailSeq
}

func flPop(fl *FreeList) (ptr, head uint64) {
	if fl.headSeq == fl.maxSeq {
		return 0, 0
	}
	node := LNode(fl.get(fl.headPage))
	idx := seq2idx(fl.headSeq)
	if node.getVersion(idx) > fl.maxVer {
		return 0, 0 // page still visible to some ongoing reader
	}
	ptr = node.getPtr(idx)
	fl.headSeq++
	if seq2idx(fl.headSeq) == 0 {
		head, fl.headPage = fl.headPage, node.getNext()
		assert(fl.headPage != 0)
	}
	return
}

func (fl *FreeList) PopHead() uint64 {
	ptr, head := flPop(fl)
	if head != 0 {
		fl.PushTail(head)
	}
	return ptr
}

func (fl *FreeList) PushTail(ptr uint64) {
	idx := seq2idx(fl.tailSeq)
	node := LNode(fl.set(fl.tailPage))
	node.setPtr(idx, ptr)
	node.setVersion(idx, fl.curVer)
	fl.tailSeq++
	if seq2idx(fl.tailSeq) == 0 {
		next, head := flPop(fl)
		if next == 0 {
			next = fl.new(make([]byte, btree.BTREE_PAGE_SIZE))
		}
		LNode(fl.set(fl.tailPage)).setNext(next)
		fl.tailPage = next
		if head != 0 {
			node := LNode(fl.set(fl.tailPage))
			node.setPtr(0, head)
			node.setVersion(0, fl.curVer)
			fl.tailSeq++
		}
	}
}

// --- File operations ---

func createFileSync(file string) (int, error) {
	// obtain the directory fd
	flags := os.O_RDONLY | syscall.O_DIRECTORY
	dirfd, err := syscall.Open(path.Dir(file), flags, 0o644)
	if err != nil {
		return -1, fmt.Errorf("open directory: %w", err)
	}
	defer syscall.Close(dirfd)

	// open or create the file
	flags = os.O_RDWR | os.O_CREATE
	fd, err := syscall.Openat(dirfd, path.Base(file), flags, 0o644)
	if err != nil {
		return -1, fmt.Errorf("open file: %w", err)
	}

	// fsync the directory
	if err = syscall.Fsync(dirfd); err != nil {
		_ = syscall.Close(fd)
		return -1, fmt.Errorf("fsync directory: %w", err)
	}
	return fd, nil
}

// --- Memory mapping ---

func extendMmap(db *KV, size int) error {
	if size <= db.mmap.total {
		return nil
	}

	alloc := max(db.mmap.total, 64<<20) // double the current address space
	for db.mmap.total+alloc < size {
		alloc *= 2
	}
	chunk, err := syscall.Mmap(
		db.fd, int64(db.mmap.total), alloc,
		syscall.PROT_READ, syscall.MAP_SHARED, // read-only
	)
	if err != nil {
		return fmt.Errorf("mmap: %w", err)
	}
	db.mmap.total += alloc
	db.mmap.chunks = append(db.mmap.chunks, chunk)
	return nil
}

func (db *KV) pageAlloc(node []byte) uint64 {
	if ptr := db.free.PopHead(); ptr != 0 { //check the free list
		db.page.updates[ptr] = node
		return ptr
	}
	return db.pageAppend(node)
}

func (db *KV) pageWrite(ptr uint64) []byte {
	if node, ok := db.page.updates[ptr]; ok {
		return node
	}
	node := make([]byte, btree.BTREE_PAGE_SIZE)
	copy(node, db.pageReadFile(ptr))
	db.page.updates[ptr] = node
	return node
}

func (db *KV) pageRead(ptr uint64) []byte {
	if node, ok := db.page.updates[ptr]; ok {
		return node
	}
	return db.pageReadFile(ptr)
}

// mmapRead reads a page from a captured chunks slice.
func mmapRead(ptr uint64, chunks [][]byte) []byte {
	start := uint64(0)
	for _, chunk := range chunks {
		end := start + uint64(len(chunk))/btree.BTREE_PAGE_SIZE
		if ptr < end {
			offset := btree.BTREE_PAGE_SIZE * (ptr - start)
			return chunk[offset : offset+btree.BTREE_PAGE_SIZE]
		}
		start = end
	}
	panic("bad ptr")
}

func (db *KV) pageReadFile(ptr uint64) []byte {
	return mmapRead(ptr, db.mmap.chunks)
}

func (db *KV) pageAppend(node []byte) uint64 {
	ptr := db.page.flushed + db.page.nappend
	db.page.nappend++
	db.page.updates[ptr] = node
	return ptr
}

func writePages(db *KV) error {
	size := (int(db.page.flushed) + int(db.page.nappend)) * btree.BTREE_PAGE_SIZE
	if err := extendMmap(db, size); err != nil {
		return err
	}
	for ptr, node := range db.page.updates {
		offset := int64(ptr) * btree.BTREE_PAGE_SIZE
		if _, err := syscall.Pwrite(db.fd, node, offset); err != nil {
			return err
		}
	}
	db.page.flushed += db.page.nappend
	db.page.nappend = 0
	db.page.updates = map[uint64][]byte{}
	return nil
}

// --- Meta page ---

// | sig | root_ptr | page_used | head_page | head_seq | tail_page | tail_seq | version |
// | 16B |    8B    |    8B     |    8B     |    8B    |    8B     |    8B    |   8B    |
func saveMeta(db *KV) []byte {
	var data [72]byte
	copy(data[:16], []byte(DB_SIG))
	binary.LittleEndian.PutUint64(data[16:], db.tree.Root())
	binary.LittleEndian.PutUint64(data[24:], db.page.flushed)
	binary.LittleEndian.PutUint64(data[32:], db.free.headPage)
	binary.LittleEndian.PutUint64(data[40:], db.free.headSeq)
	binary.LittleEndian.PutUint64(data[48:], db.free.tailPage)
	binary.LittleEndian.PutUint64(data[56:], db.free.tailSeq)
	binary.LittleEndian.PutUint64(data[64:], db.version)
	return data[:]
}

func loadMeta(db *KV, data []byte) {
	db.tree.SetRoot(binary.LittleEndian.Uint64(data[16:24]))
	db.page.flushed = binary.LittleEndian.Uint64(data[24:32])
	db.free.headPage = binary.LittleEndian.Uint64(data[32:40])
	db.free.headSeq = binary.LittleEndian.Uint64(data[40:48])
	db.free.tailPage = binary.LittleEndian.Uint64(data[48:56])
	db.free.tailSeq = binary.LittleEndian.Uint64(data[56:64])
	db.version = binary.LittleEndian.Uint64(data[64:72])
}

func readRoot(db *KV, fileSize int64) error {
	if fileSize == 0 {
		db.page.flushed = 2 // meta page and free list node
		db.free.headPage = 1
		db.free.tailPage = 1
		db.page.updates[1] = make([]byte, btree.BTREE_PAGE_SIZE) // written on first commit
		return nil
	}

	data := db.mmap.chunks[0]

	// verify signature before loading any metadata
	if !bytes.Equal([]byte(DB_SIG), data[:16]) {
		return fmt.Errorf("bad signature: not a stratakv file")
	}

	loadMeta(db, data)

	maxpages := uint64(fileSize / btree.BTREE_PAGE_SIZE)
	bad := db.page.flushed < 1 ||
		db.page.flushed > maxpages ||
		db.tree.Root() >= db.page.flushed ||
		db.free.headPage == 0 ||
		db.free.headPage >= db.page.flushed ||
		db.free.tailPage == 0 ||
		db.free.tailPage >= db.page.flushed
	if bad {
		return fmt.Errorf("bad meta page")
	}

	return nil
}

func updateRoot(db *KV) error {
	if _, err := syscall.Pwrite(db.fd, saveMeta(db), 0); err != nil {
		return fmt.Errorf("write meta page: %w", err)
	}
	return nil
}

// --- Update pipeline ---

func updateFile(db *KV) error {
	// write new nodes
	if err := writePages(db); err != nil {
		return err
	}

	// fsync to enforce the order between 1 and 3
	if err := syscall.Fsync(db.fd); err != nil {
		return err
	}

	// update the root pointer atomically
	if err := updateRoot(db); err != nil {
		return err
	}

	// fsync to make everything persistent
	if err := syscall.Fsync(db.fd); err != nil {
		return err
	}

	db.free.SetMaxSeq()
	return nil
}

func updateOrRevert(db *KV, meta []byte) error {
	if db.failed {
		if _, err := syscall.Pwrite(db.fd, meta, 0); err != nil {
			return fmt.Errorf("rewrites meta: %w", err)
		}
		if err := syscall.Fsync(db.fd); err != nil {
			return fmt.Errorf("fsync meta: %w", err)
		}
		db.failed = false
	}
	// 2-phase update: attempt, then revert on failure
	err := updateFile(db)
	if err != nil {
		loadMeta(db, meta)
		db.page.nappend = 0
		db.page.updates = map[uint64][]byte{}
		db.failed = true
	}
	return err
}

// --- Public KV API ---

// ErrLocked is returned by Open when another process already has the file open.
var ErrLocked = errors.New("database is in use by another process")

func (db *KV) Open() error {
	fd, err := createFileSync(db.Path)
	if err != nil {
		return err
	}
	// One process per file: each process keeps its own copy of the meta page
	// and free list, so a second writer would overwrite the first one's pages.
	// The lock is released when fd is closed, including on a crash.
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		if err == syscall.EWOULDBLOCK {
			return fmt.Errorf("KV.Open: %w", ErrLocked)
		}
		return fmt.Errorf("KV.Open: flock: %w", err)
	}
	db.fd = fd

	// B+Tree callbacks
	db.tree = btree.NewBTree(db.pageRead, db.pageAlloc, db.free.PushTail)

	// Freelist callbacks
	db.free.get = db.pageRead
	db.free.new = db.pageAppend
	db.free.set = db.pageWrite

	db.page.updates = map[uint64][]byte{}

	fi, err := os.Stat(db.Path)
	if err != nil {
		goto fail
	}

	if err = extendMmap(db, int(fi.Size())); err != nil {
		goto fail
	}

	if err = readRoot(db, fi.Size()); err != nil {
		goto fail
	}

	db.free.SetMaxSeq()
	// No ongoing readers at open time; all previously freed pages are safe to reuse.
	db.free.maxVer = db.version
	db.free.curVer = db.version
	return nil

fail:
	db.Close()
	return fmt.Errorf("KV.Open: %w", err)
}

func (db *KV) Close() {
	for _, chunk := range db.mmap.chunks {
		_ = syscall.Munmap(chunk)
	}
	db.mmap.chunks = nil
	if db.fd > 0 {
		_ = syscall.Close(db.fd)
	}
}

func (db *KV) Get(key []byte) ([]byte, bool) {
	return db.tree.Get(key)
}

func (db *KV) Set(key, val []byte) error {
	meta := saveMeta(db)
	db.prepareCommit(nil)
	db.tree.Insert(key, val)
	return updateOrRevert(db, meta)
}

func (db *KV) Update(req *btree.UpdateReq) (bool, error) {
	meta := saveMeta(db)
	if !db.tree.Update(req) {
		return false, nil
	}
	db.prepareCommit(nil)
	err := updateOrRevert(db, meta)
	return req.Updated, err
}

func (db *KV) Del(key []byte) (bool, error) {
	meta := saveMeta(db)
	req := &btree.DeleteReq{Key: key}
	deleted := db.tree.Delete(req)
	if deleted {
		db.prepareCommit(nil)
	}
	return deleted, updateOrRevert(db, meta)
}

// node format:
// | next | pointer + version | unused |
// |  8B  |   n*(8B + 8B)    |  ....  |
type LNode []byte

const FREE_LIST_HEADER = 8
const FREE_LIST_CAP = (btree.BTREE_PAGE_SIZE - FREE_LIST_HEADER) / 16

func (node LNode) getNext() uint64 {
	return binary.LittleEndian.Uint64(node[0:8])
}

func (node LNode) setNext(next uint64) {
	binary.LittleEndian.PutUint64(node[0:8], next)
}

func (node LNode) getPtr(idx int) uint64 {
	pos := FREE_LIST_HEADER + 16*idx
	return binary.LittleEndian.Uint64(node[pos:])
}

func (node LNode) setPtr(idx int, ptr uint64) {
	pos := FREE_LIST_HEADER + 16*idx
	binary.LittleEndian.PutUint64(node[pos:], ptr)
}

func (node LNode) getVersion(idx int) uint64 {
	pos := FREE_LIST_HEADER + 16*idx + 8
	return binary.LittleEndian.Uint64(node[pos:])
}

func (node LNode) setVersion(idx int, ver uint64) {
	pos := FREE_LIST_HEADER + 16*idx + 8
	binary.LittleEndian.PutUint64(node[pos:], ver)
}

// --- Conflict detection ---

func rangesOverlap(a, b []KeyRange) bool {
	for _, ar := range a {
		for _, br := range b {
			if bytes.Compare(ar.start, br.stop) <= 0 && bytes.Compare(br.start, ar.stop) <= 0 {
				return true
			}
		}
	}
	return false
}

func detectConflicts(kv *KV, tx *KVTX) bool {
	for i := len(kv.history) - 1; i >= 0; i-- {
		if kv.history[i].version <= tx.version {
			break // history is ordered; nothing older can conflict
		}
		if rangesOverlap(tx.reads, kv.history[i].writes) {
			return true
		}
	}
	return false
}

// trimHistory drops entries that no active reader can ever conflict against.
func trimHistory(kv *KV) {
	oldest := minVersion(kv.ongoing, kv.version)
	i := 0
	for i < len(kv.history) && kv.history[i].version <= oldest {
		i++
	}
	kv.history = append([]CommittedTX(nil), kv.history[i:]...)
}

// --- Version helpers ---

func removeVersion(s []uint64, ver uint64) []uint64 {
	for i, v := range s {
		if v == ver {
			out := make([]uint64, len(s)-1)
			copy(out, s[:i])
			copy(out[i:], s[i+1:])
			return out
		}
	}
	return s
}

func minVersion(s []uint64, fallback uint64) uint64 {
	if len(s) == 0 {
		return fallback
	}
	m := s[0]
	for _, v := range s[1:] {
		if v < m {
			m = v
		}
	}
	return m
}

func (kv *KV) prepareCommit(tx *KVTX) {
	if tx != nil {
		kv.ongoing = removeVersion(kv.ongoing, tx.version)
	}
	kv.free.maxVer = minVersion(kv.ongoing, kv.version)
	kv.version++
	kv.free.curVer = kv.version
}

// --- Transaction API ---

func (kv *KV) Begin(tx *KVTX) {
	kv.mutex.Lock()
	defer kv.mutex.Unlock()

	tx.db = kv
	tx.meta = saveMeta(kv)
	tx.version = kv.version
	kv.ongoing = append(kv.ongoing, tx.version)

	// read-only snapshot: root pointer plus a local copy of the chunks slice.
	chunks := kv.mmap.chunks
	tx.snapshot = kv.tree.Snapshot(func(ptr uint64) []byte { return mmapRead(ptr, chunks) })

	// in-memory tree for captured updates; GC reclaims nodes on TX discard
	pages := [][]byte(nil)
	tx.pending = btree.NewBTree(
		func(ptr uint64) []byte { return pages[ptr-1] },
		func(node []byte) uint64 {
			pages = append(pages, node)
			return uint64(len(pages))
		},
		func(uint64) {},
	)
}

// abort is the unlocked core of Abort.
func (kv *KV) abort(tx *KVTX) {
	kv.ongoing = removeVersion(kv.ongoing, tx.version)
	kv.free.maxVer = minVersion(kv.ongoing, kv.version)
	trimHistory(kv)
}

// Commit replays pending changes into the on-disk tree, then flushes.
func (kv *KV) Commit(tx *KVTX) error {
	kv.mutex.Lock()
	defer kv.mutex.Unlock()

	if detectConflicts(kv, tx) {
		kv.abort(tx)
		return fmt.Errorf("serialization failure")
	}
	kv.prepareCommit(tx)

	var writes []KeyRange
	iter := tx.pending.Seek([]byte{}, btree.CMP_GT) // CMP_GT skips the guard entry
	for iter.Valid() {
		key, val := iter.Deref()
		k := append([]byte(nil), key...)
		writes = append(writes, KeyRange{k, k})
		switch val[0] {
		case FLAG_UPDATED:
			kv.tree.Insert(key, val[1:])
		case FLAG_DELETED:
			kv.tree.Delete(&btree.DeleteReq{Key: key})
		}
		iter.Next()
	}
	if len(writes) > 0 {
		kv.history = append(kv.history, CommittedTX{kv.version, writes})
	}
	trimHistory(kv)
	return updateOrRevert(tx.db, tx.meta)
}

// Abort removes the transaction from the ongoing set.
func (kv *KV) Abort(tx *KVTX) {
	kv.mutex.Lock()
	defer kv.mutex.Unlock()
	kv.abort(tx)
}

// Get checks pending first (honouring deleted flags), then falls back to snapshot.
func (tx *KVTX) Get(key []byte) ([]byte, bool) {
	tx.reads = append(tx.reads, KeyRange{key, key}) // record dependency for conflict detection
	if val, ok := tx.pending.Get(key); ok {
		if val[0] == FLAG_DELETED {
			return nil, false
		}
		return val[1:], true
	}
	return tx.snapshot.Get(key)
}

// Update writes the change into pending after validating mode constraints.
func (tx *KVTX) Update(req *btree.UpdateReq) bool {
	curVal, exists := tx.Get(req.Key)
	switch req.Mode {
	case btree.MODE_UPDATE_ONLY:
		if !exists {
			return false
		}
	case btree.MODE_INSERT_ONLY:
		if exists {
			return false
		}
	}
	if exists {
		req.Old = curVal
		req.Updated = true
		req.Added = false
	} else {
		req.Old = nil
		req.Updated = true
		req.Added = true
	}
	flagged := make([]byte, 1+len(req.Val))
	flagged[0] = FLAG_UPDATED
	copy(flagged[1:], req.Val)
	tx.pending.Insert(req.Key, flagged)
	return true
}

// Del marks the key deleted in pending; returns false if the key does not exist.
func (tx *KVTX) Del(req *btree.DeleteReq) bool {
	curVal, exists := tx.Get(req.Key)
	if !exists {
		return false
	}
	req.Old = curVal
	tx.pending.Insert(req.Key, []byte{FLAG_DELETED})
	return true
}

// AddRead records a [start, stop] key range as a read dependency for conflict detection.
func (tx *KVTX) AddRead(start, stop []byte) {
	tx.reads = append(tx.reads, KeyRange{start, stop})
}

// Rollback aborts this transaction via its parent KV.
func (tx *KVTX) Rollback() {
	if tx.db != nil {
		tx.db.Abort(tx)
		tx.db = nil
	}
}

// Seek returns a merged iterator over pending and snapshot, so a TX sees its own writes.
func (tx *KVTX) Seek(key []byte, cmp int) *CombinedIter {
	dir := +1
	if cmp < 0 {
		dir = -1
	}
	ci := &CombinedIter{
		top: tx.pending.Seek(key, cmp),
		bot: tx.snapshot.Seek(key, cmp),
		dir: dir,
	}
	ci.skipDeleted()
	return ci
}

// --- CombinedIter ---

// CombinedIter merges KVTX.pending (top) and KVTX.snapshot (bot).
// pending takes priority on equal keys; FLAG_DELETED entries are skipped.
type CombinedIter struct {
	top *btree.BIter
	bot *btree.BIter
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

// --- Utilities ---

func assert(condition bool) {
	if !condition {
		panic("database structural assertion failed")
	}
}
