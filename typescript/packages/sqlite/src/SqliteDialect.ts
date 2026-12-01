import { randomBytes } from "node:crypto";
import { DesiredStateException, DialectCapabilities,
        IllegalArgumentError, LockTimeoutException, ObjectKind, SchemaObject }
        from "@epicquest-studios/schema-reconciler-core";
import type { DatabaseMetadata, Difference, Duration, ObjectId, PlannedChange,
        RenderOptions, SchemaSnapshot, SqlConnection, Dialect }
        from "@epicquest-studios/schema-reconciler-core";
import * as Catalog from "./internal/SqliteCatalog.ts";
import * as Render from "./internal/SqliteRender.ts";
import * as Check from "./internal/SqliteScriptCheck.ts";
import * as Sql from "./internal/SqliteSql.ts";
import { rebuildTableConstraint } from "./internal/SqliteConstraintRewrite.ts";
import { quoteIdentifier, scratchName } from "./internal/SqliteIdentifiers.ts";

interface Detachable {
    deferDetach(schema: string): void;
}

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

    async acquireLock(connection: SqlConnection, _namespace: string,
            timeout: Duration): Promise<void> {
        const millis = Math.max(0, Math.ceil(timeout.toMillis()));
        let previous = 0;
        const deadline = performance.now() + millis;
        try {
            const rows = await connection.query<{ busy_timeout: number }>("PRAGMA busy_timeout");
            previous = Number(rows[0]?.busy_timeout ?? 0);
            // Do not let SQLite's busy handler sleep synchronously: node:sqlite
            // runs on the event loop, so a blocking wait would starve the very
            // in-process connection whose commit releases the file lock. Poll
            // with real asynchronous sleeps instead; cross-process contention
            // observes the same lock semantics with a small additional delay.
            await connection.execute("PRAGMA busy_timeout = 0");
            for (;;) {
                try {
                    await connection.execute("BEGIN IMMEDIATE");
                    return;
                } catch (e) {
                    if (!isBusy(e)) throw e;
                    const remaining = deadline - performance.now();
                    if (remaining <= 0) {
                        throw new LockTimeoutException("SQLite database is busy or locked", e);
                    }
                    await new Promise(resolve => setTimeout(resolve,
                            Math.min(10, Math.max(1, remaining))));
                }
            }
        } finally {
            try {
                await connection.execute("PRAGMA busy_timeout = " + previous);
            } catch {
                // restoring the timeout must not mask the lock result
            }
        }
    }

    async releaseLock(_connection: SqlConnection, _namespace: string): Promise<void> {
        // SQLite database locks are transaction-scoped; commit/rollback releases them.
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
            _actual: SchemaSnapshot): Iterable<ObjectId> {
        return Render.coveredByRebuild(change, desired);
    }

    async validateChange(connection: SqlConnection, change: PlannedChange,
            targetNamespace: string): Promise<void> {
        for (const sql of change.statements) {
            if (!isForeignKeyCheck(sql)) continue;
            let rows: Record<string, unknown>[];
            try {
                rows = await connection.query<Record<string, unknown>>(sql);
            } catch (e) {
                throw new Error("PRAGMA foreign_key_check in namespace '"
                        + targetNamespace + "' failed", { cause: e });
            }
            if (rows.length > 0) {
                const first = rows[0]!;
                const detail = Object.entries(first)
                        .map(([k, v]) => k + "=" + String(v)).join(", ");
                throw new Error("PRAGMA foreign_key_check in namespace '"
                        + targetNamespace + "' returned " + rows.length
                        + " violation row(s); first row: " + detail);
            }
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
            _desired: SchemaSnapshot, targetNamespace: string): PlannedChange[] {
        return Render.renderRename(from, to, actual, targetNamespace);
    }

    dumpStatements(object: SchemaObject): string[] {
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

function isBusy(e: unknown): boolean {
    const err = e as { errcode?: number; code?: string; message?: string };
    return err.errcode === 5 || err.errcode === 6
            || /SQLITE_(BUSY|LOCKED)|database is locked|database table is locked/i
                    .test(err.message ?? "");
}

function isDetachLocked(e: unknown): boolean {
    return /locked|in transaction/i.test((e as Error).message ?? String(e));
}

function isForeignKeyCheck(sql: string): boolean {
    return /^\s*PRAGMA\s+"(?:[^"]|"")+"\.foreign_key_check\b/i.test(sql);
}
