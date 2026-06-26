package stratakv

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path"
	"syscall"
)

const DB_SIG = "StrataKV00000006"

type KV struct {
	Path string // file name
	fd   int
	tree BTree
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
	failed bool
}

type KVTX struct {
	db   *KV
	meta []byte // for rollback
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
	ptr = node.getPtr(seq2idx(fl.headSeq))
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
	LNode(fl.set(fl.tailPage)).setPtr(seq2idx(fl.tailSeq), ptr)
	fl.tailSeq++
	if seq2idx(fl.tailSeq) == 0 {
		next, head := flPop(fl)
		if next == 0 {
			next = fl.new(make([]byte, BTREE_PAGE_SIZE))
		}
		LNode(fl.set(fl.tailPage)).setNext(next)
		fl.tailPage = next
		if head != 0 {
			LNode(fl.set(fl.tailPage)).setPtr(0, head)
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
	node := make([]byte, BTREE_PAGE_SIZE)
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

func (db *KV) pageReadFile(ptr uint64) []byte {
	start := uint64(0)
	for _, chunk := range db.mmap.chunks {
		end := start + uint64(len(chunk))/BTREE_PAGE_SIZE
		if ptr < end {
			offset := BTREE_PAGE_SIZE * (ptr - start)
			return chunk[offset : offset+BTREE_PAGE_SIZE]
		}
		start = end
	}
	panic("bad ptr")
}

func (db *KV) pageAppend(node []byte) uint64 {
	ptr := db.page.flushed + db.page.nappend
	db.page.nappend++
	db.page.updates[ptr] = node
	return ptr
}

func writePages(db *KV) error {
	size := (int(db.page.flushed) + int(db.page.nappend)) * BTREE_PAGE_SIZE
	if err := extendMmap(db, size); err != nil {
		return err
	}
	for ptr, node := range db.page.updates {
		offset := int64(ptr) * BTREE_PAGE_SIZE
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

// | sig | root_ptr | page_used | head_page | head_seq | tail_page | tail_seq |
// | 16B |    8B    |    8B     |    8B     |    8B    |    8B     |    8B    |
func saveMeta(db *KV) []byte {
	var data [64]byte
	copy(data[:16], []byte(DB_SIG))
	binary.LittleEndian.PutUint64(data[16:], db.tree.root)
	binary.LittleEndian.PutUint64(data[24:], db.page.flushed)
	binary.LittleEndian.PutUint64(data[32:], db.free.headPage)
	binary.LittleEndian.PutUint64(data[40:], db.free.headSeq)
	binary.LittleEndian.PutUint64(data[48:], db.free.tailPage)
	binary.LittleEndian.PutUint64(data[56:], db.free.tailSeq)
	return data[:]
}

func loadMeta(db *KV, data []byte) {
	db.tree.root = binary.LittleEndian.Uint64(data[16:24])
	db.page.flushed = binary.LittleEndian.Uint64(data[24:32])
	db.free.headPage = binary.LittleEndian.Uint64(data[32:40])
	db.free.headSeq = binary.LittleEndian.Uint64(data[40:48])
	db.free.tailPage = binary.LittleEndian.Uint64(data[48:56])
	db.free.tailSeq = binary.LittleEndian.Uint64(data[56:64])
}

func readRoot(db *KV, fileSize int64) error {
	if fileSize == 0 {
		db.page.flushed = 2 // meta page and free list node
		db.free.headPage = 1
		db.free.tailPage = 1
		db.page.updates[1] = make([]byte, BTREE_PAGE_SIZE) // written on first commit
		return nil
	}

	data := db.mmap.chunks[0]

	// verify signature before loading any metadata
	if !bytes.Equal([]byte(DB_SIG), data[:16]) {
		return fmt.Errorf("bad signature: not a stratakv file")
	}

	loadMeta(db, data)

	maxpages := uint64(fileSize / BTREE_PAGE_SIZE)
	bad := db.page.flushed < 1 ||
		db.page.flushed > maxpages ||
		db.tree.root >= db.page.flushed ||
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

func (db *KV) Open() error {
	fd, err := createFileSync(db.Path)
	if err != nil {
		return err
	}
	db.fd = fd

	// B+Tree callbacks
	db.tree.get = db.pageRead
	db.tree.new = db.pageAlloc
	db.tree.del = db.free.PushTail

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
	db.tree.Insert(key, val)
	return updateOrRevert(db, meta)
}

func (db *KV) Update(req *UpdateReq) (bool, error) {
	meta := saveMeta(db)
	if !db.tree.Update(req) {
		return false, nil
	}
	err := updateOrRevert(db, meta)
	return req.Updated, err
}

func (db *KV) Del(key []byte) (bool, error) {
	meta := saveMeta(db)
	req := &DeleteReq{Key: key}
	deleted := db.tree.Delete(req)
	return deleted, updateOrRevert(db, meta)
}

// node format:
// | next | pointers | unused |
// |  8B  |  n*8B    |  ....  |
type LNode []byte

const FREE_LIST_HEADER = 8
const FREE_LIST_CAP = (BTREE_PAGE_SIZE - FREE_LIST_HEADER) / 8

// getters and setters
func (node LNode) getNext() uint64 {
	return binary.LittleEndian.Uint64(node[0:8])
}

func (node LNode) setNext(next uint64) {
	binary.LittleEndian.PutUint64(node[0:8], next)
}

func (node LNode) getPtr(idx int) uint64 {
	pos := FREE_LIST_HEADER + 8*idx
	return binary.LittleEndian.Uint64(node[pos:])
}

func (node LNode) setPtr(idx int, ptr uint64) {
	pos := FREE_LIST_HEADER + 8*idx
	binary.LittleEndian.PutUint64(node[pos:], ptr)
}

// --- Transaction API ---

func (kv *KV) Begin(tx *KVTX) {
	tx.db = kv
	tx.meta = saveMeta(tx.db)
}

func (kv *KV) Commit(tx *KVTX) error {
	return updateOrRevert(tx.db, tx.meta)
}

func (kv *KV) Abort(tx *KVTX) {
	loadMeta(tx.db, tx.meta)
	tx.db.page.nappend = 0
	tx.db.page.updates = map[uint64][]byte{}
}

func (tx *KVTX) Seek(key []byte, cmp int) *BIter {
	return tx.db.tree.Seek(key, cmp)
}

func (tx *KVTX) Update(req *UpdateReq) bool {
	return tx.db.tree.Update(req)
}

func (tx *KVTX) Del(req *DeleteReq) bool {
	return tx.db.tree.Delete(req)
}

func (tx *KVTX) Get(key []byte) ([]byte, bool) {
	return tx.db.tree.Get(key)
}
