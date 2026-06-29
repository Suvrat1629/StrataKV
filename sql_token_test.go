package stratakv

import (
	"testing"
)

type wantToken struct {
	typ TokenType
	lit string
}

func TestTokenize(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []wantToken
	}{
		{
			name:  "select with where",
			input: "SELECT name FROM users WHERE id = 5",
			want: []wantToken{
				{SELECT, "SELECT"},
				{IDENT, "name"},
				{FROM, "FROM"},
				{IDENT, "users"},
				{WHERE, "WHERE"},
				{IDENT, "id"},
				{EQ, "="},
				{INT, "5"},
			},
		},
		{
			name:  "insert with string literal",
			input: "INSERT INTO users VALUES (1, 'alice')",
			want: []wantToken{
				{INSERT, "INSERT"},
				{INTO, "INTO"},
				{IDENT, "users"},
				{VALUES, "VALUES"},
				{LPAREN, "("},
				{INT, "1"},
				{COMMA, ","},
				{STRING, "alice"},
				{RPAREN, ")"},
			},
		},
		{
			name:  "select star with range conditions",
			input: "SELECT * FROM users WHERE age >= 18 AND age <= 65",
			want: []wantToken{
				{SELECT, "SELECT"},
				{STAR, "*"},
				{FROM, "FROM"},
				{IDENT, "users"},
				{WHERE, "WHERE"},
				{IDENT, "age"},
				{GTE, ">="},
				{INT, "18"},
				{AND, "AND"},
				{IDENT, "age"},
				{LTE, "<="},
				{INT, "65"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Tokenize(tc.input)
			if err != nil {
				t.Fatalf("Tokenize error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("token count: got %d, want %d\ngot:  %v\nwant: %v", len(got), len(tc.want), got, tc.want)
			}
			for i, w := range tc.want {
				if got[i].Type != w.typ || got[i].Literal != w.lit {
					t.Errorf("token[%d]: got {%v %q}, want {%v %q}",
						i, got[i].Type, got[i].Literal, w.typ, w.lit)
				}
			}
		})
	}
}
