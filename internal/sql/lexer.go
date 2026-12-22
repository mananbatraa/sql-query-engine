// Package sql contains the lexer, AST and recursive-descent parser for the
// supported SQL dialect.
package sql

import (
	"fmt"
	"strings"
)

// TokenKind classifies tokens.
type TokenKind uint8

// Token kinds.
const (
	TokEOF TokenKind = iota
	TokIdent
	TokKeyword
	TokInt
	TokFloat
	TokString
	TokOp    // punctuation and operators
	TokParam // ? or $n; Text is the digits after $, empty for ?
)

// Token is a lexical token. For keywords Text is upper-cased; for quoted
// identifiers and strings it is the unquoted content.
type Token struct {
	Kind TokenKind
	Text string
	Pos  int // byte offset in the input
}

func (t Token) String() string {
	switch t.Kind {
	case TokEOF:
		return "end of input"
	case TokString:
		return fmt.Sprintf("'%s'", t.Text)
	case TokParam:
		if t.Text == "" {
			return "parameter ?"
		}
		return "parameter $" + t.Text
	}
	return fmt.Sprintf("%q", t.Text)
}

var keywords = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`
		ALL AND AS ASC BEGIN BETWEEN BY CASE CAST COMMIT CREATE CROSS DEFAULT DELETE DESC
		DISTINCT DROP ELSE END EXISTS EXPLAIN FALSE FROM GROUP HAVING IF IN INDEX INNER
		INSERT INTO IS JOIN KEY LEFT LIKE LIMIT NOT NULL OFFSET ON OR ORDER OUTER PRIMARY
		ROLLBACK SELECT SET TABLE THEN TRANSACTION TRUE UNIQUE UPDATE VALUES WHEN WHERE
		ANALYZE WORK UNION INTERSECT EXCEPT ALTER ADD COLUMN RENAME TO`) {
		keywords[k] = true
	}
}

// SyntaxError reports a lexing or parsing failure with its position.
type SyntaxError struct {
	Pos int
	Msg string
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("syntax error at position %d: %s", e.Pos, e.Msg)
}

// Lex splits input into tokens, ending with a TokEOF token.
func Lex(input string) ([]Token, error) {
	var toks []Token
	i := 0
	for i < len(input) {
		c := input[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < len(input) && input[i+1] == '-':
			for i < len(input) && input[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(input) && input[i+1] == '*':
			end := strings.Index(input[i+2:], "*/")
			if end < 0 {
				return nil, &SyntaxError{i, "unterminated comment"}
			}
			i += end + 4
		case isIdentStart(c):
			start := i
			for i < len(input) && isIdentPart(input[i]) {
				i++
			}
			word := input[start:i]
			if up := strings.ToUpper(word); keywords[up] {
				toks = append(toks, Token{TokKeyword, up, start})
			} else {
				toks = append(toks, Token{TokIdent, strings.ToLower(word), start})
			}
		case c == '"' || c == '`':
			start := i
			s, n, err := readQuoted(input[i:], c)
			if err != nil {
				return nil, &SyntaxError{start, err.Error()}
			}
			toks = append(toks, Token{TokIdent, s, start})
			i += n
		case c == '\'':
			start := i
			s, n, err := readQuoted(input[i:], '\'')
			if err != nil {
				return nil, &SyntaxError{start, err.Error()}
			}
			toks = append(toks, Token{TokString, s, start})
			i += n
		case isDigit(c) || (c == '.' && i+1 < len(input) && isDigit(input[i+1])):
			start := i
			kind := TokInt
			for i < len(input) && isDigit(input[i]) {
				i++
			}
			if i < len(input) && input[i] == '.' {
				kind = TokFloat
				i++
				for i < len(input) && isDigit(input[i]) {
					i++
				}
			}
			if i < len(input) && (input[i] == 'e' || input[i] == 'E') {
				j := i + 1
				if j < len(input) && (input[j] == '+' || input[j] == '-') {
					j++
				}
				if j < len(input) && isDigit(input[j]) {
					kind = TokFloat
					i = j
					for i < len(input) && isDigit(input[i]) {
						i++
					}
				}
			}
			if i < len(input) && isIdentStart(input[i]) {
				return nil, &SyntaxError{start, fmt.Sprintf("bad number %q", input[start:i+1])}
			}
			toks = append(toks, Token{kind, input[start:i], start})
		case c == '?':
			toks = append(toks, Token{TokParam, "", i})
			i++
		case c == '$' && i+1 < len(input) && isDigit(input[i+1]):
			start := i
			i++
			for i < len(input) && isDigit(input[i]) {
				i++
			}
			toks = append(toks, Token{TokParam, input[start+1 : i], start})
		default:
			start := i
			two := ""
			if i+1 < len(input) {
				two = input[i : i+2]
			}
			switch two {
			case "<=", ">=", "<>", "!=", "||", "==":
				toks = append(toks, Token{TokOp, two, start})
				i += 2
				continue
			}
			if strings.IndexByte("(),;.*+-/%=<>", c) < 0 {
				return nil, &SyntaxError{start, fmt.Sprintf("unexpected character %q", c)}
			}
			toks = append(toks, Token{TokOp, string(c), start})
			i++
		}
	}
	toks = append(toks, Token{TokEOF, "", len(input)})
	return toks, nil
}

// readQuoted reads a quoted string starting at s[0]==q, where a doubled quote
// escapes itself. It returns the content and the bytes consumed.
func readQuoted(s string, q byte) (string, int, error) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] != q {
			b.WriteByte(s[i])
			continue
		}
		if i+1 < len(s) && s[i+1] == q {
			b.WriteByte(q)
			i++
			continue
		}
		return b.String(), i + 1, nil
	}
	return "", 0, fmt.Errorf("unterminated quoted string")
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool { return isIdentStart(c) || isDigit(c) }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
