import { ConfigurationException } from "@epicquest-studios/schema-reconciler-core";
import type { ObjectId, SqlConnection } from "@epicquest-studios/schema-reconciler-core";
import * as PgIdentifiers from "./PgIdentifiers.ts";

/** The copy that {@code prove()} runs a plan on (spec 5.9, A.8). */

/** Two connections with the same answer are connected to the same database. */
const IDENTITY = "SELECT extract(epoch FROM pg_postmaster_start_time())::text || '/' || oid AS id,"
        + " datname AS name FROM pg_database WHERE datname = current_database()";

/** What a namespace holds, without what belongs to an extension or to another object. */
const CONTENT = "SELECT pg_describe_object(d.classid, d.objid, 0) AS name"
        + " FROM pg_depend d"
        + " WHERE d.refclassid = 'pg_namespace'::regclass AND d.refobjid = $1::oid"
        + " AND d.deptype = 'n'"
        + " AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = d.classid"
        + " AND e.objid = d.objid AND e.deptype = 'e')"
        + " ORDER BY d.classid <> 'pg_extension'::regclass, 1";

const COLUMNS = "WITH RECURSIVE types AS ("
        + " SELECT a.attname, a.attnum, a.atttypid AS type FROM pg_attribute a"
        + " JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace"
        + " WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0"
        + " AND NOT a.attisdropped AND a.attgenerated = ''"
        + " UNION ALL SELECT s.attname, s.attnum, t.typbasetype FROM types s"
        + " JOIN pg_type t ON t.oid = s.type WHERE t.typtype = 'd')"
        + " SELECT attname AS name, bool_or(type = 'numeric'::regtype) AS is_numeric"
        + " FROM types GROUP BY attname, attnum ORDER BY attnum";

export async function create(connection: SqlConnection, namespace: string,
        target: SqlConnection): Promise<void> {
    const [here] = await connection.query<{ id: string, name: string }>(IDENTITY);
    const [there] = await target.query<{ id: string }>(IDENTITY);
    if (here!.id === there!.id) {
        throw new ConfigurationException("the scratchDataSource points to the same database as the"
                + " target; prove() needs a separate one");
    }
    const database = "scratch database '" + here!.name + "' already has ";
    const quoted = PgIdentifiers.quote(namespace);
    const [existing] = await connection.query<{ oid: unknown }>(
            "SELECT oid::text AS oid FROM pg_namespace WHERE nspname = $1", [namespace]);
    if (existing !== undefined) {
        const content = await connection.query<{ name: string }>(CONTENT, [existing.oid]);
        if (content.length === 0) {
            throw new ConfigurationException(database + "an empty schema " + quoted
                    + (namespace === "public" ? ", which PostgreSQL creates in every new database" : "")
                    + ". prove() creates the schema itself; remove it there once with DROP SCHEMA "
                    + quoted + ";");
        }
        throw new ConfigurationException(database + "a schema " + quoted + " with "
                + content.length + (content.length === 1 ? " object (" : " objects (")
                + content.slice(0, 3).map(({ name }) => name).join(", ")
                + (content.length > 3 ? ", ..." : "")
                + "); prove() only works in a schema it created itself");
    }
    try {
        await connection.execute("CREATE SCHEMA " + quoted);
    } catch (e) {
        const { code } = e as { code?: unknown };
        if (code === "42P06" || code === "23505") {
            throw new ConfigurationException("another proof is using the schema " + quoted
                    + " of scratch database '" + here!.name + "'", e);
        }
        throw e;
    }
    // a script cannot declare it, so the dump leaves it out; every public schema has one
    const [comment] = await target.query<{ text: string | null }>("SELECT obj_description(oid, 'pg_namespace')"
            + " AS text FROM pg_namespace WHERE nspname = $1", [namespace]);
    if (comment?.text != null) {
        const [statement] = await connection.query<{ sql: string }>(
                "SELECT format('COMMENT ON SCHEMA %I IS %L', $1::text, $2::text) AS sql",
                [namespace, comment.text]);
        await connection.execute(statement!.sql);
    }
}

export async function drop(connection: SqlConnection, namespace: string): Promise<void> {
    await connection.execute("DROP SCHEMA " + PgIdentifiers.quote(namespace) + " CASCADE");
}

export async function readRows(connection: SqlConnection, namespace: string,
        table: ObjectId): Promise<ReadonlyMap<string, string | null>[]> {
    const columns = await connection.query<{ name: string, is_numeric: boolean }>(
            COLUMNS, [namespace, table.name]);
    // a policy must hide no row without saying so
    await connection.execute("SET LOCAL row_security = off");
    const rows = await connection.query<{ v: (string | null)[] }>("SELECT ARRAY["
            + columns.map(({ name, is_numeric }) => is_numeric
                    ? "trim_scale(" + PgIdentifiers.quote(name) + ")::text"
                    : PgIdentifiers.quote(name) + "::text").join(", ")
            + "]::text[] AS v FROM "
            + PgIdentifiers.quote(namespace) + "." + PgIdentifiers.quote(table.name));
    return rows.map(({ v }) => new Map(columns.map(({ name }, i) => [name, v[i] ?? null])));
}
