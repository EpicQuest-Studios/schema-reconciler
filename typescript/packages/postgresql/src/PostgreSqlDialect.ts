import { ConfigurationException } from "@epicquest-studios/schema-reconciler-core";
import { DesiredStateException } from "@epicquest-studios/schema-reconciler-core";
import { LockTimeoutException } from "@epicquest-studios/schema-reconciler-core";
import type { Difference, ObjectId, PlannedChange, RenderOptions } from "@epicquest-studios/schema-reconciler-core";
import { DifferenceType, ObjectKind } from "@epicquest-studios/schema-reconciler-core";
import type { SchemaObject, SchemaSnapshot } from "@epicquest-studios/schema-reconciler-core";
import type { DatabaseMetadata, Dialect } from "@epicquest-studios/schema-reconciler-core";
import { DialectCapabilities } from "@epicquest-studios/schema-reconciler-core";
import type { Duration, SqlConnection } from "@epicquest-studios/schema-reconciler-core";
import * as PgCatalog from "./internal/PgCatalog.ts";
import * as PgIdentifiers from "./internal/PgIdentifiers.ts";
import * as PgProof from "./internal/PgProof.ts";
import * as PgRender from "./internal/PgRender.ts";
import * as PgScriptCheck from "./internal/PgScriptCheck.ts";
import * as PgSql from "./internal/PgSql.ts";

/**
 * The PostgreSQL dialect of spec Appendix A — the reference implementation.
 * Supports PostgreSQL 14 and later.
 */

const SAVEPOINT = "rcl_scratch";
const LOCK_KEY_PREFIX = "studio.epicquest.schema.reconciler:";
/** The session-scoped namespace lock key per pinned connection, so scratch
 *  cleanup can release script locks without releasing the run's lock. */
const NAMESPACE_LOCKS = new WeakMap<SqlConnection, string>();
/** The search_path a session had before {@code bindDeferredNamespace}. */
const SESSION_PATHS = new WeakMap<SqlConnection, string>();
/** The statement_timeout a session had before {@code bindDeferredStatementTimeout}. */
const SESSION_TIMEOUTS = new WeakMap<SqlConnection, string>();

async function setSearchPath(connection: SqlConnection, path: string): Promise<void> {
    await connection.query("SELECT set_config('search_path', $1, false)", [path]);
}

async function setStatementTimeout(connection: SqlConnection, timeout: string): Promise<void> {
    await connection.query("SELECT set_config('statement_timeout', $1, false)", [timeout]);
}

const CREATE_EXTENSION = /^\s*CREATE\s+EXTENSION\s+(?:IF\s+NOT\s+EXISTS\s+)?("(?:[^"]|"")*"|[\w-]+)/i;


/** Releases advisory locks a desired script took, preserving this run's
 *  namespace lock when scratch shares the target connection. */
async function releaseScriptLocks(connection: SqlConnection): Promise<void> {
    const protectedKey = NAMESPACE_LOCKS.get(connection);
    if (protectedKey === undefined) {
        await connection.execute("SELECT pg_advisory_unlock_all()");
        return;
    }
    const held = await connection.query<{
        key: unknown; objsubid: number; key1: number; key2: number;
    }>("SELECT ((classid::integer::bigint << 32) | (objid::integer::bigint & 4294967295))::text AS key,"
            + " objsubid, classid::integer AS key1, objid::integer AS key2"
            + " FROM pg_locks WHERE locktype = 'advisory'"
            + " AND pid = pg_backend_pid()");
    for (const lock of held) {
        if (Number(lock.objsubid) === 1) {
            if (String(lock.key) === protectedKey) {
                continue;
            }
            await connection.query("SELECT pg_advisory_unlock($1)", [String(lock.key)]);
        } else if (Number(lock.objsubid) === 2) {
            await connection.query("SELECT pg_advisory_unlock($1, $2)",
                    [lock.key1, lock.key2]);
        }
    }
}

/** Creates the dialect — stateless, safe to share. */
export class PostgreSqlDialect implements Dialect {

    id(): string {
        return "postgresql";
    }

    supports(metaData: DatabaseMetadata): boolean {
        return metaData.databaseProductName === "PostgreSQL"
                && metaData.databaseMajorVersion >= 14;
    }

    capabilities(): DialectCapabilities {
        const kinds = new Set<ObjectKind>(
                Object.values(ObjectKind) as ObjectKind[]);
        kinds.delete(ObjectKind.OTHER);
        return new DialectCapabilities(true, true, kinds);
    }

    // ---- A.2 locking -------------------------------------------------------

    async acquireLock(connection: SqlConnection, namespace: string,
            timeout: Duration): Promise<void> {
        await connection.execute("SET LOCAL lock_timeout = '"
                + millisBounded(timeout) + "ms'");
        try {
            await connection.query(
                    "SELECT pg_advisory_lock(hashtextextended("
                            + "'" + LOCK_KEY_PREFIX + "'"
                            + " || current_database() || ':' || $1, 0))",
                    [namespace]);
            const keys = await connection.query<{ key: unknown }>(
                    "SELECT hashtextextended('" + LOCK_KEY_PREFIX + "'"
                            + " || current_database() || ':' || $1, 0) AS key",
                    [namespace]);
            if (keys[0] !== undefined) {
                NAMESPACE_LOCKS.set(connection, String(keys[0].key));
            }
        } catch (e) {
            if (sqlState(e) === "55P03") {
                throw new LockTimeoutException("namespace '" + namespace
                        + "': lock not acquired within " + timeout, { cause: e });
            }
            throw e;
        }
        await connection.execute("SET LOCAL lock_timeout = DEFAULT");
    }

    async releaseLock(connection: SqlConnection, namespace: string): Promise<void> {
        try {
            await connection.query(
                    "SELECT pg_advisory_unlock(hashtextextended('"
                            + LOCK_KEY_PREFIX + "'"
                            + " || current_database() || ':' || $1, 0))",
                    [namespace]);
        } finally {
            NAMESPACE_LOCKS.delete(connection);
        }
    }

    async bindSessionNamespace(connection: SqlConnection, namespace: string): Promise<void> {
        await connection.execute("SET LOCAL search_path = "
                + PgIdentifiers.quote(namespace));
        if (!PgIdentifiers.isScratchName(namespace)) {
            // a string-body SQL function may call one the plan creates later,
            // and records no dependency to order by; the scratch load has
            // already validated every body
            await connection.execute("SET LOCAL check_function_bodies = off");
        }
    }

    async bindDeferredNamespace(connection: SqlConnection, namespace: string): Promise<void> {
        const [row] = await connection.query<{ path: string }>(
                "SELECT current_setting('search_path') AS path");
        SESSION_PATHS.set(connection, row!.path);
        await setSearchPath(connection, PgIdentifiers.quote(namespace));
    }

    async unbindDeferredNamespace(connection: SqlConnection): Promise<void> {
        const path = SESSION_PATHS.get(connection);
        SESSION_PATHS.delete(connection);
        if (path !== undefined) {
            await setSearchPath(connection, path);
        }
    }

    /** An enum label another change uses must be committed first (A.6). */
    commitsFirst(change: PlannedChange, applying: readonly PlannedChange[]): boolean {
        return PgRender.addsUsedLabel(change, applying);
    }

    mustRebuildAround(change: PlannedChange, dependent: ObjectId): boolean {
        return PgRender.mustRebuildAround(change, dependent);
    }

    /** Detaching a partition keeps its rows, indexes and grants (A.6). */
    keepsObject(change: PlannedChange): boolean {
        return PgRender.detaches(change);
    }

    async ddlLockTimeout(connection: SqlConnection, timeout: Duration): Promise<void> {
        await connection.execute("SET LOCAL lock_timeout = '"
                + millisBounded(timeout) + "ms'");
    }

    isLockTimeout(error: unknown): boolean {
        return sqlState(error) === "55P03";
    }

    async statementTimeout(connection: SqlConnection, timeout: Duration): Promise<void> {
        await connection.execute("SET LOCAL statement_timeout = '"
                + millisBounded(timeout) + "ms'");
    }

    async bindDeferredStatementTimeout(connection: SqlConnection, timeout: Duration): Promise<void> {
        const [row] = await connection.query<{ timeout: string }>(
                "SELECT current_setting('statement_timeout') AS timeout");
        SESSION_TIMEOUTS.set(connection, row!.timeout);
        await setStatementTimeout(connection, millisBounded(timeout) + "ms");
    }

    async unbindDeferredStatementTimeout(connection: SqlConnection): Promise<void> {
        const timeout = SESSION_TIMEOUTS.get(connection);
        SESSION_TIMEOUTS.delete(connection);
        if (timeout !== undefined) {
            await setStatementTimeout(connection, timeout);
        }
    }

    // ---- A.3 scratch namespace ----------------------------------------------

    async createScratchNamespace(connection: SqlConnection,
            targetNamespace: string): Promise<string> {
        const scratch = PgIdentifiers.scratchName(
                targetNamespace, Math.floor(Math.random() * 0x1000000000000));
        // a separate scratch connection arrives here with no open
        // transaction; BEGIN is required before SAVEPOINT and is a
        // harmless warning when the transaction is already open
        await connection.execute("BEGIN");
        await connection.execute("SAVEPOINT " + SAVEPOINT);
        await connection.execute("CREATE SCHEMA " + PgIdentifiers.quote(scratch));
        return scratch;
    }

    async dropScratchNamespace(connection: SqlConnection,
            scratchNamespace: string): Promise<void> {
        try {
            await connection.execute("ROLLBACK TO SAVEPOINT " + SAVEPOINT);
            // the rollback undoes settings but not session advisory locks, which a
            // function the script invoked may have taken (the static check cannot
            // see through a call): release them before the connection is reused
            await releaseScriptLocks(connection);
        } catch (e) {
            // the savepoint is gone: the script committed (or aborted) the
            // transaction — remove the committed schema explicitly (A.3)
            await rollbackQuietly(connection);
            await releaseScriptLocks(connection);
            await connection.execute("DROP SCHEMA IF EXISTS "
                    + PgIdentifiers.quote(scratchNamespace) + " CASCADE");
            await connection.commit();
            throw new DesiredStateException("the desired script left the transaction: "
                    + "the run's savepoint is gone (" + message(e) + ")", { cause: e });
        }
    }

    // ---- A.4 script execution -----------------------------------------------

    async checkAccess(connection: SqlConnection, namespace: string | undefined,
            createNamespace: boolean): Promise<void> {
        if (namespace !== undefined) {
            // to_regnamespace parses its argument as an identifier, so
            // quote it to keep mixed-case namespaces exact
            const quoted = PgIdentifiers.quote(namespace);
            // a comma list means "any of", so each privilege is checked alone
            const rows = await connection.query<{ exists: unknown; granted: boolean }>(
                    "SELECT to_regnamespace($1) AS exists,"
                            + " has_schema_privilege(current_user, to_regnamespace($2), 'USAGE')"
                            + " AND has_schema_privilege(current_user, to_regnamespace($3), 'CREATE')"
                            + " AS granted",
                    [quoted, quoted, quoted]);
            const row = rows[0];
            if (row !== undefined && row.exists == null) {
                throw new ConfigurationException("namespace '" + namespace
                        + "' does not exist on the target database");
            }
            if (row === undefined || !row.granted) {
                throw new ConfigurationException("namespace '" + namespace
                        + "': the connecting user lacks USAGE or CREATE"
                        + " on the target namespace");
            }
        }
        if (createNamespace) {
            const rows = await connection.query<{ granted: boolean }>(
                    "SELECT has_database_privilege(current_user, current_database(),"
                            + " 'CREATE') AS granted");
            if (rows[0] === undefined || !rows[0].granted) {
                throw new ConfigurationException("the connecting user lacks"
                        + " CREATE on the database, needed for the scratch"
                        + " namespace; configure scratchDataSource to"
                        + " offload scratch creation");
            }
        }
    }

    // ---- A.4 script execution -----------------------------------------------

    createProofNamespace(connection: SqlConnection, namespace: string,
            target: SqlConnection): Promise<void> {
        return PgProof.create(connection, namespace, target);
    }

    dropProofNamespace(connection: SqlConnection, namespace: string): Promise<void> {
        return PgProof.drop(connection, namespace);
    }

    readRows(connection: SqlConnection, namespace: string,
            table: ObjectId): Promise<ReadonlyMap<string, string | null>[]> {
        return PgProof.readRows(connection, namespace, table);
    }

    async executeScript(connection: SqlConnection, script: string,
            scratchNamespace: string): Promise<void> {
        const proof = !PgIdentifiers.isScratchName(scratchNamespace);
        PgScriptCheck.check(script, scratchNamespace, proof);
        await connection.execute(script);
        if (!proof) {
            // a proof commits, so it must not move an extension that was there before
            await this.anchorScriptExtensions(connection, script, scratchNamespace);
        }
    }

    /**
     * An extension is a database-wide object anchored to a namespace; a
     * `CREATE EXTENSION IF NOT EXISTS` in the desired script no-ops
     * when the extension is already installed anywhere, so the scratch
     * snapshot would never see it. Relocating a relocatable pre-installed
     * extension into the scratch namespace lets the snapshot report the
     * anchored `EXTENSION` object — the savepoint rollback undoes the
     * relocation with everything else.
     */
    private async anchorScriptExtensions(connection: SqlConnection, script: string,
            scratchNamespace: string): Promise<void> {
        for (const statement of PgSql.statements(script)) {
            const m = CREATE_EXTENSION.exec(statement.text);
            if (m === null) {
                continue;
            }
            const raw = m[1]!;
            const name = raw.startsWith("\"")
                    ? raw.substring(1, raw.length - 1).replaceAll("\"\"", "\"")
                    : raw.toLowerCase();
            const rows = await connection.query<{ extrelocatable: boolean }>(
                    "SELECT e.extrelocatable FROM pg_extension e"
                            + " JOIN pg_namespace n ON n.oid = e.extnamespace"
                            + " WHERE e.extname = $1 AND n.nspname <> $2",
                    [name, scratchNamespace]);
            if (rows[0] !== undefined && rows[0].extrelocatable) {
                await connection.execute("ALTER EXTENSION "
                        + PgIdentifiers.quote(name)
                        + " SET SCHEMA " + PgIdentifiers.quote(scratchNamespace));
            }
        }
    }

    // ---- A.5 snapshot ---------------------------------------------------------

    readSnapshot(connection: SqlConnection, namespace: string): Promise<SchemaSnapshot> {
        return PgCatalog.read(connection, namespace);
    }

    // ---- A.6 rendering ---------------------------------------------------------

    render(difference: Difference, snapshot: SchemaSnapshot,
            targetNamespace: string, options?: RenderOptions): PlannedChange[] {
        return PgRender.render(difference, snapshot, targetNamespace, options);
    }

    renderWithActual(difference: Difference, desired: SchemaSnapshot, actual: SchemaSnapshot,
            targetNamespace: string, options?: RenderOptions): PlannedChange[] {
        return PgRender.render(difference, difference.type === DifferenceType.UNEXPECTED ? actual : desired,
                targetNamespace, options, actual, desired);
    }

    renderRename(from: ObjectId, to: ObjectId, actual: SchemaSnapshot,
            desired: SchemaSnapshot, targetNamespace: string): PlannedChange[] {
        return PgRender.renderRename(from, to, actual, desired, targetNamespace);
    }

    quoteIdentifier(identifier: string): string {
        return PgIdentifiers.quote(identifier);
    }

    /**
     * 6.1: the object's complete create-fragment list in `${namespace}`
     * token form. `PgCatalog.DUMP_SQL` joins the statements with a
     * U+0000 separator — impossible in PostgreSQL text — so the split is
     * lossless; absent means folded or unrenderable. A trailing semicolon
     * (pg_get_viewdef leaves one) is dropped: the dump terminator adds it.
     */
    dumpStatements(object: SchemaObject): string[] {
        const dump = object.attributes.get(PgCatalog.DUMP_SQL);
        if (dump === undefined) {
            return [];
        }
        return dump.split("\u0000").map(PgSql.dropTerminator);
    }

    coveredChildren(created: Difference, desired: SchemaSnapshot): Iterable<ObjectId> {
        return PgRender.coveredChildren(created, desired);
    }

    nameScopes(id: ObjectId): Iterable<string> {
        return PgRender.nameScopes(id);
    }
}

/** A positive duration below one millisecond must still bound the wait. */
function millisBounded(timeout: Duration): number {
    return Math.max(1, timeout.toMillis());
}

async function rollbackQuietly(connection: SqlConnection): Promise<void> {
    try {
        await connection.rollback();
    } catch {
        // best effort — the connection is already on its way out
    }
}

function sqlState(e: unknown): string | undefined {
    return typeof e === "object" && e !== null && "code" in e
            ? String((e as { code: unknown }).code) : undefined;
}

function message(e: unknown): string {
    return e instanceof Error ? e.message : String(e);
}
