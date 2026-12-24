package sl

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// ALTER TABLE only edits the stored schema, except that DROP COLUMN rewrites the rows.
var schemaLock = model.ChangeHazard{LockLevel: model.LockAccessExclusive}
var rewritesLock = model.ChangeHazard{LockLevel: model.LockAccessExclusive, RewritesTable: true}
var tableRebuildHazard = model.ChangeHazard{LockLevel: model.LockAccessExclusive, RewritesTable: true,
	Notes: []string{"run with PRAGMA foreign_keys = OFF set before BEGIN, or dropping the old table fires ON DELETE actions",
		"run PRAGMA foreign_key_check before COMMIT"}}

var validatesLock = model.ChangeHazard{LockLevel: model.LockAccessExclusive, ValidatesRows: true}

func mkchange(target model.ObjectId, action model.ChangeAction, safety model.ChangeSafety,
	statements []string, expected *model.Definition, reason string,
	hazard model.ChangeHazard) ([]model.PlannedChange, error) {
	c, err := model.NewPlannedChange(0, target, action, safety, statements, expected, reason, false, hazard)
	if err != nil {
		return nil, err
	}
	return []model.PlannedChange{c}, nil
}

func onechange(target model.ObjectId, action model.ChangeAction, safety model.ChangeSafety,
	statements []string, expected *model.Definition, reason string,
	hazard model.ChangeHazard) model.PlannedChange {
	c, err := model.NewPlannedChange(0, target, action, safety, statements, expected, reason, false, hazard)
	if err != nil {
		panic(err)
	}
	return c
}

func bindSQL(sqlText, namespace string) string {
	return strings.ReplaceAll(sqlText, NamespaceToken, QuoteIdentifier(namespace))
}

func bindObj(obj model.SchemaObject, key, namespace string) string {
	return bindSQL(obj.Attributes[key], namespace)
}

func rowidAlias(name string) bool {
	if !Alter354Runtime() {
		return false
	}
	switch strings.ToUpper(name) {
	case "ROWID", "_ROWID_", "OID":
		return true
	}
	return false
}

func namedConstraint(obj model.SchemaObject) bool { return obj.Attributes[ConstraintNamed] == "true" }

func topLevelWords(fragment string, wanted ...string) int {
	set := map[string]bool{}
	for _, w := range wanted {
		set[w] = true
	}
	depth, count := 0, 0
	for _, tok := range Tokens(fragment) {
		switch tok.Text {
		case "(":
			depth++
		case ")":
			depth--
		default:
			if depth == 0 && set[tok.Upper] {
				count++
			}
		}
	}
	return count
}

func topLevelNotNullConstraints(fragment string) int {
	toks := Tokens(fragment)
	depth, count := 0, 0
	for i, tok := range toks {
		switch tok.Text {
		case "(":
			depth++
		case ")":
			depth--
		default:
			if depth == 0 && tok.Upper == "NOT" && i+1 < len(toks) && toks[i+1].Upper == "NULL" {
				count++
			}
		}
	}
	return count
}

func manual(id model.ObjectId, reason string) ([]model.PlannedChange, error) {
	return mkchange(id, model.ChangeAlter, model.SafetyDestructive, nil, nil, reason, model.HazardNone)
}

func fieldsOf(canonical string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(canonical, ";") {
		if eq := strings.IndexByte(part, '='); eq > 0 {
			out[part[:eq]] = part[eq+1:]
		}
	}
	return out
}

// state is what a render works from: the actual snapshot already carries the
// names the rename hints lead to.
type state struct {
	desired, actual model.SchemaSnapshot
	// approved are the unexpected objects prune or retire removes in this run.
	approved model.ObjectSet
	ns       string
}

// Render implements SPEC D.6.
func Render(d model.Difference, desired, actual model.SchemaSnapshot,
	targetNamespace string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	id := d.ID
	unexpected := d.Type == model.DifferenceUnexpected
	snap := desired
	if unexpected {
		snap = actual
	}
	obj, ok := snap.Objects[id]
	if !ok {
		return nil, core.NewPlanningErrorf("difference %s is not renderable", id)
	}
	now := spi.RenamedID(id, options.Renames)
	after, newIDs := afterRenames(actual, desired, options.Renames)
	st := &state{desired: desired, actual: after, approved: model.NewObjectSet(), ns: targetNamespace}
	renamed := now
	if to, ok := newIDs[now]; ok {
		renamed = to
	}
	if st.settledByRename(d, renamed) {
		return nil, nil
	}
	for _, drop := range options.ApprovedDrops {
		st.approved.Add(spi.RenamedID(drop, options.Renames))
	}
	if unexpected {
		st.approved.Add(now)
	}
	table := ""
	if now.Kind == model.KindTable {
		table = now.Name
	} else if now.Kind == model.KindColumn || tableConstraintKind(now.Kind) {
		table = now.Parent
	}
	if table != "" && st.needsRebuild(table) {
		stmts, err := st.rebuildStatements(table)
		if err != nil {
			return nil, err
		}
		converts := st.conversions(table)
		reason := strings.ToLower(d.Type.String()) + " " + id.String() + st.rebuildNote(table, converts)
		hazard := tableRebuildHazard
		hazard.Notes = slices.Clone(hazard.Notes)
		if _, _, reachable := st.rowIDCopy(table); !reachable {
			hazard.Notes = append(hazard.Notes, "row ids are renumbered: columns are named rowid, _rowid_ and oid")
		}
		hazard.Notes = append(hazard.Notes, converts...)
		if unexpected {
			return mkchange(id, model.ChangeDrop, model.SafetyDestructive, stmts, nil, reason, hazard)
		}
		safety := model.SafetyDestructive
		if st.altersNoValue(table) {
			safety = model.SafetyRebuild
		}
		return mkchange(id, model.ChangeAlter, safety, stmts, &obj.Definition, reason, hazard)
	}
	switch d.Type {
	case model.DifferenceMissing:
		return st.missing(id, obj)
	case model.DifferenceDrifted:
		return st.drifted(id, obj)
	case model.DifferenceUnexpected:
		return st.unexpected(id, now, obj)
	default:
		return nil, core.NewPlanningErrorf("difference %s of type %s is not renderable", id, d.Type)
	}
}

// settledByRename reports whether the renames alone make the object what the
// script wants; now is its id after them.
func (st *state) settledByRename(d model.Difference, now model.ObjectId) bool {
	want, wanted := st.desired.Objects[now]
	have, ok := st.actual.Objects[now]
	if !wanted || !ok || want.Definition != have.Definition {
		return false
	}
	switch d.Type {
	case model.DifferenceDrifted:
		return d.Actual != nil && d.Expected != nil && *d.Actual != *d.Expected
	case model.DifferenceMissing:
		return true
	default:
		return now != d.ID
	}
}

func (st *state) rebuildNote(table string, converts []string) string {
	var gone []string
	for _, o := range st.differences(table).gone {
		if o.ID.Kind == model.KindColumn {
			gone = append(gone, o.ID.Name)
		}
	}
	note := " (atomic table rebuild"
	if len(gone) > 0 {
		note += ", drops column " + strings.Join(gone, ", ")
	}
	for _, c := range converts {
		note += "; " + c
	}
	return note + ")"
}

// inOrder lists the objects a filter selects, in object-id order.
func inOrder(snapshot model.SchemaSnapshot, keep func(model.SchemaObject) bool) []model.SchemaObject {
	var out []model.SchemaObject
	for _, o := range snapshot.Objects {
		if keep(o) {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b model.SchemaObject) int { return a.ID.Compare(b.ID) })
	return out
}

type tableDifferences struct{ missing, drifted, gone []model.SchemaObject }

// conversions is what the copy does to stored values, for each column whose
// affinity changes.
func (st *state) conversions(table string) []string {
	integers := func(a string) bool { return a == "INTEGER" || a == "NUMERIC" }
	var out []string
	for _, name := range st.commonColumns(table) {
		from, to := affinityOf(table, name, st.actual), affinityOf(table, name, st.desired)
		if from == to || to == "BLOB" || integers(from) && integers(to) {
			continue
		}
		example := "'007' becomes 7"
		switch {
		case to == "TEXT" && from == "REAL":
			example = "7.0 becomes '7.0'"
		case to == "TEXT":
			example = "7 becomes '7'"
		case to == "REAL" && integers(from):
			example = "7 becomes 7.0, and large integers lose digits"
		case to == "REAL":
			example = "'007' becomes 7.0"
		case from == "REAL":
			example = "7.0 becomes 7"
		}
		if isStrict(table, st.desired) {
			example += "; the run fails on a value that does not fit"
		}
		out = append(out, "converts stored values of "+name+" from "+from+" to "+to+" ("+example+")")
	}
	return out
}

func affinityOf(table, column string, snapshot model.SchemaSnapshot) string {
	for _, o := range columnsOf(table, snapshot) {
		if key(o.ID.Name) == key(column) {
			return affinity(fieldsOf(o.Definition.Canonical())["type"], isStrict(table, snapshot))
		}
	}
	return ""
}

func columnsOf(table string, snapshot model.SchemaSnapshot) []model.SchemaObject {
	return inOrder(snapshot, func(o model.SchemaObject) bool {
		return o.ID.Kind == model.KindColumn && o.ID.Parent == table
	})
}

func tableOption(table string, snapshot model.SchemaSnapshot, option string) bool {
	return slices.Contains(strings.Split(snapshot.Objects[tableOID(table)].Attributes[TableOptions], ";"), option)
}

func isStrict(table string, snapshot model.SchemaSnapshot) bool {
	return tableOption(table, snapshot, "strict=1")
}

// rowIDColumn is the column that is another name for the row id.
func rowIDColumn(table string, snapshot model.SchemaSnapshot) string {
	for _, o := range columnsOf(table, snapshot) {
		if o.Attributes[RowID] == "true" {
			return o.ID.Name
		}
	}
	return ""
}

// rowIDCopy is the names under which a copy writes and reads the row ids:
// empty where the tables have none or a copied column carries them, and not
// reachable where real columns hide all their names.
func (st *state) rowIDCopy(table string) (into, from string, reachable bool) {
	column := rowIDColumn(table, st.desired)
	if !tableOption(table, st.desired, "wr=0") || !tableOption(table, st.actual, "wr=0") ||
		column != "" && slices.Contains(st.commonColumns(table), column) {
		return "", "", true
	}
	nameIn := func(snapshot model.SchemaSnapshot) string {
		columns := columnsOf(table, snapshot)
		for _, name := range []string{"rowid", "_rowid_", "oid"} {
			if !slices.ContainsFunc(columns, func(o model.SchemaObject) bool { return key(o.ID.Name) == key(name) }) {
				return name
			}
		}
		return ""
	}
	into, from = nameIn(st.desired), nameIn(st.actual)
	if into == "" || from == "" {
		return "", "", false
	}
	return into, from, true
}

// altersNoValue reports whether a rebuild only spells column types
// differently: every row stays as it is.
func (st *state) altersNoValue(table string) bool {
	diff := st.differences(table)
	if st.desired.Objects[tableOID(table)].Definition != st.actual.Objects[tableOID(table)].Definition ||
		isStrict(table, st.desired) || len(diff.missing) > 0 {
		return false
	}
	for id := range st.actual.Objects {
		// approved or not, what the script does not have would be lost
		if _, wanted := st.desired.Objects[id]; !wanted && id.Parent == table &&
			(id.Kind == model.KindColumn || tableConstraintKind(id.Kind)) {
			return false
		}
	}
	for _, o := range diff.drifted {
		if o.ID.Kind != model.KindColumn || !onlyTypeChanges(o, st.actual.Objects[o.ID]) ||
			affinityOf(table, o.ID.Name, st.desired) != affinityOf(table, o.ID.Name, st.actual) {
			return false
		}
	}
	_, _, reachable := st.rowIDCopy(table)
	return reachable && rowIDColumn(table, st.desired) == rowIDColumn(table, st.actual)
}

func onlyTypeChanges(want, have model.SchemaObject) bool {
	wf, af := fieldsOf(want.Definition.Canonical()), fieldsOf(have.Definition.Canonical())
	delete(wf, "type")
	delete(af, "type")
	return maps.Equal(wf, af)
}

// differences is what changes inside a table: its columns and constraints.
func (st *state) differences(table string) tableDifferences {
	inside := func(o model.SchemaObject) bool {
		return o.ID.Parent == table && (o.ID.Kind == model.KindColumn || tableConstraintKind(o.ID.Kind))
	}
	return tableDifferences{
		missing: inOrder(st.desired, func(o model.SchemaObject) bool {
			_, have := st.actual.Objects[o.ID]
			return inside(o) && !have
		}),
		drifted: inOrder(st.desired, func(o model.SchemaObject) bool {
			have, ok := st.actual.Objects[o.ID]
			return inside(o) && ok && have.Definition != o.Definition
		}),
		gone: inOrder(st.actual, func(o model.SchemaObject) bool {
			_, wanted := st.desired.Objects[o.ID]
			return inside(o) && !wanted && st.approved.Has(o.ID)
		}),
	}
}

// needsRebuild reports whether the changes inside a table need the generalized
// rebuild. One change that does takes all others along: the direct forms before
// or after it would meet a table that lacks what they alter, or already has it.
func (st *state) needsRebuild(table string) bool {
	want, wanted := st.desired.Objects[tableOID(table)]
	have, exists := st.actual.Objects[tableOID(table)]
	if !wanted || !exists {
		return false
	}
	if want.Definition != have.Definition {
		return true
	}
	diff := st.differences(table)
	isColumn := func(o model.SchemaObject) bool { return o.ID.Kind == model.KindColumn }
	var added []string
	for _, o := range diff.missing {
		if isColumn(o) {
			added = append(added, o.ID.Name)
		}
	}
	for _, o := range diff.missing {
		if !isColumn(o) {
			if !st.comesWithColumn(o, added) && !nativeCheck(o) {
				return true
			}
			continue
		}
		if !canAddColumnDirectly(o.ID, o, fieldsOf(o.Definition.Canonical())) ||
			slices.ContainsFunc(added, func(c string) bool {
				return c != o.ID.Name && mentions(o.Attributes[ColumnSQL], c)
			}) {
			return true
		}
	}
	for _, o := range diff.drifted {
		before := st.actual.Objects[o.ID]
		if isColumn(o) && !onlyNullabilityChanges(o, before) ||
			!isColumn(o) && !(nativeCheck(o) && nativeCheck(before)) {
			return true
		}
	}
	dropsColumn := false
	for _, o := range diff.gone {
		if !isColumn(o) {
			if !nativeCheck(o) {
				return true
			}
			continue
		}
		dropsColumn = true
		if rowidAlias(o.ID.Name) || isMentioned(o.ID, st.actual) {
			return true
		}
	}
	// SQLite refuses to drop the last column that holds data
	return dropsColumn && len(st.commonColumns(table)) == 0
}

func nativeCheck(o model.SchemaObject) bool {
	return o.ID.Kind == model.KindCheck && AlterCheckRuntime() && namedConstraint(o)
}

// comesWithColumn reports whether ADD COLUMN creates this constraint: it is a
// reference or check in an added column's own definition, and appending it leads
// to the desired name.
func (st *state) comesWithColumn(o model.SchemaObject, added []string) bool {
	column := o.Attributes[InlineColumn]
	if column == "" || !slices.Contains(added, column) ||
		(o.ID.Kind != model.KindForeignKey && o.ID.Kind != model.KindCheck) {
		return false
	}
	before := 0
	for id := range st.actual.Objects {
		if id.Kind == o.ID.Kind && id.Parent == o.ID.Parent {
			before++
		}
	}
	return namedConstraint(o) || o.ID.Name == syntheticName(o.ID.Kind, before+1, []string{column})
}

func onlyNullabilityChanges(want, have model.SchemaObject) bool {
	wf, af := fieldsOf(want.Definition.Canonical()), fieldsOf(have.Definition.Canonical())
	for _, fields := range []map[string]string{wf, af} {
		for k := range fields {
			if k != "notnull" && wf[k] != af[k] {
				return false
			}
		}
	}
	// DROP NOT NULL removes one constraint; there may be several, or none
	// because the primary key of a STRICT or WITHOUT ROWID table implies it
	before := topLevelNotNullConstraints(have.Attributes[ColumnSQL])
	return Alter353Runtime() && (before == 1 || before == 0 && wf["notnull"] == "true")
}

func mentions(sqlText, name string) bool {
	return slices.ContainsFunc(Tokens(sqlText), func(t Token) bool {
		return (t.Kind == 'w' || t.Kind == 'q') && key(UnquoteIdentifier(t.Text)) == key(name)
	})
}

// isMentioned reports whether anything but the column itself names it, as far
// as a lexical search can tell.
func isMentioned(column model.ObjectId, snapshot model.SchemaSnapshot) bool {
	for id, o := range snapshot.Objects {
		sibling := id.Parent == column.Parent
		sqlText := ""
		switch {
		case id.Kind == model.KindColumn:
			if sibling && id != column {
				sqlText = o.Attributes[ColumnSQL]
			}
		case tableConstraintKind(id.Kind):
			if sibling && o.Attributes[InlineColumn] == column.Name {
				return true
			}
			sqlText = o.Attributes[ConstraintSQL]
		case id.Kind == model.KindTable, id.Kind == model.KindIndex && !sibling:
		default:
			sqlText = o.Attributes[CreateSQL]
		}
		if sqlText != "" && mentions(sqlText, column.Name) {
			return true
		}
	}
	return false
}

func (st *state) missing(id model.ObjectId, want model.SchemaObject) ([]model.PlannedChange, error) {
	switch id.Kind {
	case model.KindTable, model.KindIndex, model.KindView, model.KindTrigger:
		return mkchange(id, model.ChangeCreate, model.SafetyAdditive,
			[]string{bindObj(want, CreateSQL, st.ns)}, &want.Definition, "missing "+id.String(), model.HazardNone)
	case model.KindColumn:
		return st.missingColumn(id, id, want)
	case model.KindForeignKey, model.KindCheck:
		if column := want.Attributes[InlineColumn]; column != "" {
			columnID := oid(model.KindColumn, column, id.Parent)
			if _, exists := st.actual.Objects[columnID]; !exists {
				return st.missingColumn(id, columnID, st.desired.Objects[columnID])
			}
		}
		return mkchange(id, model.ChangeCreate, model.SafetyAdditive,
			[]string{bindSQL(addConstraint(id, want), st.ns)}, &want.Definition, "missing "+id.String(), validatesLock)
	default:
		return manual(id, "missing "+id.String()+" requires a manual change")
	}
}

func canAddColumnDirectly(id model.ObjectId, want model.SchemaObject, fields map[string]string) bool {
	if rowidAlias(id.Name) || strings.HasPrefix(want.Attributes[Generated], "stored:") {
		return false
	}
	fragment := want.Attributes[ColumnSQL]
	if topLevelWords(fragment, "PRIMARY", "UNIQUE") > 0 {
		return false
	}
	dflt := fields["default"]
	return dflt == "" || IsConstantDefault(dflt)
}

// missingColumn renders ADD COLUMN; target is the column or a constraint its
// definition declares.
func (st *state) missingColumn(target, id model.ObjectId, want model.SchemaObject) ([]model.PlannedChange, error) {
	fields := fieldsOf(want.Definition.Canonical())
	alter := bindSQL("ALTER TABLE "+NamespaceToken+"."+QuoteIdentifier(id.Parent)+
		" ADD COLUMN "+want.Attributes[ColumnSQL], st.ns)
	expected := st.desired.Objects[target].Definition
	hazard := schemaLock
	if topLevelWords(want.Attributes[ColumnSQL], "CHECK") > 0 {
		hazard = validatesLock
	}
	if fields["notnull"] != "true" {
		return mkchange(target, model.ChangeCreate, model.SafetyAdditive, []string{alter}, &expected,
			"missing nullable column "+id.Name, hazard)
	}
	if dflt := fields["default"]; dflt != "" && IsConstantDefault(dflt) && !strings.EqualFold(dflt, "NULL") {
		return mkchange(target, model.ChangeCreate, model.SafetyAdditive, []string{alter}, &expected,
			"missing NOT NULL column "+id.Name+" with a constant default", hazard)
	}
	// SQLite accepts this on an empty table and refuses it on any other
	return mkchange(target, model.ChangeCreate, model.SafetyDestructive, []string{alter}, &expected,
		"missing NOT NULL column "+id.Name+" (fails on existing rows)", validatesLock)
}

func (st *state) drifted(id model.ObjectId, want model.SchemaObject) ([]model.PlannedChange, error) {
	reason := "drifted " + id.String()
	switch id.Kind {
	case model.KindIndex, model.KindView, model.KindTrigger:
		return []model.PlannedChange{
			onechange(id, model.ChangeDrop, model.SafetyRebuild, []string{bindObj(want, DropSQL, st.ns)},
				nil, reason, schemaLock),
			onechange(id, model.ChangeCreate, model.SafetyRebuild, []string{bindObj(want, CreateSQL, st.ns)},
				&want.Definition, reason, schemaLock)}, nil
	case model.KindColumn:
		op, safety, hazard := "DROP", model.SafetyRebuild, schemaLock
		if fieldsOf(want.Definition.Canonical())["notnull"] == "true" {
			op, safety, hazard = "SET", model.SafetyDestructive, validatesLock
			reason += " (SET NOT NULL validates existing rows)"
		}
		return mkchange(id, model.ChangeAlter, safety, []string{bindSQL("ALTER TABLE "+NamespaceToken+"."+
			QuoteIdentifier(id.Parent)+" ALTER COLUMN "+QuoteIdentifier(id.Name)+" "+op+" NOT NULL", st.ns)},
			&want.Definition, reason, hazard)
	case model.KindCheck:
		return []model.PlannedChange{
			onechange(id, model.ChangeDrop, model.SafetyRebuild,
				[]string{bindSQL(dropConstraint(id), st.ns)}, nil, reason, schemaLock),
			onechange(id, model.ChangeCreate, model.SafetyRebuild,
				[]string{bindSQL(addConstraint(id, want), st.ns)}, &want.Definition, reason, validatesLock)}, nil
	default:
		return manual(id, reason+" requires a manual change")
	}
}

// unexpected renders a drop; now is the id once the rename hints have run.
func (st *state) unexpected(id, now model.ObjectId, have model.SchemaObject) ([]model.PlannedChange, error) {
	if now.Parent != "" && st.approved.Has(tableOID(now.Parent)) {
		return nil, nil // goes with its table
	}
	safety, hazard := model.SafetyRebuild, schemaLock
	drop := have.Attributes[DropSQL]
	switch id.Kind {
	case model.KindTable:
		safety = model.SafetyDestructive
	case model.KindColumn:
		safety = model.SafetyDestructive
		// a virtual column has no stored values to remove
		if !strings.HasPrefix(have.Attributes[Generated], "virtual:") {
			hazard = rewritesLock
		}
		drop = "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(now.Parent) +
			" DROP COLUMN " + QuoteIdentifier(now.Name)
	case model.KindCheck:
		drop = dropConstraint(now)
	}
	if drop == "" {
		return nil, core.NewPlanningErrorf("unexpected %s has no drop statement", id)
	}
	return mkchange(id, model.ChangeDrop, safety, []string{bindSQL(drop, st.ns)}, nil,
		"unexpected "+id.String(), hazard)
}

// rebuildStatements is SQLite's documented safe ordering: create the
// replacement, copy, drop the old table, rename the replacement.
func (st *state) rebuildStatements(table string) ([]string, error) {
	if err := st.enforceUnexpectedDependents(table); err != nil {
		return nil, err
	}
	temp := "__rcl_new_" + table
	desiredSQL := st.desired.Objects[tableOID(table)].Attributes[TableSQL]
	ts := Tokens(desiredSQL)
	objectIndex := 1
	if len(ts) > 1 && ts[1].Upper != "TABLE" {
		objectIndex = 2
	}
	nameToken, ok := ObjectNameToken(ts, objectIndex)
	if !ok {
		return nil, core.NewPlanningErrorf("table %s has an unparseable CREATE TABLE", table)
	}
	newTable, oldTable := NamespaceToken+"."+QuoteIdentifier(temp), NamespaceToken+"."+QuoteIdentifier(table)
	stmts := []string{"PRAGMA defer_foreign_keys = ON", ReplaceToken(desiredSQL, nameToken, newTable)}
	var into, from []string
	if to, of, _ := st.rowIDCopy(table); to != "" {
		into, from = append(into, to), append(from, of)
	}
	for _, c := range st.commonColumns(table) {
		into, from = append(into, QuoteIdentifier(c)), append(from, QuoteIdentifier(c))
	}
	if len(into) == 0 {
		// nothing to copy: each row is kept as a row of defaults
		into, from = defaultRow(table, st.desired)
	}
	if len(into) > 0 {
		// OR ABORT: a conflict clause of the new table must not discard rows
		stmts = append(stmts, "INSERT OR ABORT INTO "+newTable+" ("+strings.Join(into, ", ")+
			") SELECT "+strings.Join(from, ", ")+" FROM "+oldTable)
	}
	if isAutoincrement(table, st.desired) && isAutoincrement(table, st.actual) {
		// the copy only knows the surviving rows; keep the old high-water mark
		// so that ids of deleted rows are never handed out again
		sequence := NamespaceToken + ".sqlite_sequence"
		stmts = append(stmts,
			"DELETE FROM "+sequence+" WHERE name = "+StringLiteral(temp),
			"INSERT INTO "+sequence+" (name, seq) SELECT "+StringLiteral(temp)+
				", seq FROM "+sequence+" WHERE name = "+StringLiteral(table))
	}
	// otherwise RENAME rejects every view and trigger whose tables are in flux
	stmts = append(stmts, "DROP TABLE "+oldTable,
		"PRAGMA legacy_alter_table = ON",
		"ALTER TABLE "+newTable+" RENAME TO "+QuoteIdentifier(table),
		"PRAGMA legacy_alter_table = OFF")
	// what DROP TABLE removes besides the table; views are only text and stay
	for _, dependent := range inOrder(st.desired, func(o model.SchemaObject) bool {
		return o.ID.Parent == table && (o.ID.Kind == model.KindIndex || o.ID.Kind == model.KindTrigger)
	}) {
		stmts = append(stmts, dependent.Attributes[CreateSQL])
	}
	for i := range stmts {
		stmts[i] = bindSQL(stmts[i], st.ns)
	}
	return stmts, nil
}

// defaultRow is one insertable column and its default, for a copy without
// common columns.
func defaultRow(table string, desired model.SchemaSnapshot) (into, from []string) {
	columns := inOrder(desired, func(o model.SchemaObject) bool {
		return o.ID.Kind == model.KindColumn && o.ID.Parent == table && o.Attributes[Generated] == ""
	})
	if len(columns) == 0 {
		return nil, nil
	}
	dflt, ok := columns[0].Attributes[ColumnDefault]
	if !ok {
		dflt = "NULL"
	}
	return []string{QuoteIdentifier(columns[0].ID.Name)}, []string{"(" + dflt + ")"}
}

func isAutoincrement(table string, snapshot model.SchemaSnapshot) bool {
	for id, obj := range snapshot.Objects {
		if id.Kind == model.KindColumn && id.Parent == table && obj.Attributes[Autoincrement] == "true" {
			return true
		}
	}
	return false
}

// commonColumns are the columns a copy fills: in both states, and stored rather
// than generated in the new one.
func (st *state) commonColumns(table string) []string {
	have := map[string]bool{}
	for id := range st.actual.Objects {
		if id.Kind == model.KindColumn && id.Parent == table {
			have[key(id.Name)] = true
		}
	}
	common := model.NewObjectSet()
	for id, obj := range st.desired.Objects {
		if id.Kind == model.KindColumn && id.Parent == table && obj.Attributes[Generated] == "" && have[key(id.Name)] {
			common.Add(id)
		}
	}
	var out []string
	for _, id := range common.Sorted() {
		out = append(out, id.Name)
	}
	return out
}

func tableConstraintKind(kind model.ObjectKind) bool {
	return kind == model.KindPrimaryKey || kind == model.KindUnique || kind == model.KindForeignKey || kind == model.KindCheck
}

func actualRebuildDependents(table string, actual model.SchemaSnapshot) []model.ObjectId {
	out := model.NewObjectSet()
	for id := range actual.Objects {
		if id.Parent == table && (id.Kind == model.KindIndex || id.Kind == model.KindTrigger || tableConstraintKind(id.Kind)) {
			out.Add(id)
		}
	}
	for id := range actual.Objects {
		if id.Kind == model.KindView && viewDependsOnTable(id, table, actual, map[model.ObjectId]bool{}, model.NewObjectSet()) {
			out.Add(id)
		}
	}
	return out.Sorted()
}

func (st *state) enforceUnexpectedDependents(table string) error {
	for _, dep := range actualRebuildDependents(table, st.actual) {
		if _, wanted := st.desired.Objects[dep]; wanted || st.approved.Has(dep) {
			continue
		}
		return core.NewPlanningErrorf("unexpected dependent %s depends on %s but is not part of the desired state",
			dep, tableOID(table))
	}
	return nil
}

func viewDependsOnTable(view model.ObjectId, table string, snapshot model.SchemaSnapshot,
	memo map[model.ObjectId]bool, seen model.ObjectSet) bool {
	if v, ok := memo[view]; ok {
		return v
	}
	if seen.Has(view) {
		return false
	}
	seen.Add(view)
	result := false
	if obj, ok := snapshot.Objects[view]; ok {
		if obj.DependsOn.Has(tableOID(table)) {
			result = true
		} else {
			for dep := range obj.DependsOn {
				if dep.Kind == model.KindView {
					if _, exists := snapshot.Objects[dep]; exists && viewDependsOnTable(dep, table, snapshot, memo, seen) {
						result = true
						break
					}
				}
			}
		}
	}
	delete(seen, view)
	memo[view] = result
	return result
}

var rebuildRE = regexp.MustCompile(`(?i)^\s*PRAGMA\s+defer_foreign_keys\s*=\s*ON\b`)

// IsRebuild reports a change that replaces its table.
func IsRebuild(change model.PlannedChange) bool {
	return slices.ContainsFunc(change.Statements, rebuildRE.MatchString)
}

// ApprovalTarget: a rebuild applies everything that differs in its table, so
// the table is what gets approved.
func ApprovalTarget(change model.PlannedChange) model.ObjectId {
	if change.Target.Parent == "" || !IsRebuild(change) {
		return change.Target
	}
	if table := rebuiltTable(change); table != "" {
		return tableOID(table)
	}
	return tableOID(change.Target.Parent)
}

// rebuiltTable is the table a rebuild ends in; the change may name a child
// under its parent's old name.
func rebuiltTable(change model.PlannedChange) string {
	for _, stmt := range change.Statements {
		ts := Tokens(stmt)
		to := slices.IndexFunc(ts, func(t Token) bool { return t.Upper == "RENAME" })
		if len(ts) > 0 && ts[0].Upper == "ALTER" && to > 0 && to+2 < len(ts) {
			return UnquoteIdentifier(ts[to+2].Text)
		}
	}
	return ""
}

// CoveredByCompoundChange lists everything inside a rebuilt table, and its
// indexes and triggers, in either state; or the constraints ADD COLUMN creates
// from the column's own definition.
func CoveredByCompoundChange(change model.PlannedChange, desired, actual model.SchemaSnapshot) []model.ObjectId {
	out := model.NewObjectSet()
	if IsRebuild(change) {
		table := change.Target.Name
		if change.Target.Kind != model.KindTable {
			table = change.Target.Parent
			if _, ok := desired.Objects[tableOID(table)]; !ok {
				table = rebuiltTable(change)
			}
		}
		for _, snapshot := range []model.SchemaSnapshot{desired, actual} {
			for id := range snapshot.Objects {
				if id.Parent == table && (id.Kind == model.KindColumn || id.Kind == model.KindIndex ||
					id.Kind == model.KindTrigger || tableConstraintKind(id.Kind)) {
					out.Add(id)
				}
			}
		}
	} else if change.Action == model.ChangeCreate && change.Target.Parent != "" &&
		slices.ContainsFunc(change.Statements, func(s string) bool { return strings.Contains(s, " ADD COLUMN ") }) {
		column := change.Target.Name
		if change.Target.Kind != model.KindColumn {
			column = desired.Objects[change.Target].Attributes[InlineColumn]
		}
		for id, o := range desired.Objects {
			if id.Parent == change.Target.Parent && tableConstraintKind(id.Kind) && o.Attributes[InlineColumn] == column {
				out.Add(id)
			}
		}
	}
	return out.Sorted()
}

func addConstraint(id model.ObjectId, want model.SchemaObject) string {
	return "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(id.Parent) +
		" ADD CONSTRAINT " + QuoteIdentifier(id.Name) + " " + want.Attributes[ConstraintSQL]
}

func dropConstraint(id model.ObjectId) string {
	return "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(id.Parent) +
		" DROP CONSTRAINT " + QuoteIdentifier(id.Name)
}

func RenderRename(from, to model.ObjectId, actual, desired model.SchemaSnapshot, targetNamespace string) ([]model.PlannedChange, error) {
	sqlText := ""
	if from.Kind == model.KindTable {
		sqlText = "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(from.Name) +
			" RENAME TO " + QuoteIdentifier(to.Name)
	} else if from.Kind == model.KindColumn {
		if rowidAlias(from.Name) || rowidAlias(to.Name) {
			have, ok := actual.Objects[from]
			if !ok {
				return nil, core.NewPlanningErrorf("rename source %s is not in the actual snapshot", from)
			}
			expected := have.Definition
			return mkchange(to, model.ChangeAlter, model.SafetyDestructive, nil, &expected,
				"renamed "+from.String()+" to "+to.String()+" requires a manual table rebuild: SQLite 3.54 prohibits RENAME COLUMN for rowid aliases",
				model.HazardNone)
		}
		// SQLite spells the name this way wherever the column is used
		name := QuoteIdentifier(to.Name)
		if isBare(to, desired) {
			name = to.Name
		}
		// a renamed table goes first
		sqlText = "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(to.Parent) +
			" RENAME COLUMN " + QuoteIdentifier(from.Name) + " TO " + name
	} else {
		return nil, core.NewPlanningErrorf("rename of %s is not supported by SQLite", from)
	}
	have, ok := actual.Objects[from]
	if !ok {
		return nil, core.NewPlanningErrorf("rename source %s is not in the actual snapshot", from)
	}
	expected := have.Definition
	return mkchange(to, model.ChangeAlter, model.SafetyRebuild,
		[]string{bindSQL(sqlText, targetNamespace)}, &expected,
		"renamed "+from.String()+" to "+to.String(), schemaLock)
}

func CoveredChildren(created model.Difference, desired model.SchemaSnapshot) []model.ObjectId {
	if created.ID.Kind != model.KindTable {
		return nil
	}
	var out []model.ObjectId
	for id := range desired.Objects {
		if id.Parent == created.ID.Name && (id.Kind == model.KindColumn || tableConstraintKind(id.Kind)) {
			out = append(out, id)
		}
	}
	model.SortObjectIDs(out)
	return out
}

func DumpStatements(obj model.SchemaObject) []string {
	if obj.ID.Kind == model.KindOther && strings.HasPrefix(obj.ID.Name, "shadow:") {
		return nil // SQLite creates it with its virtual table
	}
	sqlText := obj.Attributes[CreateSQL]
	if sqlText == "" {
		return nil
	}
	return []string{sqlText}
}

func lowerASCII(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}, s)
}

func NameScopes(id model.ObjectId) []string {
	switch id.Kind {
	case model.KindTable, model.KindView, model.KindIndex:
		return []string{"relation:" + lowerASCII(id.Name)}
	case model.KindOther:
		name := id.Name
		if idx := strings.IndexByte(name, ':'); idx >= 0 {
			name = name[idx+1:]
		}
		return []string{"relation:" + lowerASCII(name)}
	case model.KindTrigger:
		return []string{"trigger:" + lowerASCII(id.Name)}
	case model.KindPrimaryKey, model.KindUnique, model.KindForeignKey, model.KindCheck:
		return []string{"constraint:" + id.Parent + "." + id.Name}
	}
	return nil
}
