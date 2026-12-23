import { ConfigurationException } from "@epicquest-studios/schema-reconciler-core";
import type { ObjectId, SqlConnection } from "@epicquest-studios/schema-reconciler-core";
import { executeWhenFree, isBusy } from "./SqliteBusy.ts";
import { quoteIdentifier } from "./SqliteIdentifiers.ts";
import * as Sql from "./SqliteSql.ts";

/** The copy that {@code prove()} runs a plan on (spec 5.9, D.7). */

interface Entry {
    readonly type: string;
    readonly name: string;
}

export async function create(connection: SqlConnection, namespace: string,
        target: SqlConnection): Promise<void> {
    const file = await fileOf(connection, namespace);
    if (file !== undefined && file !== "" && file === await fileOf(target, namespace)) {
        throw new ConfigurationException("the scratchDataSource points to the same database as the"
                + " target; prove() needs a separate one");
    }
    // two proofs in one file: the second waits here and then finds the first one's tables
    try {
        await executeWhenFree(connection, "BEGIN IMMEDIATE", 1000);
    } catch (e) {
        if (!isBusy(e)) throw e;
        throw new ConfigurationException("the scratch database is in use by another connection", e);
    }
    if (file === undefined) {
        await connection.execute("ATTACH DATABASE ':memory:' AS " + quoteIdentifier(namespace));
        return;
    }
    const content = await entries(connection, namespace);
    if (content.length > 0) {
        throw new ConfigurationException("the scratch database already holds " + content.length
                + (content.length === 1 ? " object (" : " objects (")
                + content.slice(0, 3).map(({ type, name }) => type + " " + name).join(", ")
                + (content.length > 3 ? ", ..." : "") + "); prove() needs an empty one");
    }
}

/** Empties the namespace: the database itself belongs to the caller. */
export async function drop(connection: SqlConnection, namespace: string): Promise<void> {
    await connection.execute("PRAGMA foreign_keys = OFF");
    // a virtual table takes its internal tables along, and a table its triggers
    for (const kind of ["view", "trigger", "virtual", "table"]) {
        for (const { type, name } of await entries(connection, namespace)) {
            if (type === kind) {
                await connection.execute("DROP " + (kind === "virtual" ? "TABLE" : kind.toUpperCase())
                        + " " + quoteIdentifier(namespace) + "." + quoteIdentifier(name));
            }
        }
    }
}

export async function readRows(connection: SqlConnection, namespace: string,
        table: ObjectId): Promise<ReadonlyMap<string, string | null>[]> {
    const ns = quoteIdentifier(namespace);
    const columns = (await connection.query<{ name: string, hidden: number }>(
            "PRAGMA " + ns + ".table_xinfo(" + Sql.stringLiteral(table.name) + ")"))
            .filter(({ hidden }) => Number(hidden) === 0).map(({ name }) => name);
    const rows = await connection.query<Record<string, string | null>>("SELECT "
            + columns.map((name, i) => {
                const column = quoteIdentifier(name);
                return "CASE typeof(" + column + ") WHEN 'blob' THEN 'x''' || hex(" + column
                        + ") || '''' ELSE CAST(" + column + " AS TEXT) END AS c" + i;
            }).join(", ") + " FROM " + ns + "." + quoteIdentifier(table.name));
    return rows.map(row => new Map(columns.map((name, i) => [name, row["c" + i] ?? null])));
}

/** The file of an attached database: empty when it is in memory, absent when nothing is attached. */
async function fileOf(connection: SqlConnection, namespace: string): Promise<string | undefined> {
    const rows = await connection.query<{ name: string, file: string | null }>("PRAGMA database_list");
    const found = rows.find(({ name }) => name.toLowerCase() === namespace.toLowerCase());
    return found === undefined ? undefined : found.file ?? "";
}

async function entries(connection: SqlConnection, namespace: string): Promise<Entry[]> {
    return connection.query<Entry>("SELECT CASE WHEN sql LIKE 'CREATE VIRTUAL%' THEN 'virtual'"
            + " ELSE type END AS type, name FROM " + quoteIdentifier(namespace) + ".sqlite_schema"
            + " WHERE substr(name, 1, 7) <> 'sqlite_' ORDER BY rowid");
}
