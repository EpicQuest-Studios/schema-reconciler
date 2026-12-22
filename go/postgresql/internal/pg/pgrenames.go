package pg

import (
	"regexp"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

const namePattern = `(?:"(?:[^"]|"")*"|[^\s"]+)`

var (
	renameTokens = regexp.MustCompile(
		`"(?:[^"]|"")*"|'(?:[^']|'')*'|\$\{namespace\}|[\p{L}_][\p{L}\p{N}_$]*|[()]`)
	indexHeader = regexp.MustCompile(`^(CREATE (?:UNIQUE )?INDEX )` + namePattern +
		`( ON (?:ONLY )?\$\{namespace\}\.)` + namePattern + `( USING \S+ )`)
	reference        = regexp.MustCompile(`^(\$\{namespace\}\.)?("(?:[^"]|"")*"|[^\s".]+)$`)
	otherNameFollows = regexp.MustCompile(`(?:::|\.|COLLATE )$`)
)

// renamedDefinition is what the renames make of an object's canonical
// definition text: PostgreSQL stores columns and tables by number and prints
// their current names. want is the desired definition; it shows how a new name
// is quoted.
func renamedDefinition(id model.ObjectId, text, want string, renames []model.RenameHint,
	desired model.SchemaSnapshot) (string, error) {
	var failed error
	spelled := func(name string) string {
		quoted, err := Quote(name)
		if err != nil {
			failed = err
		}
		if strings.Contains(want, quoted) {
			return quoted
		}
		return name
	}
	table := id.Parent
	if id.Kind == model.KindTable || id.Kind == model.KindPartition {
		table = id.Name
	}
	own := columnRenames(table, renames, desired)
	within := func(start, end int) string {
		return text[:start] + withColumns(text[start:end], own, spelled) + text[end:]
	}
	switch id.Kind {
	case model.KindTable, model.KindPartition:
		if at := strings.LastIndex(text, ";partkey="); at >= 0 {
			text = within(at+len(";partkey="), len(text))
		}
	case model.KindColumn:
		if at := strings.Index(text, ";generated="); at >= 0 { // the expression follows "s:" or "v:"
			text = within(at+len(";generated=s:"), strings.LastIndex(text, ";storage="))
		}
	case model.KindIndex:
		if m := indexHeader.FindStringSubmatch(text); m != nil {
			text = m[1] + spelled(id.Name) + m[2] + spelled(id.Parent) + m[3] +
				withColumns(text[len(m[0]):], own, spelled)
		}
	case model.KindPrimaryKey, model.KindUnique, model.KindCheck, model.KindExclusion:
		text = within(0, len(text))
	case model.KindForeignKey:
		at := strings.Index(text, ") REFERENCES ") + len(") REFERENCES ")
		open := at + strings.Index(text[at:], "(")
		end := open + strings.Index(text[open:], ")")
		m := reference.FindStringSubmatch(text[at:open])
		if m == nil {
			text = within(0, at) // a table of another schema
			break
		}
		referenced := spi.RenamedID(model.ObjectId{Kind: model.KindTable, Name: unquotedName(m[2])}, renames).Name
		text = withColumns(text[:at], own, spelled) + m[1] + spelled(referenced) +
			withColumns(text[open:end], columnRenames(referenced, renames, desired), spelled) +
			withColumns(text[end:], own, spelled)
	}
	return text, failed
}

// columnRenames are the new names of a table's columns; a partition has those
// of its parent.
func columnRenames(table string, renames []model.RenameHint, desired model.SchemaSnapshot) map[string]string {
	out := map[string]string{}
	for table != "" {
		for _, hint := range renames {
			if hint.To.Kind == model.KindColumn && hint.To.Parent == table {
				out[hint.From.Name] = hint.To.Name
			}
		}
		parent := ""
		for id := range desired.Objects {
			if id.Kind == model.KindPartition && id.Name == table {
				parent = id.Parent
			}
		}
		table = parent
	}
	return out
}

func withColumns(sql string, columns map[string]string, spelled func(string) string) string {
	var out strings.Builder
	last := 0
	for _, at := range renameTokens.FindAllStringIndex(sql, -1) {
		token := sql[at[0]:at[1]]
		name, ok := columns[unquotedName(token)]
		// the name of a function, type or collation stays
		if !ok || token[0] == '\'' || strings.HasPrefix(sql[at[1]:], "(") ||
			otherNameFollows.MatchString(sql[:at[0]]) {
			continue
		}
		out.WriteString(sql[last:at[0]] + spelled(name))
		last = at[1]
	}
	return out.String() + sql[last:]
}

func unquotedName(token string) string {
	if strings.HasPrefix(token, `"`) {
		return strings.ReplaceAll(token[1:len(token)-1], `""`, `"`)
	}
	return token
}
