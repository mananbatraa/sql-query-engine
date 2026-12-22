package sql

import (
	"strconv"
	"strings"

	"github.com/mananbatraa/sql-query-engine/internal/types"
)

// Statement is a parsed SQL statement. String renders canonical SQL that
// parses back to an equal statement.
type Statement interface {
	stmt()
	String() string
}

// Expr is a scalar expression.
type Expr interface {
	expr()
	String() string
}

// ColumnDef is one column in CREATE TABLE.
type ColumnDef struct {
	Name       string
	Type       types.Type
	NotNull    bool
	PrimaryKey bool
	Unique     bool
	Default    Expr
}

// CreateTable is CREATE TABLE.
type CreateTable struct {
	Name        string
	IfNotExists bool
	Columns     []ColumnDef
	PrimaryKey  []string // table-level PRIMARY KEY (a, b)
}

// AlterTable is ALTER TABLE with exactly one action: ADD COLUMN,
// RENAME COLUMN or RENAME TO.
type AlterTable struct {
	Name string
	// AddColumn is set for ADD [COLUMN] [IF NOT EXISTS] <column definition>.
	AddColumn   *ColumnDef
	IfNotExists bool
	// RenameColumn and NewName are set for RENAME [COLUMN] a TO b.
	RenameColumn string
	// NewName is the new table name (RENAME TO) or column name (RENAME COLUMN).
	NewName string
}

// DropTable is DROP TABLE.
type DropTable struct {
	Name     string
	IfExists bool
}

// CreateIndex is CREATE [UNIQUE] INDEX.
type CreateIndex struct {
	Name        string
	Table       string
	Columns     []string
	Unique      bool
	IfNotExists bool
}

// DropIndex is DROP INDEX.
type DropIndex struct {
	Name     string
	IfExists bool
}

// Insert is INSERT INTO ... VALUES or INSERT INTO ... SELECT.
type Insert struct {
	Table   string
	Columns []string
	Rows    [][]Expr
	Select  *Select
}

// Assignment is col = expr in UPDATE.
type Assignment struct {
	Column string
	Value  Expr
}

// Update is UPDATE.
type Update struct {
	Table string
	Set   []Assignment
	Where Expr
}

// Delete is DELETE.
type Delete struct {
	Table string
	Where Expr
}

// SelectItem is one entry of the select list.
type SelectItem struct {
	Expr      Expr   // nil for * and t.*
	Alias     string // AS alias
	Star      bool   // * or t.*
	StarTable string // t for t.*
}

// OrderItem is one ORDER BY term.
type OrderItem struct {
	Expr Expr
	Desc bool
}

// SetOp combines the rows of two queries.
type SetOp uint8

// Set operations. UNION, INTERSECT and EXCEPT remove duplicates; UNION ALL
// keeps them.
const (
	Union SetOp = iota + 1
	UnionAll
	Intersect
	Except
)

func (o SetOp) String() string {
	return [...]string{"", "UNION", "UNION ALL", "INTERSECT", "EXCEPT"}[o]
}

// CompoundPart is one "op SELECT core" after the first core of a compound
// query.
type CompoundPart struct {
	Op     SetOp
	Select *Select // a core: no ORDER BY, LIMIT or OFFSET of its own
}

// Select is a SELECT query. When Compound is non-empty, the query is
// "core op core op ...", evaluated left to right, and OrderBy, Limit and
// Offset apply to the combined result.
type Select struct {
	Compound []CompoundPart
	Distinct bool
	Items    []SelectItem
	From     TableExpr // nil for SELECT without FROM
	Where    Expr
	GroupBy  []Expr
	Having   Expr
	OrderBy  []OrderItem
	Limit    Expr
	Offset   Expr
}

// TableExpr is a FROM-clause item.
type TableExpr interface {
	tableExpr()
	String() string
}

// TableRef names a base table.
type TableRef struct {
	Name  string
	Alias string
}

// DerivedTable is a parenthesized SELECT in FROM: (SELECT ...) AS alias.
type DerivedTable struct {
	Select *Select
	Alias  string
}

// JoinKind is the type of join.
type JoinKind uint8

// Join kinds.
const (
	JoinInner JoinKind = iota
	JoinLeft
	JoinCross
	// JoinSemi and JoinAnti never come from the parser: the planner uses them
	// for decorrelated EXISTS / IN (semi) and NOT EXISTS (anti) subqueries.
	JoinSemi
	JoinAnti
)

// Join combines two table expressions.
type Join struct {
	Kind        JoinKind
	Left, Right TableExpr
	On          Expr // nil for CROSS JOIN and comma joins
}

// Begin, Commit and Rollback control transactions.
type (
	Begin    struct{}
	Commit   struct{}
	Rollback struct{}
)

// Explain shows the plan for a statement; Analyze also runs it.
type Explain struct {
	Stmt    Statement
	Analyze bool
}

// Analyze collects planner statistics for one table or all tables.
type Analyze struct {
	Table string
}

// Expressions.
type (
	// Literal is a constant.
	Literal struct{ Value types.Value }
	// Param is a bind parameter, numbered from 1. The parser numbers each ?
	// by its position in the statement; it renders as $n.
	Param struct{ N int }
	// ColumnRef is [table.]column.
	ColumnRef struct{ Table, Column string }
	// Unary is NOT x or -x.
	Unary struct {
		Op string // "NOT", "-", "+"
		X  Expr
	}
	// Binary is a binary operator: arithmetic, comparison, AND, OR, ||.
	Binary struct {
		Op   string
		L, R Expr
	}
	// IsNull is x IS [NOT] NULL.
	IsNull struct {
		X   Expr
		Not bool
	}
	// Between is x [NOT] BETWEEN lo AND hi.
	Between struct {
		X, Lo, Hi Expr
		Not       bool
	}
	// InList is x [NOT] IN (a, b, ...).
	InList struct {
		X    Expr
		List []Expr
		Not  bool
	}
	// Like is x [NOT] LIKE pattern.
	Like struct {
		X, Pattern Expr
		Not        bool
	}
	// FuncCall is name(args), name(*) or name(DISTINCT x).
	FuncCall struct {
		Name     string // upper-cased
		Args     []Expr
		Star     bool
		Distinct bool
	}
	// Case is CASE [operand] WHEN ... THEN ... [ELSE ...] END.
	Case struct {
		Operand Expr
		Whens   []When
		Else    Expr
	}
	// When is one WHEN/THEN arm.
	When struct{ Cond, Result Expr }
	// Cast is CAST(x AS type).
	Cast struct {
		X    Expr
		Type types.Type
	}
	// Subquery is a scalar subquery: (SELECT ...). It yields the single
	// column of its single row, NULL for no rows, and an error for more.
	Subquery struct{ Select *Select }
	// Exists is EXISTS (SELECT ...).
	Exists struct{ Select *Select }
	// InSubquery is x [NOT] IN (SELECT ...).
	InSubquery struct {
		X      Expr
		Select *Select
		Not    bool
	}
)

func (*CreateTable) stmt() {}
func (*DropTable) stmt()   {}
func (*AlterTable) stmt()  {}
func (*CreateIndex) stmt() {}
func (*DropIndex) stmt()   {}
func (*Insert) stmt()      {}
func (*Update) stmt()      {}
func (*Delete) stmt()      {}
func (*Select) stmt()      {}
func (*Begin) stmt()       {}
func (*Commit) stmt()      {}
func (*Rollback) stmt()    {}
func (*Explain) stmt()     {}
func (*Analyze) stmt()     {}

func (*TableRef) tableExpr()     {}
func (*Join) tableExpr()         {}
func (*DerivedTable) tableExpr() {}

func (*Literal) expr()    {}
func (*Param) expr()      {}
func (*ColumnRef) expr()  {}
func (*Unary) expr()      {}
func (*Binary) expr()     {}
func (*IsNull) expr()     {}
func (*Between) expr()    {}
func (*InList) expr()     {}
func (*Like) expr()       {}
func (*FuncCall) expr()   {}
func (*Case) expr()       {}
func (*Cast) expr()       {}
func (*Subquery) expr()   {}
func (*Exists) expr()     {}
func (*InSubquery) expr() {}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

// QuoteIdent quotes an identifier when it is not a plain lower-case name.
func QuoteIdent(s string) string {
	plain := s != ""
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '_' && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			plain = false
			break
		}
	}
	if plain && !keywords[strings.ToUpper(s)] {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func joinIdents(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = QuoteIdent(n)
	}
	return strings.Join(q, ", ")
}

func joinExprs(es []Expr) string {
	s := make([]string, len(es))
	for i, e := range es {
		s[i] = e.String()
	}
	return strings.Join(s, ", ")
}

func (s *CreateTable) String() string {
	var b strings.Builder
	b.WriteString("CREATE TABLE ")
	if s.IfNotExists {
		b.WriteString("IF NOT EXISTS ")
	}
	b.WriteString(QuoteIdent(s.Name) + " (")
	for i, c := range s.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		writeColumnDef(&b, c)
	}
	if len(s.PrimaryKey) > 0 {
		b.WriteString(", PRIMARY KEY (" + joinIdents(s.PrimaryKey) + ")")
	}
	b.WriteString(")")
	return b.String()
}

func writeColumnDef(b *strings.Builder, c ColumnDef) {
	b.WriteString(QuoteIdent(c.Name) + " " + c.Type.String())
	if c.PrimaryKey {
		b.WriteString(" PRIMARY KEY")
	}
	if c.NotNull {
		b.WriteString(" NOT NULL")
	}
	if c.Unique {
		b.WriteString(" UNIQUE")
	}
	if c.Default != nil {
		b.WriteString(" DEFAULT " + c.Default.String())
	}
}

func (s *AlterTable) String() string {
	var b strings.Builder
	b.WriteString("ALTER TABLE " + QuoteIdent(s.Name) + " ")
	switch {
	case s.AddColumn != nil:
		b.WriteString("ADD COLUMN ")
		if s.IfNotExists {
			b.WriteString("IF NOT EXISTS ")
		}
		writeColumnDef(&b, *s.AddColumn)
	case s.RenameColumn != "":
		b.WriteString("RENAME COLUMN " + QuoteIdent(s.RenameColumn) + " TO " + QuoteIdent(s.NewName))
	default:
		b.WriteString("RENAME TO " + QuoteIdent(s.NewName))
	}
	return b.String()
}

func (s *DropTable) String() string {
	if s.IfExists {
		return "DROP TABLE IF EXISTS " + QuoteIdent(s.Name)
	}
	return "DROP TABLE " + QuoteIdent(s.Name)
}

func (s *CreateIndex) String() string {
	var b strings.Builder
	b.WriteString("CREATE ")
	if s.Unique {
		b.WriteString("UNIQUE ")
	}
	b.WriteString("INDEX ")
	if s.IfNotExists {
		b.WriteString("IF NOT EXISTS ")
	}
	b.WriteString(QuoteIdent(s.Name) + " ON " + QuoteIdent(s.Table) + " (" + joinIdents(s.Columns) + ")")
	return b.String()
}

func (s *DropIndex) String() string {
	if s.IfExists {
		return "DROP INDEX IF EXISTS " + QuoteIdent(s.Name)
	}
	return "DROP INDEX " + QuoteIdent(s.Name)
}

func (s *Insert) String() string {
	var b strings.Builder
	b.WriteString("INSERT INTO " + QuoteIdent(s.Table))
	if len(s.Columns) > 0 {
		b.WriteString(" (" + joinIdents(s.Columns) + ")")
	}
	if s.Select != nil {
		b.WriteString(" " + s.Select.String())
		return b.String()
	}
	b.WriteString(" VALUES ")
	for i, r := range s.Rows {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("(" + joinExprs(r) + ")")
	}
	return b.String()
}

func (s *Update) String() string {
	var b strings.Builder
	b.WriteString("UPDATE " + QuoteIdent(s.Table) + " SET ")
	for i, a := range s.Set {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(QuoteIdent(a.Column) + " = " + a.Value.String())
	}
	if s.Where != nil {
		b.WriteString(" WHERE " + s.Where.String())
	}
	return b.String()
}

func (s *Delete) String() string {
	out := "DELETE FROM " + QuoteIdent(s.Table)
	if s.Where != nil {
		out += " WHERE " + s.Where.String()
	}
	return out
}

func (s *Select) String() string {
	var b strings.Builder
	b.WriteString("SELECT ")
	if s.Distinct {
		b.WriteString("DISTINCT ")
	}
	for i, it := range s.Items {
		if i > 0 {
			b.WriteString(", ")
		}
		switch {
		case it.Star && it.StarTable != "":
			b.WriteString(QuoteIdent(it.StarTable) + ".*")
		case it.Star:
			b.WriteString("*")
		default:
			b.WriteString(it.Expr.String())
			if it.Alias != "" {
				b.WriteString(" AS " + QuoteIdent(it.Alias))
			}
		}
	}
	if s.From != nil {
		b.WriteString(" FROM " + s.From.String())
	}
	if s.Where != nil {
		b.WriteString(" WHERE " + s.Where.String())
	}
	if len(s.GroupBy) > 0 {
		b.WriteString(" GROUP BY " + joinExprs(s.GroupBy))
	}
	if s.Having != nil {
		b.WriteString(" HAVING " + s.Having.String())
	}
	for _, c := range s.Compound {
		b.WriteString(" " + c.Op.String() + " " + c.Select.String())
	}
	if len(s.OrderBy) > 0 {
		b.WriteString(" ORDER BY ")
		for i, o := range s.OrderBy {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(o.Expr.String())
			if o.Desc {
				b.WriteString(" DESC")
			}
		}
	}
	if s.Limit != nil {
		b.WriteString(" LIMIT " + s.Limit.String())
	}
	if s.Offset != nil {
		b.WriteString(" OFFSET " + s.Offset.String())
	}
	return b.String()
}

func (t *TableRef) String() string {
	if t.Alias != "" {
		return QuoteIdent(t.Name) + " AS " + QuoteIdent(t.Alias)
	}
	return QuoteIdent(t.Name)
}

func (d *DerivedTable) String() string {
	return "(" + d.Select.String() + ") AS " + QuoteIdent(d.Alias)
}

func (j *Join) String() string {
	right := j.Right.String()
	if _, nested := j.Right.(*Join); nested {
		right = "(" + right + ")"
	}
	switch j.Kind {
	case JoinCross:
		return j.Left.String() + " CROSS JOIN " + right
	case JoinLeft:
		return j.Left.String() + " LEFT JOIN " + right + " ON " + j.On.String()
	}
	return j.Left.String() + " JOIN " + right + " ON " + j.On.String()
}

func (*Begin) String() string    { return "BEGIN" }
func (*Commit) String() string   { return "COMMIT" }
func (*Rollback) String() string { return "ROLLBACK" }

func (e *Explain) String() string {
	if e.Analyze {
		return "EXPLAIN ANALYZE " + e.Stmt.String()
	}
	return "EXPLAIN " + e.Stmt.String()
}

func (a *Analyze) String() string {
	if a.Table == "" {
		return "ANALYZE"
	}
	return "ANALYZE " + QuoteIdent(a.Table)
}

func (e *Literal) String() string { return e.Value.SQLLiteral() }
func (e *Param) String() string   { return "$" + strconv.Itoa(e.N) }

func (e *ColumnRef) String() string {
	if e.Table != "" {
		return QuoteIdent(e.Table) + "." + QuoteIdent(e.Column)
	}
	return QuoteIdent(e.Column)
}

func (e *Unary) String() string {
	if e.Op == "NOT" {
		return "(NOT " + e.X.String() + ")"
	}
	return "(" + e.Op + e.X.String() + ")"
}

func (e *Binary) String() string { return "(" + e.L.String() + " " + e.Op + " " + e.R.String() + ")" }

func (e *IsNull) String() string {
	if e.Not {
		return "(" + e.X.String() + " IS NOT NULL)"
	}
	return "(" + e.X.String() + " IS NULL)"
}

func (e *Between) String() string {
	not := ""
	if e.Not {
		not = "NOT "
	}
	return "(" + e.X.String() + " " + not + "BETWEEN " + e.Lo.String() + " AND " + e.Hi.String() + ")"
}

func (e *InList) String() string {
	not := ""
	if e.Not {
		not = "NOT "
	}
	return "(" + e.X.String() + " " + not + "IN (" + joinExprs(e.List) + "))"
}

func (e *Like) String() string {
	not := ""
	if e.Not {
		not = "NOT "
	}
	return "(" + e.X.String() + " " + not + "LIKE " + e.Pattern.String() + ")"
}

func (e *FuncCall) String() string {
	if e.Star {
		return e.Name + "(*)"
	}
	if e.Distinct {
		return e.Name + "(DISTINCT " + joinExprs(e.Args) + ")"
	}
	return e.Name + "(" + joinExprs(e.Args) + ")"
}

func (e *Case) String() string {
	var b strings.Builder
	b.WriteString("CASE")
	if e.Operand != nil {
		b.WriteString(" " + e.Operand.String())
	}
	for _, w := range e.Whens {
		b.WriteString(" WHEN " + w.Cond.String() + " THEN " + w.Result.String())
	}
	if e.Else != nil {
		b.WriteString(" ELSE " + e.Else.String())
	}
	b.WriteString(" END")
	return b.String()
}

func (e *Cast) String() string { return "CAST(" + e.X.String() + " AS " + e.Type.String() + ")" }

func (e *Subquery) String() string { return "(" + e.Select.String() + ")" }

func (e *Exists) String() string { return "EXISTS (" + e.Select.String() + ")" }

func (e *InSubquery) String() string {
	not := ""
	if e.Not {
		not = "NOT "
	}
	return "(" + e.X.String() + " " + not + "IN (" + e.Select.String() + "))"
}
