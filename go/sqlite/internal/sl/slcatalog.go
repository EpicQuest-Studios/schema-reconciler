package sl

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

const (
	TableSQL        = "sqlite.tableSql"
	CreateSQL       = "sqlite.createSql"
	DropSQL         = "sqlite.dropSql"
	ColumnSQL       = "sqlite.columnSql"
	ConstraintSQL   = "sqlite.constraintSql"
	ConstraintNamed = "sqlite.constraintNamed"
	TableOptions    = "sqlite.tableOptions"
	Generated       = "sqlite.generated"
	Collation       = "sqlite.collation"
	Autoincrement   = "sqlite.autoincrement"
	// RowID is set on the column that is another name for the table's row id.
	RowID = "sqlite.rowId"
	// ColumnDefault is the raw default expression, for a copy that has nothing
	// else to insert.
	ColumnDefault = "sqlite.columnDefault"
	// InlineColumn is the column whose definition declares the constraint.
	InlineColumn = "sqlite.inlineColumn"
)

type tableListRow struct {
	Schema, Name, Type string
	Ncol               int
	WR, Strict         int
}
type schemaRow struct {
	Type, Name, TblName string
	Rootpage            int
	SQL                 string
	HasSQL              bool
}
type xinfoRow struct {
	Cid, Hidden int
	Name, Type  string
	Notnull, PK int
	Default     string
	HasDefault  bool
}
type fkRow struct {
	ID, Seq            int
	Table, From, To    string
	OnUpdate, OnDelete string
	Match              string
}
type indexListRow struct {
	Seq             int
	Name            string
	Unique, Partial int
	Origin          string
}
type indexXInfoRow struct {
	Seqno, Cid int
	Name       string
	HasName    bool
	Desc, Key  int
	Coll       string
}

type constraintDef struct {
	Kind     model.ObjectKind
	Name     string
	Named    bool
	Clause   string
	Columns  []string
	Inline   string
	RefTable string
	HasRef   bool
}
type columnDef struct {
	Name string
	SQL  string
}
type parsedTable struct {
	Columns     []columnDef
	Constraints []constraintDef
}

func tableOID(name string) model.ObjectId { return model.ObjectId{Kind: model.KindTable, Name: name} }
func viewOID(name string) model.ObjectId  { return model.ObjectId{Kind: model.KindView, Name: name} }
func oid(kind model.ObjectKind, name, parent string) model.ObjectId {
	return model.ObjectId{Kind: kind, Name: name, Parent: parent}
}
func key(name string) string { return upperASCII(name) }

func put(objects map[model.ObjectId]model.SchemaObject, object model.SchemaObject) {
	if _, exists := objects[object.ID]; !exists {
		objects[object.ID] = object
	}
}

func object(id model.ObjectId, def string, deps []model.ObjectId, attrs map[string]string) model.SchemaObject {
	return model.NewSchemaObject(id, model.Definition(def), deps, attrs)
}

// ReadSnapshot reads and normalises every object in one SQLite schema, following SPEC D.4.
func ReadSnapshot(ctx context.Context, conn spi.Conn, namespace string) (model.SchemaSnapshot, error) {
	qn := QuoteIdentifier(namespace)
	objects := map[model.ObjectId]model.SchemaObject{}
	tableRowsRaw, err := queryRows(ctx, conn, "PRAGMA "+qn+".table_list")
	if err != nil {
		return model.SchemaSnapshot{}, err
	}
	listByName := map[string]tableListRow{}
	for _, r := range tableRowsRaw {
		if len(r) < 6 || !strings.EqualFold(strv(r[0]), namespace) {
			continue
		}
		row := tableListRow{Schema: strv(r[0]), Name: strv(r[1]), Type: strv(r[2]),
			Ncol: intv(r[3]), WR: intv(r[4]), Strict: intv(r[5])}
		listByName[row.Name] = row
	}
	schemaRowsRaw, err := queryRows(ctx, conn,
		"SELECT type, name, tbl_name, rootpage, sql FROM "+qn+".sqlite_schema ORDER BY rowid")
	if err != nil {
		return model.SchemaSnapshot{}, err
	}
	var schemaRows []schemaRow
	relationNames := map[string]bool{}
	for _, r := range schemaRowsRaw {
		if len(r) < 5 {
			continue
		}
		row := schemaRow{Type: strv(r[0]), Name: strv(r[1]), TblName: strv(r[2]),
			Rootpage: intv(r[3]), SQL: strv(r[4]), HasSQL: r[4] != nil && strv(r[4]) != ""}
		schemaRows = append(schemaRows, row)
		if (row.Type == "table" || row.Type == "view") && !strings.HasPrefix(row.Name, "sqlite_") {
			relationNames[key(row.Name)] = true
		}
	}

	type tableObject struct {
		row     schemaRow
		list    tableListRow
		hasList bool
		parsed  parsedTable
	}
	var tableObjects []tableObject
	for _, row := range schemaRows {
		if row.Type != "table" || row.Name == "sqlite_sequence" || row.Name == "sqlite_schema" {
			continue
		}
		list, hasList := listByName[row.Name]
		if hasList && (list.Type == "virtual" || list.Type == "shadow") {
			id := model.ObjectId{Kind: model.KindOther, Name: list.Type + ":" + row.Name}
			normalized := NormalizePreserveCase(row.SQL, namespace)
			put(objects, object(id, Normalize(row.SQL, namespace), nil, map[string]string{
				CreateSQL:                    anchoredCreateSQL(normalized),
				DropSQL:                      "DROP TABLE " + NamespaceToken + "." + QuoteIdentifier(row.Name),
				spi.ContentComparedAttribute: "true",
			}))
			continue
		}
		if strings.HasPrefix(row.Name, "sqlite_") {
			continue
		}
		parsed := parseCreateTable(NormalizePreserveCase(row.SQL, namespace))
		tableObjects = append(tableObjects, tableObject{row: row, list: list, hasList: hasList, parsed: parsed})
	}

	for _, t := range tableObjects {
		wr, strict := 0, 0
		if t.hasList {
			wr, strict = t.list.WR, t.list.Strict
		}
		id := tableOID(t.row.Name)
		normalized := NormalizePreserveCase(t.row.SQL, namespace)
		put(objects, object(id, fmt.Sprintf("type=table;wr=%d;strict=%d", wr, strict), nil, map[string]string{
			TableSQL:     normalized,
			CreateSQL:    anchoredCreateSQL(normalized),
			DropSQL:      "DROP TABLE " + NamespaceToken + "." + QuoteIdentifier(t.row.Name),
			TableOptions: fmt.Sprintf("wr=%d;strict=%d", wr, strict),
		}))
	}

	indexMetadata := map[string]string{}
	for _, t := range tableObjects {
		table := t.row.Name
		xrowsRaw, err := queryRows(ctx, conn,
			"PRAGMA "+qn+".table_xinfo("+StringLiteral(table)+")")
		if err != nil {
			return model.SchemaSnapshot{}, err
		}
		fragments := map[string]string{}
		for _, col := range t.parsed.Columns {
			fragments[key(col.Name)] = col.SQL
		}
		idxMeta, primaryKeyIndex, err := readIndexMetadata(ctx, conn, qn, table)
		if err != nil {
			return model.SchemaSnapshot{}, err
		}
		for name, meta := range idxMeta {
			indexMetadata[key(name)] = meta
		}
		// every other primary key has an index; INTEGER PRIMARY KEY DESC too
		rowIDKey := strings.HasPrefix(objects[tableOID(table)].Attributes[TableOptions], "wr=0;") && !primaryKeyIndex
		for _, r := range xrowsRaw {
			if len(r) < 7 {
				continue
			}
			col := xinfoRow{Cid: intv(r[0]), Name: strv(r[1]), Type: strv(r[2]), Notnull: intv(r[3]),
				Default: strv(r[4]), HasDefault: r[4] != nil, PK: intv(r[5]), Hidden: intv(r[6])}
			if col.Hidden == 1 {
				continue
			}
			fragment := fragments[key(col.Name)]
			if fragment == "" {
				fragment = QuoteIdentifier(col.Name)
			}
			generated := generatedOf(fragment, col.Hidden)
			collation := tokenAfter(fragment, "COLLATE")
			autoincrement := containsWord(fragment, "AUTOINCREMENT")
			defValue := ""
			if col.HasDefault {
				defValue = Normalize(col.Default, namespace)
			}
			canonical := strings.Join([]string{
				"type=" + CanonicalType(col.Type),
				"notnull=" + fmt.Sprint(col.Notnull != 0),
				"default=" + defValue,
				"collation=" + collation,
				"generated=" + generated,
				"autoincrement=" + fmt.Sprint(autoincrement),
			}, ";")
			attrs := map[string]string{
				ColumnSQL: fragment, Generated: generated, Collation: collation,
				Autoincrement: fmt.Sprint(autoincrement),
			}
			if col.HasDefault {
				attrs[ColumnDefault] = col.Default
			}
			if rowIDKey && col.PK > 0 {
				attrs[RowID] = "true"
			}
			put(objects, object(oid(model.KindColumn, col.Name, table), canonical, nil, attrs))
		}

		fkRowsRaw, err := queryRows(ctx, conn,
			"PRAGMA "+qn+".foreign_key_list("+StringLiteral(table)+")")
		if err != nil {
			return model.SchemaSnapshot{}, err
		}
		var fkRows []fkRow
		for _, r := range fkRowsRaw {
			if len(r) < 8 {
				continue
			}
			fkRows = append(fkRows, fkRow{ID: intv(r[0]), Seq: intv(r[1]), Table: strv(r[2]),
				From: strv(r[3]), To: strv(r[4]), OnUpdate: strv(r[5]), OnDelete: strv(r[6]), Match: strv(r[7])})
		}
		fkCanonical := foreignKeyCanonical(fkRows)
		fkOrdinal := 0
		for _, c := range t.parsed.Constraints {
			quotedCols := make([]string, len(c.Columns))
			for i, col := range c.Columns {
				quotedCols[i] = QuoteIdentifier(col)
			}
			canonical := "columns=" + strings.Join(quotedCols, ",") + ";sql=" + Normalize(c.Clause, namespace)
			if c.Kind == model.KindForeignKey {
				group := ""
				if fkOrdinal < len(fkCanonical) {
					group = fkCanonical[fkOrdinal]
				}
				fkOrdinal++
				canonical = "pragma=" + group + ";" + withTableAfter("REFERENCES", canonical, sameTable)
			}
			var deps []model.ObjectId
			if c.HasRef {
				ref := tableOID(c.RefTable)
				if _, exists := objects[ref]; exists {
					deps = append(deps, ref)
				}
			}
			attrs := map[string]string{ConstraintSQL: c.Clause, ConstraintNamed: fmt.Sprint(c.Named)}
			if c.Inline != "" {
				attrs[InlineColumn] = c.Inline
			}
			put(objects, object(oid(c.Kind, c.Name, table), canonical, deps, attrs))
		}
	}

	for _, row := range schemaRows {
		switch row.Type {
		case "index":
			if !row.HasSQL || strings.HasPrefix(row.Name, "sqlite_autoindex_") {
				continue
			}
			id := oid(model.KindIndex, row.Name, row.TblName)
			preserved := NormalizePreserveCase(row.SQL, namespace)
			put(objects, object(id, withTableAfter("ON", Normalize(row.SQL, namespace), sameTable)+";pragma="+indexMetadata[key(row.Name)], nil, map[string]string{
				CreateSQL: anchoredCreateSQL(preserved),
				DropSQL:   "DROP INDEX " + NamespaceToken + "." + QuoteIdentifier(row.Name),
			}))
		case "view":
			id := viewOID(row.Name)
			preserved := NormalizePreserveCase(row.SQL, namespace)
			put(objects, object(id, Normalize(row.SQL, namespace), nil, map[string]string{
				CreateSQL: anchoredCreateSQL(preserved),
				DropSQL:   "DROP VIEW " + NamespaceToken + "." + QuoteIdentifier(row.Name),
			}))
		case "trigger":
			id := oid(model.KindTrigger, row.Name, row.TblName)
			preserved := NormalizePreserveCase(row.SQL, namespace)
			put(objects, object(id, Normalize(row.SQL, namespace), nil, map[string]string{
				CreateSQL: anchoredCreateSQL(preserved),
				DropSQL:   "DROP TRIGGER " + NamespaceToken + "." + QuoteIdentifier(row.Name),
			}))
		}
	}
	// Resolve lexical references only after every relation object exists; sqlite_schema
	// rowid order is creation order and can place dependents before recreated parents.
	for _, row := range schemaRows {
		if row.Type != "view" && row.Type != "trigger" {
			continue
		}
		var id model.ObjectId
		self := row.TblName
		if row.Type == "view" {
			id = viewOID(row.Name)
			self = row.Name
		} else {
			id = oid(model.KindTrigger, row.Name, row.TblName)
		}
		obj, exists := objects[id]
		if !exists {
			continue
		}
		deps := lexicalRelationDependencies(Normalize(row.SQL, namespace), relationNames, self, objects)
		for dep := range deps {
			obj.DependsOn.Add(dep)
		}
		objects[id] = obj
	}
	return model.NewSchemaSnapshot(objects), nil
}

func anchoredCreateSQL(normalizedCreate string) string {
	ts := Tokens(normalizedCreate)
	if len(ts) == 0 || ts[0].Upper != "CREATE" {
		return normalizedCreate
	}
	objectIndex := 1
	if objectIndex < len(ts) && ts[objectIndex].Upper == "UNIQUE" {
		objectIndex++
	}
	if objectIndex < len(ts) && ts[objectIndex].Upper == "VIRTUAL" {
		objectIndex++
	}
	if objectIndex >= len(ts) || (ts[objectIndex].Upper != "TABLE" && ts[objectIndex].Upper != "INDEX" &&
		ts[objectIndex].Upper != "VIEW" && ts[objectIndex].Upper != "TRIGGER") {
		return normalizedCreate
	}
	name, ok := ObjectNameToken(ts, objectIndex)
	if !ok {
		return normalizedCreate
	}
	return ReplaceToken(normalizedCreate, name, NamespaceToken+"."+name.Text)
}

func parseCreateTable(sqlText string) parsedTable {
	ts := Tokens(sqlText)
	open := -1
	for i, t := range ts {
		if t.Text == "(" {
			open = i
			break
		}
	}
	if open < 0 {
		return parsedTable{}
	}
	depth, closeTok := 0, -1
	for i := open; i < len(ts); i++ {
		if ts[i].Text == "(" {
			depth++
		} else if ts[i].Text == ")" {
			depth--
			if depth == 0 {
				closeTok = i
				break
			}
		}
	}
	if closeTok < 0 {
		return parsedTable{}
	}
	inner := sqlText[ts[open].End:ts[closeTok].Start]
	items := SplitTopLevelCommas(inner)
	var out parsedTable
	ordinals := map[model.ObjectKind]int{}
	for _, item := range items {
		its := Tokens(item)
		if len(its) == 0 {
			continue
		}
		first := its[0].Upper
		tableConstraint := first == "CONSTRAINT" || first == "PRIMARY" || first == "UNIQUE" || first == "CHECK" || first == "FOREIGN"
		if tableConstraint {
			if c, ok := constraintFromTokens(its, item, "", ordinals); ok {
				out.Constraints = append(out.Constraints, c)
			}
		} else {
			name := UnquoteIdentifier(its[0].Text)
			out.Columns = append(out.Columns, columnDef{Name: name, SQL: item})
			out.Constraints = append(out.Constraints, columnConstraints(its, item, name, ordinals)...)
		}
	}
	return out
}

func constraintFromTokens(ts []Token, item, column string,
	ordinals map[model.ObjectKind]int) (constraintDef, bool) {
	i := 0
	declared := ""
	if i+1 < len(ts) && ts[i].Upper == "CONSTRAINT" {
		declared = UnquoteIdentifier(ts[i+1].Text)
		i += 2
	}
	var kind model.ObjectKind
	if i < len(ts) {
		switch ts[i].Upper {
		case "PRIMARY":
			kind = model.KindPrimaryKey
		case "UNIQUE":
			kind = model.KindUnique
		case "CHECK":
			kind = model.KindCheck
		case "FOREIGN", "REFERENCES":
			kind = model.KindForeignKey
		default:
			return constraintDef{}, false
		}
	} else {
		return constraintDef{}, false
	}
	clause := strings.TrimSpace(item[ts[i].Start:])
	cols := constraintColumns(ts, kind, column)
	refTable, hasRef := referencedTable(ts)
	ordinals[kind]++
	name := declared
	if name == "" {
		name = syntheticName(kind, ordinals[kind], cols)
	}
	return constraintDef{Kind: kind, Name: name, Named: declared != "", Clause: clause, Columns: cols,
		Inline: column, RefTable: refTable, HasRef: hasRef}, true
}

// syntheticName names the n-th constraint of a kind when the script declares no
// name. It leaves out the table, so that renaming one keeps its constraints.
func syntheticName(kind model.ObjectKind, n int, columns []string) string {
	stem := "fk"
	switch kind {
	case model.KindPrimaryKey:
		stem = "pk"
	case model.KindUnique:
		stem = "uk"
	case model.KindCheck:
		stem = "ck"
	}
	name := "unnamed_" + stem
	if n != 1 {
		name += "_" + fmt.Sprint(n)
	}
	if len(columns) > 0 {
		name += "_" + strings.Join(columns, "_")
	}
	return name
}

func columnConstraints(ts []Token, item, column string,
	ordinals map[model.ObjectKind]int) []constraintDef {
	var out []constraintDef
	for i := 0; i < len(ts); i++ {
		u := ts[i].Upper
		start := u == "CONSTRAINT" || u == "PRIMARY" || u == "UNIQUE" || u == "CHECK" || u == "REFERENCES"
		if !start {
			continue
		}
		end := len(ts)
		depth := 0
		startJ := i + 1
		if u == "CONSTRAINT" {
			startJ = i + 3
		}
		for j := startJ; j < len(ts); j++ {
			if ts[j].Text == "(" {
				depth++
			} else if ts[j].Text == ")" {
				depth--
			}
			w := ts[j].Upper
			if depth == 0 && (w == "CONSTRAINT" || w == "PRIMARY" || w == "UNIQUE" || w == "CHECK" ||
				w == "REFERENCES" || w == "NOT" || w == "DEFAULT" || w == "COLLATE" || w == "GENERATED") {
				end = j
				break
			}
		}
		sliceTs := append([]Token(nil), ts[i:end]...)
		base := ts[i].Start
		for k := range sliceTs {
			sliceTs[k].Start -= base
			sliceTs[k].End -= base
		}
		slice := strings.TrimSpace(item[ts[i].Start:ts[end-1].End])
		if c, ok := constraintFromTokens(sliceTs, slice, column, ordinals); ok {
			out = append(out, c)
		}
		i = end - 1
	}
	return out
}

func constraintColumns(ts []Token, kind model.ObjectKind, column string) []string {
	if column != "" {
		return []string{column}
	}
	open := -1
	for i := 2; i < len(ts); i++ {
		if ts[i].Text == "(" {
			open = i
			break
		}
	}
	if open < 0 {
		return nil
	}
	var cols []string
	for i := open + 1; i < len(ts) && ts[i].Text != ")"; i++ {
		if (ts[i].Kind == 'w' || ts[i].Kind == 'q') && ts[i].Text != "," {
			cols = append(cols, UnquoteIdentifier(ts[i].Text))
		}
	}
	return cols
}

func referencedTable(ts []Token) (string, bool) {
	for i, t := range ts {
		if t.Upper == "REFERENCES" && i+1 < len(ts) {
			return UnquoteIdentifier(ts[i+1].Text), true
		}
	}
	return "", false
}

func asciiUpper(value string) string { return upperASCII(value) }

func tokenAfter(fragment, keyword string) string {
	ts := Tokens(fragment)
	for i, t := range ts {
		if t.Upper == keyword && i+1 < len(ts) {
			return asciiUpper(UnquoteIdentifier(ts[i+1].Text))
		}
	}
	return ""
}

func containsWord(fragment, word string) bool {
	for _, t := range Tokens(fragment) {
		if t.Upper == word {
			return true
		}
	}
	return false
}

func generatedOf(fragment string, hidden int) string {
	if hidden != 2 && hidden != 3 {
		return ""
	}
	ts := Tokens(fragment)
	as := -1
	for i, t := range ts {
		if t.Upper == "AS" {
			as = i
			break
		}
	}
	open := -1
	if as >= 0 {
		for i := as + 1; i < len(ts); i++ {
			if ts[i].Text == "(" {
				open = i
				break
			}
		}
	}
	prefix := "virtual:"
	if hidden == 3 {
		prefix = "stored:"
	}
	if open < 0 {
		return prefix
	}
	depth, closeTok := 0, -1
	for i := open; i < len(ts); i++ {
		if ts[i].Text == "(" {
			depth++
		} else if ts[i].Text == ")" {
			depth--
			if depth == 0 {
				closeTok = i
				break
			}
		}
	}
	expr := ""
	if closeTok > open {
		expr = strings.TrimSpace(fragment[ts[open].End:ts[closeTok].Start])
	}
	return prefix + CanonicalizeWhitespace(expr)
}

func foreignKeyCanonical(rows []fkRow) []string {
	groups := map[int][]fkRow{}
	for _, row := range rows {
		groups[row.ID] = append(groups[row.ID], row)
	}
	ids := make([]int, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	// the pragma numbers foreign keys from the last declared to the first
	sort.Sort(sort.Reverse(sort.IntSlice(ids)))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		rs := groups[id]
		sort.Slice(rs, func(i, j int) bool { return rs[i].Seq < rs[j].Seq })
		parts := make([]string, len(rs))
		for i, r := range rs {
			parts[i] = strings.Join([]string{r.Table, r.From, r.To, r.OnUpdate, r.OnDelete, r.Match}, ":")
		}
		out = append(out, strings.Join(parts, ","))
	}
	return out
}

type indexKeyJSON struct {
	Cid  int    `json:"cid,omitempty"`
	Name any    `json:"name"`
	Desc bool   `json:"desc"`
	Coll string `json:"coll"`
}
type indexMetadataJSON struct {
	Origin  string         `json:"origin"`
	Unique  bool           `json:"unique"`
	Partial bool           `json:"partial"`
	Keys    []indexKeyJSON `json:"keys"`
}

func readIndexMetadata(ctx context.Context, conn spi.Conn, qn, table string) (byName map[string]string, primaryKey bool, err error) {
	rowsRaw, err := queryRows(ctx, conn, "PRAGMA "+qn+".index_list("+StringLiteral(table)+")")
	if err != nil {
		return nil, false, err
	}
	var rows []indexListRow
	for _, r := range rowsRaw {
		if len(r) >= 5 {
			rows = append(rows, indexListRow{Seq: intv(r[0]), Name: strv(r[1]), Unique: intv(r[2]),
				Origin: strv(r[3]), Partial: intv(r[4])})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	out := map[string]string{}
	for _, row := range rows {
		primaryKey = primaryKey || row.Origin == "pk"
		xraw, err := queryRows(ctx, conn, "PRAGMA "+qn+".index_xinfo("+StringLiteral(row.Name)+")")
		if err != nil {
			return nil, false, err
		}
		var xs []indexXInfoRow
		for _, r := range xraw {
			if len(r) >= 6 {
				xs = append(xs, indexXInfoRow{Seqno: intv(r[0]), Cid: intv(r[1]), Name: strv(r[2]),
					HasName: r[2] != nil, Desc: intv(r[3]), Coll: strv(r[4]), Key: intv(r[5])})
			}
		}
		sort.Slice(xs, func(i, j int) bool { return xs[i].Seqno < xs[j].Seqno })
		keys := []indexKeyJSON{}
		for _, x := range xs {
			if x.Key == 0 {
				continue
			}
			var name any
			if x.HasName {
				name = x.Name
			}
			// a column by name: its position depends on when it was added
			keys = append(keys, indexKeyJSON{Cid: min(x.Cid, 0), Name: name, Desc: x.Desc != 0, Coll: x.Coll})
		}
		buf, err := json.Marshal(indexMetadataJSON{Origin: row.Origin, Unique: row.Unique != 0,
			Partial: row.Partial != 0, Keys: keys})
		if err != nil {
			return nil, false, err
		}
		out[row.Name] = string(buf)
	}
	return out, primaryKey, nil
}

func lexicalRelationDependencies(sqlText string, relationNames map[string]bool,
	self string, objects map[model.ObjectId]model.SchemaObject) model.ObjectSet {
	deps := model.NewObjectSet()
	for _, t := range Tokens(sqlText) {
		if t.Kind != 'w' && t.Kind != 'q' {
			continue
		}
		name := UnquoteIdentifier(t.Text)
		if !relationNames[key(name)] || key(name) == key(self) {
			continue
		}
		for id := range objects {
			candidateName := id.Name
			if id.Kind == model.KindOther {
				if idx := strings.Index(candidateName, ":"); idx >= 0 {
					candidateName = candidateName[idx+1:]
				}
			}
			if (id.Kind == model.KindTable || id.Kind == model.KindView || id.Kind == model.KindOther) &&
				key(candidateName) == key(name) {
				deps.Add(id)
			}
		}
	}
	return deps
}

// --- small row-access helpers ---------------------------------------------

func queryRows(ctx context.Context, conn spi.Conn, sqlText string, args ...any) ([][]any, error) {
	rows, err := conn.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptr := make([]any, len(cols))
		for i := range vals {
			ptr[i] = &vals[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			return nil, err
		}
		out = append(out, vals)
	}
	return out, rows.Err()
}

func strv(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return fmt.Sprintf("%d", x)
	case int:
		return fmt.Sprintf("%d", x)
	default:
		return fmt.Sprintf("%v", x)
	}
}
func intv(v any) int {
	switch x := v.(type) {
	case int64:
		return int(x)
	case int:
		return x
	case float64:
		return int(x)
	default:
		return 0
	}
}
