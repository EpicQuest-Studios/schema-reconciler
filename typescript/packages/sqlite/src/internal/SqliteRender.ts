import { DatabaseSync } from "node:sqlite";
import { ChangeAction, ChangeHazard, ChangeSafety, Definition, LockLevel,
        ObjectId, ObjectIds, ObjectKind, ObjectSet, PlannedChange, PlanningException,
        SchemaObject, SchemaSnapshot }
        from "@epicquest-studios/schema-reconciler-core";
import { renamedId } from "@epicquest-studios/schema-reconciler-core";
import type { Difference, RenderOptions }
        from "@epicquest-studios/schema-reconciler-core";
import * as Catalog from "./SqliteCatalog.ts";
import { afterRenames, isBare } from "./SqliteRenames.ts";
import * as Sql from "./SqliteSql.ts";

const TOKEN = "${namespace}";
const TABLE_CONSTRAINTS: ReadonlySet<ObjectKind> = new Set([
        ObjectKind.PRIMARY_KEY, ObjectKind.UNIQUE,
        ObjectKind.FOREIGN_KEY, ObjectKind.CHECK]);
// ALTER TABLE only edits the stored schema, except that DROP COLUMN rewrites the rows
const LOCK = new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE, false, false);
const REWRITES = new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE, true, false);
const REBUILD_NOTES = [
        "run with PRAGMA foreign_keys = OFF set before BEGIN, or dropping the old table fires ON DELETE actions",
        "run PRAGMA foreign_key_check before COMMIT"];
const VALIDATES = new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE, false, true);
const DESTRUCTIVE_PRUNE = new Set<ObjectKind>([ObjectKind.TABLE, ObjectKind.COLUMN]);

function sqliteVersion(): number[] {
    const db = new DatabaseSync(":memory:");
    try {
        const row = db.prepare("SELECT sqlite_version() AS v").get() as { v: string };
        return row.v.split(".").map(Number);
    } finally {
        db.close();
    }
}
const VERSION = sqliteVersion();
const ALTER_353 = VERSION[0]! > 3 || (VERSION[0] === 3 && VERSION[1]! >= 53);
// SQLite 3.53.0 does not recognise a quoted name in DROP CONSTRAINT, and
// rendered names are always quoted
const ALTER_CHECK = ALTER_353 && !(VERSION[0] === 3 && VERSION[1] === 53 && VERSION[2] === 0);
const ALTER_354 = VERSION[0]! > 3 || (VERSION[0] === 3 && VERSION[1]! >= 54);
const ROWID_ALIASES = new Set(["ROWID", "_ROWID_", "OID"]);

function rowidAlias(name: string): boolean {
    return ALTER_354 && ROWID_ALIASES.has(asciiUpper(name));
}

/** What a render works from: the actual snapshot already carries the new names. */
interface State {
    readonly desired: SchemaSnapshot;
    readonly actual: SchemaSnapshot;
    /** Unexpected objects that prune or retire removes in this run. */
    readonly approved: ObjectSet;
    readonly ns: string;
}

export function render(difference: Difference, desired: SchemaSnapshot,
        actual: SchemaSnapshot, targetNamespace: string,
        options?: RenderOptions): PlannedChange[] {
    const id = difference.id;
    const object = (difference.type === "UNEXPECTED" ? actual : desired).objects.get(id);
    if (object === undefined) {
        throw new PlanningException("difference " + id + " is not renderable");
    }
    const renames = options?.renames ?? [];
    const approved = new ObjectSet([...options?.approvedDrops ?? []].map(d => renamedId(d, renames)));
    if (difference.type === "UNEXPECTED") {
        approved.add(renamedId(id, renames));
    }
    const after = afterRenames(actual, desired, renames);
    const state: State = { desired, actual: after.snapshot, approved, ns: targetNamespace };
    const now = renamedId(id, renames);
    if (settledByRename(difference, after.newIds.get(now) ?? now, state)) {
        return [];
    }
    const table = now.kind === ObjectKind.TABLE ? now.name
            : now.kind === ObjectKind.COLUMN || TABLE_CONSTRAINTS.has(now.kind)
                    ? now.parent : undefined;
    if (table !== undefined && needsRebuild(table, state)) {
        const converts = conversions(table, state);
        const reason = difference.type.toLowerCase() + " " + id
                + rebuildNote(table, state, converts);
        const hazard = new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE, true, false,
                [...REBUILD_NOTES, ...rowIdCopy(table, state) === "unreachable"
                        ? ["row ids are renumbered: columns are named rowid, _rowid_ and oid"] : [],
                    ...converts]);
        return [difference.type === "UNEXPECTED"
                ? new PlannedChange(0, id, ChangeAction.DROP, ChangeSafety.DESTRUCTIVE,
                        rebuildStatements(table, state), undefined, reason, false, hazard)
                : change(id, ChangeAction.ALTER, altersNoValue(table, state)
                                ? ChangeSafety.REBUILD : ChangeSafety.DESTRUCTIVE,
                        rebuildStatements(table, state), object.definition, reason, false, hazard)];
    }
    switch (difference.type) {
        case "MISSING": return missing(id, object, state);
        case "DRIFTED": return drifted(id, object, state);
        case "UNEXPECTED": return unexpected(id, now, object, state);
        default:
            throw new PlanningException("difference " + id + " of type "
                    + difference.type + " is not renderable");
    }
}

/** Whether the renames alone make the object what the script wants; `now` is its id after them. */
function settledByRename({ id, type, expected, actual }: Difference, now: ObjectId,
        state: State): boolean {
    const want = state.desired.objects.get(now);
    return want !== undefined && state.actual.objects.get(now)?.definition.equals(want.definition) === true
            && (type === "DRIFTED" ? actual !== undefined && !actual.equals(expected)
                    : type === "MISSING" || !now.equals(id));
}

function rebuildNote(table: string, state: State, converts: readonly string[]): string {
    const gone = differences(table, state).gone
            .filter(o => o.id.kind === ObjectKind.COLUMN).map(o => o.id.name).sort();
    return " (atomic table rebuild" + (gone.length === 0 ? ""
            : ", drops column " + gone.join(", "))
            + converts.map(c => "; " + c).join("") + ")";
}

/** What the copy does to stored values, for each column whose affinity changes. */
function conversions(table: string, state: State): string[] {
    const strict = isStrict(table, state.desired);
    return commonColumns(table, state).flatMap(name => {
        const from = affinityOf(table, name, state.actual);
        const to = affinityOf(table, name, state.desired);
        const integers = (a: Sql.Affinity) => a === "INTEGER" || a === "NUMERIC";
        if (from === to || to === "BLOB" || integers(from) && integers(to)) return [];
        const example = to === "TEXT" ? (from === "REAL" ? "7.0 becomes '7.0'" : "7 becomes '7'")
                : to === "REAL" ? (integers(from)
                        ? "7 becomes 7.0, and large integers lose digits" : "'007' becomes 7.0")
                : from === "REAL" ? "7.0 becomes 7" : "'007' becomes 7";
        return ["converts stored values of " + name + " from " + from + " to " + to + " (" + example
                + (strict ? "; the run fails on a value that does not fit" : "") + ")"];
    });
}

function affinityOf(table: string, column: string, snapshot: SchemaSnapshot): Sql.Affinity {
    const object = columnsOf(table, snapshot)
            .find(o => asciiUpper(o.id.name) === asciiUpper(column))!;
    return Sql.affinity(fieldsOf(object.definition.canonical).get("type") ?? "",
            isStrict(table, snapshot));
}

function columnsOf(table: string, snapshot: SchemaSnapshot): SchemaObject[] {
    return [...snapshot.objects.values()]
            .filter(o => o.id.kind === ObjectKind.COLUMN && o.id.parent === table);
}

function tableOption(table: string, snapshot: SchemaSnapshot, option: string): boolean {
    return (snapshot.objects.get(new ObjectId(ObjectKind.TABLE, table))
            ?.attributes.get(Catalog.TABLE_OPTIONS) ?? "").split(";").includes(option);
}

function isStrict(table: string, snapshot: SchemaSnapshot): boolean {
    return tableOption(table, snapshot, "strict=1");
}

/** The column that is another name for the row id. */
function rowIdColumn(table: string, snapshot: SchemaSnapshot): string | undefined {
    return columnsOf(table, snapshot)
            .find(o => o.attributes.get(Catalog.ROW_ID) === "true")?.id.name;
}

/**
 * The names under which a copy writes and reads the row ids: undefined where
 * the tables have none or a copied column carries them, "unreachable" where
 * real columns hide all their names.
 */
function rowIdCopy(table: string, state: State): [string, string] | "unreachable" | undefined {
    const { desired, actual } = state;
    const column = rowIdColumn(table, desired);
    if (!tableOption(table, desired, "wr=0") || !tableOption(table, actual, "wr=0")
            || column !== undefined && commonColumns(table, state).includes(column)) {
        return undefined;
    }
    const nameIn = (snapshot: SchemaSnapshot) => {
        const taken = new Set(columnsOf(table, snapshot).map(o => asciiUpper(o.id.name)));
        return ["rowid", "_rowid_", "oid"].find(name => !taken.has(asciiUpper(name)));
    };
    const into = nameIn(desired);
    const from = nameIn(actual);
    return into === undefined || from === undefined ? "unreachable" : [into, from];
}

/** Whether a rebuild only spells column types differently: every row stays as it is. */
function altersNoValue(table: string, state: State): boolean {
    const { desired, actual } = state;
    const tableId = new ObjectId(ObjectKind.TABLE, table);
    const { missing, drifted } = differences(table, state);
    return desired.objects.get(tableId)!.definition.equals(actual.objects.get(tableId)!.definition)
            && !isStrict(table, desired)
            && missing.length === 0
            // approved or not, what the script does not have would be lost
            && ![...actual.objects.keys()].some(id => id.parent === table
                    && (id.kind === ObjectKind.COLUMN || TABLE_CONSTRAINTS.has(id.kind))
                    && !desired.objects.has(id))
            && drifted.every(o => o.id.kind === ObjectKind.COLUMN
                    && onlyTypeChanges(o, actual.objects.get(o.id)!)
                    && affinityOf(table, o.id.name, desired) === affinityOf(table, o.id.name, actual))
            && rowIdColumn(table, desired) === rowIdColumn(table, actual)
            && rowIdCopy(table, state) !== "unreachable";
}

function onlyTypeChanges(want: SchemaObject, have: SchemaObject): boolean {
    const wf = fieldsOf(want.definition.canonical);
    const af = fieldsOf(have.definition.canonical);
    return [...new Set([...wf.keys(), ...af.keys()])]
            .every(k => k === "type" || wf.get(k) === af.get(k));
}

interface TableDifferences {
    readonly missing: readonly SchemaObject[];
    readonly drifted: readonly SchemaObject[];
    readonly gone: readonly SchemaObject[];
}

/** What changes inside a table: its columns and constraints. */
function differences(table: string, state: State): TableDifferences {
    const inside = (snapshot: SchemaSnapshot) => [...snapshot.objects.values()]
            .filter(o => o.id.parent === table
                    && (o.id.kind === ObjectKind.COLUMN || TABLE_CONSTRAINTS.has(o.id.kind)));
    const wanted = inside(state.desired);
    return {
        missing: wanted.filter(o => !state.actual.objects.has(o.id)),
        drifted: wanted.filter(o => {
            const have = state.actual.objects.get(o.id);
            return have !== undefined && !have.definition.equals(o.definition);
        }),
        gone: inside(state.actual).filter(o => !state.desired.objects.has(o.id)
                && state.approved.has(o.id)),
    };
}

/**
 * Whether the changes inside a table need the generalized rebuild. One change
 * that does takes all others along: the direct forms before or after it would
 * meet a table that lacks what they alter, or already has it.
 */
function needsRebuild(table: string, state: State): boolean {
    const tableId = new ObjectId(ObjectKind.TABLE, table);
    const want = state.desired.objects.get(tableId);
    const have = state.actual.objects.get(tableId);
    if (want === undefined || have === undefined) return false;
    if (!want.definition.equals(have.definition)) return true;
    const { missing, drifted, gone } = differences(table, state);
    const isColumn = (o: SchemaObject) => o.id.kind === ObjectKind.COLUMN;
    const added = missing.filter(isColumn).map(o => o.id.name);

    for (const o of missing) {
        if (isColumn(o)) {
            const fragment = o.attributes.get(Catalog.COLUMN_SQL) ?? "";
            if (!canAddColumnDirectly(o.id, o, fieldsOf(o.definition.canonical))
                    || added.some(c => c !== o.id.name && mentions(fragment, c))) {
                return true;
            }
        } else if (!comesWithColumn(o, added, state) && !nativeCheck(o)) {
            return true;
        }
    }
    for (const o of drifted) {
        const before = state.actual.objects.get(o.id)!;
        if (isColumn(o) ? !onlyNullabilityChanges(o, before)
                : !(nativeCheck(o) && nativeCheck(before))) {
            return true;
        }
    }
    if (gone.some(o => !isColumn(o) && !nativeCheck(o))) return true;
    const dropped = gone.filter(isColumn);
    if (dropped.length === 0) return false;
    return dropped.some(o => rowidAlias(o.id.name) || isMentioned(o.id, state.actual))
            // SQLite refuses to drop the last column that holds data
            || commonColumns(table, state).length === 0;
}

function nativeCheck(o: SchemaObject): boolean {
    return o.id.kind === ObjectKind.CHECK && ALTER_CHECK
            && o.attributes.get(Catalog.CONSTRAINT_NAMED) === "true";
}

/**
 * Whether ADD COLUMN creates this constraint: it is a reference or check in an
 * added column's own definition, and appending it leads to the desired name.
 */
function comesWithColumn(o: SchemaObject, added: readonly string[], state: State): boolean {
    const column = o.attributes.get(Catalog.INLINE_COLUMN);
    if (column === undefined || !added.includes(column)
            || (o.id.kind !== ObjectKind.FOREIGN_KEY && o.id.kind !== ObjectKind.CHECK)) {
        return false;
    }
    const before = [...state.actual.objects.keys()].filter(id =>
            id.kind === o.id.kind && id.parent === o.id.parent).length;
    return o.attributes.get(Catalog.CONSTRAINT_NAMED) === "true"
            || o.id.name === Catalog.syntheticName(o.id.kind, before + 1, [column]);
}

function onlyNullabilityChanges(want: SchemaObject, have: SchemaObject): boolean {
    const wf = fieldsOf(want.definition.canonical);
    const af = fieldsOf(have.definition.canonical);
    const before = topLevelNotNullConstraints(have.attributes.get(Catalog.COLUMN_SQL) ?? "");
    return ALTER_353
            && [...new Set([...wf.keys(), ...af.keys()])]
                    .every(k => k === "notnull" || wf.get(k) === af.get(k))
            // DROP NOT NULL removes one constraint; there may be several, or none
            // because the primary key of a STRICT or WITHOUT ROWID table implies it
            && (wf.get("notnull") === "true" ? before <= 1 : before === 1);
}

function mentions(sql: string, name: string): boolean {
    const upper = asciiUpper(name);
    return Sql.tokens(sql).some(t => (t.kind === "word" || t.kind === "quoted")
            && asciiUpper(Sql.unquoteIdentifier(t.text)) === upper);
}

/** Whether anything but the column itself names it, as far as a lexical search can tell. */
function isMentioned(column: ObjectId, snapshot: SchemaSnapshot): boolean {
    for (const o of snapshot.objects.values()) {
        const sql = o.id.kind === ObjectKind.COLUMN
                ? (o.id.parent === column.parent && !o.id.equals(column)
                        ? o.attributes.get(Catalog.COLUMN_SQL) : undefined)
                : TABLE_CONSTRAINTS.has(o.id.kind) ? o.attributes.get(Catalog.CONSTRAINT_SQL)
                : o.id.kind === ObjectKind.TABLE || o.id.kind === ObjectKind.INDEX
                        && o.id.parent !== column.parent ? undefined
                : o.attributes.get(Catalog.CREATE_SQL);
        if (sql !== undefined && mentions(sql, column.name)
                || TABLE_CONSTRAINTS.has(o.id.kind) && o.id.parent === column.parent
                        && o.attributes.get(Catalog.INLINE_COLUMN) === column.name) {
            return true;
        }
    }
    return false;
}

function asciiUpper(value: string): string {
    return value.replace(/[a-z]/g, c => c.toUpperCase());
}

function missing(id: ObjectId, want: SchemaObject, state: State): PlannedChange[] {
    const { ns } = state;
    switch (id.kind) {
        case ObjectKind.TABLE:
        case ObjectKind.INDEX:
        case ObjectKind.VIEW:
        case ObjectKind.TRIGGER:
            return [change(id, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                    [bindObj(want, Catalog.CREATE_SQL, ns)], want.definition,
                    "missing " + id)];
        case ObjectKind.COLUMN:
            return missingColumn(id, id, want, state);
        case ObjectKind.FOREIGN_KEY:
        case ObjectKind.CHECK: {
            const column = want.attributes.get(Catalog.INLINE_COLUMN);
            const columnId = column === undefined ? undefined
                    : new ObjectId(ObjectKind.COLUMN, column, id.parent);
            if (columnId !== undefined && !state.actual.objects.has(columnId)) {
                return missingColumn(id, columnId, state.desired.objects.get(columnId)!, state);
            }
            return [change(id, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                    [bind(addConstraint(id, want), ns)], want.definition,
                    "missing " + id, false, VALIDATES)];
        }
        default:
            return [manual(id, "missing " + id + " requires a manual change")];
    }
}

function topLevelWords(fragment: string, wanted: ReadonlySet<string>): number {
    let depth = 0;
    let count = 0;
    for (const token of Sql.tokens(fragment)) {
        if (token.text === "(") depth++;
        else if (token.text === ")") depth--;
        else if (depth === 0 && wanted.has(token.upper)) count++;
    }
    return count;
}

function topLevelNotNullConstraints(fragment: string): number {
    let depth = 0;
    let count = 0;
    const ts = Sql.tokens(fragment);
    for (let i = 0; i < ts.length; i++) {
        const token = ts[i]!;
        if (token.text === "(") depth++;
        else if (token.text === ")") depth--;
        else if (depth === 0 && token.upper === "NOT" && ts[i + 1]?.upper === "NULL") count++;
    }
    return count;
}

/**
 * SQLite's ADD COLUMN restrictions (including the 3.54 rowid-alias rule).
 * Anything outside the directly supported shape uses the generalized rebuild.
 */
function canAddColumnDirectly(id: ObjectId, want: SchemaObject,
        fields: ReadonlyMap<string, string>): boolean {
    if (rowidAlias(id.name)) return false;
    if ((want.attributes.get(Catalog.GENERATED) ?? "").startsWith("stored:")) return false;
    const fragment = want.attributes.get(Catalog.COLUMN_SQL) ?? "";
    if (topLevelWords(fragment, new Set(["PRIMARY", "UNIQUE"])) > 0) return false;
    const dflt = fields.get("default") ?? "";
    return dflt === "" || Sql.isConstantDefault(dflt);
}

/** ADD COLUMN; `target` is the column or a constraint its definition declares. */
function missingColumn(target: ObjectId, id: ObjectId, want: SchemaObject,
        state: State): PlannedChange[] {
    const { ns } = state;
    const fields = fieldsOf(want.definition.canonical);
    const alter = "ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(id.parent!)
            + " ADD COLUMN " + want.attributes.get(Catalog.COLUMN_SQL)!;
    const dflt = fields.get("default") ?? "";
    const expected = state.desired.objects.get(target)!.definition;
    const hazard = topLevelWords(want.attributes.get(Catalog.COLUMN_SQL)!, new Set(["CHECK"])) > 0
            ? VALIDATES : LOCK;
    if (fields.get("notnull") !== "true") {
        return [change(target, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                [bind(alter, ns)], expected,
                "missing nullable column " + id.name, false, hazard)];
    }
    if (dflt !== "" && Sql.isConstantDefault(dflt) && !/^NULL$/i.test(dflt)) {
        return [change(target, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                [bind(alter, ns)], expected,
                "missing NOT NULL column " + id.name + " with a constant default",
                false, hazard)];
    }
    // SQLite accepts this on an empty table and refuses it on any other
    return [change(target, ChangeAction.CREATE, ChangeSafety.DESTRUCTIVE,
            [bind(alter, ns)], expected,
            "missing NOT NULL column " + id.name + " (fails on existing rows)",
            false, VALIDATES)];
}

function drifted(id: ObjectId, want: SchemaObject, state: State): PlannedChange[] {
    const { ns } = state;
    switch (id.kind) {
        case ObjectKind.INDEX:
        case ObjectKind.VIEW:
        case ObjectKind.TRIGGER:
            return recreate(id, want, ns, "drifted " + id);
        case ObjectKind.COLUMN: {
            const set = fieldsOf(want.definition.canonical).get("notnull") === "true";
            return [change(id, ChangeAction.ALTER,
                    set ? ChangeSafety.DESTRUCTIVE : ChangeSafety.REBUILD,
                    [bind("ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(id.parent!)
                            + " ALTER COLUMN " + Sql.quoteIdentifier(id.name)
                            + (set ? " SET" : " DROP") + " NOT NULL", ns)],
                    want.definition,
                    "drifted " + id + (set ? " (SET NOT NULL validates existing rows)" : ""),
                    false, set ? VALIDATES : LOCK)];
        }
        case ObjectKind.CHECK:
            return [
                new PlannedChange(0, id, ChangeAction.DROP, ChangeSafety.REBUILD,
                        [bind(dropConstraint(id), ns)], undefined,
                        "drifted " + id, false, LOCK),
                new PlannedChange(0, id, ChangeAction.CREATE, ChangeSafety.REBUILD,
                        [bind(addConstraint(id, want), ns)], want.definition,
                        "drifted " + id, false, VALIDATES)];
        default:
            return [manual(id, "drifted " + id + " requires a manual change")];
    }
}

/** `now` is the id once the rename hints have run. */
function unexpected(id: ObjectId, now: ObjectId, have: SchemaObject,
        state: State): PlannedChange[] {
    if (now.parent !== undefined && state.approved.has(new ObjectId(ObjectKind.TABLE, now.parent))) {
        return []; // goes with its table
    }
    const safety = DESTRUCTIVE_PRUNE.has(id.kind)
            ? ChangeSafety.DESTRUCTIVE : ChangeSafety.REBUILD;
    const sql = id.kind === ObjectKind.COLUMN
            ? "ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(now.parent!)
                    + " DROP COLUMN " + Sql.quoteIdentifier(now.name)
            : id.kind === ObjectKind.CHECK ? dropConstraint(now)
            : have.attributes.get(Catalog.DROP_SQL);
    if (sql === undefined) {
        throw new PlanningException("unexpected " + id + " has no drop statement");
    }
    // a virtual column has no stored values to remove
    const rewrites = id.kind === ObjectKind.COLUMN
            && !(have.attributes.get(Catalog.GENERATED) ?? "").startsWith("virtual:");
    return [new PlannedChange(0, id, ChangeAction.DROP, safety,
            [bind(sql, state.ns)], undefined, "unexpected " + id, false,
            rewrites ? REWRITES : LOCK)];
}

function recreate(id: ObjectId, want: SchemaObject, ns: string,
        reason: string): PlannedChange[] {
    return [
        new PlannedChange(0, id, ChangeAction.DROP, ChangeSafety.REBUILD,
                [bindObj(want, Catalog.DROP_SQL, ns)], undefined, reason, false, LOCK),
        new PlannedChange(0, id, ChangeAction.CREATE, ChangeSafety.REBUILD,
                [bindObj(want, Catalog.CREATE_SQL, ns)], want.definition, reason, false, LOCK)];
}

/** SQLite's documented safe ordering: create replacement, copy, drop old, rename replacement. */
function rebuildStatements(table: string, state: State): string[] {
    const { desired, actual, ns } = state;
    const desiredTable = desired.objects.get(new ObjectId(ObjectKind.TABLE, table))!;
    enforceUnexpectedDependents(table, state);

    const temp = "__rcl_new_" + table;
    const desiredSql = desiredTable.attributes.get(Catalog.TABLE_SQL)!;
    const ts = Sql.tokens(desiredSql);
    const objectIndex = ts[1]?.upper === "TABLE" ? 1 : 2;
    const nameToken = Sql.objectNameToken(ts, objectIndex);
    if (nameToken === undefined) {
        throw new PlanningException("table " + table + " has an unparseable CREATE TABLE");
    }
    const createNew = Sql.replaceToken(desiredSql, nameToken,
            TOKEN + "." + Sql.quoteIdentifier(temp));
    const q = Sql.quoteIdentifier;
    const statements = ["PRAGMA defer_foreign_keys = ON", createNew];
    const common = commonColumns(table, state).map(q);
    const rowId = rowIdCopy(table, state);
    const [into, from] = Array.isArray(rowId) ? [[rowId[0], ...common], [rowId[1], ...common]]
            : common.length > 0 ? [common, common]
            // nothing to copy: each row is kept as a row of defaults
            : defaultRow(table, desired);
    if (into.length > 0) {
        // OR ABORT: a conflict clause of the new table must not discard rows
        statements.push("INSERT OR ABORT INTO " + TOKEN + "." + q(temp)
                + " (" + into.join(", ") + ") SELECT " + from.join(", ")
                + " FROM " + TOKEN + "." + q(table));
    }
    if (isAutoincrement(table, desired) && isAutoincrement(table, actual)) {
        // the copy only knows the surviving rows; keep the old high-water mark
        // so that ids of deleted rows are never handed out again
        const sequence = TOKEN + ".sqlite_sequence";
        statements.push("DELETE FROM " + sequence + " WHERE name = " + Sql.stringLiteral(temp),
                "INSERT INTO " + sequence + " (name, seq) SELECT " + Sql.stringLiteral(temp)
                        + ", seq FROM " + sequence + " WHERE name = " + Sql.stringLiteral(table));
    }
    // otherwise RENAME rejects every view and trigger whose tables are in flux
    statements.push("DROP TABLE " + TOKEN + "." + q(table),
            "PRAGMA legacy_alter_table = ON",
            "ALTER TABLE " + TOKEN + "." + q(temp) + " RENAME TO " + q(table),
            "PRAGMA legacy_alter_table = OFF");
    for (const dependent of ownIndexesAndTriggers(table, desired)) {
        statements.push(dependent.attributes.get(Catalog.CREATE_SQL)!);
    }
    return statements.map(s => bind(s, ns));
}

/** One insertable column and its default, for a copy without common columns. */
function defaultRow(table: string, desired: SchemaSnapshot): [string[], string[]] {
    const [column] = [...desired.objects.values()]
            .filter(o => o.id.kind === ObjectKind.COLUMN && o.id.parent === table
                    && o.attributes.get(Catalog.GENERATED) === "")
            .sort((a, b) => ObjectIds.ORDER(a.id, b.id));
    return column === undefined ? [[], []] : [[Sql.quoteIdentifier(column.id.name)],
        ["(" + (column.attributes.get(Catalog.COLUMN_DEFAULT) ?? "NULL") + ")"]];
}

function isAutoincrement(table: string, snapshot: SchemaSnapshot): boolean {
    for (const o of snapshot.objects.values()) {
        if (o.id.kind === ObjectKind.COLUMN && o.id.parent === table
                && o.attributes.get(Catalog.AUTOINCREMENT) === "true") {
            return true;
        }
    }
    return false;
}

/** The columns a copy fills: in both states, and stored rather than generated in the new one. */
function commonColumns(table: string, { desired, actual }: State): string[] {
    const have = new Set<string>();
    for (const o of actual.objects.values()) {
        if (o.id.kind === ObjectKind.COLUMN && o.id.parent === table) {
            have.add(o.id.name.toUpperCase());
        }
    }
    const out: string[] = [];
    for (const o of desired.objects.values()) {
        if (o.id.kind === ObjectKind.COLUMN && o.id.parent === table
                && o.attributes.get(Catalog.GENERATED) === ""
                && have.has(o.id.name.toUpperCase())) {
            out.push(o.id.name);
        }
    }
    return out.sort();
}

/**
 * Every object SQLite removes or can invalidate with the old table. Indexes,
 * triggers and constraints disappear with DROP TABLE; lexically dependent
 * views survive physically but their stored shape may no longer be valid.
 */
function actualRebuildDependents(table: string, actual: SchemaSnapshot): ObjectId[] {
    const out = new ObjectSet();
    for (const object of actual.objects.values()) {
        if (object.id.parent === table
                && (object.id.kind === ObjectKind.INDEX
                        || object.id.kind === ObjectKind.TRIGGER
                        || TABLE_CONSTRAINTS.has(object.id.kind))) {
            out.add(object.id);
        }
    }
    for (const object of actual.objects.values()) {
        if (object.id.kind === ObjectKind.VIEW
                && viewDependsOnTable(object.id, table, actual)) {
            out.add(object.id);
        }
    }
    return [...out].sort(ObjectIds.ORDER);
}

function enforceUnexpectedDependents(table: string, state: State): void {
    const tableId = new ObjectId(ObjectKind.TABLE, table);
    for (const dependent of actualRebuildDependents(table, state.actual)) {
        if (state.desired.objects.has(dependent) || state.approved.has(dependent)) {
            continue;
        }
        throw new PlanningException("unexpected dependent " + dependent
                + " depends on " + tableId + " but is not part of the desired state");
    }
}

/** What DROP TABLE removes besides the table; views are only text and stay. */
function ownIndexesAndTriggers(table: string, snapshot: SchemaSnapshot): SchemaObject[] {
    return [...snapshot.objects.values()]
            .filter(o => o.id.parent === table
                    && (o.id.kind === ObjectKind.INDEX || o.id.kind === ObjectKind.TRIGGER))
            .sort((a, b) => ObjectIds.ORDER(a.id, b.id));
}

function viewDependsOnTable(view: ObjectId, table: string,
        snapshot: SchemaSnapshot, memo: Map<string, boolean> = new Map(),
        seen: Set<string> = new Set()): boolean {
    const tableId = new ObjectId(ObjectKind.TABLE, table);
    const keyOf = view.toKey();
    const memoized = memo.get(keyOf);
    if (memoized !== undefined) return memoized;
    if (seen.has(keyOf)) return false;
    seen.add(keyOf);
    const object = snapshot.objects.get(view);
    let result = false;
    if (object !== undefined) {
        result = object.dependsOn.has(tableId)
                || [...object.dependsOn].some(dep => dep.kind === ObjectKind.VIEW
                        && snapshot.objects.has(dep)
                        && viewDependsOnTable(dep, table, snapshot, memo, seen));
    }
    seen.delete(keyOf);
    memo.set(keyOf, result);
    return result;
}

export function isRebuild(change: PlannedChange): boolean {
    return change.statements.some(s => /^\s*PRAGMA\s+defer_foreign_keys\s*=\s*ON\b/i.test(s));
}

/** A rebuild applies everything that differs in its table, so the table is what gets approved. */
export function approvalTarget(change: PlannedChange): ObjectId {
    return isRebuild(change) && change.target.parent !== undefined
            ? new ObjectId(ObjectKind.TABLE, rebuiltTable(change) ?? change.target.parent)
            : change.target;
}

/** Everything inside the table, and its indexes and triggers, in either state. */
export function coveredByRebuild(change: PlannedChange, desired: SchemaSnapshot,
        actual: SchemaSnapshot): Iterable<ObjectId> {
    const out = new ObjectSet();
    if (isRebuild(change)) {
        const table = change.target.kind === ObjectKind.TABLE ? change.target.name
                : [...desired.objects.keys()].some(id => id.kind === ObjectKind.TABLE
                        && id.name === change.target.parent) ? change.target.parent
                : rebuiltTable(change);
        for (const snapshot of [desired, actual]) {
            for (const { id } of snapshot.objects.values()) {
                if (id.parent === table && (id.kind === ObjectKind.COLUMN
                        || id.kind === ObjectKind.INDEX || id.kind === ObjectKind.TRIGGER
                        || TABLE_CONSTRAINTS.has(id.kind))) {
                    out.add(id);
                }
            }
        }
    } else if (change.action === ChangeAction.CREATE && change.target.parent !== undefined
            && change.statements.some(s => / ADD COLUMN /.test(s))) {
        // ADD COLUMN creates the constraints of the column's own definition
        const column = change.target.kind === ObjectKind.COLUMN ? change.target.name
                : desired.objects.get(change.target)?.attributes.get(Catalog.INLINE_COLUMN);
        for (const o of desired.objects.values()) {
            if (o.id.parent === change.target.parent && TABLE_CONSTRAINTS.has(o.id.kind)
                    && o.attributes.get(Catalog.INLINE_COLUMN) === column) {
                out.add(o.id);
            }
        }
    }
    return [...out].sort(ObjectIds.ORDER);
}

/** The table a rebuild ends in; the change may name a child under its parent's old name. */
function rebuiltTable(change: PlannedChange): string | undefined {
    for (const sql of change.statements) {
        const ts = Sql.tokens(sql);
        const to = ts.findIndex(t => t.upper === "RENAME");
        if (ts[0]?.upper === "ALTER" && to > 0 && ts[to + 2] !== undefined) {
            return Sql.unquoteIdentifier(ts[to + 2]!.text);
        }
    }
    return undefined;
}

function addConstraint(id: ObjectId, want: SchemaObject): string {
    return "ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(id.parent!)
            + " ADD CONSTRAINT " + Sql.quoteIdentifier(id.name) + " "
            + want.attributes.get(Catalog.CONSTRAINT_SQL);
}

function dropConstraint(id: ObjectId): string {
    return "ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(id.parent!)
            + " DROP CONSTRAINT " + Sql.quoteIdentifier(id.name);
}

function change(id: ObjectId, action: ChangeAction, safety: ChangeSafety,
        statements: string[], expected: Definition | undefined, reason: string,
        nonTransactional = false, hazard: ChangeHazard = ChangeHazard.NONE): PlannedChange {
    return new PlannedChange(0, id, action, safety, statements, expected,
            reason, nonTransactional, hazard);
}

function manual(id: ObjectId, reason: string): PlannedChange {
    return new PlannedChange(0, id, ChangeAction.ALTER, ChangeSafety.DESTRUCTIVE,
            [], undefined, reason);
}

function fieldsOf(canonical: string): Map<string, string> {
    const out = new Map<string, string>();
    for (const part of canonical.split(";")) {
        const eq = part.indexOf("=");
        if (eq > 0) out.set(part.substring(0, eq), part.substring(eq + 1));
    }
    return out;
}

function bindObj(object: SchemaObject, key: string, ns: string): string {
    return bind(object.attributes.get(key)!, ns);
}

function bind(sql: string, ns: string): string {
    return sql.replaceAll(TOKEN, Sql.quoteIdentifier(ns));
}

export function renderRename(from: ObjectId, to: ObjectId, actual: SchemaSnapshot,
        desired: SchemaSnapshot, targetNamespace: string): PlannedChange[] {
    let sql: string | undefined;
    if (from.kind === ObjectKind.TABLE) {
        sql = "ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(from.name)
                + " RENAME TO " + Sql.quoteIdentifier(to.name);
    } else if (from.kind === ObjectKind.COLUMN) {
        if (rowidAlias(from.name) || rowidAlias(to.name)) {
            const have = actual.objects.get(from)!;
            return [new PlannedChange(0, to, ChangeAction.ALTER, ChangeSafety.DESTRUCTIVE,
                    [], have.definition,
                    "renamed " + from + " to " + to + " requires a manual table rebuild:"
                    + " SQLite 3.54 prohibits RENAME COLUMN for rowid aliases")];
        }
        sql = "ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(to.parent!) // a renamed table goes first
                + " RENAME COLUMN " + Sql.quoteIdentifier(from.name)
                // SQLite spells the name this way wherever the column is used
                + " TO " + (isBare(to, desired) ? to.name : Sql.quoteIdentifier(to.name));
    }
    if (sql === undefined) {
        throw new PlanningException("rename of " + from + " is not supported by SQLite");
    }
    const have = actual.objects.get(from)!;
    return [new PlannedChange(0, to, ChangeAction.ALTER, ChangeSafety.REBUILD,
            [bind(sql, targetNamespace)], have.definition,
            "renamed " + from + " to " + to, false, LOCK)];
}

export function coveredChildren(created: Difference,
        desired: SchemaSnapshot): Iterable<ObjectId> {
    if (created.id.kind !== ObjectKind.TABLE) return [];
    const out: ObjectId[] = [];
    for (const o of desired.objects.values()) {
        if (o.id.parent === created.id.name
                && (o.id.kind === ObjectKind.COLUMN
                        || o.id.kind === ObjectKind.PRIMARY_KEY
                        || o.id.kind === ObjectKind.UNIQUE
                        || o.id.kind === ObjectKind.FOREIGN_KEY
                        || o.id.kind === ObjectKind.CHECK)) {
            out.push(o.id);
        }
    }
    return out;
}

export function nameScopes(id: ObjectId): Iterable<string> {
    const lower = (s: string) => s.replace(/[A-Z]/g, c => c.toLowerCase());
    switch (id.kind) {
        case ObjectKind.TABLE:
        case ObjectKind.VIEW:
        case ObjectKind.INDEX:
            return ["relation:" + lower(id.name)];
        case ObjectKind.OTHER: {
            const colon = id.name.indexOf(":");
            return ["relation:" + lower(colon < 0 ? id.name : id.name.substring(colon + 1))];
        }
        case ObjectKind.TRIGGER:
            return ["trigger:" + lower(id.name)];
        case ObjectKind.PRIMARY_KEY:
        case ObjectKind.UNIQUE:
        case ObjectKind.FOREIGN_KEY:
        case ObjectKind.CHECK:
            return ["constraint:" + (id.parent ?? "") + "." + id.name];
        default:
            return [];
    }
}
