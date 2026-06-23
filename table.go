package stratakv

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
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
	Name   string
	Types  []uint32
	Cols   []string
	PKeys  int    // number of primary-key columns (always the first PKeys cols)
	Prefix uint32 // auto-assigned B-tree key prefix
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
	tdef   *TableDef
	iter   *BIter
	keyEnd []byte // encoded end key for bound checks
}

// --- Internal table definitions ---

var TDEF_META = &TableDef{
	Prefix: 1,
	Name:   "@meta",
	Types:  []uint32{TYPE_BYTES, TYPE_BYTES},
	Cols:   []string{"key", "val"},
	PKeys:  1,
}

var TDEF_TABLE = &TableDef{
	Prefix: 2,
	Name:   "@table",
	Types:  []uint32{TYPE_BYTES, TYPE_BYTES},
	Cols:   []string{"name", "def"},
	PKeys:  1,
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

func encodeValues(out []byte, vals []Value) []byte {
	for _, v := range vals {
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
// n must be either tdef.PKeys (PK-only lookup) or len(tdef.Cols) (full row).
func checkRecord(tdef *TableDef, rec Record, n int) ([]Value, error) {
	if n != tdef.PKeys && n != len(tdef.Cols) {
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
	values, err := checkRecord(tdef, *rec, tdef.PKeys)
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefix, values[:tdef.PKeys])
	val, ok := db.kv.Get(key)
	if !ok {
		return false, nil
	}
	for i := tdef.PKeys; i < len(tdef.Cols); i++ {
		values[i].Type = tdef.Types[i]
	}
	decodeValues(val, values[tdef.PKeys:])
	rec.Cols = tdef.Cols
	rec.Vals = values
	return true, nil
}

func dbUpdate(db *DB, tdef *TableDef, rec Record, mode int) (bool, error) {
	values, err := checkRecord(tdef, rec, len(tdef.Cols))
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefix, values[:tdef.PKeys])
	val := encodeValues(nil, values[tdef.PKeys:])
	return db.kv.Update(key, val, mode)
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

	values1, err := checkRecord(tdef, req.Key1, tdef.PKeys)
	if err != nil {
		return err
	}
	values2, err := checkRecord(tdef, req.Key2, tdef.PKeys)
	if err != nil {
		return err
	}

	req.tdef = tdef
	keyStart := encodeKey(nil, tdef.Prefix, values1[:tdef.PKeys])
	req.keyEnd = encodeKey(nil, tdef.Prefix, values2[:tdef.PKeys])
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
	values, err := checkRecord(tdef, rec, tdef.PKeys)
	if err != nil {
		return false, err
	}
	key := encodeKey(nil, tdef.Prefix, values[:tdef.PKeys])
	return db.kv.Del(key)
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

	// allocate a new prefix from the @meta counter
	tdef.Prefix = TABLE_PREFIX_MIN
	meta := (&Record{}).AddStr("key", []byte("next_prefix"))
	ok, err = dbGet(db, TDEF_META, meta)
	assert(err == nil)
	if ok {
		tdef.Prefix = binary.LittleEndian.Uint32(meta.Get("val").Str)
		assert(tdef.Prefix > TABLE_PREFIX_MIN)
	} else {
		meta.AddStr("val", make([]byte, 4))
	}

	// persist the updated counter
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], tdef.Prefix+1)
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
	if tdef.PKeys < 1 || tdef.PKeys > len(tdef.Cols) {
		return fmt.Errorf("bad primary key count")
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
	key, val := sc.iter.Deref()
	rec.Cols = tdef.Cols
	rec.Vals = make([]Value, len(tdef.Cols))
	for i := range rec.Vals {
		rec.Vals[i].Type = tdef.Types[i]
	}
	decodeValues(key[4:], rec.Vals[:tdef.PKeys]) // skip 4-byte table prefix
	decodeValues(val, rec.Vals[tdef.PKeys:])
}
