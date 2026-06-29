package stratakv

import (
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	intLit := func(n int64) *LiteralExpr { return &LiteralExpr{Type: int(INT), Int: n} }
	strLit := func(s string) *LiteralExpr { return &LiteralExpr{Type: int(STRING), Str: s} }
	col := func(name string) *ColumnExpr { return &ColumnExpr{Name: name} }
	cmp := func(l Expr, op string, r Expr) *BinaryExpr { return &BinaryExpr{Left: l, Op: op, Right: r} }

	cases := []struct {
		name    string
		input   string
		want    Stmt
		wantErr bool
	}{
		{
			name:  "select with eq where",
			input: "SELECT name FROM users WHERE id = 5",
			want: &SelectStmt{
				Columns: []string{"name"},
				Table:   "users",
				Where:   cmp(col("id"), "=", intLit(5)),
			},
		},
		{
			name:  "select star with AND where — checks precedence",
			input: "SELECT * FROM users WHERE age >= 18 AND age <= 65",
			want: &SelectStmt{
				Columns: []string{"*"},
				Table:   "users",
				// AND is root; comparisons are its children
				Where: cmp(
					cmp(col("age"), ">=", intLit(18)),
					"AND",
					cmp(col("age"), "<=", intLit(65)),
				),
			},
		},
		{
			name:  "insert with values",
			input: "INSERT INTO users VALUES (1, 'alice')",
			want: &InsertStmt{
				Table:  "users",
				Values: []Expr{intLit(1), strLit("alice")},
			},
		},
		{
			name:  "update with set and where",
			input: "UPDATE users SET name = 'bob' WHERE id = 5",
			want: &UpdateStmt{
				Table: "users",
				Set:   []Assignment{{Column: "name", Value: strLit("bob")}},
				Where: cmp(col("id"), "=", intLit(5)),
			},
		},
		{
			name:  "delete with where",
			input: "DELETE FROM users WHERE id = 5",
			want: &DeleteStmt{
				Table: "users",
				Where: cmp(col("id"), "=", intLit(5)),
			},
		},
		{
			name:    "malformed select missing columns",
			input:   "SELECT FROM users",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (stmt: %+v)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("AST mismatch\ngot:  %#v\nwant: %#v", got, tc.want)
			}
		})
	}
}
