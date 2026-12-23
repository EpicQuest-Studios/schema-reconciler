package sl

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

type renamedColumn struct {
	to string
	// bare says that RENAME COLUMN names it without quotes, which keeps a use
	// without quotes as it is.
	bare bool
}

// renamedColumns are a table's renamed columns by their old names in upper case.
type renamedColumns map[string]renamedColumn

var indexKeyName = regexp.MustCompile(`"name":("(?:[^"\\]|\\.)*"),"desc"`)

// isBare reports whether the script writes the column's name without quotes.
func isBare(column model.ObjectId, desired model.SchemaSnapshot) bool {
	toks := Tokens(desired.Objects[column].Attributes[ColumnSQL])
	return len(toks) > 0 && toks[0].Kind == 'w'
}

// afterRenames is the actual snapshot as the renames leave it. A table rename
// edits the foreign keys and indexes of the table, RENAME COLUMN edits the
// definitions that use the column, and the name of a constraint without one
// follows its columns: newIDs has those.
func afterRenames(actual, desired model.SchemaSnapshot, renames []model.RenameHint) (
	snapshot model.SchemaSnapshot, newIDs map[model.ObjectId]model.ObjectId) {
	snapshot = spi.RenamedSnapshot(actual, renames)
	byTable := map[string]renamedColumns{}
	for _, hint := range renames {
		if hint.To.Kind == model.KindColumn {
			table := upperASCII(hint.To.Parent)
			if byTable[table] == nil {
				byTable[table] = renamedColumns{}
			}
			byTable[table][upperASCII(hint.From.Name)] = renamedColumn{hint.To.Name, isBare(hint.To, desired)}
		}
	}
	if len(renames) == 0 {
		return snapshot, nil
	}
	newIDs = map[model.ObjectId]model.ObjectId{}
	columnsOf := func(table string) renamedColumns { return byTable[upperASCII(table)] }
	tableOf := func(table string) string {
		for _, hint := range renames {
			if hint.From.Kind == model.KindTable && upperASCII(hint.From.Name) == upperASCII(table) {
				return hint.To.Name
			}
		}
		return table
	}
	objects := make(map[model.ObjectId]model.SchemaObject, len(snapshot.Objects))
	for id, object := range snapshot.Objects {
		want, ok := desired.Objects[id]
		if id.Parent != "" && !(ok && want.Definition == object.Definition) {
			object = renamedObject(object, columnsOf, tableOf)
		}
		if object.ID != id {
			newIDs[id] = object.ID
		}
		objects[object.ID] = object
	}
	return model.NewSchemaSnapshot(objects), newIDs
}

func renamedObject(object model.SchemaObject, columnsOf func(string) renamedColumns,
	tableOf func(string) string) model.SchemaObject {
	own := columnsOf(object.ID.Parent)
	canonical := object.Definition.Canonical()
	switch object.ID.Kind {
	case model.KindColumn:
		if object.Attributes[Generated] == "" {
			return object
		}
		at := strings.Index(canonical, ";generated=")
		at += strings.Index(canonical[at:], ":") + 1
		end := strings.LastIndex(canonical, ";autoincrement=")
		canonical = canonical[:at] + withColumns(canonical[at:end], own) + canonical[end:]
	case model.KindIndex:
		at := strings.LastIndex(canonical, ";pragma=")
		open := at
		for _, t := range Tokens(canonical[:at]) {
			if t.Text == "(" {
				open = t.Start
				break
			}
		}
		pragma := indexKeyName.ReplaceAllStringFunc(canonical[at:], func(key string) string {
			var name string
			if json.Unmarshal([]byte(indexKeyName.FindStringSubmatch(key)[1]), &name) != nil {
				return key
			}
			column, ok := own[upperASCII(name)]
			to, err := json.Marshal(column.to)
			if !ok || err != nil {
				return key
			}
			return `"name":` + string(to) + `,"desc"`
		})
		canonical = withTableAfter("ON", canonical[:open], func(string) string { return object.ID.Parent }) +
			withColumns(canonical[open:at], own) + pragma
	case model.KindPrimaryKey, model.KindUnique, model.KindCheck, model.KindForeignKey:
		at := strings.Index(canonical, "columns=") + len("columns=")
		end := at + strings.Index(canonical[at:], ";sql=")
		sql := canonical[end:]
		clause, inline := object.Attributes[ConstraintSQL], object.Attributes[InlineColumn]
		columnsIn := func(text, column string) []string {
			if namedConstraint(object) {
				text = "CONSTRAINT c " + text
			}
			return constraintColumns(Tokens(text), object.ID.Kind, column)
		}
		before := columnsIn(clause, inline)
		if column, ok := own[upperASCII(inline)]; ok {
			inline = column.to
		}
		after := columnsIn(renameColumns(clause, own, func(name string) string { return name }), inline)
		var quoted []string
		for _, name := range after {
			quoted = append(quoted, QuoteIdentifier(name))
		}
		if stem, ok := strings.CutSuffix(object.ID.Name, "_"+strings.Join(before, "_")); ok && !namedConstraint(object) {
			object.ID.Name = stem + "_" + strings.Join(after, "_")
		}
		split := len(sql)
		for _, t := range Tokens(sql) {
			if t.Upper == "REFERENCES" {
				split = t.Start
				break
			}
		}
		references := withColumns(sql[split:], own)
		if table, ok := referencedTable(Tokens(clause)); ok {
			references = withTableAfter("REFERENCES", withColumns(sql[split:], columnsOf(tableOf(table))), tableOf)
		}
		canonical = withReferences(canonical[:at], own, columnsOf, tableOf) + strings.Join(quoted, ",") +
			withColumns(sql[:split], own) + references
	}
	object.Definition = model.Definition(canonical)
	return object
}

// withReferences renames in the "pragma=table:from:to:..." groups of a foreign key.
func withReferences(prefix string, own renamedColumns, columnsOf func(string) renamedColumns,
	tableOf func(string) string) string {
	const tail = ";columns="
	groups, ok := strings.CutPrefix(prefix, "pragma=")
	if !ok || !strings.HasSuffix(groups, tail) {
		return prefix
	}
	parts := strings.Split(strings.TrimSuffix(groups, tail), ",")
	for i, group := range parts {
		fields := strings.Split(group, ":")
		if len(fields) != 6 {
			continue
		}
		if column, ok := own[upperASCII(fields[1])]; ok {
			fields[1] = column.to
		}
		fields[0] = tableOf(fields[0])
		if column, ok := columnsOf(fields[0])[upperASCII(fields[2])]; ok {
			fields[2] = column.to
		}
		parts[i] = strings.Join(fields, ":")
	}
	return "pragma=" + strings.Join(parts, ",") + tail
}

// withColumns is canonical SQL with its columns renamed the way RENAME COLUMN
// does it.
func withColumns(sql string, columns renamedColumns) string {
	return renameColumns(sql, columns, upperASCII)
}

func renameColumns(sql string, columns renamedColumns, canonical func(string) string) string {
	toks := Tokens(sql)
	var out strings.Builder
	last := 0
	for i, t := range toks {
		if t.Kind != 'w' && t.Kind != 'q' {
			continue
		}
		column, ok := columns[upperASCII(UnquoteIdentifier(t.Text))]
		before := ""
		if i > 0 {
			before = toks[i-1].Upper
		}
		if !ok || i+1 < len(toks) && toks[i+1].Text == "(" || // a function
			before == "COLLATE" || t.Upper == "KEY" && (before == "PRIMARY" || before == "FOREIGN") {
			continue
		}
		name := column.to
		if !column.bare || t.Kind == 'q' {
			name = QuoteIdentifier(name)
		}
		out.WriteString(sql[last:t.Start] + canonical(name))
		last = t.End
	}
	return out.String() + sql[last:]
}
