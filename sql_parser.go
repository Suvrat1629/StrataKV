package stratakv

import (
	"fmt"
	"strconv"
	"strings"
)

// Stmt is implemented by all statement types.
type Stmt interface {
	stmtNode()
}

func (*SelectStmt) stmtNode() {}
func (*InsertStmt) stmtNode() {}
func (*UpdateStmt) stmtNode() {}
func (*DeleteStmt) stmtNode() {}
func (*CreateStmt) stmtNode() {}

// Parser holds the token stream and the current read position.
type Parser struct {
	tokens []Token
	pos    int
}

func newParser(tokens []Token) *Parser {
	return &Parser{tokens: tokens}
}

func (p *Parser) peek() Token {
	if p.pos >= len(p.tokens) {
		return Token{Type: EOF}
	}
	return p.tokens[p.pos]
}

func (p *Parser) advance() Token {
	tok := p.peek()
	if tok.Type != EOF {
		p.pos++
	}
	return tok
}

func (p *Parser) expect(tt TokenType) (Token, error) {
	tok := p.advance()
	if tok.Type != tt {
		return tok, fmt.Errorf("expected %s, got %s %q at line %d col %d",
			tt, tok.Type, tok.Literal, tok.Line, tok.Col)
	}
	return tok, nil
}

// Parse tokenizes input and returns the parsed statement.
func Parse(input string) (Stmt, error) {
	tokens, err := Tokenize(input)
	if err != nil {
		return nil, err
	}
	p := newParser(tokens)
	stmt, err := p.parseStmt()
	if err != nil {
		return nil, err
	}
	if p.peek().Type == SEMI {
		p.advance()
	}
	if p.peek().Type != EOF {
		tok := p.peek()
		return nil, fmt.Errorf("unexpected token %s %q at line %d col %d",
			tok.Type, tok.Literal, tok.Line, tok.Col)
	}
	return stmt, nil
}

func (p *Parser) parseStmt() (Stmt, error) {
	switch p.peek().Type {
	case SELECT:
		return p.parseSelect()
	case INSERT:
		return p.parseInsert()
	case UPDATE:
		return p.parseUpdate()
	case DELETE:
		return p.parseDelete()
	case CREATE:
		return p.parseCreate()
	default:
		tok := p.peek()
		return nil, fmt.Errorf("expected statement keyword, got %s %q at line %d col %d",
			tok.Type, tok.Literal, tok.Line, tok.Col)
	}
}

// --- SELECT ---

func (p *Parser) parseSelect() (*SelectStmt, error) {
	p.advance() // consume SELECT

	var cols []string
	if p.peek().Type == STAR {
		p.advance()
		cols = []string{"*"}
	} else {
		col, err := p.expect(IDENT)
		if err != nil {
			return nil, err
		}
		cols = append(cols, col.Literal)
		for p.peek().Type == COMMA {
			p.advance()
			col, err = p.expect(IDENT)
			if err != nil {
				return nil, err
			}
			cols = append(cols, col.Literal)
		}
	}

	if _, err := p.expect(FROM); err != nil {
		return nil, err
	}
	table, err := p.expect(IDENT)
	if err != nil {
		return nil, err
	}

	stmt := &SelectStmt{Columns: cols, Table: table.Literal}

	if p.peek().Type == WHERE {
		p.advance()
		stmt.Where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}

	if p.peek().Type == ORDER {
		p.advance()
		if _, err := p.expect(BY); err != nil {
			return nil, err
		}
		oc, err := p.parseOrderClause()
		if err != nil {
			return nil, err
		}
		stmt.OrderBy = append(stmt.OrderBy, oc)
		for p.peek().Type == COMMA {
			p.advance()
			oc, err = p.parseOrderClause()
			if err != nil {
				return nil, err
			}
			stmt.OrderBy = append(stmt.OrderBy, oc)
		}
	}

	return stmt, nil
}

func (p *Parser) parseOrderClause() (OrderClause, error) {
	col, err := p.expect(IDENT)
	if err != nil {
		return OrderClause{}, err
	}
	oc := OrderClause{Column: col.Literal}
	switch p.peek().Type {
	case DESC:
		p.advance()
		oc.Desc = true
	case ASC:
		p.advance()
	}
	return oc, nil
}

// --- INSERT ---

func (p *Parser) parseInsert() (*InsertStmt, error) {
	p.advance() // consume INSERT
	if _, err := p.expect(INTO); err != nil {
		return nil, err
	}
	table, err := p.expect(IDENT)
	if err != nil {
		return nil, err
	}
	stmt := &InsertStmt{Table: table.Literal}

	// optional column list: INSERT INTO t (a, b) VALUES ...
	if p.peek().Type == LPAREN {
		p.advance()
		col, err := p.expect(IDENT)
		if err != nil {
			return nil, err
		}
		stmt.Columns = append(stmt.Columns, col.Literal)
		for p.peek().Type == COMMA {
			p.advance()
			col, err = p.expect(IDENT)
			if err != nil {
				return nil, err
			}
			stmt.Columns = append(stmt.Columns, col.Literal)
		}
		if _, err := p.expect(RPAREN); err != nil {
			return nil, err
		}
	}

	if _, err := p.expect(VALUES); err != nil {
		return nil, err
	}
	if _, err := p.expect(LPAREN); err != nil {
		return nil, err
	}
	val, err := p.parseOperand()
	if err != nil {
		return nil, err
	}
	stmt.Values = append(stmt.Values, val)
	for p.peek().Type == COMMA {
		p.advance()
		val, err = p.parseOperand()
		if err != nil {
			return nil, err
		}
		stmt.Values = append(stmt.Values, val)
	}
	if _, err := p.expect(RPAREN); err != nil {
		return nil, err
	}
	return stmt, nil
}

// --- UPDATE ---

func (p *Parser) parseUpdate() (*UpdateStmt, error) {
	p.advance() // consume UPDATE
	table, err := p.expect(IDENT)
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(SET); err != nil {
		return nil, err
	}
	stmt := &UpdateStmt{Table: table.Literal}

	asgn, err := p.parseAssignment()
	if err != nil {
		return nil, err
	}
	stmt.Set = append(stmt.Set, asgn)
	for p.peek().Type == COMMA {
		p.advance()
		asgn, err = p.parseAssignment()
		if err != nil {
			return nil, err
		}
		stmt.Set = append(stmt.Set, asgn)
	}

	if p.peek().Type == WHERE {
		p.advance()
		stmt.Where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	return stmt, nil
}

func (p *Parser) parseAssignment() (Assignment, error) {
	col, err := p.expect(IDENT)
	if err != nil {
		return Assignment{}, err
	}
	if _, err := p.expect(EQ); err != nil {
		return Assignment{}, err
	}
	val, err := p.parseOperand()
	if err != nil {
		return Assignment{}, err
	}
	return Assignment{Column: col.Literal, Value: val}, nil
}

// --- DELETE ---

func (p *Parser) parseDelete() (*DeleteStmt, error) {
	p.advance() // consume DELETE
	if _, err := p.expect(FROM); err != nil {
		return nil, err
	}
	table, err := p.expect(IDENT)
	if err != nil {
		return nil, err
	}
	stmt := &DeleteStmt{Table: table.Literal}
	if p.peek().Type == WHERE {
		p.advance()
		var err error
		stmt.Where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	return stmt, nil
}

// --- CREATE TABLE ---

func (p *Parser) parseCreate() (*CreateStmt, error) {
	p.advance() // consume CREATE
	if _, err := p.expect(TABLE); err != nil {
		return nil, err
	}
	table, err := p.expect(IDENT)
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(LPAREN); err != nil {
		return nil, err
	}
	stmt := &CreateStmt{Table: table.Literal}

	for {
		if p.peek().Type == PRIMARY {
			// Table-level constraint: PRIMARY KEY (col, col, ...)
			p.advance()
			if _, err := p.expect(KEY); err != nil {
				return nil, err
			}
			if _, err := p.expect(LPAREN); err != nil {
				return nil, err
			}
			pkCol, err := p.expect(IDENT)
			if err != nil {
				return nil, err
			}
			stmt.PrimaryKey = append(stmt.PrimaryKey, pkCol.Literal)
			for p.peek().Type == COMMA {
				p.advance()
				pkCol, err = p.expect(IDENT)
				if err != nil {
					return nil, err
				}
				stmt.PrimaryKey = append(stmt.PrimaryKey, pkCol.Literal)
			}
			if _, err := p.expect(RPAREN); err != nil {
				return nil, err
			}
		} else {
			// Column definition, with optional inline PRIMARY KEY suffix.
			cd, err := p.parseColumnDef()
			if err != nil {
				return nil, err
			}
			if p.peek().Type == PRIMARY {
				// Inline: col TYPE PRIMARY KEY
				p.advance() // consume PRIMARY
				if _, err := p.expect(KEY); err != nil {
					return nil, err
				}
				stmt.PrimaryKey = append(stmt.PrimaryKey, cd.Name)
			}
			stmt.Columns = append(stmt.Columns, cd)
		}
		if p.peek().Type != COMMA {
			break
		}
		p.advance() // consume comma
	}

	if _, err := p.expect(RPAREN); err != nil {
		return nil, err
	}
	return stmt, nil
}

func (p *Parser) parseColumnDef() (ColumnDef, error) {
	name, err := p.expect(IDENT)
	if err != nil {
		return ColumnDef{}, err
	}
	typTok, err := p.expect(IDENT)
	if err != nil {
		return ColumnDef{}, err
	}
	cd := ColumnDef{Name: name.Literal, Type: typTok.Literal}
	if p.peek().Type == IDENT && strings.EqualFold(p.peek().Literal, "indexed") {
		p.advance()
		cd.Indexed = true
	}
	return cd, nil
}

// --- Expression parsing (lowest precedence first) ---

func (p *Parser) parseExpr() (Expr, error) {
	return p.parseAnd()
}

func (p *Parser) parseAnd() (Expr, error) {
	left, err := p.parseComparison()
	if err != nil {
		return nil, err
	}
	for p.peek().Type == AND {
		p.advance()
		right, err := p.parseComparison()
		if err != nil {
			return nil, err
		}
		left = &BinaryExpr{Left: left, Op: "AND", Right: right}
	}
	return left, nil
}

func (p *Parser) parseComparison() (Expr, error) {
	left, err := p.parseOperand()
	if err != nil {
		return nil, err
	}
	switch p.peek().Type {
	case EQ, LT, GT, LTE, GTE:
		op := p.advance()
		right, err := p.parseOperand()
		if err != nil {
			return nil, err
		}
		return &BinaryExpr{Left: left, Op: op.Literal, Right: right}, nil
	}
	return left, nil
}

func (p *Parser) parseOperand() (Expr, error) {
	tok := p.peek()
	switch tok.Type {
	case IDENT:
		p.advance()
		return &ColumnExpr{Name: tok.Literal}, nil
	case INT:
		p.advance()
		n, err := strconv.ParseInt(tok.Literal, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid integer %q at line %d col %d", tok.Literal, tok.Line, tok.Col)
		}
		return &LiteralExpr{Type: int(INT), Int: n}, nil
	case STRING:
		p.advance()
		return &LiteralExpr{Type: int(STRING), Str: tok.Literal}, nil
	default:
		return nil, fmt.Errorf("expected operand, got %s %q at line %d col %d",
			tok.Type, tok.Literal, tok.Line, tok.Col)
	}
}
