package stratakv

import (
	"fmt"
	"strings"
)

// Result holds the output of a SQL statement.
type Result struct {
	Rows     []Record
	Affected int
}

// Execute parses sql and runs it against db.
func Execute(db *DB, sql string) (*Result, error) {
	stmt, err := Parse(sql)
	if err != nil {
		return nil, err
	}
	switch s := stmt.(type) {
	case *SelectStmt:
		return execSelect(db, s)
	case *InsertStmt:
		return execInsert(db, s)
	case *UpdateStmt:
		return execUpdate(db, s)
	case *DeleteStmt:
		return execDelete(db, s)
	case *CreateStmt:
		return execCreate(db, s)
	default:
		return nil, fmt.Errorf("unsupported statement type")
	}
}

// --- Helpers ---

func lookupTdef(db *DB, table string) (*TableDef, error) {
	var tx DBTX
	db.Begin(&tx)
	defer db.Abort(&tx)
	tdef := getTableDef(&tx.kv, table)
	if tdef == nil {
		return nil, fmt.Errorf("table not found: %s", table)
	}
	return tdef, nil
}

// literalToValue converts a parsed literal to a storage Value, inferring the
// storage type from the literal kind (INT→TYPE_INT64, STRING→TYPE_BYTES).
func literalToValue(lit *LiteralExpr) Value {
	if lit.Type == int(INT) {
		return Value{Type: TYPE_INT64, I64: lit.Int}
	}
	return Value{Type: TYPE_BYTES, Str: []byte(lit.Str)}
}

// opToCMP maps a SQL operator string to a CMP_* constant.
// Returns (0, true) for "=" (point equality, not a range bound).
func opToCMP(op string) (cmp int, isEQ bool) {
	switch op {
	case ">=":
		return CMP_GE, false
	case ">":
		return CMP_GT, false
	case "<=":
		return CMP_LE, false
	case "<":
		return CMP_LT, false
	case "=":
		return 0, true
	}
	return 0, false
}

// --- WHERE analysis ---

// whereInfo describes the access path derived from a WHERE clause.
type whereInfo struct {
	isNone    bool         // no WHERE → full scan
	isPKPoint bool         // pk = val → use db.Get
	col       string       // the column being filtered
	cmp1      int          // lower bound (CMP_GE/CMP_GT); 0 means unbounded lower
	lit1      *LiteralExpr // nil → unbounded lower
	cmp2      int          // upper bound (CMP_LE/CMP_LT); 0 means unbounded upper
	lit2      *LiteralExpr // nil → unbounded upper
}

type cmpResult struct {
	col  string
	cmp  int
	lit  *LiteralExpr
	isEQ bool
}

// singleCmp extracts one comparison from an expression of the form "col op lit".
func singleCmp(expr Expr) (cmpResult, error) {
	bin, ok := expr.(*BinaryExpr)
	if !ok {
		return cmpResult{}, fmt.Errorf("expected a comparison expression")
	}
	colExpr, ok := bin.Left.(*ColumnExpr)
	if !ok {
		return cmpResult{}, fmt.Errorf("comparison left side must be a column")
	}
	lit, ok := bin.Right.(*LiteralExpr)
	if !ok {
		return cmpResult{}, fmt.Errorf("comparison right side must be a literal")
	}
	cmp, isEQ := opToCMP(bin.Op)
	return cmpResult{col: colExpr.Name, cmp: cmp, lit: lit, isEQ: isEQ}, nil
}

// analyzeWhere determines the scan strategy from a WHERE expression.
// pkCol is the name of the primary-key column (first column in Indexes[0]).
func analyzeWhere(expr Expr, pkCol string) (whereInfo, error) {
	if expr == nil {
		return whereInfo{isNone: true}, nil
	}
	bin, ok := expr.(*BinaryExpr)
	if !ok {
		return whereInfo{}, fmt.Errorf("unsupported WHERE expression type")
	}

	if bin.Op == "AND" {
		lc, err := singleCmp(bin.Left)
		if err != nil {
			return whereInfo{}, err
		}
		rc, err := singleCmp(bin.Right)
		if err != nil {
			return whereInfo{}, err
		}
		if lc.isEQ || rc.isEQ {
			return whereInfo{}, fmt.Errorf("WHERE AND: = is not valid inside AND")
		}
		if lc.col != rc.col {
			return whereInfo{}, fmt.Errorf("WHERE AND: both sides must reference the same column (%s vs %s)", lc.col, rc.col)
		}
		info := whereInfo{col: lc.col}
		for _, c := range []cmpResult{lc, rc} {
			if c.cmp > 0 { // lower bound (GE/GT)
				if info.cmp1 != 0 {
					return whereInfo{}, fmt.Errorf("WHERE AND: duplicate lower bound")
				}
				info.cmp1, info.lit1 = c.cmp, c.lit
			} else { // upper bound (LE/LT)
				if info.cmp2 != 0 {
					return whereInfo{}, fmt.Errorf("WHERE AND: duplicate upper bound")
				}
				info.cmp2, info.lit2 = c.cmp, c.lit
			}
		}
		if info.cmp1 == 0 || info.cmp2 == 0 {
			return whereInfo{}, fmt.Errorf("WHERE AND: need one lower and one upper bound")
		}
		return info, nil
	}

	// Single comparison.
	c, err := singleCmp(expr)
	if err != nil {
		return whereInfo{}, err
	}
	if c.isEQ {
		// "col = val": point equality; use GET when col is the PK.
		return whereInfo{
			col:       c.col,
			isPKPoint: c.col == pkCol,
			cmp1:      CMP_GE,
			lit1:      c.lit,
			cmp2:      CMP_LE,
			lit2:      c.lit,
		}, nil
	}
	// Single inequality: one bound is open.
	info := whereInfo{col: c.col}
	if c.cmp > 0 { // lower bound only
		info.cmp1, info.lit1 = c.cmp, c.lit
		info.cmp2 = CMP_LE // upper bound is open (nil lit2 → empty key)
	} else { // upper bound only
		info.cmp1 = CMP_GE // lower bound is open (nil lit1 → empty key)
		info.cmp2, info.lit2 = c.cmp, c.lit
	}
	return info, nil
}

// buildScanKey builds the Scanner key record for a column+literal pair.
// A nil lit means "unbounded": returns an empty Record which encodes to just
// the table prefix, acting as ±infinity in the B-tree key space.
func buildScanKey(col string, lit *LiteralExpr) Record {
	if lit == nil {
		return Record{} // empty → prefix-only key covers the entire table
	}
	v := literalToValue(lit)
	return Record{Cols: []string{col}, Vals: []Value{v}}
}

// runScan opens an ascending range scan [key1, key2] and collects all rows.
func runScan(db *DB, table string, cmp1, cmp2 int, key1, key2 Record) (*Result, error) {
	sc := &Scanner{Cmp1: cmp1, Cmp2: cmp2, Key1: key1, Key2: key2}
	if err := db.Scan(table, sc); err != nil {
		return nil, err
	}
	defer sc.Close()
	var rows []Record
	for ; sc.Valid(); sc.Next() {
		var rec Record
		sc.Deref(&rec)
		rows = append(rows, rec)
	}
	return &Result{Rows: rows}, nil
}

// addWhereToRecord extracts column=value pairs from a WHERE expression (must
// be "col = lit" equalities) and appends them to rec. Used by UPDATE/DELETE to
// supply PK columns without a separate schema lookup.
func addWhereToRecord(rec *Record, expr Expr) error {
	bin, ok := expr.(*BinaryExpr)
	if !ok {
		return fmt.Errorf("UPDATE/DELETE WHERE must be a comparison")
	}
	if bin.Op != "=" {
		return fmt.Errorf("UPDATE/DELETE WHERE must use = (got %q)", bin.Op)
	}
	colExpr, ok := bin.Left.(*ColumnExpr)
	if !ok {
		return fmt.Errorf("WHERE left side must be a column")
	}
	lit, ok := bin.Right.(*LiteralExpr)
	if !ok {
		return fmt.Errorf("WHERE right side must be a literal")
	}
	v := literalToValue(lit)
	if v.Type == TYPE_INT64 {
		rec.AddInt64(colExpr.Name, v.I64)
	} else {
		rec.AddStr(colExpr.Name, v.Str)
	}
	return nil
}

// --- Statement executors ---

func execSelect(db *DB, s *SelectStmt) (*Result, error) {
	tdef, err := lookupTdef(db, s.Table)
	if err != nil {
		return nil, err
	}
	pkCol := tdef.Indexes[0][0]

	info, err := analyzeWhere(s.Where, pkCol)
	if err != nil {
		return nil, err
	}

	if info.isNone {
		// Full table scan: empty keys encode to table prefix, covering all rows.
		return runScan(db, s.Table, CMP_GE, CMP_LE, Record{}, Record{})
	}

	if info.isPKPoint {
		// Point lookup via db.Get.
		rec := buildScanKey(pkCol, info.lit1)
		ok, err := db.Get(s.Table, &rec)
		if err != nil {
			return nil, err
		}
		if !ok {
			return &Result{}, nil
		}
		return &Result{Rows: []Record{rec}}, nil
	}

	// Range scan (single or double bound, primary or secondary index).
	key1 := buildScanKey(info.col, info.lit1)
	key2 := buildScanKey(info.col, info.lit2)
	return runScan(db, s.Table, info.cmp1, info.cmp2, key1, key2)
}

func execInsert(db *DB, s *InsertStmt) (*Result, error) {
	cols := s.Columns
	if len(cols) == 0 {
		// No column list: map values to table columns in schema order.
		tdef, err := lookupTdef(db, s.Table)
		if err != nil {
			return nil, err
		}
		cols = tdef.Cols
	}
	if len(cols) != len(s.Values) {
		return nil, fmt.Errorf("INSERT: %d columns but %d values", len(cols), len(s.Values))
	}

	var rec Record
	for i, col := range cols {
		lit, ok := s.Values[i].(*LiteralExpr)
		if !ok {
			return nil, fmt.Errorf("INSERT values must be literals")
		}
		v := literalToValue(lit)
		if v.Type == TYPE_INT64 {
			rec.AddInt64(col, v.I64)
		} else {
			rec.AddStr(col, v.Str)
		}
	}

	ok, err := db.Insert(s.Table, rec)
	if err != nil {
		return nil, err
	}
	affected := 0
	if ok {
		affected = 1
	}
	return &Result{Affected: affected}, nil
}

func execUpdate(db *DB, s *UpdateStmt) (*Result, error) {
	// Build the record from SET assignments first, then add PK from WHERE.
	// The engine's checkRecord requires all columns; this works when the SET
	// clauses plus the WHERE PK together cover every column in the table.
	var rec Record
	for _, asgn := range s.Set {
		lit, ok := asgn.Value.(*LiteralExpr)
		if !ok {
			return nil, fmt.Errorf("UPDATE SET values must be literals")
		}
		v := literalToValue(lit)
		if v.Type == TYPE_INT64 {
			rec.AddInt64(asgn.Column, v.I64)
		} else {
			rec.AddStr(asgn.Column, v.Str)
		}
	}
	if s.Where != nil {
		if err := addWhereToRecord(&rec, s.Where); err != nil {
			return nil, err
		}
	}

	ok, err := db.Update(s.Table, rec)
	if err != nil {
		return nil, err
	}
	affected := 0
	if ok {
		affected = 1
	}
	return &Result{Affected: affected}, nil
}

func execDelete(db *DB, s *DeleteStmt) (*Result, error) {
	if s.Where == nil {
		return nil, fmt.Errorf("DELETE without WHERE is not supported")
	}
	var rec Record
	if err := addWhereToRecord(&rec, s.Where); err != nil {
		return nil, err
	}
	ok, err := db.Delete(s.Table, rec)
	if err != nil {
		return nil, err
	}
	affected := 0
	if ok {
		affected = 1
	}
	return &Result{Affected: affected}, nil
}

func execCreate(db *DB, s *CreateStmt) (*Result, error) {
	if len(s.Columns) == 0 {
		return nil, fmt.Errorf("CREATE TABLE: must have at least one column")
	}
	tdef := &TableDef{Name: s.Table}
	for _, cd := range s.Columns {
		t, err := parseColType(cd.Type)
		if err != nil {
			return nil, err
		}
		tdef.Cols = append(tdef.Cols, cd.Name)
		tdef.Types = append(tdef.Types, t)
	}
	// First column is always the primary key.
	tdef.Indexes = [][]string{{s.Columns[0].Name}}
	// Columns marked INDEXED (other than the PK) become secondary indexes.
	for _, cd := range s.Columns[1:] {
		if cd.Indexed {
			tdef.Indexes = append(tdef.Indexes, []string{cd.Name})
		}
	}
	if err := db.TableNew(tdef); err != nil {
		return nil, err
	}
	return &Result{}, nil
}

func parseColType(typ string) (uint32, error) {
	switch strings.ToUpper(typ) {
	case "INT64":
		return TYPE_INT64, nil
	case "BYTES":
		return TYPE_BYTES, nil
	default:
		return 0, fmt.Errorf("unknown column type %q (supported: INT64, BYTES)", typ)
	}
}
