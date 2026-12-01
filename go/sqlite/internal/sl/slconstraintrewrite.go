package sl

import (
	"context"
	"fmt"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// IsConstraintMutation reports ALTER TABLE ... ADD/DROP CONSTRAINT forms.
func IsConstraintMutation(sqlText string) bool {
	t := Tokens(sqlText)
	if len(t) < 4 || t[0].Upper != "ALTER" || t[1].Upper != "TABLE" {
		return false
	}
	for _, x := range t {
		if x.Upper == "CONSTRAINT" {
			return true
		}
	}
	return false
}

// ConstraintMutation is a parsed ADD/DROP CONSTRAINT mutation.
type ConstraintMutation struct {
	Table      string
	Add        bool
	Name       string
	Definition string
}

func ParseConstraintMutation(sqlText string) (ConstraintMutation, bool) {
	t := Tokens(sqlText)
	if len(t) < 6 || t[0].Upper != "ALTER" || t[1].Upper != "TABLE" {
		return ConstraintMutation{}, false
	}
	table := UnquoteIdentifier(t[2].Text)
	if len(t) > 4 && t[3].Text == "." {
		table = UnquoteIdentifier(t[4].Text)
	}
	ci := -1
	for i, x := range t {
		if x.Upper == "CONSTRAINT" {
			ci = i
			break
		}
	}
	if ci < 0 || ci+1 >= len(t) {
		return ConstraintMutation{}, false
	}
	add := false
	for i := 2; i < ci; i++ {
		if t[i].Upper == "ADD" {
			add = true
		}
		if t[i].Upper == "DROP" {
			add = false
		}
	}
	name := UnquoteIdentifier(t[ci+1].Text)
	def := ""
	if add && ci+2 < len(t) {
		def = strings.TrimSpace(sqlText[t[ci+2].Start:])
	}
	return ConstraintMutation{Table: table, Add: add, Name: name, Definition: def}, true
}

func matchingBody(sqlText string) (open, close int, ok bool) {
	t := Tokens(sqlText)
	oi, depth, cl := -1, 0, -1
	for i, x := range t {
		if x.Text == "(" {
			if oi < 0 {
				oi = i
			}
			depth++
		} else if x.Text == ")" {
			depth--
			if depth == 0 && oi >= 0 {
				cl = i
				break
			}
		}
	}
	if oi < 0 || cl < 0 {
		return 0, 0, false
	}
	return t[oi].Start, t[cl].End, true
}

func replaceCreateName(sqlText, namespace, table, replacement string) string {
	t := Tokens(sqlText)
	nameTok, ok := ObjectNameToken(t, 1)
	if !ok {
		return sqlText
	}
	// Replace the complete possibly-qualified object name.
	start := nameTok.Start
	if ObjectNameQualified(t, nameTok) {
		idx := -1
		for i := range t {
			if t[i].Start == nameTok.Start {
				idx = i
				break
			}
		}
		if idx >= 2 {
			start = t[idx-2].Start
		}
	}
	return sqlText[:start] + QuoteIdentifier(namespace) + "." + QuoteIdentifier(replacement) + sqlText[nameTok.End:]
}

func mutateCreateTable(sqlText string, mut ConstraintMutation) (string, bool) {
	open, close, ok := matchingBody(sqlText)
	if !ok {
		return "", false
	}
	body := sqlText[open+1 : close-1]
	entries := SplitTopLevelCommas(body)
	if mut.Add {
		entries = append(entries, "CONSTRAINT "+QuoteIdentifier(mut.Name)+" "+mut.Definition)
	} else {
		kept := entries[:0]
		removed := false
		for _, e := range entries {
			t := Tokens(e)
			drop := len(t) >= 2 && t[0].Upper == "CONSTRAINT" && strings.EqualFold(UnquoteIdentifier(t[1].Text), mut.Name)
			if drop {
				removed = true
				continue
			}
			kept = append(kept, e)
		}
		if !removed {
			return "", false
		}
		entries = kept
	}
	return sqlText[:open+1] + "\n  " + strings.Join(entries, ",\n  ") + "\n" + sqlText[close-1:], true
}

func tableColumnsInSQL(sqlText string) []string {
	open, close, ok := matchingBody(sqlText)
	if !ok {
		return nil
	}
	var out []string
	for _, e := range SplitTopLevelCommas(sqlText[open+1 : close-1]) {
		t := Tokens(e)
		if len(t) == 0 {
			continue
		}
		switch t[0].Upper {
		case "CONSTRAINT", "PRIMARY", "UNIQUE", "FOREIGN", "CHECK":
			continue
		}
		out = append(out, UnquoteIdentifier(t[0].Text))
	}
	return out
}

// ApplyConstraintMutation emulates SQLite's unsupported non-CHECK constraint
// mutations by a constraint-preserving table rebuild. It is deliberately small
// and deterministic: it is used both for scratch scripts and by conformance
// harnesses for direct drift injection.
func ApplyConstraintMutation(ctx context.Context, conn spi.Conn, namespace, sqlText string) error {
	mut, ok := ParseConstraintMutation(sqlText)
	if !ok {
		return fmt.Errorf("not a constraint mutation: %s", sqlText)
	}
	qn := QuoteIdentifier(namespace)
	rows, err := conn.QueryContext(ctx, "SELECT sql FROM "+qn+".sqlite_schema WHERE type='table' AND name="+StringLiteral(mut.Table))
	if err != nil {
		return err
	}
	var original string
	if rows.Next() {
		if err := rows.Scan(&original); err != nil {
			rows.Close()
			return err
		}
	}
	rows.Close()
	if original == "" {
		return fmt.Errorf("table %s not found", mut.Table)
	}
	depRows, _ := conn.QueryContext(ctx, "SELECT type, sql FROM "+qn+".sqlite_schema WHERE tbl_name="+StringLiteral(mut.Table)+" AND type IN ('index','trigger') AND sql IS NOT NULL")
	var dependents []string
	if depRows != nil {
		for depRows.Next() {
			var typ, sqlText string
			if depRows.Scan(&typ, &sqlText) == nil {
				dependents = append(dependents, sqlText)
			}
		}
		depRows.Close()
	}
	mutated, ok := mutateCreateTable(original, mut)
	if !ok {
		return fmt.Errorf("constraint %s not found on %s", mut.Name, mut.Table)
	}
	tmp := "__rcl_mut_" + mut.Table
	create := replaceCreateName(mutated, namespace, mut.Table, tmp)
	cols := tableColumnsInSQL(original)
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = QuoteIdentifier(c)
	}
	stmts := []string{"PRAGMA defer_foreign_keys = ON", create}
	if len(cols) > 0 {
		list := strings.Join(quoted, ", ")
		stmts = append(stmts, "INSERT INTO "+qn+"."+QuoteIdentifier(tmp)+" ("+list+") SELECT "+list+" FROM "+qn+"."+QuoteIdentifier(mut.Table))
	}
	stmts = append(stmts, "DROP TABLE "+qn+"."+QuoteIdentifier(mut.Table), "ALTER TABLE "+qn+"."+QuoteIdentifier(tmp)+" RENAME TO "+QuoteIdentifier(mut.Table))
	for _, st := range stmts {
		if _, err := conn.ExecContext(ctx, st); err != nil {
			return err
		}
	}
	for _, dep := range dependents {
		anchored, err := AnchorStatement(Statement{Text: dep, Tokens: Tokens(dep)}, namespace)
		if err != nil {
			anchored = dep
		}
		if _, err := conn.ExecContext(ctx, anchored); err != nil {
			return err
		}
	}
	return nil
}
