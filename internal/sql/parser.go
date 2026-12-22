package sql

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Parse parses a single statement (a trailing semicolon is allowed).
func Parse(input string) (Statement, error) {
	stmts, err := ParseAll(input)
	if err != nil {
		return nil, err
	}
	if len(stmts) != 1 {
		return nil, &SyntaxError{0, fmt.Sprintf("expected one statement, got %d", len(stmts))}
	}
	return stmts[0], nil
}

// ParsePrepared parses a single statement and returns how many parameters it
// takes: the number of ? marks, or the highest n of its $n parameters.
func ParsePrepared(input string) (Statement, int, error) {
	toks, err := Lex(input)
	if err != nil {
		return nil, 0, err
	}
	p := &parser{toks: toks}
	stmts, err := p.script()
	if err != nil {
		return nil, 0, err
	}
	if len(stmts) != 1 {
		return nil, 0, &SyntaxError{0, fmt.Sprintf("expected one statement, got %d", len(stmts))}
	}
	return stmts[0], p.params, nil
}

// ParseAll parses a semicolon-separated script.
func ParseAll(input string) ([]Statement, error) {
	toks, err := Lex(input)
	if err != nil {
		return nil, err
	}
	return (&parser{toks: toks}).script()
}

func (p *parser) script() ([]Statement, error) {
	var out []Statement
	for {
		for p.acceptOp(";") {
		}
		if p.peek().Kind == TokEOF {
			return out, nil
		}
		p.params, p.paramStyle = 0, 0
		s, err := p.statement()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
		if p.peek().Kind != TokEOF && !p.acceptOp(";") {
			return nil, p.errorf("expected ; or end of input, got %s", p.peek())
		}
	}
}

// ParseExpr parses a standalone expression.
func ParseExpr(input string) (Expr, error) {
	toks, err := Lex(input)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	e, err := p.expr()
	if err != nil {
		return nil, err
	}
	if p.peek().Kind != TokEOF {
		return nil, p.errorf("unexpected %s after expression", p.peek())
	}
	return e, nil
}

// SplitStatements splits a script into statement strings at top-level
// semicolons (ignoring those in strings and comments). The REPL uses it to
// tell whether input is complete.
func SplitStatements(input string) (stmts []string, rest string) {
	start, i := 0, 0
	for i < len(input) {
		c := input[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := i + 1
			for j < len(input) {
				if input[j] == c {
					if j+1 < len(input) && input[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			i = j + 1
		case c == '-' && i+1 < len(input) && input[i+1] == '-':
			for i < len(input) && input[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(input) && input[i+1] == '*':
			end := strings.Index(input[i+2:], "*/")
			if end < 0 {
				i = len(input)
			} else {
				i += end + 4
			}
		case c == ';':
			if s := strings.TrimSpace(input[start:i]); s != "" {
				stmts = append(stmts, s)
			}
			i++
			start = i
		default:
			i++
		}
	}
	return stmts, input[min(start, len(input)):]
}

type parser struct {
	toks []Token
	pos  int
	// params is the number of parameters of the current statement and
	// paramStyle how they are written: '?', '$', or 0 before the first one.
	params     int
	paramStyle byte
}

// MaxParams is the highest parameter number a statement may use.
const MaxParams = 65535

// param consumes a parameter token. ? takes the next free number, so mixing
// it with explicit $n numbers would be ambiguous and is rejected.
func (p *parser) param() (Expr, error) {
	t := p.peek()
	style := byte('?')
	if t.Text != "" {
		style = '$'
	}
	if p.paramStyle != 0 && p.paramStyle != style {
		return nil, p.errorf("cannot mix ? and $n parameters in one statement")
	}
	n := p.params + 1
	if style == '$' {
		var err error
		if n, err = strconv.Atoi(t.Text); err != nil || n < 1 {
			n = MaxParams + 1
		}
	}
	if n > MaxParams {
		return nil, p.errorf("parameter numbers go from 1 to %d", MaxParams)
	}
	p.next()
	p.paramStyle = style
	p.params = max(p.params, n)
	return &Param{n}, nil
}

func (p *parser) peek() Token { return p.toks[p.pos] }

func (p *parser) peekAt(n int) Token {
	if p.pos+n < len(p.toks) {
		return p.toks[p.pos+n]
	}
	return p.toks[len(p.toks)-1]
}

func (p *parser) next() Token {
	t := p.toks[p.pos]
	if t.Kind != TokEOF {
		p.pos++
	}
	return t
}

func (p *parser) errorf(format string, args ...any) error {
	return &SyntaxError{p.peek().Pos, fmt.Sprintf(format, args...)}
}

func (p *parser) isKeyword(kw string) bool {
	t := p.peek()
	return t.Kind == TokKeyword && t.Text == kw
}

func (p *parser) acceptKeyword(kws ...string) bool {
	for i, kw := range kws {
		t := p.peekAt(i)
		if t.Kind != TokKeyword || t.Text != kw {
			return false
		}
	}
	p.pos += len(kws)
	return true
}

func (p *parser) expectKeyword(kws ...string) error {
	if !p.acceptKeyword(kws...) {
		return p.errorf("expected %s, got %s", strings.Join(kws, " "), p.peek())
	}
	return nil
}

func (p *parser) isOp(op string) bool {
	t := p.peek()
	return t.Kind == TokOp && t.Text == op
}

func (p *parser) acceptOp(op string) bool {
	if p.isOp(op) {
		p.pos++
		return true
	}
	return false
}

func (p *parser) expectOp(op string) error {
	if !p.acceptOp(op) {
		return p.errorf("expected %q, got %s", op, p.peek())
	}
	return nil
}

func (p *parser) ident() (string, error) {
	t := p.peek()
	if t.Kind == TokKeyword && nonReserved[t.Text] {
		p.pos++
		return strings.ToLower(t.Text), nil
	}
	if t.Kind != TokIdent {
		return "", p.errorf("expected identifier, got %s", t)
	}
	p.pos++
	return t.Text, nil
}

// nonReserved keywords may also be used as table and column names.
var nonReserved = map[string]bool{
	"KEY": true, "TRANSACTION": true, "WORK": true, "ANALYZE": true,
	"ADD": true, "COLUMN": true, "RENAME": true, "TO": true,
}

func (p *parser) identList() ([]string, error) {
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	var out []string
	for {
		id, err := p.ident()
		if err != nil {
			return nil, err
		}
		out = append(out, id)
		if !p.acceptOp(",") {
			break
		}
	}
	return out, p.expectOp(")")
}

func (p *parser) statement() (Statement, error) {
	t := p.peek()
	if t.Kind != TokKeyword {
		return nil, p.errorf("expected a statement, got %s", t)
	}
	switch t.Text {
	case "SELECT":
		return p.selectStmt()
	case "INSERT":
		return p.insert()
	case "UPDATE":
		return p.update()
	case "DELETE":
		return p.deleteStmt()
	case "CREATE":
		return p.create()
	case "DROP":
		return p.drop()
	case "ALTER":
		return p.alter()
	case "BEGIN":
		p.next()
		_ = p.acceptKeyword("TRANSACTION") || p.acceptKeyword("WORK")
		return &Begin{}, nil
	case "COMMIT":
		p.next()
		_ = p.acceptKeyword("TRANSACTION") || p.acceptKeyword("WORK")
		return &Commit{}, nil
	case "ROLLBACK":
		p.next()
		_ = p.acceptKeyword("TRANSACTION") || p.acceptKeyword("WORK")
		return &Rollback{}, nil
	case "EXPLAIN":
		p.next()
		analyze := p.acceptKeyword("ANALYZE")
		inner, err := p.statement()
		if err != nil {
			return nil, err
		}
		if _, ok := inner.(*Explain); ok {
			return nil, p.errorf("nested EXPLAIN")
		}
		return &Explain{Stmt: inner, Analyze: analyze}, nil
	case "ANALYZE":
		p.next()
		a := &Analyze{}
		if p.peek().Kind == TokIdent {
			a.Table, _ = p.ident()
		}
		return a, nil
	}
	return nil, p.errorf("unsupported statement %s", t)
}

func (p *parser) create() (Statement, error) {
	p.next() // CREATE
	if p.acceptKeyword("TABLE") {
		return p.createTable()
	}
	unique := p.acceptKeyword("UNIQUE")
	if p.acceptKeyword("INDEX") {
		return p.createIndex(unique)
	}
	return nil, p.errorf("expected TABLE or INDEX after CREATE")
}

func (p *parser) createTable() (Statement, error) {
	ct := &CreateTable{IfNotExists: p.acceptKeyword("IF", "NOT", "EXISTS")}
	var err error
	if ct.Name, err = p.ident(); err != nil {
		return nil, err
	}
	if err := p.expectOp("("); err != nil {
		return nil, err
	}
	for {
		if p.acceptKeyword("PRIMARY", "KEY") {
			if ct.PrimaryKey != nil {
				return nil, p.errorf("multiple primary keys")
			}
			if ct.PrimaryKey, err = p.identList(); err != nil {
				return nil, err
			}
		} else {
			col, err := p.columnDef()
			if err != nil {
				return nil, err
			}
			ct.Columns = append(ct.Columns, col)
		}
		if !p.acceptOp(",") {
			break
		}
	}
	if err := p.expectOp(")"); err != nil {
		return nil, err
	}
	if len(ct.Columns) == 0 {
		return nil, p.errorf("table needs at least one column")
	}
	return ct, nil
}

func (p *parser) columnDef() (ColumnDef, error) {
	var c ColumnDef
	var err error
	if c.Name, err = p.ident(); err != nil {
		return c, err
	}
	tt := p.next()
	if tt.Kind != TokIdent && tt.Kind != TokKeyword {
		return c, p.errorf("expected a type for column %s", c.Name)
	}
	if c.Type, err = types.ParseType(tt.Text); err != nil {
		return c, &SyntaxError{tt.Pos, err.Error()}
	}
	// Ignore a length like VARCHAR(255).
	if p.acceptOp("(") {
		for !p.acceptOp(")") {
			if p.peek().Kind == TokEOF {
				return c, p.errorf("unterminated type length")
			}
			p.next()
		}
	}
	for {
		switch {
		case p.acceptKeyword("PRIMARY", "KEY"):
			c.PrimaryKey = true
		case p.acceptKeyword("NOT", "NULL"):
			c.NotNull = true
		case p.acceptKeyword("NULL"):
		case p.acceptKeyword("UNIQUE"):
			c.Unique = true
		case p.acceptKeyword("DEFAULT"):
			if c.Default, err = p.unary(); err != nil {
				return c, err
			}
		default:
			return c, nil
		}
	}
}

func (p *parser) createIndex(unique bool) (Statement, error) {
	ci := &CreateIndex{Unique: unique, IfNotExists: p.acceptKeyword("IF", "NOT", "EXISTS")}
	var err error
	if ci.Name, err = p.ident(); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("ON"); err != nil {
		return nil, err
	}
	if ci.Table, err = p.ident(); err != nil {
		return nil, err
	}
	if ci.Columns, err = p.identList(); err != nil {
		return nil, err
	}
	return ci, nil
}

func (p *parser) alter() (Statement, error) {
	p.next() // ALTER
	if err := p.expectKeyword("TABLE"); err != nil {
		return nil, err
	}
	at := &AlterTable{}
	var err error
	if at.Name, err = p.ident(); err != nil {
		return nil, err
	}
	switch {
	case p.acceptKeyword("ADD"):
		_ = p.acceptKeyword("COLUMN")
		at.IfNotExists = p.acceptKeyword("IF", "NOT", "EXISTS")
		col, err := p.columnDef()
		if err != nil {
			return nil, err
		}
		at.AddColumn = &col
	case p.acceptKeyword("RENAME", "TO"):
		if at.NewName, err = p.ident(); err != nil {
			return nil, err
		}
	case p.acceptKeyword("RENAME"):
		_ = p.acceptKeyword("COLUMN")
		if at.RenameColumn, err = p.ident(); err != nil {
			return nil, err
		}
		if err := p.expectKeyword("TO"); err != nil {
			return nil, err
		}
		if at.NewName, err = p.ident(); err != nil {
			return nil, err
		}
	default:
		return nil, p.errorf("expected ADD COLUMN, RENAME COLUMN or RENAME TO after ALTER TABLE %s", at.Name)
	}
	return at, nil
}

func (p *parser) drop() (Statement, error) {
	p.next() // DROP
	switch {
	case p.acceptKeyword("TABLE"):
		d := &DropTable{IfExists: p.acceptKeyword("IF", "EXISTS")}
		var err error
		d.Name, err = p.ident()
		return d, err
	case p.acceptKeyword("INDEX"):
		d := &DropIndex{IfExists: p.acceptKeyword("IF", "EXISTS")}
		var err error
		d.Name, err = p.ident()
		return d, err
	}
	return nil, p.errorf("expected TABLE or INDEX after DROP")
}

func (p *parser) insert() (Statement, error) {
	p.next() // INSERT
	if err := p.expectKeyword("INTO"); err != nil {
		return nil, err
	}
	ins := &Insert{}
	var err error
	if ins.Table, err = p.ident(); err != nil {
		return nil, err
	}
	if p.isOp("(") {
		if ins.Columns, err = p.identList(); err != nil {
			return nil, err
		}
	}
	if p.isKeyword("SELECT") {
		ins.Select, err = p.selectStmt()
		return ins, err
	}
	if err := p.expectKeyword("VALUES"); err != nil {
		return nil, err
	}
	for {
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		row, err := p.exprList()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp(")"); err != nil {
			return nil, err
		}
		ins.Rows = append(ins.Rows, row)
		if !p.acceptOp(",") {
			return ins, nil
		}
	}
}

func (p *parser) update() (Statement, error) {
	p.next() // UPDATE
	u := &Update{}
	var err error
	if u.Table, err = p.ident(); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("SET"); err != nil {
		return nil, err
	}
	for {
		col, err := p.ident()
		if err != nil {
			return nil, err
		}
		if err := p.expectOp("="); err != nil {
			return nil, err
		}
		v, err := p.expr()
		if err != nil {
			return nil, err
		}
		u.Set = append(u.Set, Assignment{col, v})
		if !p.acceptOp(",") {
			break
		}
	}
	if p.acceptKeyword("WHERE") {
		if u.Where, err = p.expr(); err != nil {
			return nil, err
		}
	}
	return u, nil
}

func (p *parser) deleteStmt() (Statement, error) {
	p.next() // DELETE
	if err := p.expectKeyword("FROM"); err != nil {
		return nil, err
	}
	d := &Delete{}
	var err error
	if d.Table, err = p.ident(); err != nil {
		return nil, err
	}
	if p.acceptKeyword("WHERE") {
		if d.Where, err = p.expr(); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// selectStmt parses a full query: one or more SELECT cores joined by set
// operators, then ORDER BY / LIMIT / OFFSET for the whole result.
func (p *parser) selectStmt() (*Select, error) {
	s, err := p.selectCore()
	if err != nil {
		return nil, err
	}
	for {
		var op SetOp
		switch {
		case p.acceptKeyword("UNION"):
			op = Union
			if p.acceptKeyword("ALL") {
				op = UnionAll
			}
		case p.acceptKeyword("INTERSECT"):
			op = Intersect
		case p.acceptKeyword("EXCEPT"):
			op = Except
		}
		if op == 0 {
			break
		}
		core, err := p.selectCore()
		if err != nil {
			return nil, err
		}
		s.Compound = append(s.Compound, CompoundPart{Op: op, Select: core})
	}
	return s, p.orderLimit(s)
}

// selectCore parses SELECT ... [HAVING ...], without ORDER BY or LIMIT.
func (p *parser) selectCore() (*Select, error) {
	if err := p.expectKeyword("SELECT"); err != nil {
		return nil, err
	}
	s := &Select{}
	if p.acceptKeyword("DISTINCT") {
		s.Distinct = true
	} else {
		p.acceptKeyword("ALL")
	}
	for {
		it, err := p.selectItem()
		if err != nil {
			return nil, err
		}
		s.Items = append(s.Items, it)
		if !p.acceptOp(",") {
			break
		}
	}
	var err error
	if p.acceptKeyword("FROM") {
		if s.From, err = p.fromClause(); err != nil {
			return nil, err
		}
	}
	if p.acceptKeyword("WHERE") {
		if s.Where, err = p.expr(); err != nil {
			return nil, err
		}
	}
	if p.acceptKeyword("GROUP", "BY") {
		if s.GroupBy, err = p.exprList(); err != nil {
			return nil, err
		}
	}
	if p.acceptKeyword("HAVING") {
		if s.Having, err = p.expr(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (p *parser) orderLimit(s *Select) error {
	var err error
	if p.acceptKeyword("ORDER", "BY") {
		for {
			e, err := p.expr()
			if err != nil {
				return err
			}
			o := OrderItem{Expr: e}
			if p.acceptKeyword("DESC") {
				o.Desc = true
			} else {
				p.acceptKeyword("ASC")
			}
			s.OrderBy = append(s.OrderBy, o)
			if !p.acceptOp(",") {
				break
			}
		}
	}
	if p.acceptKeyword("LIMIT") {
		if s.Limit, err = p.expr(); err != nil {
			return err
		}
		if p.acceptOp(",") { // LIMIT offset, count
			s.Offset = s.Limit
			if s.Limit, err = p.expr(); err != nil {
				return err
			}
		}
	}
	if p.acceptKeyword("OFFSET") {
		if s.Offset, err = p.expr(); err != nil {
			return err
		}
	}
	return nil
}

func (p *parser) selectItem() (SelectItem, error) {
	if p.acceptOp("*") {
		return SelectItem{Star: true}, nil
	}
	if p.peek().Kind == TokIdent && p.peekAt(1).Text == "." && p.peekAt(2).Text == "*" && p.peekAt(2).Kind == TokOp {
		t := p.next().Text
		p.pos += 2
		return SelectItem{Star: true, StarTable: t}, nil
	}
	e, err := p.expr()
	if err != nil {
		return SelectItem{}, err
	}
	it := SelectItem{Expr: e}
	if p.acceptKeyword("AS") {
		if it.Alias, err = p.ident(); err != nil {
			return it, err
		}
	} else if p.peek().Kind == TokIdent {
		it.Alias, _ = p.ident()
	}
	return it, nil
}

func (p *parser) fromClause() (TableExpr, error) {
	left, err := p.tablePrimary()
	if err != nil {
		return nil, err
	}
	for {
		switch {
		case p.acceptOp(","):
			right, err := p.tablePrimary()
			if err != nil {
				return nil, err
			}
			left = &Join{Kind: JoinCross, Left: left, Right: right}
		case p.acceptKeyword("CROSS", "JOIN"):
			right, err := p.tablePrimary()
			if err != nil {
				return nil, err
			}
			left = &Join{Kind: JoinCross, Left: left, Right: right}
		case p.isKeyword("JOIN") || p.isKeyword("INNER") || p.isKeyword("LEFT"):
			kind := JoinInner
			if p.acceptKeyword("LEFT") {
				kind = JoinLeft
				p.acceptKeyword("OUTER")
			} else {
				p.acceptKeyword("INNER")
			}
			if err := p.expectKeyword("JOIN"); err != nil {
				return nil, err
			}
			right, err := p.tablePrimary()
			if err != nil {
				return nil, err
			}
			if err := p.expectKeyword("ON"); err != nil {
				return nil, err
			}
			on, err := p.expr()
			if err != nil {
				return nil, err
			}
			left = &Join{Kind: kind, Left: left, Right: right, On: on}
		default:
			return left, nil
		}
	}
}

func (p *parser) tablePrimary() (TableExpr, error) {
	if p.acceptOp("(") {
		if p.isKeyword("SELECT") {
			sel, err := p.selectStmt()
			if err != nil {
				return nil, err
			}
			if err := p.expectOp(")"); err != nil {
				return nil, err
			}
			p.acceptKeyword("AS")
			if p.peek().Kind != TokIdent {
				return nil, p.errorf("a subquery in FROM needs an alias")
			}
			alias, err := p.ident()
			return &DerivedTable{Select: sel, Alias: alias}, err
		}
		te, err := p.fromClause()
		if err != nil {
			return nil, err
		}
		return te, p.expectOp(")")
	}
	name, err := p.ident()
	if err != nil {
		return nil, err
	}
	ref := &TableRef{Name: name}
	if p.acceptKeyword("AS") {
		if ref.Alias, err = p.ident(); err != nil {
			return nil, err
		}
	} else if p.peek().Kind == TokIdent {
		ref.Alias, _ = p.ident()
	}
	return ref, nil
}

func (p *parser) exprList() ([]Expr, error) {
	var out []Expr
	for {
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		if !p.acceptOp(",") {
			return out, nil
		}
	}
}

// Expression grammar, lowest to highest precedence:
//
//	OR < AND < NOT < comparison/IS/IN/BETWEEN/LIKE < || < + - < * / % < unary
func (p *parser) expr() (Expr, error) { return p.orExpr() }

func (p *parser) orExpr() (Expr, error) {
	l, err := p.andExpr()
	if err != nil {
		return nil, err
	}
	for p.acceptKeyword("OR") {
		r, err := p.andExpr()
		if err != nil {
			return nil, err
		}
		l = &Binary{"OR", l, r}
	}
	return l, nil
}

func (p *parser) andExpr() (Expr, error) {
	l, err := p.notExpr()
	if err != nil {
		return nil, err
	}
	for p.acceptKeyword("AND") {
		r, err := p.notExpr()
		if err != nil {
			return nil, err
		}
		l = &Binary{"AND", l, r}
	}
	return l, nil
}

func (p *parser) notExpr() (Expr, error) {
	if p.acceptKeyword("NOT") {
		x, err := p.notExpr()
		if err != nil {
			return nil, err
		}
		return &Unary{"NOT", x}, nil
	}
	return p.comparison()
}

func (p *parser) comparison() (Expr, error) {
	l, err := p.concat()
	if err != nil {
		return nil, err
	}
	for {
		t := p.peek()
		switch {
		case t.Kind == TokOp && (t.Text == "=" || t.Text == "==" || t.Text == "<>" || t.Text == "!=" ||
			t.Text == "<" || t.Text == "<=" || t.Text == ">" || t.Text == ">="):
			p.next()
			op := t.Text
			switch op {
			case "==":
				op = "="
			case "!=":
				op = "<>"
			}
			r, err := p.concat()
			if err != nil {
				return nil, err
			}
			l = &Binary{op, l, r}
		case p.isKeyword("IS"):
			p.next()
			not := p.acceptKeyword("NOT")
			if err := p.expectKeyword("NULL"); err != nil {
				return nil, err
			}
			l = &IsNull{l, not}
		case p.isKeyword("NOT") && (p.peekAt(1).Text == "IN" || p.peekAt(1).Text == "BETWEEN" || p.peekAt(1).Text == "LIKE") && p.peekAt(1).Kind == TokKeyword:
			p.next()
			if l, err = p.postfixPredicate(l, true); err != nil {
				return nil, err
			}
		case p.isKeyword("IN") || p.isKeyword("BETWEEN") || p.isKeyword("LIKE"):
			if l, err = p.postfixPredicate(l, false); err != nil {
				return nil, err
			}
		default:
			return l, nil
		}
	}
}

func (p *parser) postfixPredicate(l Expr, not bool) (Expr, error) {
	switch p.next().Text {
	case "IN":
		if err := p.expectOp("("); err != nil {
			return nil, err
		}
		if p.isKeyword("SELECT") {
			sel, err := p.selectStmt()
			if err != nil {
				return nil, err
			}
			return &InSubquery{l, sel, not}, p.expectOp(")")
		}
		list, err := p.exprList()
		if err != nil {
			return nil, err
		}
		return &InList{l, list, not}, p.expectOp(")")
	case "BETWEEN":
		lo, err := p.concat()
		if err != nil {
			return nil, err
		}
		if err := p.expectKeyword("AND"); err != nil {
			return nil, err
		}
		hi, err := p.concat()
		if err != nil {
			return nil, err
		}
		return &Between{l, lo, hi, not}, nil
	default: // LIKE
		pat, err := p.concat()
		if err != nil {
			return nil, err
		}
		return &Like{l, pat, not}, nil
	}
}

func (p *parser) concat() (Expr, error) {
	l, err := p.additive()
	if err != nil {
		return nil, err
	}
	for p.acceptOp("||") {
		r, err := p.additive()
		if err != nil {
			return nil, err
		}
		l = &Binary{"||", l, r}
	}
	return l, nil
}

func (p *parser) additive() (Expr, error) {
	l, err := p.multiplicative()
	if err != nil {
		return nil, err
	}
	for p.isOp("+") || p.isOp("-") {
		op := p.next().Text
		r, err := p.multiplicative()
		if err != nil {
			return nil, err
		}
		l = &Binary{op, l, r}
	}
	return l, nil
}

func (p *parser) multiplicative() (Expr, error) {
	l, err := p.unary()
	if err != nil {
		return nil, err
	}
	for p.isOp("*") || p.isOp("/") || p.isOp("%") {
		op := p.next().Text
		r, err := p.unary()
		if err != nil {
			return nil, err
		}
		l = &Binary{op, l, r}
	}
	return l, nil
}

func (p *parser) unary() (Expr, error) {
	if p.isOp("-") || p.isOp("+") {
		op := p.next().Text
		// Fold signs into numeric literals so -5 is a constant.
		if t := p.peek(); t.Kind == TokInt || t.Kind == TokFloat {
			p.next()
			return numberLiteral(t, op == "-")
		}
		x, err := p.unary()
		if err != nil {
			return nil, err
		}
		if op == "+" {
			return x, nil
		}
		if lit, ok := x.(*Literal); ok && lit.Value.IsNumeric() {
			v, err := types.Negate(lit.Value)
			if err == nil {
				return &Literal{v}, nil
			}
		}
		return &Unary{"-", x}, nil
	}
	return p.primary()
}

func numberLiteral(t Token, neg bool) (Expr, error) {
	if t.Kind == TokInt {
		u, err := strconv.ParseUint(t.Text, 10, 64)
		if err == nil {
			switch {
			case neg && u == 1<<63:
				return &Literal{types.Int(math.MinInt64)}, nil
			case u <= math.MaxInt64:
				i := int64(u)
				if neg {
					i = -i
				}
				return &Literal{types.Int(i)}, nil
			}
		}
		// Too large for INTEGER: fall through to REAL.
	}
	f, err := strconv.ParseFloat(t.Text, 64)
	if err != nil || math.IsInf(f, 0) {
		return nil, &SyntaxError{t.Pos, fmt.Sprintf("number %s out of range", t.Text)}
	}
	if neg {
		f = -f
	}
	return &Literal{types.Float(f)}, nil
}

func (p *parser) primary() (Expr, error) {
	t := p.peek()
	if t.Kind == TokKeyword && nonReserved[t.Text] {
		t = Token{TokIdent, strings.ToLower(t.Text), t.Pos}
	}
	switch t.Kind {
	case TokInt, TokFloat:
		p.next()
		return numberLiteral(t, false)
	case TokString:
		p.next()
		return &Literal{types.Text(t.Text)}, nil
	case TokParam:
		return p.param()
	case TokOp:
		if t.Text == "(" {
			p.next()
			if p.isKeyword("SELECT") {
				sel, err := p.selectStmt()
				if err != nil {
					return nil, err
				}
				return &Subquery{sel}, p.expectOp(")")
			}
			e, err := p.expr()
			if err != nil {
				return nil, err
			}
			return e, p.expectOp(")")
		}
	case TokKeyword:
		switch t.Text {
		case "NULL":
			p.next()
			return &Literal{types.Null}, nil
		case "TRUE":
			p.next()
			return &Literal{types.Bool(true)}, nil
		case "FALSE":
			p.next()
			return &Literal{types.Bool(false)}, nil
		case "CASE":
			return p.caseExpr()
		case "EXISTS":
			p.next()
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			sel, err := p.selectStmt()
			if err != nil {
				return nil, err
			}
			return &Exists{sel}, p.expectOp(")")
		case "CAST":
			p.next()
			if err := p.expectOp("("); err != nil {
				return nil, err
			}
			x, err := p.expr()
			if err != nil {
				return nil, err
			}
			if err := p.expectKeyword("AS"); err != nil {
				return nil, err
			}
			tt := p.next()
			typ, err := types.ParseType(tt.Text)
			if err != nil {
				return nil, &SyntaxError{tt.Pos, err.Error()}
			}
			return &Cast{x, typ}, p.expectOp(")")
		}
	case TokIdent:
		p.next()
		if p.isOp("(") {
			return p.funcCall(strings.ToUpper(t.Text))
		}
		if p.acceptOp(".") {
			col, err := p.ident()
			if err != nil {
				return nil, err
			}
			return &ColumnRef{Table: t.Text, Column: col}, nil
		}
		return &ColumnRef{Column: t.Text}, nil
	}
	return nil, p.errorf("unexpected %s in expression", t)
}

func (p *parser) funcCall(name string) (Expr, error) {
	p.next() // (
	f := &FuncCall{Name: name}
	if p.acceptOp("*") {
		f.Star = true
		return f, p.expectOp(")")
	}
	if p.acceptOp(")") {
		return f, nil
	}
	f.Distinct = p.acceptKeyword("DISTINCT")
	args, err := p.exprList()
	if err != nil {
		return nil, err
	}
	f.Args = args
	return f, p.expectOp(")")
}

func (p *parser) caseExpr() (Expr, error) {
	p.next() // CASE
	c := &Case{}
	var err error
	if !p.isKeyword("WHEN") {
		if c.Operand, err = p.expr(); err != nil {
			return nil, err
		}
	}
	for p.acceptKeyword("WHEN") {
		cond, err := p.expr()
		if err != nil {
			return nil, err
		}
		if err := p.expectKeyword("THEN"); err != nil {
			return nil, err
		}
		res, err := p.expr()
		if err != nil {
			return nil, err
		}
		c.Whens = append(c.Whens, When{cond, res})
	}
	if len(c.Whens) == 0 {
		return nil, p.errorf("CASE needs at least one WHEN")
	}
	if p.acceptKeyword("ELSE") {
		if c.Else, err = p.expr(); err != nil {
			return nil, err
		}
	}
	return c, p.expectKeyword("END")
}
