package sl

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const NamespaceToken = "${namespace}"

// Token is one lexical SQL token outside comments. Positions are byte offsets
// in the original text. Quoted identifiers keep ASCII-uppercase semantics in
// Upper because SQLite compares identifiers ASCII-case-insensitively.
type Token struct {
	Text       string
	Start, End int
	Upper      string
	Kind       byte // 'w' word, 'q' quoted identifier, 's' string, 'p' punctuation
}

func upperASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - 32
		}
		return r
	}, s)
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func spanAt(text string, pos int) (end int, kind byte, ok bool) {
	if pos >= len(text) {
		return 0, 0, false
	}
	c := text[pos]
	if c == '\'' || c == '"' || c == '`' {
		q := c
		for i := pos + 1; i < len(text); i++ {
			if text[i] == q {
				if i+1 < len(text) && text[i+1] == q {
					i++
					continue
				}
				if c == '\'' {
					return i + 1, 's', true
				}
				return i + 1, 'q', true
			}
		}
		if c == '\'' {
			return len(text), 's', true
		}
		return len(text), 'q', true
	}
	if c == '[' {
		if end := strings.IndexByte(text[pos+1:], ']'); end >= 0 {
			return pos + 1 + end + 1, 'q', true
		}
		return len(text), 'q', true
	}
	if c == '-' && pos+1 < len(text) && text[pos+1] == '-' {
		if end := strings.IndexByte(text[pos:], '\n'); end >= 0 {
			return pos + end, 'c', true
		}
		return len(text), 'c', true
	}
	if c == '/' && pos+1 < len(text) && text[pos+1] == '*' {
		if end := strings.Index(text[pos+2:], "*/"); end >= 0 {
			return pos + 2 + end + 2, 'c', true
		}
		return len(text), 'c', true
	}
	return 0, 0, false
}

func wordByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		(c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// Tokens lexes SQL outside comments. Word characters outside ASCII are kept
// together using byte >= 0x80; punctuation splitting is still byte-oriented,
// which is sufficient for the structural positions this package needs.
func Tokens(text string) []Token {
	var out []Token
	for i := 0; i < len(text); {
		if end, kind, ok := spanAt(text, i); ok {
			if kind != 'c' {
				raw := text[i:end]
				up := raw
				if kind != 's' {
					up = upperASCII(raw)
				}
				out = append(out, Token{Text: raw, Start: i, End: end, Upper: up, Kind: kind})
			}
			i = end
			continue
		}
		c := text[i]
		if isSpaceByte(c) {
			i++
			continue
		}
		if wordByte(c) {
			start := i
			i++
			for i < len(text) && wordByte(text[i]) {
				i++
			}
			raw := text[start:i]
			out = append(out, Token{Text: raw, Start: start, End: i, Upper: upperASCII(raw), Kind: 'w'})
			continue
		}
		out = append(out, Token{Text: text[i : i+1], Start: i, End: i + 1, Upper: text[i : i+1], Kind: 'p'})
		i++
	}
	return out
}

// ReplaceNamespaceRefs implements rule 5.3(1) for SQLite identifiers.
func ReplaceNamespaceRefs(text, namespace string) string {
	tokens := Tokens(text)
	if len(tokens) == 0 {
		return text
	}
	var out strings.Builder
	cursor := 0
	for i := 0; i+1 < len(tokens); i++ {
		t := tokens[i]
		if tokens[i+1].Text != "." || t.Kind == 's' {
			continue
		}
		if !strings.EqualFold(UnquoteIdentifier(t.Text), namespace) {
			continue
		}
		out.WriteString(text[cursor:t.Start])
		out.WriteString(NamespaceToken)
		out.WriteByte('.')
		cursor = tokens[i+1].End
		i++
	}
	out.WriteString(text[cursor:])
	return out.String()
}

func collapse(text string, upper bool) string {
	var out strings.Builder
	pending := false
	for i := 0; i < len(text); {
		if end, kind, ok := spanAt(text, i); ok {
			if kind == 'c' {
				pending = out.Len() > 0
			} else {
				if pending && out.Len() > 0 {
					out.WriteByte(' ')
				}
				pending = false
				raw := text[i:end]
				if upper && kind != 's' {
					raw = upperASCII(raw)
				}
				out.WriteString(raw)
			}
			i = end
			continue
		}
		c := text[i]
		if isSpaceByte(c) {
			pending = out.Len() > 0
			i++
		} else {
			if pending && out.Len() > 0 {
				out.WriteByte(' ')
			}
			pending = false
			if upper {
				out.WriteString(upperASCII(text[i : i+1]))
			} else {
				out.WriteByte(c)
			}
			i++
		}
	}
	return strings.TrimSpace(out.String())
}

// Normalize canonicalises catalog SQL for comparison: namespace token,
// comments removed, whitespace collapsed, ASCII case uppercased outside
// string literals.
func Normalize(text, namespace string) string {
	return collapse(ReplaceNamespaceRefs(text, namespace), true)
}

// NormalizePreserveCase is the render-fragment counterpart: it preserves the
// catalog's identifier case while applying whitespace/comment normalisation.
func NormalizePreserveCase(text, namespace string) string {
	return collapse(ReplaceNamespaceRefs(text, namespace), false)
}

// CanonicalizeWhitespace normalises a small catalog expression/type string.
func CanonicalizeWhitespace(text string) string { return collapse(text, true) }

var typePunctuation = regexp.MustCompile(` ?([(),]) ?`)

// CanonicalType is a declared type in one spelling: `decimal(10, 2)` is
// `DECIMAL(10,2)`.
func CanonicalType(typeName string) string {
	return typePunctuation.ReplaceAllString(CanonicalizeWhitespace(typeName), "$1")
}

// affinity is what a column does to the values stored in it
// (datatype3.html, 3.1).
func affinity(canonicalType string, strict bool) string {
	has := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return strings.Contains(canonicalType, n) })
	}
	switch {
	case strict && canonicalType == "ANY":
		return "BLOB"
	case has("INT"):
		return "INTEGER"
	case has("CHAR", "CLOB", "TEXT"):
		return "TEXT"
	case has("BLOB") || canonicalType == "":
		return "BLOB"
	case has("REAL", "FLOA", "DOUB"):
		return "REAL"
	}
	return "NUMERIC"
}

// Statement is one top-level script statement.
type Statement struct {
	Text   string
	Tokens []Token
	Offset int
}

// SplitStatements splits at top-level semicolons. CREATE TRIGGER bodies are
// opaque: inner semicolons belong to the trigger, not the script.
func SplitStatements(script string) []Statement {
	tokens := Tokens(script)
	var out []Statement
	start := 0
	var stmt []Token
	trigger := false
	depth := 0
	complete := false
	flush := func(end int) {
		text := strings.TrimSpace(script[start:end])
		if len(stmt) > 0 && text != "" {
			rel := append([]Token(nil), stmt...)
			lead := len(script[start:end]) - len(strings.TrimLeft(script[start:end], " \t\r\n\v\f"))
			for i := range rel {
				rel[i].Start -= start + lead
				rel[i].End -= start + lead
			}
			out = append(out, Statement{Text: text, Tokens: rel, Offset: start + lead})
		}
		stmt = nil
		trigger, depth, complete = false, 0, false
	}
	for _, t := range tokens {
		if t.Text == ";" && (!trigger || complete) {
			flush(t.Start)
			start = t.End
			continue
		}
		if len(stmt) == 0 {
			start = t.Start
		}
		stmt = append(stmt, t)
		if len(stmt) >= 2 && stmt[0].Upper == "CREATE" {
			for _, x := range stmt {
				if x.Upper == "TRIGGER" {
					trigger = true
					break
				}
			}
		}
		if trigger && !complete {
			if t.Upper == "BEGIN" || t.Upper == "CASE" {
				depth++
			} else if t.Upper == "END" && depth > 0 {
				depth--
				if depth == 0 {
					complete = true
				}
			}
		}
	}
	flush(len(script))
	return out
}

// SplitTopLevelCommas splits a comma list at parenthesis depth zero.
func SplitTopLevelCommas(text string) []string {
	tokens := Tokens(text)
	var parts []string
	start, depth := 0, 0
	for _, t := range tokens {
		switch t.Text {
		case "(":
			depth++
		case ")":
			depth--
		case ",":
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(text[start:t.Start]))
				start = t.End
			}
		}
	}
	parts = append(parts, strings.TrimSpace(text[start:]))
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func UnquoteIdentifier(token string) string {
	t := strings.TrimSpace(token)
	if len(t) >= 2 && t[0] == '"' && t[len(t)-1] == '"' {
		return strings.ReplaceAll(t[1:len(t)-1], "\"\"", "\"")
	}
	if len(t) >= 2 && t[0] == '`' && t[len(t)-1] == '`' {
		return strings.ReplaceAll(t[1:len(t)-1], "``", "`")
	}
	if len(t) >= 2 && t[0] == '[' && t[len(t)-1] == ']' {
		return t[1 : len(t)-1]
	}
	return t
}

func QuoteIdentifier(identifier string) string {
	return "\"" + strings.ReplaceAll(identifier, "\"", "\"\"") + "\""
}

func StringLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func ReplaceToken(text string, token Token, replacement string) string {
	return text[:token.Start] + replacement + text[token.End:]
}

// ObjectNameToken finds the object token after CREATE/ALTER/DROP's object
// word at objectWordIndex. In a schema-qualified a.b it returns b.
func ObjectNameToken(tokens []Token, objectWordIndex int) (Token, bool) {
	i := objectWordIndex + 1
	if i+2 < len(tokens) && tokens[i].Upper == "IF" && tokens[i+1].Upper == "NOT" && tokens[i+2].Upper == "EXISTS" {
		i += 3
	} else if i+1 < len(tokens) && tokens[i].Upper == "IF" && tokens[i+1].Upper == "EXISTS" {
		i += 2
	}
	if i < len(tokens) && tokens[i].Upper == "VIRTUAL" {
		i++
	}
	if i >= len(tokens) {
		return Token{}, false
	}
	if i+2 < len(tokens) && tokens[i+1].Text == "." {
		return tokens[i+2], true
	}
	return tokens[i], true
}

func ObjectNameQualified(tokens []Token, token Token) bool {
	idx := -1
	for i, t := range tokens {
		if t.Start == token.Start && t.End == token.End {
			idx = i
			break
		}
	}
	return idx >= 2 && tokens[idx-1].Text == "."
}

// IsConstantDefault reports whether a SQLite default expression is a literal
// constant safe for ADD COLUMN.
func IsConstantDefault(expr string) bool {
	s := strings.TrimSpace(expr)
	if s == "" {
		return false
	}
	up := strings.ToUpper(s)
	if up == "NULL" || up == "TRUE" || up == "FALSE" {
		return true
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		inner := s[1 : len(s)-1]
		return !strings.Contains(strings.ReplaceAll(inner, "''", ""), "'")
	}
	if len(s) >= 3 && (s[0] == 'x' || s[0] == 'X') && s[1] == '\'' && s[len(s)-1] == '\'' {
		for _, r := range s[2 : len(s)-1] {
			if !unicode.Is(unicode.ASCII_Hex_Digit, r) {
				return false
			}
		}
		return (len(s)-3)%2 == 0
	}
	if _, ok := parseNumeric(s); ok {
		return true
	}
	return false
}

func parseNumeric(s string) (float64, bool) {
	var f float64
	err := error(nil)
	// strconv is intentionally isolated here so the lexical file stays small.
	// SQLite accepts the same forms Go's ParseFloat accepts for our purposes.
	if s == "" {
		return 0, false
	}
	// hexadecimal integer literals are not accepted as numeric defaults here;
	// SQLite treats their affinity differently, so conservatively reject them.
	if strings.ContainsAny(s, "xX") {
		return 0, false
	}
	// small manual validation before conversion
	for i, r := range s {
		if !unicode.IsDigit(r) && !strings.ContainsRune("+-.eE", r) {
			return 0, false
		} else if strings.ContainsRune("+-", r) && i != 0 {
			prev := s[i-1]
			if prev != 'e' && prev != 'E' {
				return 0, false
			}
		}
	}
	var n int
	if n, err = fmtSscanf(s, &f); err != nil || n != 1 {
		return 0, false
	}
	return f, true
}

// fmtSscanf is a variable indirection to keep imports explicit and testable.
var fmtSscanf = func(s string, f *float64) (int, error) {
	var n int
	var err error
	n, err = sscanfOne(s, f)
	return n, err
}

func sscanfOne(s string, f *float64) (int, error) {
	// unicode/utf8 import is used to make invalid UTF-8 reject rather than scan.
	if !utf8.ValidString(s) {
		return 0, errInvalidNumber{}
	}
	var v float64
	_, err := fmtScanfFloat(s, &v)
	if err != nil {
		return 0, err
	}
	*f = v
	return 1, nil
}

type errInvalidNumber struct{}

func (errInvalidNumber) Error() string { return "invalid number" }

var fmtScanfFloat = func(s string, out *float64) (int, error) {
	// Replaced in init below; this indirection avoids exposing strconv in the public docs of this file.
	return scanFloat(s, out)
}

// scanFloat is a tiny wrapper around strconv.ParseFloat. It is written here
// rather than through fmt scanning because all input must be consumed.
func scanFloat(s string, out *float64) (int, error) {
	v, err := strconvParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	*out = v
	return 1, nil
}

var strconvParseFloat = func(s string, bitSize int) (float64, error) {
	return strconv.ParseFloat(s, bitSize)
}

var bareName = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// withTableAfter is canonical SQL with the table named after keyword in one
// spelling: a table rename leaves `REFERENCES "Q"` where the script has
// `REFERENCES Q`.
func withTableAfter(keyword, sql string, rename func(table string) string) string {
	toks := Tokens(sql)
	at := slices.IndexFunc(toks, func(t Token) bool { return t.Upper == keyword })
	if at < 0 || at+1 >= len(toks) {
		return sql
	}
	name := upperASCII(rename(UnquoteIdentifier(toks[at+1].Text)))
	if !bareName.MatchString(name) {
		name = QuoteIdentifier(name)
	}
	return ReplaceToken(sql, toks[at+1], name)
}

func sameTable(table string) string { return table }
