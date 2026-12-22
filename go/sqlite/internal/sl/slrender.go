package sl

import (
	"strings"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

var rebuildLock = model.ChangeHazard{LockLevel: model.LockAccessExclusive, RewritesTable: true}
var tableRebuildHazard = model.ChangeHazard{LockLevel: model.LockAccessExclusive, RewritesTable: true,
	Notes: []string{"run with PRAGMA foreign_keys = OFF set before BEGIN, or dropping the old table fires ON DELETE actions"}}
var validatesLock = model.ChangeHazard{LockLevel: model.LockAccessExclusive, RewritesTable: true, ValidatesRows: true}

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

// Render implements SPEC D.6.
func Render(d model.Difference, desired, actual model.SchemaSnapshot,
	targetNamespace string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	id := d.ID
	snap := desired
	if d.Type == model.DifferenceUnexpected {
		snap = actual
	}
	obj, ok := snap.Objects[id]
	if !ok {
		return nil, core.NewPlanningErrorf("difference %s is not renderable", id)
	}
	switch d.Type {
	case model.DifferenceMissing:
		return renderMissing(id, obj, desired, actual, targetNamespace, options)
	case model.DifferenceDrifted:
		return renderDrifted(id, obj, d, desired, actual, targetNamespace, options)
	case model.DifferenceUnexpected:
		return renderUnexpected(id, obj, desired, actual, targetNamespace, options)
	default:
		return nil, core.NewPlanningErrorf("difference %s of type %s is not renderable", id, d.Type)
	}
}

func renderMissing(id model.ObjectId, want model.SchemaObject, desired, actual model.SchemaSnapshot,
	ns string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	expected := want.Definition
	switch id.Kind {
	case model.KindTable, model.KindIndex, model.KindView, model.KindTrigger:
		return mkchange(id, model.ChangeCreate, model.SafetyAdditive,
			[]string{bindObj(want, CreateSQL, ns)}, &expected, "missing "+id.String(), model.HazardNone)
	case model.KindColumn:
		return missingColumn(id, want, desired, actual, ns, options)
	case model.KindCheck:
		if Alter353Runtime() && namedConstraint(want) {
			return mkchange(id, model.ChangeCreate, model.SafetyAdditive,
				[]string{bindSQL(addConstraint(id, want), ns)}, &expected, "missing "+id.String(), validatesLock)
		}
		c, err := rebuild(id, want, desired, actual, ns, "missing "+id.String(), options)
		if err != nil {
			return nil, err
		}
		return []model.PlannedChange{c}, nil
	case model.KindPrimaryKey, model.KindUnique, model.KindForeignKey:
		c, err := rebuild(id, want, desired, actual, ns, "missing "+id.String(), options)
		if err != nil {
			return nil, err
		}
		return []model.PlannedChange{c}, nil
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

func missingColumn(id model.ObjectId, want model.SchemaObject, desired, actual model.SchemaSnapshot,
	ns string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	fields := fieldsOf(want.Definition.Canonical())
	fragment := want.Attributes[ColumnSQL]
	alter := "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(id.Parent) +
		" ADD COLUMN " + fragment
	expected := want.Definition
	notnull := fields["notnull"] == "true"
	dflt := fields["default"]
	if !canAddColumnDirectly(id, want, fields) {
		if notnull && dflt == "" {
			return manual(id, "missing NOT NULL column "+id.Name+" requires a manual change")
		}
		c, err := rebuild(id, want, desired, actual, ns, "missing "+id.String(), options)
		if err != nil {
			return nil, err
		}
		return []model.PlannedChange{c}, nil
	}
	if !notnull {
		return mkchange(id, model.ChangeCreate, model.SafetyAdditive, []string{bindSQL(alter, ns)}, &expected,
			"missing nullable column "+id.Name, rebuildLock)
	}
	if dflt != "" && IsConstantDefault(dflt) && !strings.EqualFold(dflt, "NULL") {
		return mkchange(id, model.ChangeCreate, model.SafetyAdditive, []string{bindSQL(alter, ns)}, &expected,
			"missing NOT NULL column "+id.Name+" with a constant default", validatesLock)
	}
	return manual(id, "missing NOT NULL column "+id.Name+" requires a manual change")
}

func renderDrifted(id model.ObjectId, want model.SchemaObject, d model.Difference,
	desired, actual model.SchemaSnapshot, ns string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	expected := want.Definition
	switch id.Kind {
	case model.KindIndex, model.KindView, model.KindTrigger:
		dropSQL := bindObj(want, DropSQL, ns)
		createSQL := bindObj(want, CreateSQL, ns)
		drop := onechange(id, model.ChangeDrop, model.SafetyRebuild, []string{dropSQL}, nil,
			"drifted "+id.String(), rebuildLock)
		create := onechange(id, model.ChangeCreate, model.SafetyRebuild, []string{createSQL}, &expected,
			"drifted "+id.String(), rebuildLock)
		return []model.PlannedChange{drop, create}, nil
	case model.KindTable:
		c, err := rebuild(id, want, desired, actual, ns, "drifted "+id.String(), options)
		if err != nil {
			return nil, err
		}
		return []model.PlannedChange{c}, nil
	case model.KindColumn:
		return driftedColumn(id, want, d, desired, actual, ns, options)
	case model.KindCheck:
		if Alter353Runtime() && namedConstraint(want) && namedConstraint(actual.Objects[id]) {
			drop := onechange(id, model.ChangeDrop, model.SafetyRebuild,
				[]string{bindSQL(dropConstraint(id), ns)}, nil, "drifted "+id.String(), rebuildLock)
			create := onechange(id, model.ChangeCreate, model.SafetyRebuild,
				[]string{bindSQL(addConstraint(id, want), ns)}, &expected, "drifted "+id.String(), validatesLock)
			return []model.PlannedChange{drop, create}, nil
		}
		c, err := rebuild(id, want, desired, actual, ns, "drifted "+id.String(), options)
		if err != nil {
			return nil, err
		}
		return []model.PlannedChange{c}, nil
	case model.KindPrimaryKey, model.KindUnique, model.KindForeignKey:
		c, err := rebuild(id, want, desired, actual, ns, "drifted "+id.String(), options)
		if err != nil {
			return nil, err
		}
		return []model.PlannedChange{c}, nil
	default:
		return manual(id, "drifted "+id.String()+" requires a manual change")
	}
}

func driftedColumn(id model.ObjectId, want model.SchemaObject, d model.Difference,
	desired, actual model.SchemaSnapshot, ns string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	wf := fieldsOf(want.Definition.Canonical())
	af := map[string]string{}
	if d.Actual != nil {
		af = fieldsOf(d.Actual.Canonical())
	}
	keys := map[string]bool{}
	for k := range wf {
		keys[k] = true
	}
	for k := range af {
		keys[k] = true
	}
	var changed []string
	for k := range keys {
		if wf[k] != af[k] {
			changed = append(changed, k)
		}
	}
	onlyNotnull := len(changed) > 0
	for _, k := range changed {
		if k != "notnull" {
			onlyNotnull = false
		}
	}
	expected := want.Definition
	redundantNotNull := topLevelNotNullConstraints(actual.Objects[id].Attributes[ColumnSQL]) > 1
	if Alter353Runtime() && !redundantNotNull && onlyNotnull {
		set := wf["notnull"] == "true"
		op := "DROP"
		safety := model.SafetyRebuild
		hazard := rebuildLock
		reason := "drifted " + id.String()
		if set {
			op = "SET"
			safety = model.SafetyDestructive
			hazard = validatesLock
			reason += " (SET NOT NULL validates existing rows)"
		}
		stmt := "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(id.Parent) +
			" ALTER COLUMN " + QuoteIdentifier(id.Name) + " " + op + " NOT NULL"
		return mkchange(id, model.ChangeAlter, safety, []string{bindSQL(stmt, ns)}, &expected, reason, hazard)
	}
	c, err := rebuild(id, want, desired, actual, ns, "drifted "+id.String(), options)
	if err != nil {
		return nil, err
	}
	return []model.PlannedChange{c}, nil
}

func renderUnexpected(id model.ObjectId, have model.SchemaObject, desired, actual model.SchemaSnapshot,
	ns string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	parent := id.Parent
	if options.RenamedParents != nil && options.RenamedParents[parent] != "" {
		parent = options.RenamedParents[parent]
	}
	safety := model.SafetyRebuild
	if id.Kind == model.KindTable || id.Kind == model.KindColumn {
		safety = model.SafetyDestructive
	}
	reason := "unexpected " + id.String()
	if id.Kind == model.KindColumn {
		if !rowidAlias(id.Name) {
			stmt := "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(parent) +
				" DROP COLUMN " + QuoteIdentifier(id.Name)
			return mkchange(id, model.ChangeDrop, safety, []string{bindSQL(stmt, ns)}, nil, reason, rebuildLock)
		}
		if _, ok := desired.Objects[tableOID(parent)]; ok {
			stmts, err := TableRebuildStatements(parent, desired, actual, ns, options)
			if err != nil {
				return nil, err
			}
			return mkchange(id, model.ChangeDrop, safety, stmts, nil,
				reason+" (SQLite 3.54 prohibits DROP COLUMN for rowid aliases)", tableRebuildHazard)
		}
	}
	if id.Kind == model.KindCheck && Alter353Runtime() && namedConstraint(have) {
		dropID := model.ObjectId{Kind: id.Kind, Name: id.Name, Parent: parent}
		return mkchange(id, model.ChangeDrop, safety, []string{bindSQL(dropConstraint(dropID), ns)}, nil, reason, rebuildLock)
	}
	if id.Kind == model.KindPrimaryKey || id.Kind == model.KindUnique || id.Kind == model.KindForeignKey || id.Kind == model.KindCheck {
		tableID := tableOID(parent)
		if _, ok := desired.Objects[tableID]; ok {
			renamed := parent != id.Parent && id.Parent != ""
			rebuildActual := actual
			rebuildOptions := options
			if renamed {
				rebuildActual = snapshotWithRenamedTable(actual, id.Parent, parent)
				rebuildOptions = optionsForRenamedTable(options, id.Parent, parent, id)
			}
			stmts, err := TableRebuildStatements(parent, desired, rebuildActual, ns, rebuildOptions)
			if err != nil {
				return nil, err
			}
			return mkchange(id, model.ChangeDrop, model.SafetyDestructive, stmts, nil, reason, tableRebuildHazard)
		}
	}
	drop := have.Attributes[DropSQL]
	if drop == "" {
		return nil, core.NewPlanningErrorf("unexpected %s has no drop statement", id)
	}
	return mkchange(id, model.ChangeDrop, safety, []string{bindSQL(drop, ns)}, nil, reason, rebuildLock)
}

func rebuild(id model.ObjectId, want model.SchemaObject, desired, actual model.SchemaSnapshot,
	ns, reason string, options spi.RenderOptions) (model.PlannedChange, error) {
	table := id.Name
	if id.Kind != model.KindTable {
		table = id.Parent
	}
	stmts, err := TableRebuildStatements(table, desired, actual, ns, options)
	if err != nil {
		return model.PlannedChange{}, err
	}
	expected := want.Definition
	return onechange(id, model.ChangeAlter, model.SafetyDestructive, stmts, &expected,
		reason+" (atomic table rebuild)", tableRebuildHazard), nil
}

// TableRebuildStatements implements SQLite's documented replacement-table ordering,
// including protection and atomic recreation of dependents.
func TableRebuildStatements(table string, desired, actual model.SchemaSnapshot,
	namespace string, options spi.RenderOptions) ([]string, error) {
	tableID := tableOID(table)
	desiredTable, ok := desired.Objects[tableID]
	if !ok {
		return nil, core.NewPlanningErrorf("table %s cannot be rebuilt: desired definition is missing", table)
	}
	if _, ok := actual.Objects[tableID]; !ok {
		return nil, core.NewPlanningErrorf("table %s cannot be rebuilt: actual definition is missing", table)
	}
	if err := enforceUnexpectedDependents(table, desired, actual, options); err != nil {
		return nil, err
	}
	temp := "__rcl_new_" + table
	desiredSQL := desiredTable.Attributes[TableSQL]
	ts := Tokens(desiredSQL)
	objectIndex := 1
	if len(ts) > 1 && ts[1].Upper != "TABLE" {
		objectIndex = 2
	}
	nameToken, ok := ObjectNameToken(ts, objectIndex)
	if !ok {
		return nil, core.NewPlanningErrorf("table %s has an unparseable CREATE TABLE", table)
	}
	createNew := ReplaceToken(desiredSQL, nameToken,
		NamespaceToken+"."+QuoteIdentifier(temp))
	common := commonColumns(table, desired, actual)
	stmts := []string{"PRAGMA defer_foreign_keys = ON", createNew}
	if len(common) > 0 {
		cols := make([]string, len(common))
		for i, c := range common {
			cols[i] = QuoteIdentifier(c)
		}
		list := strings.Join(cols, ", ")
		stmts = append(stmts, "INSERT INTO "+NamespaceToken+"."+QuoteIdentifier(temp)+
			" ("+list+") SELECT "+list+" FROM "+NamespaceToken+"."+QuoteIdentifier(table))
	}
	if isAutoincrement(table, desired) && isAutoincrement(table, actual) {
		// the copy only knows the surviving rows; keep the old high-water mark
		// so that ids of deleted rows are never handed out again
		sequence := NamespaceToken + ".sqlite_sequence"
		stmts = append(stmts,
			"DELETE FROM "+sequence+" WHERE name = "+StringLiteral(temp),
			"INSERT INTO "+sequence+" (name, seq) SELECT "+StringLiteral(temp)+
				", seq FROM "+sequence+" WHERE name = "+StringLiteral(table))
	}
	recreation, err := recreationDependents(table, desired)
	if err != nil {
		return nil, err
	}
	for i := len(recreation) - 1; i >= 0; i-- {
		if recreation[i].Kind == model.KindView {
			stmts = append(stmts, "DROP VIEW IF EXISTS "+NamespaceToken+"."+QuoteIdentifier(recreation[i].Name))
		}
	}
	stmts = append(stmts,
		"DROP TABLE "+NamespaceToken+"."+QuoteIdentifier(table),
		"ALTER TABLE "+NamespaceToken+"."+QuoteIdentifier(temp)+" RENAME TO "+QuoteIdentifier(table))
	for _, dep := range recreation {
		obj := desired.Objects[dep]
		create := obj.Attributes[CreateSQL]
		if create == "" {
			return nil, core.NewPlanningErrorf("dependent %s of table %s has no create statement", dep, table)
		}
		stmts = append(stmts, create)
	}
	stmts = append(stmts, "PRAGMA "+NamespaceToken+".foreign_key_check")
	for i := range stmts {
		stmts[i] = bindSQL(stmts[i], namespace)
	}
	return stmts, nil
}

func isAutoincrement(table string, snapshot model.SchemaSnapshot) bool {
	for id, obj := range snapshot.Objects {
		if id.Kind == model.KindColumn && id.Parent == table && obj.Attributes[Autoincrement] == "true" {
			return true
		}
	}
	return false
}

func commonColumns(table string, desired, actual model.SchemaSnapshot) []string {
	have := map[string]bool{}
	for id := range actual.Objects {
		if id.Kind == model.KindColumn && id.Parent == table {
			have[key(id.Name)] = true
		}
	}
	var out []string
	for id, obj := range desired.Objects {
		if id.Kind == model.KindColumn && id.Parent == table && obj.Attributes[Generated] == "" && have[key(id.Name)] {
			out = append(out, id.Name)
		}
	}
	sortStrings(out)
	return out
}

func sortStrings(v []string) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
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

func enforceUnexpectedDependents(table string, desired, actual model.SchemaSnapshot, options spi.RenderOptions) error {
	approved := model.NewObjectSet(options.ApprovedDrops...)
	tableID := tableOID(table)
	for _, dep := range actualRebuildDependents(table, actual) {
		if _, wanted := desired.Objects[dep]; wanted || approved.Has(dep) {
			continue
		}
		return core.NewPlanningErrorf("unexpected dependent %s depends on %s but is not part of the desired state", dep, tableID)
	}
	return nil
}

func recreationDependents(table string, desired model.SchemaSnapshot) ([]model.ObjectId, error) {
	ids := model.NewObjectSet()
	for id := range desired.Objects {
		if id.Parent == table && (id.Kind == model.KindIndex || id.Kind == model.KindTrigger) {
			ids.Add(id)
		}
	}
	for id := range desired.Objects {
		if id.Kind == model.KindView && viewDependsOnTable(id, table, desired, map[model.ObjectId]bool{}, model.NewObjectSet()) {
			ids.Add(id)
		}
	}
	return dependencyOrder(ids.Sorted(), desired)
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

func dependencyOrder(ids []model.ObjectId, snapshot model.SchemaSnapshot) ([]model.ObjectId, error) {
	members := model.NewObjectSet(ids...)
	emitted := model.NewObjectSet()
	var out []model.ObjectId
	remaining := append([]model.ObjectId(nil), ids...)
	for len(remaining) > 0 {
		progress := false
		for i, id := range remaining {
			obj := snapshot.Objects[id]
			blocked := false
			for dep := range obj.DependsOn {
				if members.Has(dep) && !emitted.Has(dep) {
					blocked = true
					break
				}
			}
			if !blocked {
				out = append(out, id)
				emitted.Add(id)
				remaining = append(remaining[:i], remaining[i+1:]...)
				progress = true
				break
			}
		}
		if !progress {
			return nil, core.NewPlanningErrorf("dependency cycle involving dependents of a table rebuild")
		}
	}
	return out, nil
}

func CoveredByCompoundChange(change model.PlannedChange, desired model.SchemaSnapshot) []model.ObjectId {
	if change.Action != model.ChangeAlter {
		return nil
	}
	found := false
	for _, st := range change.Statements {
		if strings.Contains(strings.ToUpper(st), "DEFER_FOREIGN_KEYS") {
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	table := change.Target.Name
	if change.Target.Kind != model.KindTable {
		table = change.Target.Parent
	}
	if table == "" {
		return nil
	}
	out := model.NewObjectSet()
	for id := range desired.Objects {
		if id.Parent == table && (id.Kind == model.KindColumn || tableConstraintKind(id.Kind)) {
			out.Add(id)
		}
	}
	if recreation, err := recreationDependents(table, desired); err == nil {
		for _, id := range recreation {
			out.Add(id)
		}
	}
	return out.Sorted()
}

func renameObjectID(id model.ObjectId, from, to string) model.ObjectId {
	if id.Kind == model.KindTable && id.Name == from {
		return tableOID(to)
	}
	if id.Parent == from {
		return model.ObjectId{Kind: id.Kind, Name: id.Name, Parent: to}
	}
	return id
}

func snapshotWithRenamedTable(actual model.SchemaSnapshot, from, to string) model.SchemaSnapshot {
	objects := map[model.ObjectId]model.SchemaObject{}
	for _, obj := range actual.Objects {
		id := renameObjectID(obj.ID, from, to)
		deps := model.NewObjectSet()
		for dep := range obj.DependsOn {
			deps.Add(renameObjectID(dep, from, to))
		}
		objects[id] = model.SchemaObject{ID: id, Definition: obj.Definition, DependsOn: deps, Attributes: obj.Attributes}
	}
	return model.NewSchemaSnapshot(objects)
}

func optionsForRenamedTable(options spi.RenderOptions, from, to string, self model.ObjectId) spi.RenderOptions {
	mapped := model.NewObjectSet()
	for _, id := range options.ApprovedDrops {
		mapped.Add(renameObjectID(id, from, to))
	}
	mapped.Add(renameObjectID(self, from, to))
	options.ApprovedDrops = mapped.Sorted()
	return options
}

func addConstraint(id model.ObjectId, want model.SchemaObject) string {
	return "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(id.Parent) +
		" ADD CONSTRAINT " + QuoteIdentifier(id.Name) + " " + want.Attributes[ConstraintSQL]
}

func dropConstraint(id model.ObjectId) string {
	return "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(id.Parent) +
		" DROP CONSTRAINT " + QuoteIdentifier(id.Name)
}

func RenderRename(from, to model.ObjectId, actual model.SchemaSnapshot, targetNamespace string) ([]model.PlannedChange, error) {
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
		sqlText = "ALTER TABLE " + NamespaceToken + "." + QuoteIdentifier(from.Parent) +
			" RENAME COLUMN " + QuoteIdentifier(from.Name) + " TO " + QuoteIdentifier(to.Name)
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
		"renamed "+from.String()+" to "+to.String(), rebuildLock)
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
