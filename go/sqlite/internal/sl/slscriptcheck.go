package sl

import (
	"fmt"
	"strings"
)

// ScriptCheckReport is the lexical-script validation result.
type ScriptCheckReport struct {
	Valid   bool
	Message string
}

func invalid(format string, args ...any) ScriptCheckReport {
	return ScriptCheckReport{Message: fmt.Sprintf(format, args...)}
}

var databasePragmas = map[string]bool{
	"APPLICATION_ID": true, "AUTO_VACUUM": true, "AUTOMATIC_INDEX": true,
	"BUSY_TIMEOUT": true, "CACHE_SIZE": true, "CACHE_SPILL": true,
	"CASE_SENSITIVE_LIKE": true, "CELL_SIZE_CHECK": true, "CHECKPOINT_FULLFSYNC": true,
	"DEFER_FOREIGN_KEYS": true, "ENCRYPTION_KEY": true, "FOREIGN_KEYS": true,
	"FULLFSYNC": true, "IGNORE_CHECK_CONSTRAINTS": true, "JOURNAL_MODE": true,
	"JOURNAL_SIZE_LIMIT": true, "LEGACY_ALTER_TABLE": true, "LOCKING_MODE": true,
	"MAX_PAGE_COUNT": true, "MMAP_SIZE": true, "PAGE_COUNT": true, "PAGE_SIZE": true,
	"QUERY_ONLY": true, "READ_UNCOMMITTED": true, "RECURSIVE_TRIGGERS": true,
	"REVERSE_UNORDERED_SELECTS": true, "SCHEMA_VERSION": true, "SECURE_DELETE": true,
	"SYNCHRONOUS": true, "TEMP_STORE": true, "TRUSTED_SCHEMA": true,
	"USER_VERSION": true, "WAL_AUTOCHECKPOINT": true, "WRITABLE_SCHEMA": true,
}

var schemaPragmas = map[string]bool{
	"TABLE_LIST": true, "TABLE_INFO": true, "TABLE_XINFO": true,
	"INDEX_LIST": true, "INDEX_INFO": true, "INDEX_XINFO": true,
	"FOREIGN_KEY_LIST": true, "FOREIGN_KEY_CHECK": true,
	"INTEGRITY_CHECK": true, "QUICK_CHECK": true, "FUNCTION_LIST": true,
	"MODULE_LIST": true, "PRAGMA_LIST": true, "COLLATION_LIST": true,
}

var dataKeywords = map[string]bool{
	"INSERT": true, "REPLACE": true, "UPDATE": true, "DELETE": true, "WITH": true, "SELECT": true,
}

// CheckScript is the frozen best-effort lexical guard of the SQLite profile.
func CheckScript(script, scratchNamespace string) ScriptCheckReport {
	for _, st := range SplitStatements(script) {
		if r := CheckStatement(st, scratchNamespace); !r.Valid {
			return r
		}
	}
	return ScriptCheckReport{Valid: true}
}

func CheckStatement(st Statement, scratchNamespace string) ScriptCheckReport {
	t := st.Tokens
	if len(t) == 0 {
		return ScriptCheckReport{Valid: true}
	}
	first := t[0].Upper
	switch first {
	case "ATTACH", "DETACH", "VACUUM":
		return invalid("ScriptCheck: %s is forbidden", first)
	case "BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE", "END":
		return invalid("ScriptCheck: transaction control is forbidden")
	case "PRAGMA":
		if len(t) < 2 {
			return invalid("ScriptCheck: malformed PRAGMA")
		}
		i := 1
		schemaQualified := false
		schema := ""
		if i+2 < len(t) && t[i+1].Text == "." {
			schemaQualified = true
			schema = UnquoteIdentifier(t[i].Text)
			i += 2
		}
		name := strings.ToUpper(UnquoteIdentifier(t[i].Text))
		if idx := strings.IndexByte(name, '('); idx >= 0 {
			name = name[:idx]
		}
		if schemaQualified {
			if !strings.EqualFold(schema, scratchNamespace) {
				return invalid("ScriptCheck: schema-qualified PRAGMA %s is forbidden", name)
			}
			if !schemaPragmas[name] {
				return invalid("ScriptCheck: PRAGMA %s is forbidden", name)
			}
			return ScriptCheckReport{Valid: true}
		}
		if databasePragmas[name] || strings.Contains(t[i].Text, "=") || (i+1 < len(t) && t[i+1].Text == "=") {
			return invalid("ScriptCheck: database or connection-wide PRAGMA %s is forbidden", name)
		}
		if !schemaPragmas[name] {
			return invalid("ScriptCheck: PRAGMA %s is forbidden", name)
		}
		return ScriptCheckReport{Valid: true}
	case "CREATE", "ALTER", "DROP":
		objIdx := 1
		if first == "CREATE" {
			// Skip CREATE modifiers and object-kind tokens. TABLE is idx 1;
			// UNIQUE INDEX is idx 2; TEMP/TEMPORARY are forbidden below.
			if len(t) > 1 && (t[1].Upper == "TEMP" || t[1].Upper == "TEMPORARY") {
				return invalid("ScriptCheck: temporary objects are forbidden")
			}
			if len(t) > 2 && t[1].Upper == "UNIQUE" && t[2].Upper == "INDEX" {
				objIdx = 2
			}
		}
		if objIdx >= len(t) {
			return invalid("ScriptCheck: malformed DDL")
		}
		switch t[objIdx].Upper {
		case "TABLE", "INDEX", "VIEW", "TRIGGER", "VIRTUAL":
			// accepted object words
		default:
			if first != "DROP" || t[objIdx].Upper != "CONSTRAINT" {
				return invalid("ScriptCheck: %s %s is not a SQLite schema DDL form", first, t[objIdx].Upper)
			}
		}
		nameTok, ok := ObjectNameToken(t, objIdx)
		if ok && ObjectNameQualified(t, nameTok) {
			// object name itself was selected after a.b; inspect the qualifier.
			idx := -1
			for i := range t {
				if t[i].Start == nameTok.Start {
					idx = i
					break
				}
			}
			if idx >= 2 {
				qual := UnquoteIdentifier(t[idx-2].Text)
				if !strings.EqualFold(qual, scratchNamespace) {
					return invalid("ScriptCheck: DDL must target ${namespace}, not %s", qual)
				}
			}
		}
		return ScriptCheckReport{Valid: true}
	case "WITH", "SELECT", "INSERT", "UPDATE", "DELETE":
		return invalid("ScriptCheck: only schema DDL is accepted")
	default:
		return invalid("ScriptCheck: unsupported leading keyword %s", first)
	}
}

// AnchorScript rewrites every accepted DDL object name to be schema-qualified
// with the scratch namespace, returning one executable statement per input
// statement. It is lexical and mirrors the TypeScript implementation.
func AnchorScript(script, scratchNamespace string) ([]string, error) {
	return anchorScript(script, scratchNamespace, false)
}

// AnchorProofScript is AnchorScript for a script of a proof, whose seed also
// holds statements that change rows.
func AnchorProofScript(script, namespace string) ([]string, error) {
	return anchorScript(script, namespace, true)
}

func anchorScript(script, scratchNamespace string, proof bool) ([]string, error) {
	var out []string
	for _, st := range SplitStatements(script) {
		if proof && len(st.Tokens) > 0 && dataKeywords[st.Tokens[0].Upper] {
			out = append(out, st.Text)
			continue
		}
		anchored, err := AnchorStatement(st, scratchNamespace)
		if err != nil {
			return nil, err
		}
		out = append(out, anchored)
	}
	return out, nil
}

func AnchorStatement(st Statement, scratchNamespace string) (string, error) {
	if r := CheckStatement(st, scratchNamespace); !r.Valid {
		return "", fmt.Errorf("%s", r.Message)
	}
	t := st.Tokens
	if len(t) == 0 || (t[0].Upper != "CREATE" && t[0].Upper != "ALTER" && t[0].Upper != "DROP") {
		return st.Text, nil
	}
	objIdx := 1
	if t[0].Upper == "CREATE" && len(t) > 2 && ((t[1].Upper == "UNIQUE" && t[2].Upper == "INDEX") || (t[1].Upper == "VIRTUAL" && t[2].Upper == "TABLE")) {
		objIdx = 2
	}
	// SQLite does not implement ALTER/DROP CONSTRAINT natively; those are
	// rewritten later and must not be object-name anchored here.
	if len(t) > objIdx && t[objIdx].Upper == "CONSTRAINT" {
		return st.Text, nil
	}
	nameTok, ok := ObjectNameToken(t, objIdx)
	if !ok {
		return st.Text, nil
	}
	if ObjectNameQualified(t, nameTok) {
		idx := -1
		for i := range t {
			if t[i].Start == nameTok.Start {
				idx = i
				break
			}
		}
		if idx >= 2 {
			// replace only qualifier token; retain the dot.
			return st.Text[:t[idx-2].Start] + QuoteIdentifier(scratchNamespace) + st.Text[t[idx-2].End:], nil
		}
	}
	return st.Text[:nameTok.Start] + QuoteIdentifier(scratchNamespace) + "." + st.Text[nameTok.Start:], nil
}
