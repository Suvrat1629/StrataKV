package table

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"stratakv/btree"
	"stratakv/kv"
)

// Column types
const (
	TYPE_BYTES = 1
	TYPE_INT64 = 2
)

// User table prefixes start here; 1 and 2 are reserved for internal tables.
const TABLE_PREFIX_MIN = 3

type Value struct {
	Type uint32
	I64  int64
	Str  []byte
}

type Record struct {
	Cols []string
	Vals []Value
}

type TableDef struct {
	Name     string
	Types    []uint32   // column types
	Cols     []string   // column names; PK columns come first
	Indexes  [][]string // Indexes[0] is the primary key; rest are secondary indexes
	Prefixes []uint32   // one B-tree prefix per index, auto-assigned
}

type DB struct {
	Path string
	kv   kv.KV
}

type DBTX struct {
	kv kv.KVTX
	db *DB
}

// Scanner holds the state for an active range scan.
type Scanner struct {
	Cmp1 int // CMP_?? — comparison for Key1 (start bound)
	Cmp2 int // CMP_?? — comparison for Key2 (end bound)
	Key1 Record
	Key2 Record
	// internal
	tx     *kv.KVTX
	tdef   *TableDef
	index  int // which index is being scanned (0 = primary)
	iter   *kv.CombinedIter
	keyEnd []byte // encoded end key for bound checks
}

// --- Internal table definitions ---

var TDEF_META = &TableDef{
	Prefixes: []uint32{1},
	Name:     "@meta",
	Types:    []uint32{TYPE_BYTES, TYPE_BYTES},
	Cols:     []string{"key", "val"},
	Indexes:  [][]string{{"key"}},
}

var TDEF_TABLE = &TableDef{
	Prefixes: []uint32{2},
	Name:     "@table",
	Types:    []uint32{TYPE_BYTES, TYPE_BYTES},
	Cols:     []string{"name", "def"},
	Indexes:  [][]string{{"name"}},
}

// --- Record helpers ---

func (rec *Record) AddStr(col string, val []byte) *Record {
	rec.Cols = append(rec.Cols, col)
	rec.Vals = append(rec.Vals, Value{Type: TYPE_BYTES, Str: val})
	return rec
}

func (rec *Record) AddInt64(col string, val int64) *Record {
	rec.Cols = append(rec.Cols, col)
	rec.Vals = append(rec.Vals, Value{Type: TYPE_INT64, I64: val})
	return rec
}

func (rec *Record) Get(col string) *Value {
	for i, c := range rec.Cols {
		if c == col {
			return &rec.Vals[i]
		}
	}
	return nil
}

// --- DB lifecycle ---

func (db *DB) Open() error {
	db.kv.Path = db.Path
	return db.kv.Open()
}

func (db *DB) Close() {
	db.kv.Close()
}

// --- Key encoding ---

func encodeKey(out []byte, prefix uint32, vals []Value) []byte {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], prefix)
	out = append(out, buf[:]...)
	out = encodeValues(out, vals)
	return out
}

func encodeKeyPartial(out []byte, prefix uint32, vals []Value, cmp int) []byte {
	out = encodeKey(out, prefix, vals)
	if cmp == btree.CMP_GT || cmp == btree.CMP_LE {
		out = append(out, 0xff) // unreachable +infinity sentinel
	}
	return out
}

func encodeValues(out []byte, vals []Value) []byte {
	for _, v := range vals {
		out = append(out, byte(v.Type)) // type tag; TYPE_BYTES=1, TYPE_INT64=2 — never 0xff
		switch v.Type {
		case TYPE_INT64:
			var b [8]byte
			u := uint64(v.I64) + (1 << 63) // bias so that sort order is preserved
			binary.BigEndian.PutUint64(b[:], u)
			out = append(out, b[:]...)
		case TYPE_BYTES:
			out = append(out, escapeString(v.Str)...)
			out = append(out, 0) // null terminator separates columns
		default:
			panic("bad value type")
		}
	}
	return out
}

// escapeString replaces 0x00 → 0x01 0x01 and 0x01 → 0x01 0x02 so that no
// real null byte appears in string data, allowing null as a column separator.
func escapeString(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for _, b := range in {
		switch b {
		case 0:
			out = append(out, 1, 1)
		case 1:
			out = append(out, 1, 2)
		default:
			out = append(out, b)
		}
	}
	return out
}

func decodeValues(in []byte, out []Value) {
	pos := 0
	for i := range out {
		pos++ // skip type tag
		switch out[i].Type {
		case TYPE_INT64:
			u := binary.BigEndian.Uint64(in[pos : pos+8])
			out[i].I64 = int64(u - (1 << 63))
			pos += 8
		case TYPE_BYTES:
			end := pos
			for in[end] != 0 {
				end++
			}
			out[i].Str = unescapeString(in[pos:end])
			pos = end + 1
		default:
			panic("bad value type")
		}
	}
}

func unescapeString(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for i := 0; i < len(in); i++ {
		if in[i] == 1 {
			i++
			assert(i < len(in))
			assert(in[i] == 1 || in[i] == 2)
			out = append(out, in[i]-1) // 0x01→0x00, 0x02→0x01
		} else {
			out = append(out, in[i])
		}
	}
	return out
}

// --- Internal helpers ---

// checkRecord reorders and validates the record against the schema.
func checkRecord(tdef *TableDef, rec Record, n int) ([]Value, error) {
	if n != len(tdef.Indexes[0]) && n != len(tdef.Cols) {
		return nil, fmt.Errorf("checkRecord: bad n=%d", n)
	}
	values := make([]Value, len(tdef.Cols))
	for i, col := range tdef.Cols {
		v := rec.Get(col)
		if v == nil {
			if i < n {
				return nil, fmt.Errorf("missing column: %s", col)
			}
			continue
		}
		if v.Type != tdef.Types[i] {
			return nil, fmt.Errorf("bad type for column: %s", col)
		}
		values[i] = *v
	}
	return values, nil
}

func getTableDef(tx *kv.KVTX, name string) *TableDef {
	rec := (&Record{}).AddStr("name", []byte(name))
	ok, err := dbGet(tx, TDEF_TABLE, rec)
	assert(err == nil)
	if !ok {
		return nil
	}
	tdef := &TableDef{}
	err = json.Unmarshal(rec.Get("def").Str, tdef)
	assert(err == nil)
	return tdef
}

func dbGet(tx *kv.KVTX, tdef *TableDef, rec *Record) (bool, error) {
	npk := len(tdef.Indexes[0])
	values, err := checkRecord(tdef, *rec, npk)
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefixes[0], values[:npk])
	val, ok := tx.Get(key)
	if !ok {
		return false, nil
	}
	for i := npk; i < len(tdef.Cols); i++ {
		values[i].Type = tdef.Types[i]
	}
	decodeValues(val, values[npk:])
	rec.Cols = tdef.Cols
	rec.Vals = values
	return true, nil
}

func dbUpdate(tx *kv.KVTX, tdef *TableDef, rec Record, mode int) (bool, error) {
	npk := len(tdef.Indexes[0])
	values, err := checkRecord(tdef, rec, len(tdef.Cols))
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefixes[0], values[:npk])
	val := encodeValues(nil, values[npk:])

	// Check every key this write will produce before touching the transaction,
	// so an oversized row is rejected cleanly instead of panicking in the B+tree.
	if err := checkEntrySize(key, val); err != nil {
		return false, err
	}
	for i := 1; i < len(tdef.Indexes); i++ {
		if err := checkEntrySize(indexKey(tdef, i, values), nil); err != nil {
			return false, fmt.Errorf("index %v: %w", tdef.Indexes[i], err)
		}
	}

	req := &btree.UpdateReq{Key: key, Val: val, Mode: mode}
	tx.Update(req)

	if req.Updated && !req.Added && len(tdef.Indexes) > 1 {
		oldVals := make([]Value, len(tdef.Cols)-npk)
		for i := range oldVals {
			oldVals[i].Type = tdef.Types[npk+i]
		}
		decodeValues(req.Old, oldVals)
		oldFull := make([]Value, len(tdef.Cols))
		copy(oldFull[:npk], values[:npk]) // PK unchanged
		copy(oldFull[npk:], oldVals)
		if err := deleteIndexKeys(tx, tdef, oldFull); err != nil {
			return false, err
		}
	}
	if req.Updated && len(tdef.Indexes) > 1 {
		if err := addIndexKeys(tx, tdef, values); err != nil {
			return false, err
		}
	}

	return req.Updated, nil
}

var (
	ErrKeyTooLarge   = errors.New("key too large")
	ErrValueTooLarge = errors.New("row too large")
)

// checkEntrySize enforces the B+tree's per-entry limits on an encoded key/value.
func checkEntrySize(key, val []byte) error {
	if len(key) > btree.BTREE_MAX_KEY_SIZE {
		return fmt.Errorf("%w: %d bytes encoded, limit is %d", ErrKeyTooLarge, len(key), btree.BTREE_MAX_KEY_SIZE)
	}
	if len(val) > btree.BTREE_MAX_VALUE_SIZE {
		return fmt.Errorf("%w: %d bytes encoded, limit is %d", ErrValueTooLarge, len(val), btree.BTREE_MAX_VALUE_SIZE)
	}
	return nil
}

func colMap(tdef *TableDef) map[string]int {
	m := make(map[string]int, len(tdef.Cols))
	for i, col := range tdef.Cols {
		m[col] = i
	}
	return m
}

func indexRecord(tdef *TableDef, index int, rec Record) []Value {
	cm := colMap(tdef)
	ncols := len(rec.Cols)
	vals := make([]Value, ncols)
	for i, col := range tdef.Indexes[index][:ncols] {
		pos := cm[col]
		vals[i].Type = tdef.Types[pos]
		if v := rec.Get(col); v != nil {
			vals[i] = *v
			vals[i].Type = tdef.Types[pos]
		}
	}
	return vals
}

func indexKey(tdef *TableDef, index int, vals []Value) []byte {
	cm := colMap(tdef)
	indexCols := tdef.Indexes[index]
	pkCols := tdef.Indexes[0]

	inIndex := make(map[string]bool, len(indexCols))
	for _, col := range indexCols {
		inIndex[col] = true
	}

	combined := make([]Value, 0, len(indexCols)+len(pkCols))
	for _, col := range indexCols {
		combined = append(combined, vals[cm[col]])
	}
	for _, col := range pkCols {
		if !inIndex[col] {
			combined = append(combined, vals[cm[col]])
		}
	}
	return encodeKey(nil, tdef.Prefixes[index], combined)
}

func addIndexKeys(tx *kv.KVTX, tdef *TableDef, vals []Value) error {
	for i := 1; i < len(tdef.Indexes); i++ {
		req := &btree.UpdateReq{Key: indexKey(tdef, i, vals), Val: nil, Mode: btree.MODE_UPSERT}
		tx.Update(req)
	}
	return nil
}

func deleteIndexKeys(tx *kv.KVTX, tdef *TableDef, vals []Value) error {
	for i := 1; i < len(tdef.Indexes); i++ {
		req := &btree.DeleteReq{Key: indexKey(tdef, i, vals)}
		deleted := tx.Del(req)
		assert(deleted)
	}
	return nil
}

func dbDelete(tx *kv.KVTX, tdef *TableDef, rec Record) (bool, error) {
	npk := len(tdef.Indexes[0])
	values, err := checkRecord(tdef, rec, npk)
	if err != nil {
		return false, err
	}

	var fullVals []Value
	if len(tdef.Indexes) > 1 {
		fullRec := Record{Cols: rec.Cols, Vals: append([]Value{}, rec.Vals...)}
		ok, err := dbGet(tx, tdef, &fullRec)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		fullVals = fullRec.Vals
	}

	key := encodeKey(nil, tdef.Prefixes[0], values[:npk])
	req := &btree.DeleteReq{Key: key}
	if !tx.Del(req) {
		return false, nil
	}

	if len(tdef.Indexes) > 1 {
		if err := deleteIndexKeys(tx, tdef, fullVals); err != nil {
			return false, err
		}
	}
	return true, nil
}

func dbScan(tx *kv.KVTX, tdef *TableDef, req *Scanner) error {
	switch {
	case req.Cmp1 > 0 && req.Cmp2 < 0: // ascending
	case req.Cmp1 < 0 && req.Cmp2 > 0: // descending
	default:
		return fmt.Errorf("bad range")
	}

	isCovered := func(index []string) bool {
		key := req.Key1.Cols
		return len(index) >= len(key) && slices.Equal(index[:len(key)], key)
	}
	req.index = slices.IndexFunc(tdef.Indexes, isCovered)
	if req.index < 0 {
		return fmt.Errorf("no index covers query columns: %v", req.Key1.Cols)
	}

	req.tx = tx
	req.tdef = tdef

	vals1 := indexRecord(tdef, req.index, req.Key1)
	vals2 := indexRecord(tdef, req.index, req.Key2)

	keyStart := encodeKeyPartial(nil, tdef.Prefixes[req.index], vals1, req.Cmp1)
	req.keyEnd = encodeKeyPartial(nil, tdef.Prefixes[req.index], vals2, req.Cmp2)
	req.iter = tx.Seek(keyStart, req.Cmp1)

	readKey1 := encodeKey(nil, tdef.Prefixes[req.index], vals1)
	readKey2 := encodeKey(nil, tdef.Prefixes[req.index], vals2)
	if req.Cmp1 > 0 {
		tx.AddRead(readKey1, readKey2)
	} else {
		tx.AddRead(readKey2, readKey1)
	}
	return nil
}

// --- Transaction lifecycle ---

func (db *DB) Begin(tx *DBTX) {
	tx.db = db
	db.kv.Begin(&tx.kv)
}

func (db *DB) Commit(tx *DBTX) error {
	return db.kv.Commit(&tx.kv)
}

func (db *DB) Abort(tx *DBTX) {
	db.kv.Abort(&tx.kv)
}

// --- DBTX operations ---

func (tx *DBTX) Get(table string, rec *Record) (bool, error) {
	tdef := getTableDef(&tx.kv, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbGet(&tx.kv, tdef, rec)
}

func (tx *DBTX) Set(table string, rec Record, mode int) (bool, error) {
	tdef := getTableDef(&tx.kv, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbUpdate(&tx.kv, tdef, rec, mode)
}

func (tx *DBTX) Delete(table string, rec Record) (bool, error) {
	tdef := getTableDef(&tx.kv, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbDelete(&tx.kv, tdef, rec)
}

func (tx *DBTX) Scan(table string, req *Scanner) error {
	tdef := getTableDef(&tx.kv, table)
	if tdef == nil {
		return fmt.Errorf("table not found: %s", table)
	}
	return dbScan(&tx.kv, tdef, req)
}

// --- Public API (auto-transaction wrappers) ---

func (db *DB) Get(table string, rec *Record) (bool, error) {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	return tx.Get(table, rec)
}

func (db *DB) Upsert(table string, rec Record) (bool, error) {
	var tx DBTX
	db.Begin(&tx)
	ok, err := tx.Set(table, rec, btree.MODE_UPSERT)
	if err != nil {
		db.Abort(&tx)
		return false, err
	}
	return ok, db.Commit(&tx)
}

func (db *DB) Insert(table string, rec Record) (bool, error) {
	var tx DBTX
	db.Begin(&tx)
	ok, err := tx.Set(table, rec, btree.MODE_INSERT_ONLY)
	if err != nil || !ok {
		db.Abort(&tx)
		if err != nil {
			return false, err
		}
		return false, fmt.Errorf("insert: key already exists in table %s", table)
	}
	return true, db.Commit(&tx)
}

func (db *DB) Update(table string, rec Record) (bool, error) {
	var tx DBTX
	db.Begin(&tx)
	ok, err := tx.Set(table, rec, btree.MODE_UPDATE_ONLY)
	if err != nil || !ok {
		db.Abort(&tx)
		return false, err
	}
	return true, db.Commit(&tx)
}

func (db *DB) Delete(table string, rec Record) (bool, error) {
	var tx DBTX
	db.Begin(&tx)
	ok, err := tx.Delete(table, rec)
	if err != nil || !ok {
		db.Abort(&tx)
		return false, err
	}
	return true, db.Commit(&tx)
}

func (db *DB) Scan(tableName string, req *Scanner) error {
	// heap-allocate so the KVTX outlives this function (Scanner holds req.tx)
	tx := new(kv.KVTX)
	db.kv.Begin(tx)
	tdef := getTableDef(tx, tableName)
	if tdef == nil {
		db.kv.Abort(tx)
		return fmt.Errorf("table not found: %s", tableName)
	}
	return dbScan(tx, tdef, req)
}

func (db *DB) ListTables() ([]string, error) {
	tx := new(kv.KVTX)
	db.kv.Begin(tx)
	sc := &Scanner{
		Cmp1: btree.CMP_GE,
		Cmp2: btree.CMP_LE,
		Key1: Record{},
		Key2: Record{},
	}
	if err := dbScan(tx, TDEF_TABLE, sc); err != nil {
		db.kv.Abort(tx)
		return nil, err
	}
	defer sc.Close()
	var names []string
	for ; sc.Valid(); sc.Next() {
		var rec Record
		sc.Deref(&rec)
		if v := rec.Get("name"); v != nil {
			names = append(names, string(v.Str))
		}
	}
	slices.Sort(names)
	return names, nil
}

// TableDef looks up a table definition by name.
// Returns nil and an error if the table does not exist.
func (db *DB) TableDef(name string) (*TableDef, error) {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	tdef := getTableDef(&tx.kv, name)
	if tdef == nil {
		return nil, fmt.Errorf("table not found: %s", name)
	}
	return tdef, nil
}

// --- Schema management ---

func (db *DB) TableNew(tdef *TableDef) error {
	if err := tableDefCheck(tdef); err != nil {
		return err
	}

	var tx DBTX
	db.Begin(&tx)

	// reject duplicate table names
	table := (&Record{}).AddStr("name", []byte(tdef.Name))
	ok, err := dbGet(&tx.kv, TDEF_TABLE, table)
	assert(err == nil)
	if ok {
		db.Abort(&tx)
		return fmt.Errorf("table exists: %s", tdef.Name)
	}

	// allocate one prefix per index from the @meta counter
	nextPrefix := uint32(TABLE_PREFIX_MIN)
	meta := (&Record{}).AddStr("key", []byte("next_prefix"))
	ok, err = dbGet(&tx.kv, TDEF_META, meta)
	assert(err == nil)
	if ok {
		nextPrefix = binary.LittleEndian.Uint32(meta.Get("val").Str)
		assert(nextPrefix > TABLE_PREFIX_MIN)
	} else {
		meta.AddStr("val", make([]byte, 4))
	}
	tdef.Prefixes = make([]uint32, len(tdef.Indexes))
	for i := range tdef.Indexes {
		tdef.Prefixes[i] = nextPrefix + uint32(i)
	}

	// persist the updated counter
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], nextPrefix+uint32(len(tdef.Indexes)))
	meta.Get("val").Str = buf[:]
	if _, err := dbUpdate(&tx.kv, TDEF_META, *meta, btree.MODE_UPSERT); err != nil {
		db.Abort(&tx)
		return err
	}

	// persist the schema
	val, err := json.Marshal(tdef)
	assert(err == nil)
	table.AddStr("def", val)
	if _, err := dbUpdate(&tx.kv, TDEF_TABLE, *table, btree.MODE_INSERT_ONLY); err != nil {
		db.Abort(&tx)
		return err
	}

	return db.Commit(&tx)
}

func tableDefCheck(tdef *TableDef) error {
	if tdef.Name == "" || tdef.Name[0] == '@' {
		return fmt.Errorf("invalid table name: %q", tdef.Name)
	}
	if len(tdef.Cols) != len(tdef.Types) {
		return fmt.Errorf("cols/types length mismatch")
	}
	if len(tdef.Indexes) == 0 {
		return fmt.Errorf("table must have at least one index")
	}
	seen := map[string]bool{}
	for i, col := range tdef.Cols {
		if col == "" {
			return fmt.Errorf("column %d has empty name", i)
		}
		if seen[col] {
			return fmt.Errorf("duplicate column name: %s", col)
		}
		seen[col] = true
		if tdef.Types[i] != TYPE_BYTES && tdef.Types[i] != TYPE_INT64 {
			return fmt.Errorf("column %s has unknown type %d", col, tdef.Types[i])
		}
	}
	for i, index := range tdef.Indexes {
		if len(index) == 0 {
			return fmt.Errorf("index %d has no columns", i)
		}
		for _, col := range index {
			if !seen[col] {
				return fmt.Errorf("index %d references unknown column: %s", i, col)
			}
		}
	}
	for i, col := range tdef.Indexes[0] {
		if tdef.Cols[i] != col {
			return fmt.Errorf("primary key column %q must be at Cols[%d]", col, i)
		}
	}
	return nil
}

// --- Scanner ---

func (sc *Scanner) Close() {
	if sc.tx != nil {
		sc.tx.Rollback()
		sc.tx = nil
	}
}

func (sc *Scanner) Valid() bool {
	if !sc.iter.Valid() {
		return false
	}
	key, _ := sc.iter.Deref()
	return btree.CmpOK(key, sc.Cmp2, sc.keyEnd)
}

func (sc *Scanner) Next() {
	assert(sc.Valid())
	if sc.Cmp1 > 0 {
		sc.iter.Next()
	} else {
		sc.iter.Prev()
	}
}

func (sc *Scanner) Deref(rec *Record) {
	assert(sc.Valid())
	tdef := sc.tdef
	npk := len(tdef.Indexes[0])

	if sc.index == 0 {
		key, val := sc.iter.Deref()
		rec.Cols = tdef.Cols
		rec.Vals = make([]Value, len(tdef.Cols))
		for i := range rec.Vals {
			rec.Vals[i].Type = tdef.Types[i]
		}
		decodeValues(key[4:], rec.Vals[:npk]) // skip 4-byte table prefix; decode PK
		decodeValues(val, rec.Vals[npk:])
		return
	}

	// secondary index: reconstruct the PK from the index key, then fetch the full row
	key, _ := sc.iter.Deref()
	cm := colMap(tdef)
	indexCols := tdef.Indexes[sc.index]
	pkCols := tdef.Indexes[0]

	inIndex := make(map[string]bool, len(indexCols))
	for _, col := range indexCols {
		inIndex[col] = true
	}
	var extraCols []string
	for _, col := range pkCols {
		if !inIndex[col] {
			extraCols = append(extraCols, col)
		}
	}

	allVals := make([]Value, len(indexCols)+len(extraCols))
	for i, col := range indexCols {
		allVals[i].Type = tdef.Types[cm[col]]
	}
	for i, col := range extraCols {
		allVals[len(indexCols)+i].Type = tdef.Types[cm[col]]
	}
	decodeValues(key[4:], allVals)

	valMap := make(map[string]Value, len(allVals))
	for i, col := range indexCols {
		valMap[col] = allVals[i]
	}
	for i, col := range extraCols {
		valMap[col] = allVals[len(indexCols)+i]
	}

	pkRec := Record{}
	for _, col := range pkCols {
		pkRec.Cols = append(pkRec.Cols, col)
		pkRec.Vals = append(pkRec.Vals, valMap[col])
	}
	ok, err := dbGet(sc.tx, tdef, &pkRec)
	assert(err == nil && ok)
	*rec = pkRec
}

// --- Utilities ---

func assert(condition bool) {
	if !condition {
		panic("database structural assertion failed")
	}
}
