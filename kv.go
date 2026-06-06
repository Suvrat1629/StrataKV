package stratakv

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path"
	"syscall"

	"golang.org/x/sys/unix"
)

const DB_SIG = "StrataKV00000006"

type KV struct {
	Path string // file name
	fd   int
	tree BTree
	mmap struct {
		total  int      // mmap size can be larger than the file size
		chunks [][]byte // multiple mmaps, can be non-contiguous
	}
	page struct {
		flushed uint64   // database size in number of pages
		temp    [][]byte // newly allocated pages, not yet on disk
	}
	failed bool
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

func (db *KV) pageRead(ptr uint64) []byte {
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
	ptr := db.page.flushed + uint64(len(db.page.temp))
	db.page.temp = append(db.page.temp, node)
	return ptr
}

func writePages(db *KV) error {
	size := (int(db.page.flushed) + len(db.page.temp)) * BTREE_PAGE_SIZE
	if err := extendMmap(db, size); err != nil {
		return err
	}
	offset := int64(db.page.flushed * BTREE_PAGE_SIZE)
	if _, err := unix.Pwritev(db.fd, db.page.temp, offset); err != nil {
		return err
	}
	// discard in-mem data
	db.page.flushed += uint64(len(db.page.temp))
	db.page.temp = db.page.temp[:0]
	return nil
}

// --- Meta page ---

// | sig | root_ptr | page_used |
// | 16B |    8B    |    8B     |
func saveMeta(db *KV) []byte {
	var data [32]byte
	copy(data[:16], []byte(DB_SIG))
	binary.LittleEndian.PutUint64(data[16:], db.tree.root)
	binary.LittleEndian.PutUint64(data[24:], db.page.flushed)
	return data[:]
}

func loadMeta(db *KV, data []byte) {
	db.tree.root = binary.LittleEndian.Uint64(data[16:24])
	db.page.flushed = binary.LittleEndian.Uint64(data[24:32])
}

func readRoot(db *KV, fileSize int64) error {
	if fileSize == 0 {
		db.page.flushed = 1 // meta page initialised on first write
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
		db.tree.root >= db.page.flushed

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
	return syscall.Fsync(db.fd)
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
		db.page.temp = db.page.temp[:0]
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

	db.tree.get = db.pageRead
	db.tree.new = db.pageAppend
	db.tree.del = func(uint64) {}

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

func (db *KV) Del(key []byte) (bool, error) {
	meta := saveMeta(db)
	deleted := db.tree.Delete(key)
	return deleted, updateOrRevert(db, meta)
}
