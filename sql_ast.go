package stratakv

// Expr is implemented by all expression node types.
type Expr interface {
	exprNode()
}

// BinaryExpr represents a binary operation: Left Op Right (e.g. age >= 18).
type BinaryExpr struct {
	Left  Expr
	Op    string
	Right Expr
}

// ColumnExpr references a column by name.
type ColumnExpr struct {
	Name string
}

// LiteralExpr is a typed scalar literal.
// Type reuses the lexer's INT / STRING constants.
type LiteralExpr struct {
	Type int
	Int  int64
	Str  string
}

func (*BinaryExpr) exprNode()  {}
func (*ColumnExpr) exprNode()  {}
func (*LiteralExpr) exprNode() {}

// OrderClause describes a single ORDER BY column.
type OrderClause struct {
	Column string
	Desc   bool
}

// Assignment is a column = value pair used in UPDATE SET clauses.
type Assignment struct {
	Column string
	Value  Expr
}

// ColumnDef describes a column in a CREATE TABLE statement.
type ColumnDef struct {
	Name    string
	Type    string
	Indexed bool
}

// SelectStmt represents SELECT col, ... FROM table [WHERE expr] [ORDER BY ...].
type SelectStmt struct {
	Columns []string
	Table   string
	Where   Expr
	OrderBy []OrderClause
}

// InsertStmt represents INSERT INTO table [(cols)] VALUES (exprs).
type InsertStmt struct {
	Table   string
	Columns []string
	Values  []Expr
}

// UpdateStmt represents UPDATE table SET col=val [WHERE expr].
type UpdateStmt struct {
	Table string
	Set   []Assignment
	Where Expr
}

// DeleteStmt represents DELETE FROM table [WHERE expr].
type DeleteStmt struct {
	Table string
	Where Expr
}

// CreateStmt represents CREATE TABLE table (col type, ...).
// PrimaryKey holds the PK column names; empty means "first column" fallback.
type CreateStmt struct {
	Table      string
	Columns    []ColumnDef
	PrimaryKey []string
}
