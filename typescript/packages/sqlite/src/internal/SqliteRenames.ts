import { Definition, ObjectId, ObjectKind, ObjectMap, renamedSnapshot, SchemaObject,
    SchemaSnapshot } from "@epicquest-studios/schema-reconciler-core";
import type { RenameHint } from "@epicquest-studios/schema-reconciler-core";
import * as Catalog from "./SqliteCatalog.ts";
import * as Sql from "./SqliteSql.ts";

interface Renamed {
    readonly to: string;
    /** Whether RENAME COLUMN names it without quotes, which keeps a use without quotes as it is. */
    readonly bare: boolean;
}

/** A table's renamed columns by their old names in upper case. */
type Columns = ReadonlyMap<string, Renamed>;

/** Whether the script writes the column's name without quotes. */
export function isBare(column: ObjectId, desired: SchemaSnapshot): boolean {
    const fragment = desired.objects.get(column)?.attributes.get(Catalog.COLUMN_SQL) ?? "";
    return Sql.tokens(fragment)[0]?.kind === "word";
}

/**
 * The actual snapshot as the renames leave it. A table rename edits the
 * foreign keys and indexes of the table, RENAME COLUMN edits the definitions
 * that use the column, and the name of a constraint without one
 * follows its columns: `newIds` has those.
 */
export function afterRenames(actual: SchemaSnapshot, desired: SchemaSnapshot,
        renames: readonly RenameHint[]): { snapshot: SchemaSnapshot; newIds: ObjectMap<ObjectId> } {
    const snapshot = renamedSnapshot(actual, renames);
    const newIds = new ObjectMap<ObjectId>();
    const byTable = new Map<string, Map<string, Renamed>>();
    for (const { from, to } of renames) {
        if (to.kind === ObjectKind.COLUMN) {
            const table = Sql.upperAscii(to.parent!);
            byTable.set(table, (byTable.get(table) ?? new Map<string, Renamed>())
                    .set(Sql.upperAscii(from.name), { to: to.name, bare: isBare(to, desired) }));
        }
    }
    if (renames.length === 0) {
        return { snapshot, newIds };
    }
    const tableOf = (table: string): string => renames.find(({ from }) => from.kind === ObjectKind.TABLE
            && Sql.upperAscii(from.name) === Sql.upperAscii(table))?.to.name ?? table;
    const columnsOf = (table: string): Columns => byTable.get(Sql.upperAscii(table)) ?? new Map();
    const objects: [ObjectId, SchemaObject][] = [];
    for (const object of snapshot.objects.values()) {
        const { id, definition } = object;
        const same = desired.objects.get(id)?.definition.equals(definition) === true;
        const renamed = same || id.parent === undefined ? undefined
                : renamedObject(object, columnsOf, tableOf);
        if (renamed === undefined) {
            objects.push([id, object]);
            continue;
        }
        if (!renamed.id.equals(id)) {
            newIds.set(id, renamed.id);
        }
        objects.push([renamed.id, new SchemaObject(renamed.id, new Definition(renamed.canonical),
                object.dependsOn, object.attributes)]);
    }
    return { snapshot: SchemaSnapshot.of(objects), newIds };
}

function renamedObject({ id, definition: { canonical }, attributes }: SchemaObject,
        columnsOf: (table: string) => Columns,
        tableOf: (table: string) => string): { id: ObjectId; canonical: string } | undefined {
    const own = columnsOf(id.parent!);
    switch (id.kind) {
        case ObjectKind.COLUMN: {
            const at = canonical.indexOf(":", canonical.indexOf(";generated=")) + 1;
            const end = canonical.lastIndexOf(";autoincrement=");
            return attributes.get(Catalog.GENERATED) === "" ? undefined
                    : { id, canonical: canonical.substring(0, at)
                            + withColumns(canonical.substring(at, end), own) + canonical.substring(end) };
        }
        case ObjectKind.INDEX: {
            const at = canonical.lastIndexOf(";pragma=");
            const open = Sql.tokens(canonical).find(t => t.text === "(")!.start;
            let pragma = canonical.substring(at);
            for (const [from, { to }] of own) {
                pragma = pragma.replace(/"name":("(?:[^"\\]|\\.)*"),"desc"/g, (key, name: string) =>
                        Sql.upperAscii(JSON.parse(name) as string) === from
                                ? '"name":' + JSON.stringify(to) + ',"desc"' : key);
            }
            return { id, canonical: Sql.withTableAfter("ON", canonical.substring(0, open), () => id.parent!)
                    + withColumns(canonical.substring(open, at), own) + pragma };
        }
        case ObjectKind.PRIMARY_KEY:
        case ObjectKind.UNIQUE:
        case ObjectKind.CHECK:
        case ObjectKind.FOREIGN_KEY: {
            const at = canonical.indexOf("columns=") + "columns=".length;
            const end = canonical.indexOf(";sql=", at);
            const sql = canonical.substring(end);
            const clause = attributes.get(Catalog.CONSTRAINT_SQL) ?? "";
            const named = attributes.get(Catalog.CONSTRAINT_NAMED) !== "false";
            const inline = attributes.get(Catalog.INLINE_COLUMN);
            const columnsIn = (text: string, column: string | undefined) => Catalog.constraintColumns(
                    Sql.tokens((named ? "CONSTRAINT c " : "") + text), id.kind, column);
            const before = columnsIn(clause, inline);
            const after = columnsIn(withColumns(clause, own, s => s), inline === undefined ? undefined
                    : own.get(Sql.upperAscii(inline))?.to ?? inline);
            const suffix = "_" + before.join("_");
            const name = !named && id.name.endsWith(suffix)
                    ? id.name.slice(0, -suffix.length) + "_" + after.join("_") : id.name;
            const reference = Sql.tokens(sql).find(t => t.upper === "REFERENCES");
            const table = Catalog.referencedTable(Sql.tokens(clause));
            const split = reference?.start ?? sql.length;
            return { id: new ObjectId(id.kind, name, id.parent),
                canonical: withReferences(canonical.substring(0, at), own, columnsOf, tableOf)
                        + after.map(Sql.quoteIdentifier).join(",") + withColumns(sql.substring(0, split), own)
                        + (table === undefined ? withColumns(sql.substring(split), own) : Sql.withTableAfter("REFERENCES",
                                withColumns(sql.substring(split), columnsOf(tableOf(table))), tableOf)) };
        }
        default:
            return undefined;
    }
}

/** The "pragma=table:from:to:..." groups of a foreign key. */
function withReferences(prefix: string, own: Columns,
        columnsOf: (table: string) => Columns, tableOf: (table: string) => string): string {
    const match = /^pragma=(.*);columns=$/s.exec(prefix);
    if (match === null) {
        return prefix;
    }
    return "pragma=" + match[1]!.split(",").map(group => {
        const parts = group.split(":");
        if (parts.length === 6) {
            parts[1] = own.get(Sql.upperAscii(parts[1]!))?.to ?? parts[1]!;
            parts[0] = tableOf(parts[0]!);
            parts[2] = columnsOf(parts[0]).get(Sql.upperAscii(parts[2]!))?.to ?? parts[2]!;
        }
        return parts.join(":");
    }).join(",") + ";columns=";
}

/** SQL, canonical by default, with its columns renamed the way RENAME COLUMN does it. */
function withColumns(sql: string, columns: Columns,
        canonical: (name: string) => string = Sql.upperAscii): string {
    const ts = Sql.tokens(sql);
    let out = "";
    let last = 0;
    ts.forEach((t, i) => {
        const column = t.kind === "word" || t.kind === "quoted"
                ? columns.get(Sql.upperAscii(Sql.unquoteIdentifier(t.text))) : undefined;
        const before = ts[i - 1]?.upper;
        if (column === undefined || ts[i + 1]?.text === "(" // a function
                || before === "COLLATE" || t.upper === "KEY" && (before === "PRIMARY" || before === "FOREIGN")) {
            return;
        }
        out += sql.substring(last, t.start) + canonical(column.bare && t.kind === "word"
                ? column.to : Sql.quoteIdentifier(column.to));
        last = t.end;
    });
    return out + sql.substring(last);
}
