import { Definition } from "@epicquest-studios/schema-reconciler-core";
import { ObjectId } from "@epicquest-studios/schema-reconciler-core";
import { ObjectKind } from "@epicquest-studios/schema-reconciler-core";
import { ObjectMap } from "@epicquest-studios/schema-reconciler-core";
import { ObjectSet } from "@epicquest-studios/schema-reconciler-core";
import { SchemaObject } from "@epicquest-studios/schema-reconciler-core";
import { SchemaSnapshot } from "@epicquest-studios/schema-reconciler-core";
import type { SqlConnection } from "@epicquest-studios/schema-reconciler-core";
import { Dialect } from "@epicquest-studios/schema-reconciler-core";
import * as Sql from "./SqliteSql.ts";

export const TABLE_SQL = "sqlite.tableSql";
export const CREATE_SQL = "sqlite.createSql";
export const DROP_SQL = "sqlite.dropSql";
export const COLUMN_SQL = "sqlite.columnSql";
export const CONSTRAINT_SQL = "sqlite.constraintSql";
export const CONSTRAINT_NAMED = "sqlite.constraintNamed";
export const TABLE_OPTIONS = "sqlite.tableOptions";
export const GENERATED = "sqlite.generated";
export const COLLATION = "sqlite.collation";
export const AUTOINCREMENT = "sqlite.autoincrement";
/** Set on the column that is another name for the table's row id. */
export const ROW_ID = "sqlite.rowId";
/** The raw default expression, for a copy that has nothing else to insert. */
export const COLUMN_DEFAULT = "sqlite.columnDefault";
/** The column whose definition declares the constraint. */
export const INLINE_COLUMN = "sqlite.inlineColumn";

const TOKEN = "${namespace}";

interface TableListRow {
    schema: string; name: string; type: string; ncol: number; wr: number; strict: number;
}
interface SchemaRow {
    type: string; name: string; tbl_name: string; rootpage: number | null; sql: string | null;
}
interface XInfoRow {
    cid: number; name: string; type: string; notnull: number;
    dflt_value: string | null; pk: number; hidden: number;
}
interface FkRow {
    id: number; seq: number; table: string; from: string | null; to: string | null;
    on_update: string; on_delete: string; match: string;
}
interface IndexListRow {
    seq: number; name: string; unique: number; origin: string; partial: number;
}
interface IndexXInfoRow {
    seqno: number; cid: number; name: string | null; desc: number; coll: string; key: number;
}

interface ConstraintDef {
    kind: ObjectKind;
    name: string;
    named: boolean;
    clause: string;
    columns: string[];
    inline?: string;
    refTable?: string;
}

interface ColumnDef {
    name: string;
    sql: string;
}

interface ParsedTable {
    columns: ColumnDef[];
    constraints: ConstraintDef[];
}

/** Reads and normalises every object in one SQLite schema. */
export async function read(connection: SqlConnection, namespace: string): Promise<SchemaSnapshot> {
    const qn = Sql.quoteIdentifier(namespace);
    const tableRows = await connection.query<TableListRow>(
            "PRAGMA " + qn + ".table_list");
    const schemaRows = await connection.query<SchemaRow>(
            "SELECT type, name, tbl_name, rootpage, sql FROM " + qn + ".sqlite_schema ORDER BY rowid");
    const listByName = new Map<string, TableListRow>();
    for (const row of tableRows) {
        if (key(row.schema) === key(namespace)) listByName.set(row.name, row);
    }
    const objects = new ObjectMap<SchemaObject>();
    const indexMetadata = new Map<string, string>();
    const relationNames = new Set<string>();
    for (const row of schemaRows) {
        if ((row.type === "table" || row.type === "view") && !row.name.startsWith("sqlite_")) {
            relationNames.add(key(row.name));
        }
    }

    const tableObjects: { row: SchemaRow; list: TableListRow | undefined; parsed: ParsedTable }[] = [];
    for (const row of schemaRows) {
        if (row.type !== "table" || row.name === "sqlite_sequence" || row.name === "sqlite_schema") {
            continue;
        }
        const list = listByName.get(row.name);
        const sqlText = row.sql ?? "";
        if (list?.type === "virtual" || list?.type === "shadow") {
            const id = new ObjectId(ObjectKind.OTHER, list.type + ":" + row.name);
            put(objects, new SchemaObject(id, new Definition(Sql.normalize(sqlText, namespace)),
                    [], attrs(new Map([[CREATE_SQL, anchoredCreateSql(Sql.normalizePreserveCase(sqlText, namespace))],
                            [DROP_SQL, "DROP TABLE " + TOKEN + "." + Sql.quoteIdentifier(row.name)]]),
                            new Map([[Dialect.CONTENT_COMPARED_ATTRIBUTE, "true"]]))));
            continue;
        }
        if (row.name.startsWith("sqlite_")) {
            continue;
        }
        const parsed = parseCreateTable(Sql.normalizePreserveCase(sqlText, namespace));
        tableObjects.push({ row, list, parsed });
    }

    // Tables first, so foreign-key references can resolve to their table object.
    for (const t of tableObjects) {
        const id = new ObjectId(ObjectKind.TABLE, t.row.name);
        const canonical = "type=table;wr=" + Number(t.list?.wr ?? 0)
                + ";strict=" + Number(t.list?.strict ?? 0);
        const normalized = Sql.normalizePreserveCase(t.row.sql ?? "", namespace);
        put(objects, new SchemaObject(id, new Definition(canonical), [],
                attrs(new Map([
                        [TABLE_SQL, normalized],
                        [CREATE_SQL, anchoredCreateSql(normalized)],
                        [DROP_SQL, "DROP TABLE " + TOKEN + "." + Sql.quoteIdentifier(t.row.name)],
                        [TABLE_OPTIONS, "wr=" + Number(t.list?.wr ?? 0)
                                + ";strict=" + Number(t.list?.strict ?? 0)]]))));
    }

    for (const t of tableObjects) {
        const table = t.row.name;
        const xinfo = await connection.query<XInfoRow>(
                "PRAGMA " + qn + ".table_xinfo(" + Sql.stringLiteral(table) + ")");
        const fragments = new Map<string, string>();
        for (const col of t.parsed.columns) fragments.set(key(col.name), col.sql);
        const indexes = await readIndexMetadata(connection, qn, table);
        for (const [name, metadata] of indexes.byName) {
            indexMetadata.set(key(name), metadata);
        }
        // every other primary key has an index; INTEGER PRIMARY KEY DESC too
        const rowIdKey = Number(t.list?.wr ?? 0) === 0 && !indexes.primaryKey;
        for (const col of xinfo) {
            if (col.hidden === 1) continue; // virtual-table implementation detail
            const id = new ObjectId(ObjectKind.COLUMN, col.name, table);
            const fragment = fragments.get(key(col.name)) ?? Sql.quoteIdentifier(col.name);
            const generated = generatedOf(fragment, col.hidden);
            const collation = tokenAfter(fragment, "COLLATE");
            const autoincrement = /\bAUTOINCREMENT\b/i.test(fragment);
            const fields: string[] = [
                    "type=" + Sql.canonicalType(col.type),
                    "notnull=" + (col.notnull !== 0),
                    "default=" + (col.dflt_value == null
                            ? "" : Sql.normalize(col.dflt_value, namespace)),
                    "collation=" + collation,
                    "generated=" + generated,
                    "autoincrement=" + autoincrement];
            const deps = new ObjectSet();
            put(objects, new SchemaObject(id, new Definition(fields.join(";")), deps,
                    attrs(new Map([[COLUMN_SQL, fragment],
                            [GENERATED, generated], [COLLATION, collation],
                            [AUTOINCREMENT, String(autoincrement)]]),
                            new Map([
                                ...(col.dflt_value == null ? [] : [[COLUMN_DEFAULT, col.dflt_value] as const]),
                                ...(rowIdKey && col.pk > 0 ? [[ROW_ID, "true"] as const] : [])]))));
        }

        const fkRows = await connection.query<FkRow>(
                "PRAGMA " + qn + ".foreign_key_list(" + Sql.stringLiteral(table) + ")");
        const fkCanonical = foreignKeyCanonical(fkRows);
        let fkOrdinal = 0;
        for (const c of t.parsed.constraints) {
            let kindCanonical = "columns=" + c.columns.map(Sql.quoteIdentifier).join(",")
                    + ";sql=" + (c.kind === ObjectKind.FOREIGN_KEY
                            ? Sql.withTableAfter("REFERENCES", Sql.normalize(c.clause, namespace))
                            : Sql.normalize(c.clause, namespace));
            if (c.kind === ObjectKind.FOREIGN_KEY) {
                // Match pragma groups in declaration order; the grouped rows carry the authoritative actions.
                const group = fkCanonical[fkOrdinal] ?? "";
                fkOrdinal++;
                kindCanonical = "pragma=" + group + ";" + kindCanonical;
            }
            const id = new ObjectId(c.kind, c.name, table);
            const deps = new ObjectSet();
            if (c.refTable !== undefined) {
                const ref = new ObjectId(ObjectKind.TABLE, c.refTable);
                if (objects.has(ref)) deps.add(ref);
            }
            put(objects, new SchemaObject(id, new Definition(kindCanonical), deps,
                    attrs(new Map([[CONSTRAINT_SQL, c.clause],
                            [CONSTRAINT_NAMED, String(c.named)]]),
                            new Map(c.inline === undefined ? [] : [[INLINE_COLUMN, c.inline]]))));
        }
    }

    for (const row of schemaRows) {
        if (row.type === "index") {
            if (row.sql == null || row.name.startsWith("sqlite_autoindex_")) continue;
            const id = new ObjectId(ObjectKind.INDEX, row.name, row.tbl_name);
            const normalized = Sql.withTableAfter("ON", Sql.normalize(row.sql, namespace))
                    + ";pragma=" + (indexMetadata.get(key(row.name)) ?? "");
            const preserved = Sql.normalizePreserveCase(row.sql, namespace);
            put(objects, new SchemaObject(id, new Definition(normalized), [],
                    attrs(new Map([
                            [CREATE_SQL, anchoredCreateSql(preserved)],
                            [DROP_SQL, "DROP INDEX " + TOKEN + "." + Sql.quoteIdentifier(row.name)]]))));
        } else if (row.type === "view") {
            const id = new ObjectId(ObjectKind.VIEW, row.name);
            const normalized = Sql.normalize(row.sql ?? "", namespace);
            const preserved = Sql.normalizePreserveCase(row.sql ?? "", namespace);
            const deps = lexicalRelationDependencies(normalized, relationNames, row.name, objects);
            put(objects, new SchemaObject(id, new Definition(normalized), deps,
                    attrs(new Map([
                            [CREATE_SQL, anchoredCreateSql(preserved)],
                            [DROP_SQL, "DROP VIEW " + TOKEN + "." + Sql.quoteIdentifier(row.name)]]))));
        } else if (row.type === "trigger") {
            const id = new ObjectId(ObjectKind.TRIGGER, row.name, row.tbl_name);
            const normalized = Sql.normalize(row.sql ?? "", namespace);
            const preserved = Sql.normalizePreserveCase(row.sql ?? "", namespace);
            const deps = lexicalRelationDependencies(normalized, relationNames, row.tbl_name, objects);
            put(objects, new SchemaObject(id, new Definition(normalized), deps,
                    attrs(new Map([
                            [CREATE_SQL, anchoredCreateSql(preserved)],
                            [DROP_SQL, "DROP TRIGGER " + TOKEN + "." + Sql.quoteIdentifier(row.name)]]))));
        }
    }
    // sqlite_schema rowid order is creation order, so a dropped and recreated
    // view can appear after its dependents. Resolve lexical view/trigger
    // references only after every relation object has been inserted.
    for (const row of schemaRows) {
        if (row.type !== "view" && row.type !== "trigger") continue;
        const id = row.type === "view"
                ? new ObjectId(ObjectKind.VIEW, row.name)
                : new ObjectId(ObjectKind.TRIGGER, row.name, row.tbl_name);
        const object = objects.get(id);
        if (object === undefined) continue;
        const normalized = Sql.normalize(row.sql ?? "", namespace);
        const deps = lexicalRelationDependencies(normalized, relationNames,
                row.type === "view" ? row.name : row.tbl_name, objects);
        for (const dep of deps) object.dependsOn.add(dep);
    }
    return SchemaSnapshot.of(objects);
}

function put(objects: ObjectMap<SchemaObject>, object: SchemaObject): void {
    if (!objects.has(object.id)) objects.set(object.id, object);
}

function attrs(base: Map<string, string>, markers: Map<string, string> = new Map())
        : ReadonlyMap<string, string> {
    for (const [k, v] of markers) base.set(k, v);
    return base;
}

function key(name: string): string {
    return name.toUpperCase();
}

/** Anchors the object name in a schema-stripped CREATE fragment to the namespace token. */
export function anchoredCreateSql(normalizedCreate: string): string {
    const ts = Sql.tokens(normalizedCreate);
    if (ts[0]?.upper !== "CREATE") return normalizedCreate;
    let objectIndex = 1;
    if (ts[objectIndex]?.upper === "UNIQUE") objectIndex++;
    if (ts[objectIndex]?.upper === "VIRTUAL") objectIndex++;
    if (!["TABLE", "INDEX", "VIEW", "TRIGGER"].includes(ts[objectIndex]?.upper ?? "")) {
        return normalizedCreate;
    }
    const name = Sql.objectNameToken(ts, objectIndex);
    if (name === undefined) return normalizedCreate;
    return Sql.replaceToken(normalizedCreate, name, TOKEN + "." + name.text);
}

function parseCreateTable(sql: string): ParsedTable {
    const ts = Sql.tokens(sql);
    const open = ts.findIndex(t => t.text === "(");
    if (open < 0) return { columns: [], constraints: [] };
    let depth = 0;
    let close = -1;
    for (let i = open; i < ts.length; i++) {
        if (ts[i]!.text === "(") depth++;
        else if (ts[i]!.text === ")") {
            depth--;
            if (depth === 0) { close = i; break; }
        }
    }
    if (close < 0) return { columns: [], constraints: [] };
    const inner = sql.substring(ts[open]!.end, ts[close]!.start);
    const items = Sql.splitTopLevelCommas(inner);
    const columns: ColumnDef[] = [];
    const constraints: ConstraintDef[] = [];
    const ordinals = new Map<ObjectKind, number>();
    for (const item of items) {
        const its = Sql.tokens(item);
        if (its.length === 0) continue;
        const first = its[0]!.upper;
        const tableConstraint = first === "CONSTRAINT" || first === "PRIMARY"
                || first === "UNIQUE" || first === "CHECK" || first === "FOREIGN";
        if (tableConstraint) {
            const c = constraintFromTokens(its, item, undefined, ordinals);
            if (c !== undefined) constraints.push(c);
        } else {
            const name = Sql.unquoteIdentifier(its[0]!.text);
            columns.push({ name, sql: item });
            constraints.push(...columnConstraints(its, item, name, ordinals));
        }
    }
    return { columns, constraints };
}

function constraintFromTokens(ts: readonly Sql.SqlToken[], item: string,
        column: string | undefined,
        ordinals: Map<ObjectKind, number>): ConstraintDef | undefined {
    let i = 0;
    let declared: string | undefined;
    if (ts[i]?.upper === "CONSTRAINT" && ts[i + 1] !== undefined) {
        declared = Sql.unquoteIdentifier(ts[i + 1]!.text);
        i += 2;
    }
    let kind: ObjectKind | undefined;
    if (ts[i]?.upper === "PRIMARY") kind = ObjectKind.PRIMARY_KEY;
    else if (ts[i]?.upper === "UNIQUE") kind = ObjectKind.UNIQUE;
    else if (ts[i]?.upper === "CHECK") kind = ObjectKind.CHECK;
    else if (ts[i]?.upper === "FOREIGN" || ts[i]?.upper === "REFERENCES") kind = ObjectKind.FOREIGN_KEY;
    if (kind === undefined) return undefined;
    const clause = item.substring(ts[i]!.start).trim();
    const cols = constraintColumns(ts, kind, column);
    const refTable = referencedTable(ts);
    const n = (ordinals.get(kind) ?? 0) + 1;
    ordinals.set(kind, n);
    return { kind, name: declared ?? syntheticName(kind, n, cols),
        named: declared !== undefined, clause, columns: cols,
        ...(column !== undefined ? { inline: column } : {}), ...(refTable !== undefined ? { refTable } : {}) };
}

/**
 * The name given to the n-th constraint of a kind when the script declares
 * none. It leaves out the table, so that renaming one keeps its constraints.
 */
export function syntheticName(kind: ObjectKind, n: number,
        columns: readonly string[]): string {
    const stem = kind === ObjectKind.PRIMARY_KEY ? "pk"
            : kind === ObjectKind.UNIQUE ? "uk"
            : kind === ObjectKind.CHECK ? "ck" : "fk";
    return "unnamed_" + stem + (n === 1 ? "" : "_" + n)
            + (columns.length > 0 ? "_" + columns.join("_") : "");
}

function columnConstraints(ts: readonly Sql.SqlToken[], item: string, column: string,
        ordinals: Map<ObjectKind, number>): ConstraintDef[] {
    const out: ConstraintDef[] = [];
    for (let i = 0; i < ts.length; i++) {
        const u = ts[i]!.upper;
        const start = u === "CONSTRAINT" || u === "PRIMARY" || u === "UNIQUE"
                || u === "CHECK" || u === "REFERENCES";
        if (!start) continue;
        let end = ts.length;
        let depth = 0;
        for (let j = u === "CONSTRAINT" ? i + 3 : i + 1; j < ts.length; j++) {
            if (ts[j]!.text === "(") depth++;
            else if (ts[j]!.text === ")") depth--;
            const w = ts[j]!.upper;
            if (depth === 0 && (w === "CONSTRAINT" || w === "PRIMARY" || w === "UNIQUE"
                    || w === "CHECK" || w === "REFERENCES" || w === "NOT"
                    || w === "DEFAULT" || w === "COLLATE" || w === "GENERATED")) {
                end = j;
                break;
            }
        }
        const sliceTs = ts.slice(i, end);
        // cut only the end: the token offsets count from the start of the item
        const c = constraintFromTokens(sliceTs, item.substring(0, ts[end - 1]!.end),
                column, ordinals);
        if (c !== undefined) out.push(c);
        i = end - 1;
    }
    return out;
}

export function constraintColumns(ts: readonly Sql.SqlToken[], kind: ObjectKind,
        column: string | undefined): string[] {
    if (column !== undefined) return [column];
    // PRIMARY KEY (a,b), UNIQUE (a,b), FOREIGN KEY (a,b)
    const start = kind === ObjectKind.FOREIGN_KEY ? 2 : 2;
    const open = ts.findIndex((t, i) => i >= start && t.text === "(");
    if (open < 0) return [];
    const cols: string[] = [];
    for (let i = open + 1; i < ts.length && ts[i]!.text !== ")"; i++) {
        if ((ts[i]!.kind === "word" || ts[i]!.kind === "quoted")
                && ts[i]!.text !== ",") {
            cols.push(Sql.unquoteIdentifier(ts[i]!.text));
        }
    }
    return cols;
}

export function referencedTable(ts: readonly Sql.SqlToken[]): string | undefined {
    const i = ts.findIndex(t => t.upper === "REFERENCES");
    if (i < 0) return undefined;
    const t = ts[i + 1];
    return t === undefined ? undefined : Sql.unquoteIdentifier(t.text);
}

function asciiUpper(value: string): string {
    return value.replace(/[a-z]/g, c => c.toUpperCase());
}

function tokenAfter(fragment: string, keyword: string): string {
    const ts = Sql.tokens(fragment);
    const i = ts.findIndex(t => t.upper === keyword);
    return i >= 0 && ts[i + 1] !== undefined
            ? asciiUpper(Sql.unquoteIdentifier(ts[i + 1]!.text)) : "";
}

function generatedOf(fragment: string, hidden: number): string {
    if (hidden !== 2 && hidden !== 3) return "";
    const ts = Sql.tokens(fragment);
    const as = ts.findIndex(t => t.upper === "AS");
    const open = as >= 0 ? ts.findIndex((t, i) => i > as && t.text === "(") : -1;
    if (open < 0) return hidden === 2 ? "virtual:" : "stored:";
    let depth = 0;
    let close = -1;
    for (let i = open; i < ts.length; i++) {
        if (ts[i]!.text === "(") depth++;
        else if (ts[i]!.text === ")") {
            depth--;
            if (depth === 0) { close = i; break; }
        }
    }
    const expr = close > open
            ? fragment.substring(ts[open]!.end, ts[close]!.start).trim() : "";
    return (hidden === 2 ? "virtual:" : "stored:") + Sql.canonicalizeWhitespace(expr);
}

function foreignKeyCanonical(rows: readonly FkRow[]): string[] {
    const groups = new Map<number, FkRow[]>();
    for (const row of rows) {
        const list = groups.get(row.id) ?? [];
        list.push(row);
        groups.set(row.id, list);
    }
    // the pragma numbers foreign keys from the last declared to the first
    return [...groups.entries()].sort((a, b) => b[0] - a[0]).map(([, rs]) => {
        rs.sort((a, b) => a.seq - b.seq);
        return rs.map(r => [r.table, r.from ?? "", r.to ?? "", r.on_update, r.on_delete, r.match]
                .join(":")).join(",");
    });
}

async function readIndexMetadata(connection: SqlConnection, qn: string,
        table: string): Promise<{ byName: Map<string, string>; primaryKey: boolean }> {
    const rows = await connection.query<IndexListRow>(
            "PRAGMA " + qn + ".index_list(" + Sql.stringLiteral(table) + ")");
    const out = new Map<string, string>();
    for (const row of [...rows].sort((a, b) => a.seq - b.seq)) {
        const xinfo = await connection.query<IndexXInfoRow>(
                "PRAGMA " + qn + ".index_xinfo(" + Sql.stringLiteral(row.name) + ")");
        const keys = xinfo.filter(x => x.key !== 0)
                .sort((a, b) => a.seqno - b.seqno)
                // a column by name: its position depends on when it was added
                .map(x => ({ ...(x.cid < 0 ? { cid: x.cid } : {}), name: x.name,
                    desc: x.desc !== 0, coll: x.coll }));
        out.set(row.name, JSON.stringify({
            origin: row.origin,
            unique: row.unique !== 0,
            partial: row.partial !== 0,
            keys,
        }));
    }
    return { byName: out, primaryKey: rows.some(row => row.origin === "pk") };
}

function lexicalRelationDependencies(sql: string, relationNames: ReadonlySet<string>,
        self: string, objects: ObjectMap<SchemaObject>): ObjectSet {
    const deps = new ObjectSet();
    for (const t of Sql.tokens(sql)) {
        if (t.kind !== "word" && t.kind !== "quoted") continue;
        const name = Sql.unquoteIdentifier(t.text);
        if (!relationNames.has(key(name)) || key(name) === key(self)) continue;
        for (const candidate of objects.values()) {
            const candidateName = candidate.id.kind === ObjectKind.OTHER
                    ? candidate.id.name.substring(candidate.id.name.indexOf(":") + 1)
                    : candidate.id.name;
            if ((candidate.id.kind === ObjectKind.TABLE || candidate.id.kind === ObjectKind.VIEW
                    || candidate.id.kind === ObjectKind.OTHER)
                    && key(candidateName) === key(name)) {
                deps.add(candidate.id);
            }
        }
    }
    return deps;
}
