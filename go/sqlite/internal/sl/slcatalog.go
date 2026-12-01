package sl

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

type columnMeta struct {
	Name          string
	Type          string
	NotNull       bool
	Default       string
	PKOrdinal     int
	InlineUnique  bool
	InlineFKTable string
	InlineFKCols  []string
	Generated     int
}

type relationMeta struct {
	Name       string
	Kind       string // table|view
	SQL        string
	Columns    []columnMeta
	PrimaryKey []string
	Uniques    []constraintMeta
	FKs        []constraintMeta
	Checks     []constraintMeta
	Strict     bool
	WithoutRow bool
}

type constraintMeta struct {
	Name       string
	Columns    []string
	RefTable   string
	RefColumns []string
	OnUpdate   string
	OnDelete   string
	Expression string
}

type indexMeta struct {
	Name    string
	SQL     string
	Unique  bool
	Origin  string
	Columns []string
	Where   string
}

func tableOID(name string) model.ObjectId { return model.ObjectId{Kind: model.KindTable, Name: name} }
func viewOID(name string) model.ObjectId  { return model.ObjectId{Kind: model.KindView, Name: name} }

type parentChilder struct{ parent string }

func oid(kind model.ObjectKind, name, parent string) model.ObjectId {
	return model.ObjectId{Kind: kind, Name: name, Parent: parent}
}

func keywordIndex(tokens []Token, words ...string) int {
	want := map[string]bool{}
	for _, w := range words {
		want[w] = true
	}
	depth := 0
	for i, t := range tokens {
		switch t.Text {
		case "(", "[", "{":
			depth++
		case ")", "]", "}":
			depth--
		}
		if depth == 0 && want[t.Upper] {
			return i
		}
	}
	return -1
}

func constraintName(header []Token, fallback string) string {
	if len(header) >= 2 && header[0].Upper == "CONSTRAINT" {
		return UnquoteIdentifier(header[1].Text)
	}
	return fallback
}

func parseIdentList(text string) []string {
	parts := SplitTopLevelCommas(text)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		toks := Tokens(p)
		if len(toks) > 0 {
			out = append(out, UnquoteIdentifier(toks[0].Text))
		}
	}
	return out
}

func splitTypeConstraints(def string) (string, []Token) {
	toks := Tokens(def)
	depth := 0
	cut := len(toks)
	for i, t := range toks {
		if t.Text == "(" {
			depth++
		} else if t.Text == ")" {
			depth--
		}
		if depth == 0 && i > 0 {
			switch t.Upper {
			case "CONSTRAINT", "PRIMARY", "NOT", "NULL", "UNIQUE", "DEFAULT", "CHECK", "COLLATE", "REFERENCES", "GENERATED", "AS":
				cut = i
			}
		}
		if cut != len(toks) {
			break
		}
	}
	if cut == len(toks) {
		return CanonicalizeWhitespace(def), toks[1:]
	}
	end := toks[cut].Start
	typ := CanonicalizeWhitespace(def[:end])
	rest := toks[cut:]
	return typ, rest
}

func columnGenerated(def string) int {
	up := strings.ToUpper(def)
	if strings.Contains(up, "STORED") {
		return 3
	}
	if strings.Contains(up, "VIRTUAL") {
		return 2
	}
	return 0
}

func parseTableSQL(name, sql string) *relationMeta {
	rel := &relationMeta{Name: name, Kind: "table", SQL: sql}
	toks := Tokens(sql)
	open := -1
	for i, t := range toks {
		if t.Text == "(" {
			open = i
			break
		}
	}
	if open < 0 {
		return rel
	}
	depth := 0
	closeTok := -1
	for i := open; i < len(toks); i++ {
		if toks[i].Text == "(" {
			depth++
		} else if toks[i].Text == ")" {
			depth--
			if depth == 0 {
				closeTok = i
				break
			}
		}
	}
	if closeTok < 0 {
		return rel
	}
	body := sql[toks[open].End:toks[closeTok].Start]
	if closeTok+1 < len(toks) {
		tail := strings.ToUpper(sql[toks[closeTok].End:])
		rel.Strict = strings.Contains(tail, "STRICT")
		rel.WithoutRow = strings.Contains(tail, "WITHOUT") && strings.Contains(tail, "ROWID")
	}
	entries := SplitTopLevelCommas(body)
	tableCons := 0
	for _, ent := range entries {
		et := Tokens(ent)
		if len(et) == 0 {
			continue
		}
		first := et[0].Upper
		if first == "CONSTRAINT" || first == "PRIMARY" || first == "UNIQUE" || first == "FOREIGN" || first == "CHECK" {
			tableCons++
			headerEnd := 0
			if first == "CONSTRAINT" {
				headerEnd = 2
			}
			kindTok := -1
			for i := headerEnd; i < len(et); i++ {
				if et[i].Upper == "PRIMARY" || et[i].Upper == "UNIQUE" || et[i].Upper == "FOREIGN" || et[i].Upper == "CHECK" {
					kindTok = i
					break
				}
			}
			if kindTok < 0 {
				continue
			}
			kind := et[kindTok].Upper
			fallback := fmt.Sprintf("%s_tck_%d", name, tableCons)
			if kind == "PRIMARY" {
				fallback = name + "_pk"
			}
			cname := constraintName(et[:kindTok], fallback)
			if kind == "PRIMARY" || kind == "UNIQUE" {
				lp := -1
				for i := kindTok; i < len(et); i++ {
					if et[i].Text == "(" {
						lp = i
						break
					}
				}
				if lp >= 0 {
					d, rp := 0, -1
					for i := lp; i < len(et); i++ {
						if et[i].Text == "(" {
							d++
						} else if et[i].Text == ")" {
							d--
							if d == 0 {
								rp = i
								break
							}
						}
					}
					if rp > lp {
						cols := parseIdentList(ent[et[lp].End:et[rp].Start])
						if kind == "PRIMARY" {
							rel.PrimaryKey = cols
						} else {
							rel.Uniques = append(rel.Uniques, constraintMeta{Name: cname, Columns: cols})
						}
					}
				}
			} else if kind == "FOREIGN" {
				lp, rp := -1, -1
				for i := kindTok; i < len(et); i++ {
					if et[i].Text == "(" && lp < 0 {
						lp = i
						d := 0
						for j := i; j < len(et); j++ {
							if et[j].Text == "(" {
								d++
							} else if et[j].Text == ")" {
								d--
								if d == 0 {
									rp = j
									break
								}
							}
						}
						break
					}
				}
				cols := []string{}
				if lp >= 0 && rp > lp {
					cols = parseIdentList(ent[et[lp].End:et[rp].Start])
				}
				ri := keywordIndex(et[rp+1:], "REFERENCES")
				cm := constraintMeta{Name: cname, Columns: cols}
				if ri >= 0 {
					ri += rp + 1
					if ri+1 < len(et) {
						cm.RefTable = UnquoteIdentifier(et[ri+1].Text)
					}
					if ri+2 < len(et) && et[ri+2].Text == "(" {
						d, end := 0, -1
						for j := ri + 2; j < len(et); j++ {
							if et[j].Text == "(" {
								d++
							} else if et[j].Text == ")" {
								d--
								if d == 0 {
									end = j
									break
								}
							}
						}
						if end > 0 {
							cm.RefColumns = parseIdentList(ent[et[ri+2].End:et[end].Start])
						}
					}
					up := strings.ToUpper(ent)
					for _, x := range []struct{ key, val string }{
						{"ON UPDATE CASCADE", "CASCADE"}, {"ON UPDATE SET NULL", "SET NULL"}, {"ON UPDATE SET DEFAULT", "SET DEFAULT"}, {"ON UPDATE RESTRICT", "RESTRICT"}, {"ON UPDATE NO ACTION", "NO ACTION"},
						{"ON DELETE CASCADE", "CASCADE"}, {"ON DELETE SET NULL", "SET NULL"}, {"ON DELETE SET DEFAULT", "SET DEFAULT"}, {"ON DELETE RESTRICT", "RESTRICT"}, {"ON DELETE NO ACTION", "NO ACTION"},
					} {
						if strings.Contains(up, x.key) {
							if strings.HasPrefix(x.key, "ON UPDATE") {
								cm.OnUpdate = x.val
							} else {
								cm.OnDelete = x.val
							}
						}
					}
				}
				rel.FKs = append(rel.FKs, cm)
			} else if kind == "CHECK" {
				lp := -1
				for i := kindTok; i < len(et); i++ {
					if et[i].Text == "(" {
						lp = i
						break
					}
				}
				if lp >= 0 {
					d, rp := 0, -1
					for i := lp; i < len(et); i++ {
						if et[i].Text == "(" {
							d++
						} else if et[i].Text == ")" {
							d--
							if d == 0 {
								rp = i
								break
							}
						}
					}
					if rp > lp {
						expr := strings.TrimSpace(ent[et[lp].Start:et[rp].End])
						rel.Checks = append(rel.Checks, constraintMeta{Name: cname, Expression: expr})
					}
				}
			}
			continue
		}
		// column definition
		cname := UnquoteIdentifier(et[0].Text)
		typ, rest := splitTypeConstraints(ent[et[0].End:])
		cm := columnMeta{Name: cname, Type: typ, Generated: columnGenerated(ent)}
		restText := ent[et[0].End:]
		if len(rest) > 0 {
			restText = restText[rest[0].Start-et[0].End:]
		}
		up := strings.ToUpper(restText)
		if strings.Contains(up, "NOT NULL") {
			cm.NotNull = true
		}
		if strings.Contains(up, "PRIMARY KEY") {
			rel.PrimaryKey = append(rel.PrimaryKey, cname)
		}
		if strings.Contains(up, "UNIQUE") {
			cm.InlineUnique = true
		}
		if idx := strings.Index(up, "DEFAULT"); idx >= 0 {
			toks2 := Tokens(restText[idx+len("DEFAULT"):])
			if len(toks2) > 0 {
				// take first token or balanced parenthesized expression
				if toks2[0].Text == "(" {
					d, end := 0, -1
					for j, tk := range toks2 {
						if tk.Text == "(" {
							d++
						} else if tk.Text == ")" {
							d--
							if d == 0 {
								end = j
								break
							}
						}
					}
					if end >= 0 {
						frag := restText[idx+len("DEFAULT"):]
						cm.Default = CanonicalizeWhitespace(frag[toks2[0].Start:toks2[end].End])
					}
				} else {
					cm.Default = CanonicalizeWhitespace(toks2[0].Text)
				}
			}
		}
		if ri := strings.Index(up, "REFERENCES"); ri >= 0 {
			rt := Tokens(restText[ri:])
			if len(rt) > 1 {
				cm.InlineFKTable = UnquoteIdentifier(rt[1].Text)
				if len(rt) > 2 && rt[2].Text == "(" {
					d, end := 0, -1
					for j := 2; j < len(rt); j++ {
						if rt[j].Text == "(" {
							d++
						} else if rt[j].Text == ")" {
							d--
							if d == 0 {
								end = j
								break
							}
						}
					}
					if end > 2 {
						frag := restText[ri:]
						cm.InlineFKCols = parseIdentList(frag[rt[2].Start:rt[end].End])
					}
				}
			}
		}
		rel.Columns = append(rel.Columns, cm)
	}
	// merge inline foreign keys not visible in foreign_key_list parsing differences
	for i, c := range rel.Columns {
		if c.InlineFKTable != "" {
			_ = i
			rel.FKs = append(rel.FKs, constraintMeta{Name: name + "_" + c.Name + "_fk", Columns: []string{c.Name}, RefTable: c.InlineFKTable, RefColumns: c.InlineFKCols})
		}
		if c.InlineUnique {
			rel.Uniques = append(rel.Uniques, constraintMeta{Name: name + "_" + c.Name + "_key", Columns: []string{c.Name}})
		}
	}
	return rel
}

func indexColumns(sqlText string) []string {
	toks := Tokens(sqlText)
	oi := keywordIndex(toks, "ON")
	if oi < 0 {
		return nil
	}
	lp := -1
	for i := oi; i < len(toks); i++ {
		if toks[i].Text == "(" {
			lp = i
			break
		}
	}
	if lp < 0 {
		return nil
	}
	d, rp := 0, -1
	for i := lp; i < len(toks); i++ {
		if toks[i].Text == "(" {
			d++
		} else if toks[i].Text == ")" {
			d--
			if d == 0 {
				rp = i
				break
			}
		}
	}
	if rp <= lp {
		return nil
	}
	var out []string
	for _, part := range SplitTopLevelCommas(sqlText[toks[lp].End:toks[rp].Start]) {
		pt := Tokens(part)
		if len(pt) > 0 {
			out = append(out, CanonicalizeWhitespace(part))
		}
	}
	return out
}

func indexWhere(sqlText string) string {
	toks := Tokens(sqlText)
	wi := keywordIndex(toks, "WHERE")
	if wi < 0 {
		return ""
	}
	return CanonicalizeWhitespace(sqlText[toks[wi].End:])
}

func normalizeType(t string) string {
	up := CanonicalizeWhitespace(t)
	if up == "" {
		return ""
	}
	// SQLite affinity is deliberately not collapsed: canonical comparison keeps
	// the declared type text, normalising only whitespace/case.
	return up
}

func colDef(table string, c columnMeta) string {
	return fmt.Sprintf("name=%s;type=%s;notnull=%v;default=%s;generated=%v",
		c.Name, normalizeType(c.Type), c.NotNull, c.Default, c.Generated)
}

func colsCanonical(cols []string) string {
	cp := append([]string(nil), cols...)
	for i := range cp {
		cp[i] = CanonicalizeWhitespace(cp[i])
	}
	return "[" + strings.Join(cp, ",") + "]"
}

func pkDef(table string, cols []string) string {
	return "table=" + table + ";columns=" + colsCanonical(cols)
}
func uniqueDef(table string, c constraintMeta) string {
	return "name=" + c.Name + ";table=" + table + ";columns=" + colsCanonical(c.Columns)
}
func fkDef(table string, c constraintMeta) string {
	ou, od := c.OnUpdate, c.OnDelete
	if ou == "" {
		ou = "NO ACTION"
	}
	if od == "" {
		od = "NO ACTION"
	}
	return fmt.Sprintf("name=%s;table=%s;columns=%s;referencedTable=%s;referencedColumns=%s;onUpdate=%s;onDelete=%s",
		c.Name, table, colsCanonical(c.Columns), c.RefTable, colsCanonical(c.RefColumns), ou, od)
}
func checkDef(table string, c constraintMeta) string {
	return "name=" + c.Name + ";table=" + table + ";expression=" + CanonicalizeWhitespace(c.Expression)
}

func attrs(kv ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

func add(objects map[model.ObjectId]model.SchemaObject, id model.ObjectId, def string, deps []model.ObjectId, at map[string]string) {
	objects[id] = model.NewSchemaObject(id, model.Definition(def), deps, at)
}

func queryRows(ctx context.Context, conn spi.Conn, sql string, args ...any) ([][]any, error) {
	rows, err := conn.QueryContext(ctx, sql, args...)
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
func boolv(v any) bool { return intv(v) != 0 }

type tableListRow struct {
	Schema, Name, Type string
	Ncol               int
	WR, Strict         bool
}

// ReadSnapshot reads one attached SQLite schema.
func ReadSnapshot(ctx context.Context, conn spi.Conn, namespace string) (model.SchemaSnapshot, error) {
	objects := map[model.ObjectId]model.SchemaObject{}
	qn := QuoteIdentifier(namespace)
	rows, err := queryRows(ctx, conn, "PRAGMA "+qn+".table_list")
	if err != nil {
		return model.SchemaSnapshot{}, err
	}
	var tables []tableListRow
	shadows := map[string]bool{}
	for _, r := range rows {
		if len(r) < 6 {
			continue
		}
		tr := tableListRow{Name: strv(r[1]), Type: strv(r[2]), Ncol: intv(r[3]), WR: boolv(r[4]), Strict: boolv(r[5])}
		if strings.HasPrefix(tr.Name, "sqlite_") {
			continue
		}
		if tr.Type == "shadow" {
			shadows[tr.Name] = true
			continue
		}
		if tr.Type == "table" || tr.Type == "view" {
			tables = append(tables, tr)
		}
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
	schemaRows, err := queryRows(ctx, conn, "SELECT type, name, tbl_name, sql FROM "+qn+".sqlite_schema")
	if err != nil {
		return model.SchemaSnapshot{}, err
	}
	type srow struct{ typ, name, tbl, sql string }
	smap := map[string]srow{}
	var sqlRows []srow
	for _, r := range schemaRows {
		if len(r) < 4 {
			continue
		}
		sr := srow{strv(r[0]), strv(r[1]), strv(r[2]), strv(r[3])}
		sqlRows = append(sqlRows, sr)
		smap[sr.typ+"/"+sr.name] = sr
	}
	rels := map[string]*relationMeta{}
	for _, t := range tables {
		sqlText := ""
		if sr, ok := smap[t.Type+"/"+t.Name]; ok {
			sqlText = sr.sql
		}
		var rel *relationMeta
		if t.Type == "table" {
			rel = parseTableSQL(t.Name, sqlText)
			rel.Strict = t.Strict
			rel.WithoutRow = t.WR
		} else {
			rel = &relationMeta{Name: t.Name, Kind: "view", SQL: sqlText}
		}
		rels[t.Name] = rel
		// xinfo supplies authoritative nullability/defaults, including ALTER additions.
		xr, err := queryRows(ctx, conn, "PRAGMA "+qn+".table_xinfo("+StringLiteral(t.Name)+")")
		if err == nil {
			rel.Columns = rel.Columns[:0]
			for _, x := range xr {
				if len(x) < 5 {
					continue
				}
				rel.Columns = append(rel.Columns, columnMeta{Name: strv(x[1]), Type: strv(x[2]), NotNull: boolv(x[3]), Default: CanonicalizeWhitespace(strv(x[4])), PKOrdinal: intv(x[5])})
			}
		}
	}
	// table objects, columns, and table constraints
	for _, t := range tables {
		rel := rels[t.Name]
		if t.Type == "table" {
			parts := []string{"type=table"}
			if rel.Strict {
				parts = append(parts, "strict=true")
			}
			if rel.WithoutRow {
				parts = append(parts, "withoutRowid=true")
			}
			add(objects, tableOID(t.Name), strings.Join(parts, ";"), nil, attrs("sql", NormalizePreserveCase(rel.SQL, namespace), "table", t.Name))
			pkcols := append([]string(nil), rel.PrimaryKey...)
			if len(pkcols) == 0 {
				type pkc struct {
					name string
					ord  int
				}
				var arr []pkc
				for _, c := range rel.Columns {
					if c.PKOrdinal > 0 {
						arr = append(arr, pkc{c.Name, c.PKOrdinal})
					}
				}
				sort.Slice(arr, func(i, j int) bool { return arr[i].ord < arr[j].ord })
				for _, x := range arr {
					pkcols = append(pkcols, x.name)
				}
			}
			for _, c := range rel.Columns {
				add(objects, oid(model.KindColumn, c.Name, t.Name), colDef(t.Name, c), []model.ObjectId{tableOID(t.Name)}, attrs("table", t.Name, "type", c.Type, "notnull", fmt.Sprint(c.NotNull), "default", c.Default))
			}
			if len(pkcols) > 0 {
				add(objects, oid(model.KindPrimaryKey, t.Name+"_pk", t.Name), pkDef(t.Name, pkcols), []model.ObjectId{tableOID(t.Name)}, attrs("table", t.Name, "columns", strings.Join(pkcols, ",")))
			}
			for _, u := range rel.Uniques {
				deps := []model.ObjectId{tableOID(t.Name)}
				add(objects, oid(model.KindUnique, u.Name, t.Name), uniqueDef(t.Name, u), deps, attrs("table", t.Name, "columns", strings.Join(u.Columns, ",")))
			}
			// foreign keys from pragma are authoritative for inline unnamed actions
			fkr, err := queryRows(ctx, conn, "PRAGMA "+qn+".foreign_key_list("+StringLiteral(t.Name)+")")
			if err == nil && len(fkr) > 0 {
				type ag struct {
					cols, refs  []string
					table, u, d string
				}
				groups := map[int]*ag{}
				var ids []int
				for _, r := range fkr {
					if len(r) < 7 {
						continue
					}
					id := intv(r[0])
					g := groups[id]
					if g == nil {
						g = &ag{table: strv(r[2]), u: strv(r[5]), d: strv(r[6])}
						groups[id] = g
						ids = append(ids, id)
					}
					g.cols = append(g.cols, strv(r[3]))
					g.refs = append(g.refs, strv(r[4]))
				}
				sort.Ints(ids)
				for n, id := range ids {
					g := groups[id]
					name := t.Name + "_fk_" + fmt.Sprint(id)
					// Prefer parser names when shape/order matches; table constraints commonly have deliberate names.
					for _, parsed := range rel.FKs {
						if strings.Join(parsed.Columns, ",") == strings.Join(g.cols, ",") && parsed.RefTable == g.table {
							name = parsed.Name
							if parsed.OnUpdate != "" {
								g.u = parsed.OnUpdate
							}
							if parsed.OnDelete != "" {
								g.d = parsed.OnDelete
							}
							break
						}
					}
					_ = n
					cm := constraintMeta{Name: name, Columns: g.cols, RefTable: g.table, RefColumns: g.refs, OnUpdate: g.u, OnDelete: g.d}
					add(objects, oid(model.KindForeignKey, name, t.Name), fkDef(t.Name, cm), []model.ObjectId{tableOID(t.Name), tableOID(g.table)}, attrs("table", t.Name, "columns", strings.Join(g.cols, ","), "referencedTable", g.table, "referencedColumns", strings.Join(g.refs, ",")))
				}
			}
			for _, ck := range rel.Checks {
				add(objects, oid(model.KindCheck, ck.Name, t.Name), checkDef(t.Name, ck), []model.ObjectId{tableOID(t.Name)}, attrs("table", t.Name, "expression", ck.Expression))
			}
		} else if t.Type == "view" {
			def := "sql=" + Normalize(rel.SQL, namespace)
			add(objects, viewOID(t.Name), def, nil, attrs("sql", NormalizePreserveCase(rel.SQL, namespace), "view", t.Name))
		}
	}
	// indexes
	for _, sr := range sqlRows {
		if sr.typ != "index" || sr.sql == "" {
			continue
		}
		parent := sr.tbl
		if _, ok := rels[parent]; !ok {
			continue
		}
		cols := indexColumns(sr.sql)
		where := indexWhere(sr.sql)
		unique := strings.Contains(strings.ToUpper(sr.sql), "UNIQUE INDEX")
		def := fmt.Sprintf("table=%s;columns=%s;unique=%v;where=%s", parent, colsCanonical(cols), unique, CanonicalizeWhitespace(where))
		add(objects, oid(model.KindIndex, sr.name, parent), def, []model.ObjectId{tableOID(parent)}, attrs("sql", NormalizePreserveCase(sr.sql, namespace), "table", parent))
	}
	// triggers
	for _, sr := range sqlRows {
		if sr.typ != "trigger" || sr.sql == "" {
			continue
		}
		parent := sr.tbl
		base := tableOID(parent)
		if _, ok := objects[base]; !ok {
			base = viewOID(parent)
		}
		def := "sql=" + Normalize(sr.sql, namespace)
		add(objects, oid(model.KindTrigger, sr.name, parent), def, []model.ObjectId{base}, attrs("sql", NormalizePreserveCase(sr.sql, namespace), "table", parent))
	}
	// unsupported virtual tables and shadows
	for _, sr := range sqlRows {
		if sr.typ == "table" && strings.Contains(strings.ToUpper(sr.sql), "VIRTUAL TABLE") {
			id := model.ObjectId{Kind: model.KindOther, Name: "virtual:" + sr.name}
			add(objects, id, "type=virtualTable;module=unknown;sql="+Normalize(sr.sql, namespace), nil, attrs("category", "virtualTable"))
		}
	}
	for sh := range shadows {
		id := model.ObjectId{Kind: model.KindOther, Name: "shadow:" + sh}
		add(objects, id, "type=shadowTable", nil, attrs("category", "virtualTable"))
	}
	// dependency extraction for views/triggers/indexes after all relations exist.
	for id, obj := range objects {
		if id.Kind != model.KindView && id.Kind != model.KindTrigger && id.Kind != model.KindIndex {
			continue
		}
		sqlText := obj.Attributes["sql"]
		if sqlText == "" {
			continue
		}
		deps := []model.ObjectId{}
		if obj.DependsOn != nil {
			deps = obj.DependsOn.Sorted()
		}
		seen := model.NewObjectSet(deps...)
		for rid := range objects {
			if rid == id || (rid.Kind != model.KindTable && rid.Kind != model.KindView && rid.Kind != model.KindOther) {
				continue
			}
			name := rid.Name
			if rid.Kind == model.KindOther {
				if strings.HasPrefix(name, "virtual:") || strings.HasPrefix(name, "shadow:") {
					name = strings.SplitN(name, ":", 2)[1]
				}
			}
			if referencesIdentifier(sqlText, name) {
				if !seen.Has(rid) {
					deps = append(deps, rid)
					seen.Add(rid)
				}
			}
		}
		obj.DependsOn = model.NewObjectSet(deps...)
		objects[id] = obj
	}
	return model.NewSchemaSnapshot(objects), nil
}

func referencesIdentifier(sqlText, name string) bool {
	for _, t := range Tokens(sqlText) {
		if t.Kind == 'w' || t.Kind == 'q' {
			if strings.EqualFold(UnquoteIdentifier(t.Text), name) {
				return true
			}
		}
	}
	return false
}

// RenderCreateSQL renders a desired object's stored fragment. It is used by
// the render file and tests.
func RenderCreateSQL(id model.ObjectKind) {}
