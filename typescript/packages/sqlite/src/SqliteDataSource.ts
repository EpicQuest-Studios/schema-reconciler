import { DatabaseSync } from "node:sqlite";
import type { DatabaseMetadata, SqlConnection, SqlDataSource }
        from "@epicquest-studios/schema-reconciler-core";
import { executeWhenFree } from "./internal/SqliteBusy.ts";

/** SQLite metadata plus the exact engine version needed for feature gates. */
export interface SqliteDatabaseMetadata extends DatabaseMetadata {
    readonly sqliteVersion: string;
}

/**
 * A zero-dependency SqlConnection over node:sqlite DatabaseSync.
 *
 * node:sqlite is synchronous internally; the async SPI is implemented by
 * already-resolved promises. Transaction start is deliberately deferred:
 * SQLite does not allow BEGIN inside BEGIN, and the dialect must be able to
 * choose BEGIN IMMEDIATE in acquireLock after the engine has switched
 * auto-commit off.
 */
export class SqliteConnection implements SqlConnection {
    readonly database: DatabaseSync;
    private autoCommit = true;
    private inTransaction = false;
    private readonly pendingDetach: string[] = [];
    private commitWait = 0;
    private suspended: { namespace: string, changes: number, droppedTable: boolean } | undefined;

    constructor(database: DatabaseSync) {
        this.database = database;
    }

    static memory(): SqliteConnection {
        return new SqliteConnection(new DatabaseSync(":memory:"));
    }

    static file(path: string): SqliteConnection {
        return new SqliteConnection(new DatabaseSync(path));
    }

    async metadata(): Promise<SqliteDatabaseMetadata> {
        const row = this.database.prepare("SELECT sqlite_version() AS v").get() as { v: string };
        return {
            databaseProductName: "SQLite",
            databaseMajorVersion: Number(row.v.split(".")[0]),
            sqliteVersion: row.v,
        };
    }

    async execute(sql: string): Promise<void> {
        this.database.exec(sql);
        if (this.suspended !== undefined && /\bDROP\s+TABLE\b/i.test(sql)) {
            this.suspended.droppedTable = true;
        }
        if (/^\s*BEGIN\b/i.test(sql) || /^\s*SAVEPOINT\b/i.test(sql)) {
            this.inTransaction = true;
        } else if (/^\s*(?:COMMIT|END)\s*;?\s*$/i.test(sql)
                || /^\s*ROLLBACK\s*;?\s*$/i.test(sql)) {
            this.inTransaction = false;
        }
    }

    async query<R = Record<string, unknown>>(sql: string,
            params: readonly unknown[] = []): Promise<R[]> {
        const stmt = this.database.prepare(sql);
        return stmt.all(...params as never[]) as R[];
    }

    getAutoCommit(): boolean {
        return this.autoCommit;
    }

    async setAutoCommit(on: boolean): Promise<void> {
        if (this.autoCommit === on) return;
        if (on && this.inTransaction) {
            this.checkForeignKeys();
            try {
                this.database.exec("COMMIT");
            } catch {
                // the outermost savepoint may already have committed the unit of work
            }
            this.inTransaction = false;
            await this.afterTransaction();
        }
        this.autoCommit = on;
    }

    async commit(): Promise<void> {
        if (this.inTransaction) {
            this.checkForeignKeys();
            try {
                await executeWhenFree(this, "COMMIT", this.commitWait);
            } catch (e) {
                if (!/no transaction is active/i.test(message(e))) throw e;
            }
            this.inTransaction = false;
        }
        await this.afterTransaction();
    }

    async rollback(): Promise<void> {
        if (this.inTransaction) {
            try {
                this.database.exec("ROLLBACK");
            } catch (e) {
                if (!/no transaction is active/i.test(message(e))) throw e;
            }
            this.inTransaction = false;
        }
        await this.afterTransaction();
    }

    /** Used by SqliteDialect when DETACH must wait for transaction end. */
    deferDetach(schema: string): void {
        if (!this.pendingDetach.includes(schema)) this.pendingDetach.push(schema);
    }

    /**
     * Used by SqliteDialect: how long the current transaction's COMMIT may
     * wait for other connections' readers (SPEC.md D.3).
     */
    waitOnCommit(millis: number): void {
        this.commitWait = millis;
    }

    /**
     * Used by SqliteDialect before BEGIN: switches foreign-key enforcement off
     * until the transaction ends, because DROP TABLE fires ON DELETE actions
     * and the pragma is a no-op inside a transaction (SPEC.md D.3). A no-op
     * when enforcement is already off.
     */
    async suspendForeignKeys(namespace: string): Promise<void> {
        const row = this.database.prepare("PRAGMA foreign_keys").get() as
                { foreign_keys: number } | undefined;
        if (this.suspended !== undefined || row?.foreign_keys !== 1) return;
        this.database.exec("PRAGMA foreign_keys = OFF");
        this.suspended = { namespace, changes: this.totalChanges(), droppedTable: false };
    }

    private totalChanges(): number {
        return (this.database.prepare("SELECT total_changes() AS n").get() as { n: number }).n;
    }

    /** Stands in for the suspended enforcement: nothing orphaned is committed. */
    private checkForeignKeys(): void {
        const run = this.suspended;
        if (run === undefined || !run.droppedTable && this.totalChanges() === run.changes) return;
        const rows = this.database.prepare("PRAGMA \"" + run.namespace.replaceAll("\"", "\"\"")
                + "\".foreign_key_check").all() as { table: string, parent: string }[];
        if (rows.length > 0) {
            throw new Error("foreign key check before commit found " + rows.length
                    + " violation row(s); first: table " + rows[0]!.table
                    + " references " + rows[0]!.parent);
        }
    }

    private async afterTransaction(): Promise<void> {
        this.commitWait = 0;
        if (this.suspended !== undefined && this.database.isOpen) {
            this.suspended = undefined;
            this.database.exec("PRAGMA foreign_keys = ON");
        }
        await this.flushDetach();
    }

    private async flushDetach(): Promise<void> {
        while (this.pendingDetach.length > 0 && this.database.isOpen) {
            const schema = this.pendingDetach.shift()!;
            // Transaction end is the documented retry point for the deferred
            // detach. Any failure here is unexpected: leaving the schema
            // attached would leak scratch objects into a reused connection.
            this.database.exec("DETACH DATABASE \"" + schema.replaceAll("\"", "\"\"") + "\"");
        }
    }

    async close(): Promise<void> {
        if (!this.database.isOpen) return;
        let error: unknown;
        try {
            if (this.inTransaction) await this.rollback();
            else await this.afterTransaction();
        } catch (e) {
            error = e;
        }
        try {
            this.database.close();
        } catch (e) {
            if (error === undefined) error = e;
        }
        if (error !== undefined) throw error;
    }
}

/** A SqlDataSource that creates one SQLite connection per connect(). */
export class SqliteDataSource implements SqlDataSource {
    private readonly open: () => DatabaseSync;

    constructor(pathOrOpen: string | (() => DatabaseSync)) {
        this.open = typeof pathOrOpen === "string"
                ? () => new DatabaseSync(pathOrOpen)
                : pathOrOpen;
    }

    static memory(): SqliteDataSource {
        // Each connection to ':memory:' owns a distinct database; use it for
        // single-connection runs or as a scratch-only data source.
        return new SqliteDataSource(() => new DatabaseSync(":memory:"));
    }

    async connect(): Promise<SqliteConnection> {
        return new SqliteConnection(this.open());
    }
}

function message(e: unknown): string {
    return e instanceof Error ? e.message : String(e);
}
