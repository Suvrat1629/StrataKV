package sql

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"stratakv/btree"
	"stratakv/table"
)

// Result holds the output of a SQL statement.
type Result struct {
	Rows     []table.Record
	Affected int
}

// Execute parses sql and runs it against db.
func Execute(db *table.DB, query string) (*Result, error) {
	stmt, err := Parse(query)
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

// literalToValue converts a parsed literal to a storage Value, inferring the
// storage type from the literal kind (INT→TYPE_INT64, STRING→TYPE_BYTES).
func literalToValue(lit *LiteralExpr) table.Value {
	if lit.Type == int(INT) {
		return table.Value{Type: table.TYPE_INT64, I64: lit.Int}
	}
	return table.Value{Type: table.TYPE_BYTES, Str: []byte(lit.Str)}
}

// opToCMP maps a SQL operator string to a CMP_* constant.
// Returns (0, true) for "=" (point equality, not a range bound).
func opToCMP(op string) (cmp int, isEQ bool) {
	switch op {
	case ">=":
		return btree.CMP_GE, false
	case ">":
		return btree.CMP_GT, false
	case "<=":
		return btree.CMP_LE, false
	case "<":
		return btree.CMP_LT, false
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
			cmp1:      btree.CMP_GE,
			lit1:      c.lit,
			cmp2:      btree.CMP_LE,
			lit2:      c.lit,
		}, nil
	}
	// Single inequality: one bound is open.
	info := whereInfo{col: c.col}
	if c.cmp > 0 { // lower bound only
		info.cmp1, info.lit1 = c.cmp, c.lit
		info.cmp2 = btree.CMP_LE // upper bound is open (nil lit2 → empty key)
	} else { // upper bound only
		info.cmp1 = btree.CMP_GE // lower bound is open (nil lit1 → empty key)
		info.cmp2, info.lit2 = c.cmp, c.lit
	}
	return info, nil
}

// buildScanKey builds the Scanner key record for a column+literal pair.
// A nil lit means "unbounded": returns an empty Record which encodes to just
// the table prefix, acting as ±infinity in the B-tree key space.
func buildScanKey(col string, lit *LiteralExpr) table.Record {
	if lit == nil {
		return table.Record{} // empty → prefix-only key covers the entire table
	}
	v := literalToValue(lit)
	return table.Record{Cols: []string{col}, Vals: []table.Value{v}}
}

// runScan opens an ascending range scan [key1, key2] and collects all rows.
func runScan(db *table.DB, tbl string, cmp1, cmp2 int, key1, key2 table.Record) ([]table.Record, error) {
	sc := &table.Scanner{Cmp1: cmp1, Cmp2: cmp2, Key1: key1, Key2: key2}
	if err := db.Scan(tbl, sc); err != nil {
		return nil, err
	}
	defer sc.Close()
	var rows []table.Record
	for ; sc.Valid(); sc.Next() {
		var rec table.Record
		sc.Deref(&rec)
		rows = append(rows, rec)
	}
	return rows, nil
}

// compareValues returns -1, 0, or 1 for a < b, a == b, a > b.
func compareValues(a, b table.Value) int {
	if a.Type == table.TYPE_INT64 {
		switch {
		case a.I64 < b.I64:
			return -1
		case a.I64 > b.I64:
			return 1
		default:
			return 0
		}
	}
	return bytes.Compare(a.Str, b.Str)
}

// sortRows sorts rows in place according to the ORDER BY clauses.
func sortRows(rows []table.Record, orderBy []OrderClause) {
	sort.SliceStable(rows, func(i, j int) bool {
		for _, oc := range orderBy {
			vi := rows[i].Get(oc.Column)
			vj := rows[j].Get(oc.Column)
			if vi == nil || vj == nil {
				continue
			}
			cmp := compareValues(*vi, *vj)
			if cmp == 0 {
				continue
			}
			if oc.Desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return false
	})
}

// projectRows trims each row to only the requested columns, in the order given.
func projectRows(rows []table.Record, cols []string) []table.Record {
	out := make([]table.Record, len(rows))
	for i, row := range rows {
		for _, col := range cols {
			if v := row.Get(col); v != nil {
				out[i].Cols = append(out[i].Cols, col)
				out[i].Vals = append(out[i].Vals, *v)
			}
		}
	}
	return out
}

// addWhereToRecord extracts column=value pairs from a WHERE expression (must
// be "col = lit" equalities) and appends them to rec. Used by UPDATE/DELETE to
// supply PK columns without a separate schema lookup.
func addWhereToRecord(rec *table.Record, expr Expr) error {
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
	if v.Type == table.TYPE_INT64 {
		rec.AddInt64(colExpr.Name, v.I64)
	} else {
		rec.AddStr(colExpr.Name, v.Str)
	}
	return nil
}

// --- Statement executors ---

func execSelect(db *table.DB, s *SelectStmt) (*Result, error) {
	tdef, err := db.TableDef(s.Table)
	if err != nil {
		return nil, err
	}
	pkCol := tdef.Indexes[0][0]

	info, err := analyzeWhere(s.Where, pkCol)
	if err != nil {
		return nil, err
	}

	// Collect matching rows.
	var rows []table.Record
	switch {
	case info.isNone:
		// Full table scan: empty keys cover the entire table.
		rows, err = runScan(db, s.Table, btree.CMP_GE, btree.CMP_LE, table.Record{}, table.Record{})
	case info.isPKPoint && len(tdef.Indexes[0]) == 1:
		rec := buildScanKey(pkCol, info.lit1)
		var ok bool
		ok, err = db.Get(s.Table, &rec)
		if err == nil && ok {
			rows = []table.Record{rec}
		}
	default:
		// Range scan (primary or secondary index, single or double bound).
		key1 := buildScanKey(info.col, info.lit1)
		key2 := buildScanKey(info.col, info.lit2)
		rows, err = runScan(db, s.Table, info.cmp1, info.cmp2, key1, key2)
	}
	if err != nil {
		return nil, err
	}

	// ORDER BY — sort in memory after collection.
	if len(s.OrderBy) > 0 {
		sortRows(rows, s.OrderBy)
	}

	// Column projection — trim to requested columns unless SELECT *.
	if !(len(s.Columns) == 1 && s.Columns[0] == "*") {
		rows = projectRows(rows, s.Columns)
	}

	return &Result{Rows: rows}, nil
}

func execInsert(db *table.DB, s *InsertStmt) (*Result, error) {
	cols := s.Columns
	if len(cols) == 0 {
		// No column list: map values to table columns in schema order.
		tdef, err := db.TableDef(s.Table)
		if err != nil {
			return nil, err
		}
		cols = tdef.Cols
	}
	if len(cols) != len(s.Values) {
		return nil, fmt.Errorf("INSERT: %d columns but %d values", len(cols), len(s.Values))
	}

	var rec table.Record
	for i, col := range cols {
		lit, ok := s.Values[i].(*LiteralExpr)
		if !ok {
			return nil, fmt.Errorf("INSERT values must be literals")
		}
		v := literalToValue(lit)
		if v.Type == table.TYPE_INT64 {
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

// setRecordCol overwrites the value for col in rec if the column already
// exists, otherwise appends it. This lets SET assignments overlay a fetched
// row without creating duplicate column entries.
func setRecordCol(rec *table.Record, col string, val table.Value) {
	for i, c := range rec.Cols {
		if c == col {
			rec.Vals[i] = val
			return
		}
	}
	rec.Cols = append(rec.Cols, col)
	rec.Vals = append(rec.Vals, val)
}

func execUpdate(db *table.DB, s *UpdateStmt) (*Result, error) {
	if s.Where == nil {
		return nil, fmt.Errorf("UPDATE without WHERE is not supported")
	}

	// 1. Build a PK-only key record from the WHERE clause.
	var key table.Record
	if err := addWhereToRecord(&key, s.Where); err != nil {
		return nil, err
	}

	// 2. Fetch the existing full row so we have every column for the write.
	rec := key
	ok, err := db.Get(s.Table, &rec)
	if err != nil {
		return nil, err
	}
	if !ok {
		return &Result{Affected: 0}, nil
	}

	// 3. Overlay only the SET columns onto the fetched row.
	for _, asgn := range s.Set {
		lit, ok := asgn.Value.(*LiteralExpr)
		if !ok {
			return nil, fmt.Errorf("UPDATE SET values must be literals")
		}
		setRecordCol(&rec, asgn.Column, literalToValue(lit))
	}

	// 4. Write back the merged complete row.
	ok, err = db.Update(s.Table, rec)
	if err != nil {
		return nil, err
	}
	affected := 0
	if ok {
		affected = 1
	}
	return &Result{Affected: affected}, nil
}

func execDelete(db *table.DB, s *DeleteStmt) (*Result, error) {
	if s.Where == nil {
		return nil, fmt.Errorf("DELETE without WHERE is not supported")
	}
	var rec table.Record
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

func execCreate(db *table.DB, s *CreateStmt) (*Result, error) {
	if len(s.Columns) == 0 {
		return nil, fmt.Errorf("CREATE TABLE: must have at least one column")
	}
	tdef := &table.TableDef{Name: s.Table}
	for _, cd := range s.Columns {
		t, err := parseColType(cd.Type)
		if err != nil {
			return nil, err
		}
		tdef.Cols = append(tdef.Cols, cd.Name)
		tdef.Types = append(tdef.Types, t)
	}

	// Determine primary key columns.
	var pkCols []string
	if len(s.PrimaryKey) > 0 {
		// Validate: the engine requires PK columns to be the leading columns
		// of the table in the exact order declared.
		for i, pkCol := range s.PrimaryKey {
			if i >= len(s.Columns) || s.Columns[i].Name != pkCol {
				return nil, fmt.Errorf("CREATE TABLE: primary key column %q must be declared at position %d (PK columns must be the leading columns in order)", pkCol, i+1)
			}
		}
		pkCols = s.PrimaryKey
	} else {
		pkCols = []string{s.Columns[0].Name}
	}
	tdef.Indexes = [][]string{pkCols}

	// Columns marked INDEXED that are not part of the PK become secondary indexes.
	pkSet := make(map[string]bool, len(pkCols))
	for _, c := range pkCols {
		pkSet[c] = true
	}
	for _, cd := range s.Columns {
		if cd.Indexed && !pkSet[cd.Name] {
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
		return table.TYPE_INT64, nil
	case "BYTES":
		return table.TYPE_BYTES, nil
	default:
		return 0, fmt.Errorf("unknown column type %q (supported: INT64, BYTES)", typ)
	}
}
