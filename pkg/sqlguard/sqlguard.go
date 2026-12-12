// Package sqlguard checks that untrusted SQL is a single read-only query.
//
// It is one layer of several. The database is also opened read-only and
// immutable with PRAGMA query_only, and queries run with a timeout, a row
// cap and SQLite length limits. The guard exists to give a clear error
// early, not to be the only barrier.
package sqlguard

import (
	"errors"
	"fmt"
	"strings"
)

// MaxLen is the largest SQL text accepted, in bytes.
const MaxLen = 16 << 10

// Error explains why SQL was rejected.
type Error struct {
	Reason string
}

func (e *Error) Error() string { return e.Reason }

func reject(format string, args ...any) error {
	return &Error{Reason: fmt.Sprintf(format, args...)}
}

// IsRejection reports whether err came from Check.
func IsRejection(err error) bool {
	var e *Error
	return errors.As(err, &e)
}

// Statements that may start a query.
var allowedFirst = map[string]bool{"SELECT": true, "WITH": true, "VALUES": true, "EXPLAIN": true}

// Keywords that only appear in statements that write, change the schema,
// change connection state or manage transactions.
var denied = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "REPLACE": true, "UPSERT": true,
	"CREATE": true, "DROP": true, "ALTER": true, "ATTACH": true, "DETACH": true,
	"PRAGMA": true, "VACUUM": true, "REINDEX": true, "ANALYZE": true,
	"BEGIN": true, "COMMIT": true, "ROLLBACK": true, "SAVEPOINT": true, "RELEASE": true,
}

// Functions that load code or expose internals.
var deniedFuncs = map[string]bool{
	"LOAD_EXTENSION": true, "FTS3_TOKENIZER": true, "READFILE": true, "WRITEFILE": true,
	"EDIT": true, "SQLITE_DBPAGE": true,
}

// Check returns nil if sql is one SELECT, WITH, VALUES or EXPLAIN
// statement with no writing keywords outside string literals.
func Check(sql string) error {
	if len(sql) > MaxLen {
		return reject("query is %d bytes; the limit is %d", len(sql), MaxLen)
	}
	toks, err := tokenize(sql)
	if err != nil {
		return err
	}
	// Split on top-level semicolons; allow one trailing semicolon.
	var stmts [][]token
	var cur []token
	for _, t := range toks {
		if t.kind == tPunct && t.text == ";" {
			if len(cur) > 0 {
				stmts = append(stmts, cur)
			}
			cur = nil
			continue
		}
		cur = append(cur, t)
	}
	if len(cur) > 0 {
		stmts = append(stmts, cur)
	}
	if len(stmts) == 0 {
		return reject("query is empty")
	}
	if len(stmts) > 1 {
		return reject("only one statement is allowed; found %d", len(stmts))
	}
	st := stmts[0]
	first := st[0]
	if first.kind != tWord || !allowedFirst[first.upper()] {
		return reject("only SELECT, WITH, VALUES and EXPLAIN queries are allowed; got %q", first.text)
	}
	for i, t := range st {
		next := ""
		if i+1 < len(st) {
			next = st[i+1].text
		}
		if t.kind == tIdent {
			// SQLite takes a quoted name as a function name too:
			// "load_extension"(...), [edit](...), `readfile`(...).
			if u := strings.ToUpper(unquote(t.text)); deniedFuncs[u] && next == "(" {
				return reject("function %s() is not allowed", strings.ToLower(u))
			}
			continue
		}
		if t.kind != tWord {
			continue
		}
		u := t.upper()
		if deniedFuncs[u] && next == "(" {
			return reject("function %s() is not allowed", strings.ToLower(u))
		}
		if denied[u] {
			// replace() is a string function, not REPLACE INTO.
			if u == "REPLACE" && next == "(" {
				continue
			}
			return reject("%s is not allowed in a read-only query", u)
		}
	}
	return nil
}

type tokKind int

const (
	tWord tokKind = iota
	tString
	tIdent // quoted identifier
	tNumber
	tPunct
	tParam
)

type token struct {
	kind tokKind
	text string
}

func (t token) upper() string { return strings.ToUpper(t.text) }

func isIdentStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || c >= '0' && c <= '9' || c == '$'
}

// tokenize splits SQLite SQL into tokens, dropping whitespace and comments.
func tokenize(s string) ([]token, error) {
	var out []token
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				i = len(s) // SQLite accepts an unterminated trailing comment
			} else {
				i += end + 4
			}
		case c == '\'' || c == '"' || c == '`':
			j, err := scanQuoted(s, i, c)
			if err != nil {
				return nil, err
			}
			kind := tIdent
			if c == '\'' {
				kind = tString
			}
			out = append(out, token{kind, s[i:j]})
			i = j
		case c == '[':
			end := strings.IndexByte(s[i:], ']')
			if end < 0 {
				return nil, reject("unterminated [identifier]")
			}
			out = append(out, token{tIdent, s[i : i+end+1]})
			i += end + 1
		case (c == 'x' || c == 'X') && i+1 < len(s) && s[i+1] == '\'':
			j, err := scanQuoted(s, i+1, '\'')
			if err != nil {
				return nil, err
			}
			out = append(out, token{tString, s[i:j]})
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < len(s) && isIdentChar(s[j]) {
				j++
			}
			out = append(out, token{tWord, s[i:j]})
			i = j
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9':
			j := i + 1
			for j < len(s) && (isIdentChar(s[j]) || s[j] == '.' ||
				(s[j] == '+' || s[j] == '-') && (s[j-1] == 'e' || s[j-1] == 'E')) {
				j++
			}
			out = append(out, token{tNumber, s[i:j]})
			i = j
		case c == '?' || c == ':' || c == '@' || c == '$':
			j := i + 1
			for j < len(s) && isIdentChar(s[j]) {
				j++
			}
			out = append(out, token{tParam, s[i:j]})
			i = j
		default:
			out = append(out, token{tPunct, string(c)})
			i++
		}
	}
	return out, nil
}

// scanQuoted returns the index after the closing quote that matches the
// quote at s[i]. A doubled quote is an escaped quote.
func scanQuoted(s string, i int, q byte) (int, error) {
	for j := i + 1; j < len(s); j++ {
		if s[j] == q {
			if j+1 < len(s) && s[j+1] == q {
				j++
				continue
			}
			return j + 1, nil
		}
	}
	return 0, reject("unterminated quoted text starting at byte %d", i)
}

// unquote returns the name inside a quoted identifier token.
func unquote(s string) string {
	if len(s) < 2 {
		return s
	}
	if s[0] == '[' {
		return s[1 : len(s)-1]
	}
	q := s[:1]
	return strings.ReplaceAll(s[1:len(s)-1], q+q, q)
}
