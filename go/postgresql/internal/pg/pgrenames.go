package pg

import (
	"regexp"
	"slices"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
)

const (
	namePattern      = `(?:"(?:[^"]|"")*"|[^\s"]+)`
	anyName          = `(?:"(?:[^"]|"")*"|[^\s".()']+)`
	aName            = `("(?:[^"]|"")*"|[^\s".()']+)`
	namespacePattern = `\$\{namespace\}\.`
)

var (
	renameTokens = regexp.MustCompile(
		`"(?:[^"]|"")*"|'(?:[^']|'')*'|\$\{namespace\}|[\p{L}_][\p{L}\p{N}_$]*|[()]`)
	indexHeader = regexp.MustCompile(`^(CREATE (?:UNIQUE )?INDEX )` + namePattern +
		`( ON (?:ONLY )?\$\{namespace\}\.)` + namePattern + `( USING \S+ )`)
	reference        = regexp.MustCompile(`^(\$\{namespace\}\.)?("(?:[^"]|"")*"|[^\s".]+)$`)
	otherNameFollows = regexp.MustCompile(`(?:::|\.|COLLATE )$`)
	quotedNames      = regexp.MustCompile(`"(?:[^"]|"")*"`)
	plainColumn      = regexp.MustCompile(`^(?:"(?:[^"]|"")*"|[^\s"()]+)$`)
	policyClause     = regexp.MustCompile(`;(?:using|check)=`)
	sequenceOwner    = regexp.MustCompile(`;owned_by=` + namespacePattern + aName + `\.` + aName + `$`)
	regclass         = regexp.MustCompile(`('(?:` + namespacePattern + `)?)` + aName + `('::regclass)`)
	statisticsParts  = regexp.MustCompile(`(?s)^(CREATE STATISTICS ` + namespacePattern + `)` + anyName +
		`((?: \([a-z_, ]*\))? ON )(.*)( FROM (?:` + namespacePattern + `)?)` + aName + `$`)
	triggerParts = regexp.MustCompile(`(?s)^(CREATE (?:CONSTRAINT )?TRIGGER ` + anyName +
		` (?:BEFORE|AFTER|INSTEAD OF) )(.*?)( ON (?:` + namespacePattern + `)?)` + aName + `( .*)$`)
	ruleParts = regexp.MustCompile(`(?s)^(CREATE RULE ` + anyName + ` AS ON [A-Z]+ TO (?:` +
		namespacePattern + `)?)` + aName + `(.*)$`)
)

var relationKinds = []model.ObjectKind{model.KindTable, model.KindPartition, model.KindForeignTable,
	model.KindView, model.KindMaterializedView, model.KindSequence}

// outputRename renames an output column of a view.
type outputRename struct{ from, to string }

// objectRenames are what the renames make of the objects that use the renamed
// ones: PostgreSQL stores columns and tables by number and prints their
// current names. actual is nil for a caller that has one snapshot; views then
// stay unknown.
type objectRenames struct {
	renames       []model.RenameHint
	approvedDrops []model.ObjectId
	desired       model.SchemaSnapshot
	actual        *model.SchemaSnapshot
	views         map[string]map[string]string
	failed        error
}

// definition is an object's canonical definition after the renames, with the
// output columns of a view to rename as well for that to come true. want is
// the desired definition; it shows how a new name is quoted.
func (r *objectRenames) definition(id model.ObjectId, have, want string) (string, []outputRename, error) {
	r.views = map[string]map[string]string{}
	var outputs []outputRename
	if id.Kind == model.KindView || id.Kind == model.KindMaterializedView {
		have, outputs = r.view(id, have, want)
	} else {
		have = r.other(id, have, r.spelling(want))
	}
	return have, outputs, r.failed
}

func (r *objectRenames) other(id model.ObjectId, text string, spelled func(string) string) string {
	within := func(start, end int, table string) string {
		return text[:start] + withColumns(text[start:end], r.columns(table), spelled) + text[end:]
	}
	query := func(text string, only string, sources ...namedSource) string {
		if renamed, _, ok := renamedQuery(text, r.names(spelled), sources, only, nil); ok {
			return renamed
		}
		return text
	}
	oldAndNew := []namedSource{{"old", querySource{id.Parent, false}}, {"new", querySource{id.Parent, false}}}
	switch id.Kind {
	case model.KindTable, model.KindPartition:
		if at := strings.LastIndex(text, ";partkey="); at >= 0 {
			return within(at+len(";partkey="), len(text), id.Name)
		}
	case model.KindColumn:
		if at := strings.Index(text, ";generated="); at >= 0 { // the expression follows "s:" or "v:"
			return within(at+len(";generated=s:"), strings.LastIndex(text, ";storage="), id.Parent)
		}
		return regclass.ReplaceAllStringFunc(text, func(literal string) string {
			m := regclass.FindStringSubmatch(literal)
			return m[1] + spelled(r.relation(unquotedName(m[2]))) + m[3]
		})
	case model.KindIndex:
		if m := indexHeader.FindStringSubmatch(text); m != nil {
			return m[1] + spelled(id.Name) + m[2] + spelled(id.Parent) + m[3] +
				withColumns(text[len(m[0]):], r.columns(id.Parent), spelled)
		}
	case model.KindPrimaryKey, model.KindUnique, model.KindCheck, model.KindExclusion:
		return within(0, len(text), id.Parent)
	case model.KindForeignKey:
		at := strings.Index(text, ") REFERENCES ") + len(") REFERENCES ")
		open := at + strings.Index(text[at:], "(")
		end := open + strings.Index(text[open:], ")")
		m := reference.FindStringSubmatch(text[at:open])
		if m == nil {
			return within(0, at, id.Parent) // a table of another schema
		}
		table := r.relation(unquotedName(m[2]))
		return withColumns(text[:at], r.columns(id.Parent), spelled) + m[1] + spelled(table) +
			withColumns(text[open:end], r.columns(table), spelled) +
			withColumns(text[end:], r.columns(id.Parent), spelled)
	case model.KindSequence:
		if m := sequenceOwner.FindStringSubmatch(text); m != nil {
			table, column := r.relation(unquotedName(m[1])), unquotedName(m[2])
			if to, ok := r.columns(table)[column]; ok {
				column = to
			}
			return strings.TrimSuffix(text, m[0]) + ";owned_by=" + nsToken + "." + r.quoted(table) + "." + r.quoted(column)
		}
	case model.KindTrigger:
		if m := triggerParts.FindStringSubmatch(text); m != nil {
			return m[1] + withColumns(m[2], r.columns(id.Parent), spelled) + m[3] +
				spelled(r.relation(unquotedName(m[4]))) + query(m[5], "", oldAndNew...)
		}
	case model.KindRule:
		if m := ruleParts.FindStringSubmatch(text); m != nil {
			return m[1] + spelled(r.relation(unquotedName(m[2]))) + query(m[3], "", oldAndNew...)
		}
	case model.KindPolicy:
		at := len(text)
		if m := policyClause.FindStringIndex(text); m != nil {
			at = m[0]
		}
		old := id.Parent
		for _, hint := range r.renames {
			if hint.To.Parent == "" && hint.To.Name == id.Parent {
				old = hint.From.Name
				break
			}
		}
		return text[:at] + query(text[at:], id.Parent, namedSource{old, querySource{id.Parent, true}})
	case model.KindStatistics:
		return r.statistics(id.Name, text, spelled)
	}
	return text
}

// statistics lists the columns first, by name, and then the expressions.
func (r *objectRenames) statistics(name, text string, spelled func(string) string) string {
	m := statisticsParts.FindStringSubmatch(text)
	if m == nil {
		return text
	}
	table := r.relation(unquotedName(m[5]))
	var columns, expressions []string
	for _, item := range listItems(m[3]) {
		item = withColumns(item, r.columns(table), spelled)
		if plainColumn.MatchString(item) {
			columns = append(columns, item)
		} else {
			expressions = append(expressions, item)
		}
	}
	slices.SortFunc(columns, func(a, b string) int { return strings.Compare(unquotedName(a), unquotedName(b)) })
	return m[1] + spelled(name) + m[2] + strings.Join(append(columns, expressions...), ", ") + m[4] + spelled(table)
}

// view is the definition of a view, which keeps the names of its output
// columns: they need a rename of their own to match the desired ones.
func (r *objectRenames) view(id model.ObjectId, have, want string) (string, []outputRename) {
	nowQuery, nowColumns, rest, ok := viewParts(have)
	thenQuery, _, _, thenOK := viewParts(want)
	if !ok || !thenOK {
		return have, nil
	}
	names := r.names(r.spelling(want))
	unchanged := queryNames{
		relation: func(old string) string { return old },
		columns:  func(string) map[string]string { return nil },
		spelled:  names.spelled,
	}
	_, before, ok := renamedQuery(nowQuery, names, nil, "", nil)
	_, after, thenOK := renamedQuery(thenQuery, unchanged, nil, "", nil)
	if !ok || !thenOK || len(before) != len(after) {
		return have, nil
	}
	var outputs []outputRename
	for i, name := range before {
		if name != after[i] {
			outputs = append(outputs, outputRename{name, after[i]})
		}
	}
	for _, output := range outputs {
		if r.actual == nil || slices.Contains(before, output.to) || !r.grantFollows(id, output) {
			return have, nil
		}
	}
	columns, ok := renamedColumnList(nowColumns, before, after)
	query, _, queryOK := renamedQuery(nowQuery, names, nil, "", after)
	if !ok || !queryOK || r.actual == nil {
		return have, nil
	}
	return "viewdef=" + query + ";cols=" + columns + rest, outputs
}

// grantFollows reports whether a column's own grant can follow its rename: it
// neither has to go nor to change.
func (r *objectRenames) grantFollows(view model.ObjectId, output outputRename) bool {
	old := r.oldID(view).Name
	have, granted := r.actual.Objects[model.ObjectId{Kind: model.KindPrivileges, Name: output.from, Parent: old}]
	want, wanted := r.desired.Objects[model.ObjectId{Kind: model.KindPrivileges, Name: output.to, Parent: view.Name}]
	if !granted {
		return true
	}
	for _, name := range []string{old, view.Name} {
		if slices.Contains(r.approvedDrops, model.ObjectId{Kind: model.KindPrivileges, Name: output.from, Parent: name}) {
			return false
		}
	}
	return !wanted || want.Definition == have.Definition
}

func (r *objectRenames) names(spelled func(string) string) queryNames {
	return queryNames{relation: r.relation, columns: r.columns, spelled: spelled}
}

func (r *objectRenames) quoted(name string) string {
	quoted, err := Quote(name)
	if err != nil {
		r.failed = err
	}
	return quoted
}

func (r *objectRenames) spelling(want string) func(string) string {
	quoted := quotedNames.FindAllString(want, -1)
	return func(name string) string {
		if q := r.quoted(name); slices.Contains(quoted, q) {
			return q
		}
		return name
	}
}

// relation is a relation's new name; all kinds of relations share one set of
// names.
func (r *objectRenames) relation(old string) string {
	for _, hint := range r.renames {
		if hint.From.Name == old && slices.Contains(relationKinds, hint.From.Kind) {
			return hint.To.Name
		}
	}
	return old
}

func (r *objectRenames) oldID(id model.ObjectId) model.ObjectId {
	for _, hint := range r.renames {
		if hint.To == id {
			return hint.From
		}
	}
	return id
}

// columns are the new names of a relation's columns; a partition has those of
// its parent.
func (r *objectRenames) columns(relation string) map[string]string {
	out := map[string]string{}
	for at := relation; at != ""; {
		for _, hint := range r.renames {
			if hint.To.Kind == model.KindColumn && hint.To.Parent == at {
				out[hint.From.Name] = hint.To.Name
			}
		}
		parent := ""
		for id := range r.desired.Objects {
			if id.Kind == model.KindPartition && id.Name == at {
				parent = id.Parent
			}
		}
		at = parent
	}
	if relation == "" || len(out) > 0 {
		return out
	}
	return r.viewColumns(relation)
}

// viewColumns are the output columns that a view's own change renames.
func (r *objectRenames) viewColumns(name string) map[string]string {
	if known, ok := r.views[name]; ok {
		return known
	}
	r.views[name] = nil
	if r.actual == nil {
		return nil
	}
	for _, kind := range []model.ObjectKind{model.KindView, model.KindMaterializedView} {
		id := model.ObjectId{Kind: kind, Name: name}
		want, wanted := r.desired.Objects[id]
		have, had := r.actual.Objects[r.oldID(id)]
		if !wanted || !had || have.Definition == want.Definition {
			continue
		}
		canonical, outputs := r.view(id, have.Definition.Canonical(), want.Definition.Canonical())
		if canonical == want.Definition.Canonical() {
			columns := map[string]string{}
			for _, output := range outputs {
				columns[output.from] = output.to
			}
			r.views[name] = columns
		}
	}
	return r.views[name]
}

// viewParts splits "viewdef=<query>;cols=<name type, ...>;options=...".
func viewParts(canonical string) (query, columns, rest string, ok bool) {
	restAt := strings.LastIndex(canonical, ";options=")
	if restAt < 0 {
		return "", "", "", false
	}
	columnsAt := strings.LastIndex(canonical[:restAt], ";cols=")
	if columnsAt < 0 {
		return "", "", "", false
	}
	return canonical[len("viewdef="):columnsAt], canonical[columnsAt+len(";cols=") : restAt], canonical[restAt:], true
}

// renamedColumnList renames in "name type, name type", where a name is not
// quoted.
func renamedColumnList(columns string, before, after []string) (string, bool) {
	var out strings.Builder
	for i, name := range before {
		rest, ok := strings.CutPrefix(columns, name+" ")
		if !ok {
			return "", false
		}
		next := len(rest)
		if i+1 < len(before) {
			if next = strings.Index(rest, ", "+before[i+1]+" "); next < 0 {
				return "", false
			}
			out.WriteString(after[i] + " " + rest[:next] + ", ")
			columns = rest[next+len(", "):]
			continue
		}
		out.WriteString(after[i] + " " + rest)
	}
	return out.String(), true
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
