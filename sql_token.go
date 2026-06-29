package stratakv

import (
	"fmt"
	"strings"
	"unicode"
)

type TokenType int

const (
	// keywords
	SELECT TokenType = iota
	FROM
	WHERE
	INSERT
	INTO
	VALUES
	UPDATE
	SET
	DELETE
	CREATE
	TABLE
	AND
	ORDER
	BY
	ASC
	DESC
	PRIMARY
	KEY

	// literals / identifiers
	IDENT
	INT
	STRING

	// operators
	EQ  // =
	LT  // <
	GT  // >
	LTE // <=
	GTE // >=

	// punctuation
	LPAREN // (
	RPAREN // )
	COMMA  // ,
	STAR   // *
	SEMI   // ;

	EOF
	ILLEGAL
)

var tokenTypeNames = map[TokenType]string{
	SELECT: "SELECT", FROM: "FROM", WHERE: "WHERE",
	INSERT: "INSERT", INTO: "INTO", VALUES: "VALUES",
	UPDATE: "UPDATE", SET: "SET", DELETE: "DELETE",
	CREATE: "CREATE", TABLE: "TABLE", AND: "AND",
	ORDER: "ORDER", BY: "BY", ASC: "ASC", DESC: "DESC",
	PRIMARY: "PRIMARY", KEY: "KEY",
	IDENT: "IDENT", INT: "INT", STRING: "STRING",
	EQ: "=", LT: "<", GT: ">", LTE: "<=", GTE: ">=",
	LPAREN: "(", RPAREN: ")", COMMA: ",", STAR: "*", SEMI: ";",
	EOF: "EOF", ILLEGAL: "ILLEGAL",
}

func (t TokenType) String() string {
	if s, ok := tokenTypeNames[t]; ok {
		return s
	}
	return "UNKNOWN"
}

var keywords = map[string]TokenType{
	"select": SELECT, "from": FROM, "where": WHERE,
	"insert": INSERT, "into": INTO, "values": VALUES,
	"update": UPDATE, "set": SET, "delete": DELETE,
	"create": CREATE, "table": TABLE, "and": AND,
	"order": ORDER, "by": BY, "asc": ASC, "desc": DESC,
	"primary": PRIMARY, "key": KEY,
}

type Token struct {
	Type    TokenType
	Literal string
	Line    int
	Col     int
}

type Lexer struct {
	input []rune
	pos   int
	line  int
	col   int
}

func NewLexer(input string) *Lexer {
	return &Lexer{input: []rune(input), pos: 0, line: 1, col: 1}
}

func (l *Lexer) peek() (rune, bool) {
	if l.pos >= len(l.input) {
		return 0, false
	}
	return l.input[l.pos], true
}

func (l *Lexer) advance() rune {
	ch := l.input[l.pos]
	l.pos++
	if ch == '\n' {
		l.line++
		l.col = 1
	} else {
		l.col++
	}
	return ch
}

func (l *Lexer) skipWhitespace() {
	for {
		ch, ok := l.peek()
		if !ok || !unicode.IsSpace(ch) {
			break
		}
		l.advance()
	}
}

func (l *Lexer) NextToken() Token {
	l.skipWhitespace()

	line, col := l.line, l.col

	ch, ok := l.peek()
	if !ok {
		return Token{Type: EOF, Literal: "", Line: line, Col: col}
	}

	switch {
	case unicode.IsLetter(ch) || ch == '_':
		return l.readIdent(line, col)
	case unicode.IsDigit(ch):
		return l.readInt(line, col)
	case ch == '\'':
		return l.readString(line, col)
	case ch == '<':
		l.advance()
		if next, ok2 := l.peek(); ok2 && next == '=' {
			l.advance()
			return Token{Type: LTE, Literal: "<=", Line: line, Col: col}
		}
		return Token{Type: LT, Literal: "<", Line: line, Col: col}
	case ch == '>':
		l.advance()
		if next, ok2 := l.peek(); ok2 && next == '=' {
			l.advance()
			return Token{Type: GTE, Literal: ">=", Line: line, Col: col}
		}
		return Token{Type: GT, Literal: ">", Line: line, Col: col}
	case ch == '=':
		l.advance()
		return Token{Type: EQ, Literal: "=", Line: line, Col: col}
	case ch == '(':
		l.advance()
		return Token{Type: LPAREN, Literal: "(", Line: line, Col: col}
	case ch == ')':
		l.advance()
		return Token{Type: RPAREN, Literal: ")", Line: line, Col: col}
	case ch == ',':
		l.advance()
		return Token{Type: COMMA, Literal: ",", Line: line, Col: col}
	case ch == '*':
		l.advance()
		return Token{Type: STAR, Literal: "*", Line: line, Col: col}
	case ch == ';':
		l.advance()
		return Token{Type: SEMI, Literal: ";", Line: line, Col: col}
	default:
		l.advance()
		return Token{Type: ILLEGAL, Literal: string(ch), Line: line, Col: col}
	}
}

func (l *Lexer) readIdent(line, col int) Token {
	var sb strings.Builder
	for {
		ch, ok := l.peek()
		if !ok || (!unicode.IsLetter(ch) && !unicode.IsDigit(ch) && ch != '_') {
			break
		}
		sb.WriteRune(l.advance())
	}
	lit := sb.String()
	if tt, ok := keywords[strings.ToLower(lit)]; ok {
		return Token{Type: tt, Literal: strings.ToUpper(lit), Line: line, Col: col}
	}
	return Token{Type: IDENT, Literal: lit, Line: line, Col: col}
}

func (l *Lexer) readInt(line, col int) Token {
	var sb strings.Builder
	for {
		ch, ok := l.peek()
		if !ok || !unicode.IsDigit(ch) {
			break
		}
		sb.WriteRune(l.advance())
	}
	return Token{Type: INT, Literal: sb.String(), Line: line, Col: col}
}

func (l *Lexer) readString(line, col int) Token {
	l.advance() // consume opening '
	var sb strings.Builder
	for {
		ch, ok := l.peek()
		if !ok {
			return Token{Type: ILLEGAL, Literal: sb.String(), Line: line, Col: col}
		}
		if ch == '\'' {
			l.advance() // consume closing '
			break
		}
		sb.WriteRune(l.advance())
	}
	return Token{Type: STRING, Literal: sb.String(), Line: line, Col: col}
}

// Tokenize lexes the entire input and returns all tokens (excluding EOF) or an
// error if any ILLEGAL token is encountered.
func Tokenize(input string) ([]Token, error) {
	l := NewLexer(input)
	var tokens []Token
	for {
		tok := l.NextToken()
		if tok.Type == EOF {
			break
		}
		if tok.Type == ILLEGAL {
			return nil, fmt.Errorf("illegal character %q at line %d col %d", tok.Literal, tok.Line, tok.Col)
		}
		tokens = append(tokens, tok)
	}
	return tokens, nil
}
