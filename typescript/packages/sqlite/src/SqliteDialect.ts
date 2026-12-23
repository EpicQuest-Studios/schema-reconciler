import { randomBytes } from "node:crypto";
import { DesiredStateException, DialectCapabilities,
        IllegalArgumentError, LockTimeoutException, ObjectKind, SchemaObject }
        from "@epicquest-studios/schema-reconciler-core";
import type { DatabaseMetadata, Difference, Duration, ObjectId, PlannedChange,
        RenderOptions, SchemaSnapshot, SqlConnection, Dialect }
        from "@epicquest-studios/schema-reconciler-core";
import * as Catalog from "./internal/SqliteCatalog.ts";
import * as Proof from "./internal/SqliteProof.ts";
import * as Render from "./internal/SqliteRender.ts";
import * as Check from "./internal/SqliteScriptCheck.ts";
import * as Sql from "./internal/SqliteSql.ts";
import { rebuildTableConstraint } from "./internal/SqliteConstraintRewrite.ts";
import { executeWhenFree, isBusy } from "./internal/SqliteBusy.ts";
import { quoteIdentifier, scratchName } from "./internal/SqliteIdentifiers.ts";

interface Detachable {
    deferDetach(schema: string): void;
}

interface ForeignKeySuspender {
    suspendForeignKeys(namespace: string): Promise<void>;
}

interface CommitWaiter {
    waitOnCommit(millis: number): void;
}

/** Connections whose adapter cannot restore enforcement itself; see releaseLock. */
const SUSPENDED = new WeakSet<SqlConnection>();

/** Connections that had legacy_alter_table on before the run. */
const LEGACY_ALTER = new WeakSet<SqlConnection>();

/** SQLite 3.37+ dialect (SPEC.md Appendix D). Stateless and safe to share. */
export class SqliteDialect implements Dialect {
    id(): string {
        return "sqlite";
    }

    supports(metadata: DatabaseMetadata): boolean {
        if (metadata.databaseProductName !== "SQLite") return false;
        const exact = (metadata as { sqliteVersion?: unknown }).sqliteVersion;
        if (typeof exact !== "string") {
            // SQLite's semantic feature version is in the minor component; a
            // product major version alone cannot prove table_list support.
            return false;
        }
        const parts = exact.split(".").map(Number);
        const [major, minor] = parts;
        if (!Number.isInteger(major) || !Number.isInteger(minor)) return false;
        return major! > 3 || (major === 3 && minor! >= 37);
    }

    coreMajorVersion(): number {
        return 1;
    }

    capabilities(): DialectCapabilities {
        return new DialectCapabilities(true, false, new Set([
                ObjectKind.TABLE, ObjectKind.COLUMN, ObjectKind.PRIMARY_KEY,
                ObjectKind.UNIQUE, ObjectKind.FOREIGN_KEY, ObjectKind.CHECK,
                ObjectKind.INDEX, ObjectKind.VIEW, ObjectKind.TRIGGER]), true);
    }

    async acquireLock(connection: SqlConnection, namespace: string,
            timeout: Duration): Promise<void> {
        await suspendForeignKeys(connection, namespace);
        await suspendLegacyAlter(connection);
        const millis = Math.max(0, Math.ceil(timeout.toMillis()));
        try {
            await executeWhenFree(connection, "BEGIN IMMEDIATE", millis);
        } catch (e) {
            await restorePragmas(connection);
            if (!isBusy(e)) throw e;
            throw new LockTimeoutException("SQLite database is busy or locked", e);
        }
        (connection as SqlConnection & Partial<CommitWaiter>).waitOnCommit?.(millis);
    }

    async releaseLock(connection: SqlConnection, _namespace: string): Promise<void> {
        // SQLite database locks are transaction-scoped; commit/rollback releases them.
        await restorePragmas(connection);
    }

    async checkAccess(_connection: SqlConnection, namespace: string | undefined,
            _createNamespace: boolean): Promise<void> {
        if (namespace !== undefined) quoteIdentifier(namespace);
    }

    async createScratchNamespace(connection: SqlConnection,
            targetNamespace: string): Promise<string> {
        const seed = randomBytes(6).readUIntLE(0, 6);
        const name = scratchName(targetNamespace, seed);
        await connection.execute("ATTACH DATABASE ':memory:' AS " + quoteIdentifier(name));
        await connection.execute("SAVEPOINT rcl_scratch");
        return name;
    }

    async dropScratchNamespace(connection: SqlConnection,
            scratchNamespace: string): Promise<void> {
        let error: unknown;
        try {
            await connection.execute("ROLLBACK TO SAVEPOINT rcl_scratch");
            await connection.execute("RELEASE SAVEPOINT rcl_scratch");
        } catch (e) {
            error = e;
        }
        try {
            await connection.execute("DETACH DATABASE " + quoteIdentifier(scratchNamespace));
        } catch (e) {
            if (connection.getAutoCommit() || !isDetachLocked(e)) {
                if (error === undefined) error = e;
            } else {
                const detachable = connection as SqlConnection & Partial<Detachable>;
                if (detachable.deferDetach === undefined) {
                    if (error === undefined) error = e;
                } else {
                    detachable.deferDetach(scratchNamespace);
                }
            }
        }
        if (error !== undefined) {
            throw new DesiredStateException("could not drop SQLite scratch namespace '"
                    + scratchNamespace + "'", error);
        }
    }

    createProofNamespace(connection: SqlConnection, namespace: string,
            target: SqlConnection): Promise<void> {
        return Proof.create(connection, namespace, target);
    }

    dropProofNamespace(connection: SqlConnection, namespace: string): Promise<void> {
        return Proof.drop(connection, namespace);
    }

    readRows(connection: SqlConnection, namespace: string,
            table: ObjectId): Promise<ReadonlyMap<string, string | null>[]> {
        return Proof.readRows(connection, namespace, table);
    }

    async executeScript(connection: SqlConnection, script: string,
            scratchNamespace: string): Promise<void> {
        Check.check(script, scratchNamespace);
        const anchored = Check.anchorScript(script, scratchNamespace);
        const statements = Sql.splitStatements(anchored);
        const needsConstraintRewrite = statements.some(st => {
            const ts = st.tokens;
            return ts[0]?.upper === "ALTER" && ts[1]?.upper === "TABLE"
                    && ts.some(t => t.upper === "CONSTRAINT");
        });
        if (!needsConstraintRewrite) {
            await connection.execute(anchored);
            return;
        }
        for (const st of statements) {
            const ts = st.tokens;
            if (ts[0]?.upper !== "ALTER" || ts[1]?.upper !== "TABLE") {
                await connection.execute(st.text);
                continue;
            }
            const object = Sql.objectNameToken(ts, 1);
            if (object === undefined) {
                await connection.execute(st.text);
                continue;
            }
            const table = Sql.unquoteIdentifier(object.text);
            const add = ts.findIndex(t => t.upper === "ADD");
            const drop = ts.findIndex(t => t.upper === "DROP");
            const constraint = ts.findIndex(t => t.upper === "CONSTRAINT");
            if (add >= 0 && constraint === add + 1 && ts[constraint + 1] !== undefined) {
                const name = Sql.unquoteIdentifier(ts[constraint + 1]!.text);
                const first = ts[constraint + 2];
                if (first === undefined) throw new Error("empty ADD CONSTRAINT clause");
                const clause = anchored.substring(first.start, ts[ts.length - 1]!.end);
                if (first.upper === "CHECK") {
                    await connection.execute(st.text); // native on SQLite 3.53+
                } else {
                    await rebuildTableConstraint(connection, scratchNamespace,
                            table, undefined, { name, clause });
                }
                continue;
            }
            if (drop >= 0 && constraint === drop + 1 && ts[constraint + 1] !== undefined) {
                const name = Sql.unquoteIdentifier(ts[constraint + 1]!.text);
                await rebuildTableConstraint(connection, scratchNamespace,
                        table, name, undefined);
                continue;
            }
            await connection.execute(st.text);
        }
    }

    async readSnapshot(connection: SqlConnection, namespace: string): Promise<SchemaSnapshot> {
        return Catalog.read(connection, namespace);
    }

    coveredByCompoundChange(change: PlannedChange, desired: SchemaSnapshot,
            actual: SchemaSnapshot): Iterable<ObjectId> {
        return Render.coveredByRebuild(change, desired, actual);
    }

    approvalTarget(change: PlannedChange): ObjectId {
        return Render.approvalTarget(change);
    }

    /** Checked once: a parent key and the foreign keys onto it may change in separate rebuilds. */
    async validateApplied(connection: SqlConnection, applied: readonly PlannedChange[],
            targetNamespace: string): Promise<void> {
        if (!applied.some(Render.isRebuild)) return;
        const pragma = "PRAGMA foreign_key_check in namespace '" + targetNamespace + "'";
        let rows: Record<string, unknown>[];
        try {
            rows = await connection.query<Record<string, unknown>>(
                    "PRAGMA " + quoteIdentifier(targetNamespace) + ".foreign_key_check");
        } catch (e) {
            throw new Error(pragma + " failed: " + (e as Error).message, { cause: e });
        }
        if (rows.length > 0) {
            throw new Error(pragma + " returned " + rows.length + " violation row(s); first row: "
                    + Object.entries(rows[0]!).map(([k, v]) => k + "=" + String(v)).join(", "));
        }
    }

    render(difference: Difference, snapshot: SchemaSnapshot, targetNamespace: string,
            options?: RenderOptions): PlannedChange[] {
        // Preferring renderWithActual is optional; this fallback keeps the SPI total.
        return Render.render(difference, snapshot, snapshot, targetNamespace, options);
    }

    renderWithActual(difference: Difference, desired: SchemaSnapshot,
            actual: SchemaSnapshot, targetNamespace: string,
            options?: RenderOptions): PlannedChange[] {
        return Render.render(difference, desired, actual, targetNamespace, options);
    }

    renderRename(from: ObjectId, to: ObjectId, actual: SchemaSnapshot,
            desired: SchemaSnapshot, targetNamespace: string): PlannedChange[] {
        return Render.renderRename(from, to, actual, desired, targetNamespace);
    }

    dumpStatements(object: SchemaObject): string[] {
        if (object.id.kind === ObjectKind.OTHER && object.id.name.startsWith("shadow:")) {
            return []; // SQLite creates it with its virtual table
        }
        const sql = object.attributes.get(Catalog.CREATE_SQL);
        return sql === undefined ? [] : [sql];
    }

    quoteIdentifier(identifier: string): string {
        if (identifier.length === 0 || identifier.includes("\u0000")) {
            throw new IllegalArgumentError("illegal SQLite identifier: " + identifier);
        }
        return quoteIdentifier(identifier);
    }

    coveredChildren(created: Difference, desired: SchemaSnapshot): Iterable<ObjectId> {
        return Render.coveredChildren(created, desired);
    }

    nameScopes(id: ObjectId): Iterable<string> {
        return Render.nameScopes(id);
    }
}

/**
 * A table rebuild drops the old table, which would fire ON DELETE actions on
 * its children. The pragma is a no-op inside a transaction, so enforcement
 * must be off before BEGIN, when it is not yet known whether the plan rebuilds.
 */
async function suspendForeignKeys(connection: SqlConnection, namespace: string): Promise<void> {
    const suspender = connection as SqlConnection & Partial<ForeignKeySuspender>;
    if (suspender.suspendForeignKeys !== undefined) {
        await suspender.suspendForeignKeys(namespace);
        return;
    }
    const rows = await connection.query<{ foreign_keys: number }>("PRAGMA foreign_keys");
    if (Number(rows[0]?.foreign_keys) !== 1) return;
    await connection.execute("PRAGMA foreign_keys = OFF");
    SUSPENDED.add(connection);
}

/**
 * Rename hints must rewrite views and triggers, so the run starts with
 * legacy_alter_table off; rebuilds switch it on for their own rename.
 */
async function suspendLegacyAlter(connection: SqlConnection): Promise<void> {
    const rows = await connection.query<{ legacy_alter_table: number }>("PRAGMA legacy_alter_table");
    if (Number(rows[0]?.legacy_alter_table) !== 1) return;
    await connection.execute("PRAGMA legacy_alter_table = OFF");
    LEGACY_ALTER.add(connection);
}

/** Pragmas survive a rollback, so a rebuild that failed midway is undone here too. */
async function restorePragmas(connection: SqlConnection): Promise<void> {
    await connection.execute("PRAGMA legacy_alter_table = "
            + (LEGACY_ALTER.delete(connection) ? "ON" : "OFF"));
    if (SUSPENDED.delete(connection)) {
        await connection.execute("PRAGMA foreign_keys = ON");
    }
}

function isDetachLocked(e: unknown): boolean {
    return /locked|in transaction/i.test((e as Error).message ?? String(e));
}
