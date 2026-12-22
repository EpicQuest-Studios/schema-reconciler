import { DatabaseSync } from "node:sqlite";
import { ChangeAction, ChangeHazard, ChangeSafety, Definition, LockLevel,
        ObjectId, ObjectIds, ObjectKind, ObjectSet, PlannedChange, PlanningException,
        SchemaObject, SchemaSnapshot }
        from "@epicquest-studios/schema-reconciler-core";
import type { Difference, RenderOptions }
        from "@epicquest-studios/schema-reconciler-core";
import * as Catalog from "./SqliteCatalog.ts";
import * as Sql from "./SqliteSql.ts";

const TOKEN = "${namespace}";
const LOCK = new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE, true, false);
const REBUILD = new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE, true, false,
        ["run with PRAGMA foreign_keys = OFF set before BEGIN, or dropping the old table fires ON DELETE actions"]);
const VALIDATES = new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE, true, true);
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
const ALTER_354 = VERSION[0]! > 3 || (VERSION[0] === 3 && VERSION[1]! >= 54);
const ROWID_ALIASES = new Set(["ROWID", "_ROWID_", "OID"]);

function rowidAlias(name: string): boolean {
    return ALTER_354 && ROWID_ALIASES.has(name.replace(/[a-z]/g, c => c.toUpperCase()));
}

function namedConstraint(object: SchemaObject | undefined): boolean {
    return object?.attributes.get(Catalog.CONSTRAINT_NAMED) === "true";
}

export function render(difference: Difference, desired: SchemaSnapshot,
        actual: SchemaSnapshot, targetNamespace: string,
        options?: RenderOptions): PlannedChange[] {
    const id = difference.id;
    const object = (difference.type === "UNEXPECTED" ? actual : desired).objects.get(id);
    if (object === undefined) {
        throw new PlanningException("difference " + id + " is not renderable");
    }
    switch (difference.type) {
        case "MISSING": return missing(id, object, desired, actual, targetNamespace, options);
        case "DRIFTED": return drifted(id, object, difference, desired, actual, targetNamespace, options);
        case "UNEXPECTED": return unexpected(id, object, desired, actual, targetNamespace, options);
        default:
            throw new PlanningException("difference " + id + " of type "
                    + difference.type + " is not renderable");
    }
}

function missing(id: ObjectId, want: SchemaObject, desired: SchemaSnapshot,
        actual: SchemaSnapshot, ns: string, options?: RenderOptions): PlannedChange[] {
    switch (id.kind) {
        case ObjectKind.TABLE:
            return [change(id, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                    [bindObj(want, Catalog.CREATE_SQL, ns)], want.definition,
                    "missing " + id)];
        case ObjectKind.COLUMN:
            return missingColumn(id, want, desired, actual, ns, options);
        case ObjectKind.INDEX:
        case ObjectKind.VIEW:
        case ObjectKind.TRIGGER:
            return [change(id, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                    [bindObj(want, Catalog.CREATE_SQL, ns)], want.definition,
                    "missing " + id)];
        case ObjectKind.CHECK:
            if (ALTER_353 && namedConstraint(want)) {
                return [change(id, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                        [bind(addConstraint(id, want), ns)], want.definition,
                        "missing " + id, false, VALIDATES)];
            }
            return [rebuild(id, want, desired, actual, ns, "missing " + id, options)];
        case ObjectKind.PRIMARY_KEY:
        case ObjectKind.UNIQUE:
        case ObjectKind.FOREIGN_KEY:
            return [rebuild(id, want, desired, actual, ns, "missing " + id, options)];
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

function missingColumn(id: ObjectId, want: SchemaObject, desired: SchemaSnapshot,
        actual: SchemaSnapshot, ns: string, options?: RenderOptions): PlannedChange[] {
    const fields = fieldsOf(want.definition.canonical);
    const fragment = want.attributes.get(Catalog.COLUMN_SQL)!;
    const alter = "ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(id.parent!)
            + " ADD COLUMN " + fragment;
    const notnull = fields.get("notnull") === "true";
    const dflt = fields.get("default") ?? "";
    const direct = canAddColumnDirectly(id, want, fields);
    if (!direct) {
        if (notnull && dflt === "") {
            return [manual(id, "missing NOT NULL column " + id.name
                    + " requires a manual change")];
        }
        return [rebuild(id, want, desired, actual, ns, "missing " + id, options)];
    }
    if (!notnull) {
        return [change(id, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                [bind(alter, ns)], want.definition,
                "missing nullable column " + id.name, false, LOCK)];
    }
    if (dflt !== "" && Sql.isConstantDefault(dflt) && !/^NULL$/i.test(dflt)) {
        return [change(id, ChangeAction.CREATE, ChangeSafety.ADDITIVE,
                [bind(alter, ns)], want.definition,
                "missing NOT NULL column " + id.name + " with a constant default",
                false, VALIDATES)];
    }
    return [manual(id, "missing NOT NULL column " + id.name
            + " requires a manual change")];
}

function drifted(id: ObjectId, want: SchemaObject, difference: Difference,
        desired: SchemaSnapshot, actual: SchemaSnapshot, ns: string,
        options?: RenderOptions): PlannedChange[] {
    switch (id.kind) {
        case ObjectKind.INDEX:
        case ObjectKind.VIEW:
        case ObjectKind.TRIGGER:
            return recreate(id, want, ns, "drifted " + id);
        case ObjectKind.TABLE:
            return [rebuild(id, want, desired, actual, ns, "drifted " + id, options)];
        case ObjectKind.COLUMN:
            return driftedColumn(id, want, difference, desired, actual, ns, options);
        case ObjectKind.CHECK:
            if (ALTER_353 && namedConstraint(want) && namedConstraint(actual.objects.get(id))) {
                return [
                    new PlannedChange(0, id, ChangeAction.DROP, ChangeSafety.REBUILD,
                            [bind(dropConstraint(id), ns)], undefined,
                            "drifted " + id, false, LOCK),
                    new PlannedChange(0, id, ChangeAction.CREATE, ChangeSafety.REBUILD,
                            [bind(addConstraint(id, want), ns)], want.definition,
                            "drifted " + id, false, VALIDATES)];
            }
            return [rebuild(id, want, desired, actual, ns, "drifted " + id, options)];
        case ObjectKind.PRIMARY_KEY:
        case ObjectKind.UNIQUE:
        case ObjectKind.FOREIGN_KEY:
            return [rebuild(id, want, desired, actual, ns, "drifted " + id, options)];
        default:
            return [manual(id, "drifted " + id + " requires a manual change")];
    }
}

function driftedColumn(id: ObjectId, want: SchemaObject, difference: Difference,
        desired: SchemaSnapshot, actual: SchemaSnapshot, ns: string,
        options?: RenderOptions): PlannedChange[] {
    const wf = fieldsOf(want.definition.canonical);
    const af = fieldsOf(difference.actual?.canonical ?? "");
    const keys = new Set([...wf.keys(), ...af.keys()]);
    const changed = [...keys].filter(k => wf.get(k) !== af.get(k));
    const actualFragment = actual.objects.get(id)?.attributes.get(Catalog.COLUMN_SQL) ?? "";
    const redundantNotNull = topLevelNotNullConstraints(actualFragment) > 1;
    if (ALTER_353 && !redundantNotNull && changed.length > 0 && changed.every(k => k === "notnull")) {
        const table = TOKEN + "." + Sql.quoteIdentifier(id.parent!);
        const col = Sql.quoteIdentifier(id.name);
        const set = wf.get("notnull") === "true";
        return [change(id, ChangeAction.ALTER,
                set ? ChangeSafety.DESTRUCTIVE : ChangeSafety.REBUILD,
                [bind("ALTER TABLE " + table + " ALTER COLUMN " + col
                        + (set ? " SET" : " DROP") + " NOT NULL", ns)],
                want.definition,
                "drifted " + id + (set ? " (SET NOT NULL validates existing rows)" : ""),
                false, set ? VALIDATES : LOCK)];
    }
    return [rebuild(id, want, desired, actual, ns, "drifted " + id, options)];
}

function unexpected(id: ObjectId, have: SchemaObject, desired: SchemaSnapshot,
        actual: SchemaSnapshot, ns: string, options?: RenderOptions): PlannedChange[] {
    const parent = options?.renamedParents?.get(id.parent ?? "") ?? id.parent;
    const safety = DESTRUCTIVE_PRUNE.has(id.kind)
            ? ChangeSafety.DESTRUCTIVE : ChangeSafety.REBUILD;
    const reason = "unexpected " + id;
    if (id.kind === ObjectKind.COLUMN) {
        if (!rowidAlias(id.name)) {
            return [new PlannedChange(0, id, ChangeAction.DROP, safety,
                    [bind("ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(parent!)
                            + " DROP COLUMN " + Sql.quoteIdentifier(id.name), ns)],
                    undefined, reason, false, LOCK)];
        }
        const tableId = new ObjectId(ObjectKind.TABLE, parent!);
        if (desired.objects.has(tableId)) {
            return [new PlannedChange(0, id, ChangeAction.DROP, safety,
                    rebuildStatements(parent!, desired, actual, ns, options), undefined,
                    reason + " (SQLite 3.54 prohibits DROP COLUMN for rowid aliases)", false, REBUILD)];
        }
    }
    if (id.kind === ObjectKind.CHECK && ALTER_353 && namedConstraint(have)) {
        return [new PlannedChange(0, id, ChangeAction.DROP, safety,
                [bind(dropConstraint(new ObjectId(id.kind, id.name, parent)), ns)],
                undefined, reason, false, LOCK)];
    }
    if (id.kind === ObjectKind.PRIMARY_KEY || id.kind === ObjectKind.UNIQUE
            || id.kind === ObjectKind.FOREIGN_KEY || id.kind === ObjectKind.CHECK) {
        // Desired still contains the table without this constraint; the rebuild removes it.
        const tableId = new ObjectId(ObjectKind.TABLE, parent!);
        const tableWant = desired.objects.get(tableId);
        if (tableWant !== undefined) {
            const renamed = parent !== id.parent && id.parent !== undefined;
            const rebuildActual = renamed
                    ? snapshotWithRenamedTable(actual, id.parent!, parent!) : actual;
            const rebuildOptions = renamed
                    ? optionsForRenamedTable(options, id.parent!, parent!, id) : options;
            return [new PlannedChange(0, id, ChangeAction.DROP, ChangeSafety.DESTRUCTIVE,
                    rebuildStatements(parent!, desired, rebuildActual, ns, rebuildOptions), undefined,
                    reason, false, REBUILD)];
        }
    }
    const drop = have.attributes.get(Catalog.DROP_SQL);
    if (drop === undefined) {
        throw new PlanningException("unexpected " + id + " has no drop statement");
    }
    return [new PlannedChange(0, id, ChangeAction.DROP, safety,
            [bind(drop, ns)], undefined, reason, false, LOCK)];
}

function recreate(id: ObjectId, want: SchemaObject, ns: string,
        reason: string): PlannedChange[] {
    return [
        new PlannedChange(0, id, ChangeAction.DROP, ChangeSafety.REBUILD,
                [bindObj(want, Catalog.DROP_SQL, ns)], undefined, reason, false, LOCK),
        new PlannedChange(0, id, ChangeAction.CREATE, ChangeSafety.REBUILD,
                [bindObj(want, Catalog.CREATE_SQL, ns)], want.definition, reason, false, LOCK)];
}

function rebuild(id: ObjectId, want: SchemaObject, desired: SchemaSnapshot,
        actual: SchemaSnapshot, ns: string, reason: string,
        options?: RenderOptions): PlannedChange {
    const table = id.kind === ObjectKind.TABLE ? id.name : id.parent!;
    return change(id, ChangeAction.ALTER, ChangeSafety.DESTRUCTIVE,
            rebuildStatements(table, desired, actual, ns, options), want.definition,
            reason + " (atomic table rebuild)", false, REBUILD);
}

/** SQLite's documented safe ordering: create replacement, copy, drop old, rename replacement. */
function rebuildStatements(table: string, desired: SchemaSnapshot,
        actual: SchemaSnapshot, ns: string, options?: RenderOptions): string[] {
    const desiredTable = desired.objects.get(new ObjectId(ObjectKind.TABLE, table));
    const actualTable = actual.objects.get(new ObjectId(ObjectKind.TABLE, table));
    if (desiredTable === undefined || actualTable === undefined) {
        throw new PlanningException("table " + table + " cannot be rebuilt: "
                + "its desired or actual definition is missing");
    }
    enforceUnexpectedDependents(table, desired, actual, options);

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
    const common = commonColumns(table, desired, actual);
    const q = Sql.quoteIdentifier;
    const statements = [
        "PRAGMA defer_foreign_keys = ON",
        createNew];
    if (common.length > 0) {
        const cols = common.map(q).join(", ");
        statements.push("INSERT INTO " + TOKEN + "." + q(temp)
                + " (" + cols + ") SELECT " + cols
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
    const recreation = recreationDependents(table, desired);
    const views = recreation.filter(id => id.kind === ObjectKind.VIEW);
    for (const view of [...views].reverse()) {
        statements.push("DROP VIEW IF EXISTS " + TOKEN + "." + q(view.name));
    }
    statements.push("DROP TABLE " + TOKEN + "." + q(table));
    statements.push("ALTER TABLE " + TOKEN + "." + q(temp)
            + " RENAME TO " + q(table));

    for (const dependent of recreation) {
        const object = desired.objects.get(dependent)!;
        const create = object.attributes.get(Catalog.CREATE_SQL);
        if (create === undefined) {
            throw new PlanningException("dependent " + dependent
                    + " of table " + table + " has no create statement");
        }
        statements.push(create);
    }
    statements.push("PRAGMA " + TOKEN + ".foreign_key_check");
    return statements.map(s => bind(s, ns));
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

function commonColumns(table: string, desired: SchemaSnapshot,
        actual: SchemaSnapshot): string[] {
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
    return out;
}

const TABLE_CONSTRAINTS: ReadonlySet<ObjectKind> = new Set([
        ObjectKind.PRIMARY_KEY, ObjectKind.UNIQUE,
        ObjectKind.FOREIGN_KEY, ObjectKind.CHECK]);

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

function enforceUnexpectedDependents(table: string, desired: SchemaSnapshot,
        actual: SchemaSnapshot, options?: RenderOptions): void {
    const approved = new ObjectSet(options?.approvedDrops ?? []);
    const tableId = new ObjectId(ObjectKind.TABLE, table);
    for (const dependent of actualRebuildDependents(table, actual)) {
        if (desired.objects.has(dependent) || approved.has(dependent)) {
            continue;
        }
        throw new PlanningException("unexpected dependent " + dependent
                + " depends on " + tableId + " but is not part of the desired state");
    }
}

/** Desired indexes/triggers plus affected views, in create-after-prerequisite order. */
function recreationDependents(table: string, desired: SchemaSnapshot): ObjectId[] {
    const ids = new ObjectSet();
    for (const object of desired.objects.values()) {
        if (object.id.parent === table
                && (object.id.kind === ObjectKind.INDEX
                        || object.id.kind === ObjectKind.TRIGGER)) {
            ids.add(object.id);
        }
    }
    for (const object of desired.objects.values()) {
        if (object.id.kind === ObjectKind.VIEW
                && viewDependsOnTable(object.id, table, desired)) {
            ids.add(object.id);
        }
    }
    return dependencyOrder([...ids], desired);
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

/** Topological order over the selected objects, with ObjectId order as the tie-break. */
function dependencyOrder(ids: ObjectId[], snapshot: SchemaSnapshot): ObjectId[] {
    const members = new ObjectSet(ids);
    const emitted = new ObjectSet();
    const out: ObjectId[] = [];
    const remaining = [...ids].sort(ObjectIds.ORDER);
    while (remaining.length > 0) {
        const before = remaining.length;
        for (let i = 0; i < remaining.length; i++) {
            const id = remaining[i]!;
            const object = snapshot.objects.get(id)!;
            const blocked = [...object.dependsOn].some(dep => members.has(dep)
                    && !emitted.has(dep));
            if (!blocked) {
                out.push(id);
                emitted.add(id);
                remaining.splice(i, 1);
                break;
            }
        }
        if (remaining.length === before) {
            throw new PlanningException("dependency cycle involving dependents of a table rebuild");
        }
    }
    return out;
}

/** Desired table internals and dependents recreated by one atomic table rebuild. */
export function coveredByRebuild(change: PlannedChange, desired: SchemaSnapshot): Iterable<ObjectId> {
    if (change.action !== ChangeAction.ALTER
            || !change.statements.some(s => /^\s*PRAGMA\s+defer_foreign_keys\s*=\s*ON\b/i.test(s))) {
        return [];
    }
    const table = change.target.kind === ObjectKind.TABLE
            ? change.target.name : change.target.parent;
    if (table === undefined) return [];
    const out = new ObjectSet();
    for (const object of desired.objects.values()) {
        if (object.id.parent === table
                && (object.id.kind === ObjectKind.COLUMN
                        || TABLE_CONSTRAINTS.has(object.id.kind))) {
            out.add(object.id);
        }
    }
    for (const id of recreationDependents(table, desired)) {
        out.add(id);
    }
    return [...out].sort(ObjectIds.ORDER);
}


function renameObjectId(id: ObjectId, from: string, to: string): ObjectId {
    if (id.kind === ObjectKind.TABLE && id.name === from) {
        return new ObjectId(ObjectKind.TABLE, to);
    }
    if (id.parent === from) {
        return new ObjectId(id.kind, id.name, to);
    }
    return id;
}

function snapshotWithRenamedTable(actual: SchemaSnapshot,
        from: string, to: string): SchemaSnapshot {
    const objects: [ObjectId, SchemaObject][] = [];
    for (const object of actual.objects.values()) {
        const id = renameObjectId(object.id, from, to);
        const deps = [...object.dependsOn].map(dep => renameObjectId(dep, from, to));
        objects.push([id, new SchemaObject(id, object.definition, deps, object.attributes)]);
    }
    return SchemaSnapshot.of(objects);
}

function optionsForRenamedTable(options: RenderOptions | undefined,
        from: string, to: string, self: ObjectId): RenderOptions {
    const approved = new ObjectSet(options?.approvedDrops ?? []);
    const mapped = new ObjectSet();
    for (const id of approved) {
        mapped.add(renameObjectId(id, from, to));
    }
    mapped.add(renameObjectId(self, from, to));
    return { ...(options ?? {}), approvedDrops: [...mapped] };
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

export function renderRename(from: ObjectId, to: ObjectId,
        actual: SchemaSnapshot, targetNamespace: string): PlannedChange[] {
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
        sql = "ALTER TABLE " + TOKEN + "." + Sql.quoteIdentifier(from.parent!)
                + " RENAME COLUMN " + Sql.quoteIdentifier(from.name)
                + " TO " + Sql.quoteIdentifier(to.name);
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
