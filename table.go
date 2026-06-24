package stratakv

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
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
	kv   KV
}

// Scanner holds the state for an active range scan.
// Cmp1 is the start-bound comparison, Cmp2 is the end-bound comparison.
// For ascending scans Cmp1 > 0 and Cmp2 < 0; for descending, reversed.
type Scanner struct {
	Cmp1 int // CMP_?? — comparison for Key1 (start bound)
	Cmp2 int // CMP_?? — comparison for Key2 (end bound)
	Key1 Record
	Key2 Record
	// internal
	db     *DB
	tdef   *TableDef
	index  int // which index is being scanned (0 = primary)
	iter   *BIter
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
	if cmp == CMP_GT || cmp == CMP_LE {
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
// n must be either len(tdef.Indexes[0]) (PK-only) or len(tdef.Cols) (full row).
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

func getTableDef(db *DB, name string) *TableDef {
	rec := (&Record{}).AddStr("name", []byte(name))
	ok, err := dbGet(db, TDEF_TABLE, rec)
	assert(err == nil)
	if !ok {
		return nil
	}
	tdef := &TableDef{}
	err = json.Unmarshal(rec.Get("def").Str, tdef)
	assert(err == nil)
	return tdef
}

func dbGet(db *DB, tdef *TableDef, rec *Record) (bool, error) {
	npk := len(tdef.Indexes[0])
	values, err := checkRecord(tdef, *rec, npk)
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefixes[0], values[:npk])
	val, ok := db.kv.Get(key)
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

func dbUpdate(db *DB, tdef *TableDef, rec Record, mode int) (bool, error) {
	npk := len(tdef.Indexes[0])
	values, err := checkRecord(tdef, rec, len(tdef.Cols))
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefixes[0], values[:npk])
	val := encodeValues(nil, values[npk:])

	req := &UpdateReq{Key: key, Val: val, Mode: mode}
	if _, err = db.kv.Update(req); err != nil {
		return false, err
	}

	if req.Updated && !req.Added && len(tdef.Indexes) > 1 {
		oldVals := make([]Value, len(tdef.Cols)-npk)
		for i := range oldVals {
			oldVals[i].Type = tdef.Types[npk+i]
		}
		decodeValues(req.Old, oldVals)
		oldFull := make([]Value, len(tdef.Cols))
		copy(oldFull[:npk], values[:npk]) // PK unchanged
		copy(oldFull[npk:], oldVals)
		if err := deleteIndexKeys(db, tdef, oldFull); err != nil {
			return false, err
		}
	}
	if req.Updated && len(tdef.Indexes) > 1 {
		if err := addIndexKeys(db, tdef, values); err != nil {
			return false, err
		}
	}

	return req.Updated, nil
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

func addIndexKeys(db *DB, tdef *TableDef, vals []Value) error {
	for i := 1; i < len(tdef.Indexes); i++ {
		req := &UpdateReq{Key: indexKey(tdef, i, vals), Val: nil, Mode: MODE_UPSERT}
		if _, err := db.kv.Update(req); err != nil {
			return err
		}
	}
	return nil
}

func deleteIndexKeys(db *DB, tdef *TableDef, vals []Value) error {
	for i := 1; i < len(tdef.Indexes); i++ {
		deleted, err := db.kv.Del(indexKey(tdef, i, vals))
		if err != nil {
			return err
		}
		assert(deleted)
	}
	return nil
}

func (db *DB) execUpdate(table string, rec Record, mode int) (bool, error) {
	tdef := getTableDef(db, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbUpdate(db, tdef, rec, mode)
}

func dbScan(db *DB, tdef *TableDef, req *Scanner) error {
	// Cmp1 and Cmp2 must have opposite signs: one side opens the range, the
	// other closes it. Ascending: Cmp1 > 0 (GE/GT), Cmp2 < 0 (LE/LT).
	// Descending: Cmp1 < 0 (LE/LT), Cmp2 > 0 (GE/GT).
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

	req.db = db
	req.tdef = tdef

	vals1 := indexRecord(tdef, req.index, req.Key1)
	vals2 := indexRecord(tdef, req.index, req.Key2)

	keyStart := encodeKeyPartial(nil, tdef.Prefixes[req.index], vals1, req.Cmp1)
	req.keyEnd = encodeKeyPartial(nil, tdef.Prefixes[req.index], vals2, req.Cmp2)
	req.iter = db.kv.tree.Seek(keyStart, req.Cmp1)
	return nil
}

// --- Public API ---

func (db *DB) Get(table string, rec *Record) (bool, error) {
	tdef := getTableDef(db, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbGet(db, tdef, rec)
}

func (db *DB) Upsert(table string, rec Record) (bool, error) {
	return db.execUpdate(table, rec, MODE_UPSERT)
}

func (db *DB) Insert(table string, rec Record) (bool, error) {
	added, err := db.execUpdate(table, rec, MODE_INSERT_ONLY)
	if err == nil && !added {
		err = fmt.Errorf("insert: key already exists in table %s", table)
	}
	return added, err
}

func (db *DB) Update(table string, rec Record) (bool, error) {
	return db.execUpdate(table, rec, MODE_UPDATE_ONLY)
}

func (db *DB) Delete(table string, rec Record) (bool, error) {
	tdef := getTableDef(db, table)
	if tdef == nil {
		return false, fmt.Errorf("table not found: %s", table)
	}
	return dbDelete(db, tdef, rec)
}

func dbDelete(db *DB, tdef *TableDef, rec Record) (bool, error) {
	npk := len(tdef.Indexes[0])
	values, err := checkRecord(tdef, rec, npk)
	if err != nil {
		return false, err
	}

	var fullVals []Value
	if len(tdef.Indexes) > 1 {
		fullRec := Record{Cols: rec.Cols, Vals: append([]Value{}, rec.Vals...)}
		ok, err := dbGet(db, tdef, &fullRec)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
		fullVals = fullRec.Vals // in tdef.Cols order
	}

	key := encodeKey(nil, tdef.Prefixes[0], values[:npk])
	deleted, err := db.kv.Del(key)
	if err != nil || !deleted {
		return deleted, err
	}

	if len(tdef.Indexes) > 1 {
		if err := deleteIndexKeys(db, tdef, fullVals); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (db *DB) Scan(table string, req *Scanner) error {
	tdef := getTableDef(db, table)
	if tdef == nil {
		return fmt.Errorf("table not found: %s", table)
	}
	return dbScan(db, tdef, req)
}

func (db *DB) TableNew(tdef *TableDef) error {
	if err := tableDefCheck(tdef); err != nil {
		return err
	}

	// reject duplicate table names
	table := (&Record{}).AddStr("name", []byte(tdef.Name))
	ok, err := dbGet(db, TDEF_TABLE, table)
	assert(err == nil)
	if ok {
		return fmt.Errorf("table exists: %s", tdef.Name)
	}

	// allocate one prefix per index from the @meta counter
	nextPrefix := uint32(TABLE_PREFIX_MIN)
	meta := (&Record{}).AddStr("key", []byte("next_prefix"))
	ok, err = dbGet(db, TDEF_META, meta)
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
	if _, err := dbUpdate(db, TDEF_META, *meta, MODE_UPSERT); err != nil {
		return err
	}

	// persist the schema
	val, err := json.Marshal(tdef)
	assert(err == nil)
	table.AddStr("def", val)
	if _, err := dbUpdate(db, TDEF_TABLE, *table, MODE_INSERT_ONLY); err != nil {
		return err
	}

	return nil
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

func (sc *Scanner) Valid() bool {
	if !sc.iter.Valid() {
		return false
	}
	key, _ := sc.iter.Deref()
	return cmpOK(key, sc.Cmp2, sc.keyEnd)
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
	ok, err := dbGet(sc.db, tdef, &pkRec)
	assert(err == nil && ok)
	*rec = pkRec
}
