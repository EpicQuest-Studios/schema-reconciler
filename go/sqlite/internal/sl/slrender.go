package sl

import (
	"fmt"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

func mkchange(target model.ObjectId, action model.ChangeAction, safety model.ChangeSafety,
	statements []string, expected *model.Definition, reason string) ([]model.PlannedChange, error) {
	h := model.HazardNone
	if safety == model.SafetyRebuild {
		h = model.ChangeHazard{LockLevel: model.LockAccessExclusive, RewritesTable: true}
	}
	c, err := model.NewPlannedChange(0, target, action, safety, statements, expected, reason, false, h)
	if err != nil {
		return nil, err
	}
	return []model.PlannedChange{c}, nil
}

func bindSQL(sqlText, namespace string) string {
	return strings.ReplaceAll(sqlText, NamespaceToken, QuoteIdentifier(namespace))
}

func qualifyCreateSQL(sqlText, namespace string) string {
	toks := Tokens(sqlText)
	if len(toks) == 0 {
		return sqlText
	}
	objIdx := 1
	if len(toks) > 2 && toks[0].Upper == "CREATE" && toks[1].Upper == "UNIQUE" && toks[2].Upper == "INDEX" {
		objIdx = 2
	}
	nameTok, ok := ObjectNameToken(toks, objIdx)
	if !ok || ObjectNameQualified(toks, nameTok) {
		return sqlText
	}
	return sqlText[:nameTok.Start] + QuoteIdentifier(namespace) + "." + sqlText[nameTok.Start:]
}

func createSQL(obj model.SchemaObject, targetNamespace string) (string, bool) {
	sqlText := obj.Attributes["sql"]
	if sqlText == "" {
		return "", false
	}
	sqlText = qualifyCreateSQL(bindSQL(sqlText, targetNamespace), targetNamespace)
	return sqlText, true
}

func dropStatement(id model.ObjectId, namespace string, renamed map[string]string) string {
	parent := id.Parent
	if renamed != nil && renamed[parent] != "" {
		parent = renamed[parent]
	}
	qn := QuoteIdentifier(namespace)
	switch id.Kind {
	case model.KindTable:
		return "DROP TABLE " + qn + "." + QuoteIdentifier(id.Name)
	case model.KindView:
		return "DROP VIEW " + qn + "." + QuoteIdentifier(id.Name)
	case model.KindIndex:
		return "DROP INDEX " + qn + "." + QuoteIdentifier(id.Name)
	case model.KindTrigger:
		return "DROP TRIGGER " + qn + "." + QuoteIdentifier(id.Name)
	default:
		return ""
	}
}

func objectByKindParent(snapshot model.SchemaSnapshot, kind model.ObjectKind, parent string) (model.SchemaObject, bool) {
	best := model.SchemaObject{}
	found := false
	for id, obj := range snapshot.Objects {
		if id.Kind == kind && id.Parent == parent && (!found || id.Compare(best.ID) < 0) {
			best, found = obj, true
		}
	}
	return best, found
}

func tableColumns(snapshot model.SchemaSnapshot, table string) []model.SchemaObject {
	var out []model.SchemaObject
	for id, obj := range snapshot.Objects {
		if id.Kind == model.KindColumn && id.Parent == table {
			out = append(out, obj)
		}
	}
	// model ids are already comparable; sort by names for deterministic SQL.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].ID.Name < out[j-1].ID.Name; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func sqliteTypeAffinity(typ string) string {
	u := strings.ToUpper(typ)
	switch {
	case strings.Contains(u, "INT"):
		return "INTEGER"
	case strings.Contains(u, "CHAR") || strings.Contains(u, "CLOB") || strings.Contains(u, "TEXT"):
		return "TEXT"
	case strings.Contains(u, "BLOB") || u == "":
		return "BLOB"
	case strings.Contains(u, "REAL") || strings.Contains(u, "FLOA") || strings.Contains(u, "DOUB"):
		return "REAL"
	default:
		return "NUMERIC"
	}
}

func destructiveColumnTypeChange(desired, actual model.SchemaSnapshot, table string) bool {
	dm, am := map[string]string{}, map[string]string{}
	for _, c := range tableColumns(desired, table) {
		dm[c.ID.Name] = c.Attributes["type"]
	}
	for _, c := range tableColumns(actual, table) {
		am[c.ID.Name] = c.Attributes["type"]
		if _, ok := dm[c.ID.Name]; !ok {
			return true // dropping a populated column is destructive
		}
	}
	for n, dt := range dm {
		at, ok := am[n]
		if ok && sqliteTypeAffinity(dt) != sqliteTypeAffinity(at) {
			return true
		}
	}
	return false
}

// TableRebuildStatements implements the safe SQLite replacement-table order:
// create replacement, copy common columns, drop old, rename replacement, then
// validate foreign keys. Dependent indexes/triggers/views are recreated as
// their own graph-ordered changes.
func TableRebuildStatements(table string, desired, actual model.SchemaSnapshot, namespace string) ([]string, bool) {
	obj, ok := desired.Objects[model.ObjectId{Kind: model.KindTable, Name: table}]
	if !ok {
		return nil, false
	}
	create, ok := createSQL(obj, namespace)
	if !ok {
		return nil, false
	}
	qn := QuoteIdentifier(namespace)
	qt := QuoteIdentifier(table)
	tmp := "__rcl_new_" + table
	qtmp := QuoteIdentifier(tmp)
	// Retarget the desired CREATE TABLE to the replacement name using the
	// table-name token so both quoted and unquoted names match.
	toks := Tokens(create)
	nameTok, ok := ObjectNameToken(toks, 1)
	if !ok {
		return nil, false
	}
	create = create[:nameTok.Start] + qtmp + create[nameTok.End:]
	common := []string{}
	desiredNames := map[string]bool{}
	actualNames := map[string]bool{}
	for _, c := range tableColumns(desired, table) {
		desiredNames[c.ID.Name] = true
	}
	for _, c := range tableColumns(actual, table) {
		if desiredNames[c.ID.Name] {
			actualNames[c.ID.Name] = true
			common = append(common, c.ID.Name)
		}
	}
	stmts := []string{"PRAGMA defer_foreign_keys = ON", create}
	if len(common) > 0 {
		cols := make([]string, len(common))
		for i, c := range common {
			cols[i] = QuoteIdentifier(c)
		}
		list := strings.Join(cols, ", ")
		stmts = append(stmts, "INSERT INTO "+qn+"."+qtmp+" ("+list+") SELECT "+list+" FROM "+qn+"."+qt)
	}
	stmts = append(stmts,
		"DROP TABLE "+qn+"."+qt,
		"ALTER TABLE "+qn+"."+qtmp+" RENAME TO "+qt,
		"PRAGMA "+qn+".foreign_key_check("+StringLiteral(table)+")",
	)
	return stmts, true
}

func rebuildReason(d model.Difference) string {
	return "SQLite table rebuild for " + d.ID.String()
}

// Render implements the SQLite rendering profile. It intentionally routes
// column and table-constraint drift through one atomic table rebuild, because
// SQLite cannot mutate those table subobjects independently before 3.53 and
// even 3.53 supports only a small CHECK/NOT NULL subset.
func Render(d model.Difference, desired, actual model.SchemaSnapshot,
	targetNamespace string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	id := d.ID
	snap := desired
	if d.Type == model.DifferenceUnexpected {
		snap = actual
	}
	obj, ok := snap.Objects[id]
	if d.Type == model.DifferenceUnexpected {
		stmt := dropStatement(id, targetNamespace, options.RenamedParents)
		if stmt == "" {
			return nil, nil
		}
		safety := model.SafetyRebuild
		if id.Kind == model.KindTable || id.Kind == model.KindColumn {
			safety = model.SafetyDestructive
		}
		return mkchange(id, model.ChangeDrop, safety, []string{stmt}, nil,
			"drop unexpected "+id.String())
	}
	if !ok {
		return nil, nil
	}
	expected := obj.Definition

	if d.Type == model.DifferenceMissing {
		switch id.Kind {
		case model.KindTable, model.KindView, model.KindIndex, model.KindTrigger:
			stmt, ok := createSQL(obj, targetNamespace)
			if !ok {
				return mkchange(id, model.ChangeCreate, model.SafetyAdditive, nil, &expected,
					"SQLite cannot reconstruct "+id.String())
			}
			return mkchange(id, model.ChangeCreate, model.SafetyAdditive, []string{stmt}, &expected,
				"create missing "+id.String())
		case model.KindColumn:
			// A later table create covers children. On an existing table use a
			// safe native ADD COLUMN when possible; otherwise rebuild.
			if _, exists := actual.Objects[model.ObjectId{Kind: model.KindTable, Name: id.Parent}]; !exists {
				return nil, nil
			}
			typ := obj.Attributes["type"]
			if typ == "" {
				typ = "BLOB"
			}
			notnull := obj.Attributes["notnull"] == "true"
			def := obj.Attributes["default"]
			if !notnull || (def != "" && IsConstantDefault(def)) {
				stmt := "ALTER TABLE " + QuoteIdentifier(targetNamespace) + "." + QuoteIdentifier(id.Parent) +
					" ADD COLUMN " + QuoteIdentifier(id.Name) + " " + typ
				if notnull {
					stmt += " NOT NULL"
				}
				if def != "" {
					stmt += " DEFAULT " + def
				}
				return mkchange(id, model.ChangeCreate, model.SafetyAdditive, []string{stmt}, &expected,
					"add missing column "+id.String())
			}
			stmts, ok := TableRebuildStatements(id.Parent, desired, actual, targetNamespace)
			if !ok {
				return mkchange(id, model.ChangeCreate, model.SafetyRebuild, nil, &expected, "manual table rebuild required")
			}
			return mkchange(id, model.ChangeCreate, model.SafetyRebuild, stmts, &expected,
				"add column by SQLite table rebuild")
		case model.KindPrimaryKey, model.KindUnique, model.KindForeignKey, model.KindCheck:
			stmts, ok := TableRebuildStatements(id.Parent, desired, actual, targetNamespace)
			if !ok {
				return mkchange(id, model.ChangeCreate, model.SafetyRebuild, nil, &expected, "manual constraint restoration required")
			}
			return mkchange(id, model.ChangeCreate, model.SafetyAdditive, stmts, &expected,
				"restore constraint by SQLite table rebuild")
		}
	}

	// DRIFTED.
	switch id.Kind {
	case model.KindTable:
		stmts, ok := TableRebuildStatements(id.Name, desired, actual, targetNamespace)
		if !ok {
			return mkchange(id, model.ChangeAlter, model.SafetyRebuild, nil, &expected, "manual table rebuild required")
		}
		safety := model.SafetyRebuild
		if destructiveColumnTypeChange(desired, actual, id.Name) {
			safety = model.SafetyDestructive
		}
		return mkchange(id, model.ChangeAlter, safety, stmts, &expected, rebuildReason(d))
	case model.KindColumn:
		stmts, ok := TableRebuildStatements(id.Parent, desired, actual, targetNamespace)
		if !ok {
			return mkchange(id, model.ChangeAlter, model.SafetyRebuild, nil, &expected, "manual column alteration required")
		}
		safety := model.SafetyRebuild
		if a, exists := actual.Objects[id]; exists {
			if sqliteTypeAffinity(a.Attributes["type"]) != sqliteTypeAffinity(obj.Attributes["type"]) {
				safety = model.SafetyDestructive
			}
			if a.Attributes["notnull"] != "true" && obj.Attributes["notnull"] == "true" {
				safety = model.SafetyDestructive
			}
		}
		return mkchange(id, model.ChangeAlter, safety, stmts, &expected, rebuildReason(d))
	case model.KindPrimaryKey, model.KindUnique, model.KindForeignKey, model.KindCheck:
		stmts, ok := TableRebuildStatements(id.Parent, desired, actual, targetNamespace)
		if !ok {
			return mkchange(id, model.ChangeAlter, model.SafetyRebuild, nil, &expected, "manual constraint replacement required")
		}
		return mkchange(id, model.ChangeAlter, model.SafetyRebuild, stmts, &expected,
			"replace constraint in one atomic SQLite table rebuild")
	case model.KindView, model.KindIndex, model.KindTrigger:
		create, ok := createSQL(obj, targetNamespace)
		if !ok {
			return mkchange(id, model.ChangeAlter, model.SafetyRebuild, nil, &expected,
				"SQLite cannot reconstruct "+id.String())
		}
		drop := dropStatement(id, targetNamespace, nil)
		dc, err := mkchange(id, model.ChangeDrop, model.SafetyRebuild, []string{drop}, nil, "recreate drifted "+id.String())
		if err != nil {
			return nil, err
		}
		cc, err := mkchange(id, model.ChangeCreate, model.SafetyRebuild, []string{create}, &expected, "recreate drifted "+id.String())
		if err != nil {
			return nil, err
		}
		return append(dc, cc...), nil
	}
	return nil, nil
}

// CoveredChildren reports table children created by CREATE TABLE.
func CoveredChildren(created model.Difference, desired model.SchemaSnapshot) []model.ObjectId {
	if created.ID.Kind != model.KindTable {
		return nil
	}
	var out []model.ObjectId
	for id := range desired.Objects {
		if id.Parent == created.ID.Name && (id.Kind == model.KindColumn || id.Kind == model.KindPrimaryKey ||
			id.Kind == model.KindUnique || id.Kind == model.KindForeignKey || id.Kind == model.KindCheck) {
			out = append(out, id)
		}
	}
	model.SortObjectIDs(out)
	return out
}

func DumpStatements(obj model.SchemaObject) []string {
	sqlText := obj.Attributes["sql"]
	if sqlText == "" {
		return nil
	}
	return []string{sqlText}
}

func NameScopes(id model.ObjectId) []string {
	if id.Kind == model.KindTable || id.Kind == model.KindView {
		return []string{"relation:" + id.Name}
	}
	if id.Kind == model.KindIndex || id.Kind == model.KindTrigger {
		return []string{"schemaObject:" + id.Name}
	}
	return nil
}

var _ = fmt.Sprintf
