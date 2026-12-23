import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, unlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { DatabaseSync } from "node:sqlite";
import type { SqlConnection, SqlDataSource } from "@epicquest-studios/schema-reconciler-core";
import { dialectConformanceSuite } from "@epicquest-studios/schema-reconciler-tck";
import { SqliteConnection, SqliteDialect } from "../src/index.ts";
import { rebuildTableConstraint } from "../src/internal/SqliteConstraintRewrite.ts";

/**
 * SQLite TCK harness. Every target namespace is a zero-length SQLite database
 * file attached under the test namespace name; the connection's own `main`
 * is in-memory. This gives every connection the same namespace set while
 * preserving real file locking for concurrency tests.
 */

const RUN = process.hrtime.bigint().toString(16);
const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-tck-"));
const dialect = new SqliteDialect();
const namespaces = new Map<string, string>();
let sequence = 0;

function q(s: string): string {
    return '"' + s.replaceAll('"', '""') + '"';
}

function attachAll(db: DatabaseSync): DatabaseSync {
    for (const [name, file] of namespaces) {
        db.exec("ATTACH DATABASE '" + file.replaceAll("'", "''") + "' AS " + q(name));
    }
    return db;
}

class StatefulDataSource implements SqlDataSource {
    async connect(): Promise<SqliteConnection> {
        return new SqliteConnection(attachAll(new DatabaseSync(":memory:")));
    }
}

const backing = new StatefulDataSource();

/** Pool-like wrapper: close returns the session to the pool instead of closing it. */
class Pool implements SqlDataSource {
    private readonly issued: SqliteConnection[] = [];

    async connect(): Promise<SqlConnection> {
        const real = new SqliteConnection(attachAll(new DatabaseSync(":memory:")));
        this.issued.push(real);
        const pooled: SqlConnection & { deferDetach(schema: string): void } = {
            metadata: () => real.metadata(),
            execute: sql => real.execute(sql),
            query: (sql, params) => real.query(sql, params),
            getAutoCommit: () => real.getAutoCommit(),
            setAutoCommit: on => real.setAutoCommit(on),
            commit: () => real.commit(),
            rollback: () => real.rollback(),
            deferDetach: (schema: string) => real.deferDetach(schema),
            close: () => Promise.resolve(),
        };
        return pooled;
    }

    realConnections(): readonly SqliteConnection[] {
        return this.issued;
    }

    async closeAll(): Promise<void> {
        for (const c of this.issued.splice(0)) {
            try { await c.close(); } catch { /* best effort */ }
        }
    }
}


function unquote(v: string): string {
    return v.startsWith('"') && v.endsWith('"')
            ? v.substring(1, v.length - 1).replaceAll('""', '"') : v;
}

/** Executes PostgreSQL-shaped setup DDL in SQLite's grammar where possible. */
async function executeDdl(sql: string, c: SqlConnection): Promise<void> {
    let m = /^CREATE INDEX\s+([A-Za-z_][\w$]*)\s+ON\s+(("[^"]+")|[A-Za-z_][\w$]*)\.(("[^"]+")|[A-Za-z_][\w$]*)\s*(.*)$/is.exec(sql);
    if (m !== null) {
        const idx = m[1]!, ns = unquote(m[2]!), table = unquote(m[4]!);
        await c.execute("CREATE INDEX " + q(ns) + "." + q(idx)
                + " ON " + q(table) + " " + m[6]!);
        return;
    }
    m = /^CREATE OR REPLACE VIEW\s+(("[^"]+")|[A-Za-z_][\w$]*)\.(("[^"]+")|[A-Za-z_][\w$]*)\s+AS\s+(.*)$/is.exec(sql);
    if (m !== null) {
        const ns = unquote(m[1]!), view = unquote(m[3]!);
        await c.execute("DROP VIEW IF EXISTS " + q(ns) + "." + q(view)
                + "; CREATE VIEW " + q(ns) + "." + q(view)
                + " AS " + m[5]!);
        return;
    }
    m = /^DROP TRIGGER\s+([A-Za-z_][\w$]*)\s+ON\s+(("[^"]+")|[A-Za-z_][\w$]*)\.(("[^"]+")|[A-Za-z_][\w$]*)\s*;?\s*$/is.exec(sql);
    if (m !== null) {
        await c.execute("DROP TRIGGER " + q(unquote(m[2]!)) + "." + q(m[1]!));
        return;
    }
    m = /^ALTER TABLE\s+(("[^"]+")|[A-Za-z_][\w$]*)\.(("[^"]+")|[A-Za-z_][\w$]*)\s+(DROP|ADD)\s+CONSTRAINT\s+([A-Za-z_][\w$]*)(?:\s+(.*))?;?\s*$/is.exec(sql);
    if (m !== null) {
        const ns = unquote(m[1]!), table = unquote(m[3]!), op = m[5]!.toUpperCase();
        const name = m[6]!, clause = m[7] ?? "";
        if (op === "DROP") {
            await rebuildTableConstraint(c, ns, table, name, undefined);
        } else if (/^\s*CHECK\b/i.test(clause)) {
            await c.execute("ALTER TABLE " + q(ns) + "." + q(table)
                    + " ADD CONSTRAINT " + q(name) + " " + clause);
        } else {
            await rebuildTableConstraint(c, ns, table, undefined, { name, clause });
        }
        return;
    }
    await c.execute(sql);
}

const pool = new Pool();

/** A second file per namespace, so that what a proof leaves behind would be found. */
const proof: SqlDataSource = {
    async connect() {
        const db = new DatabaseSync(":memory:");
        for (const name of namespaces.keys()) {
            db.exec("ATTACH DATABASE '" + join(dir, name + ".proof.db").replaceAll("'", "''")
                    + "' AS " + q(name));
        }
        return new SqliteConnection(db);
    },
};

process.on("exit", () => {
    try { rmSync(dir, { recursive: true, force: true }); } catch { /* best effort */ }
});

dialectConformanceSuite({
    dataSource: () => pool,
    scratchDataSource: () => backing,
    proofDataSource: () => proof,
    cloneFixtures: () => ["clone/sqlite.sql", "fingerprint/sqlite-schema.sql"].map(name => ({
        name,
        async load(ns: string) {
            const db = new DatabaseSync(namespaces.get(ns)!);
            db.exec(readFileSync(new URL("../../../../java/fixtures/" + name, import.meta.url), "utf8")
                    .replaceAll("${namespace}.", ""));
            db.close();
        },
    })),
    dialect: () => dialect,

    async createNamespace() {
        const name = "tck_" + RUN + "_" + (++sequence);
        namespaces.set(name, join(dir, name + ".db"));
        return name;
    },

    async dropNamespace(ns: string) {
        const file = namespaces.get(ns);
        namespaces.delete(ns);
        await pool.closeAll();
        if (file !== undefined) {
            try { unlinkSync(file); } catch { /* may not have been created yet */ }
        }
    },

    async assertNoScratchNamespacesLeft() {
        const c = await backing.connect();
        try {
            const rows = await c.query<{ count: number }>(
                    "SELECT count(*) AS count FROM pragma_database_list"
                    + " WHERE name LIKE '%\\_\\_rcl\\_%' ESCAPE '\\'");
            assert.equal(Number(rows[0]!.count), 0, "scratch namespaces leaked");
        } finally {
            await c.close();
        }
    },

    async assertCleanSession() {
        for (const c of pool.realConnections()) {
            assert.ok(c.getAutoCommit(), "connection left with autoCommit=false");
        }
    },

    isScratchBoundary: sql => sql.toUpperCase().includes("SAVEPOINT RCL_SCRATCH")
            || sql.toUpperCase().includes("__RCL_"),
    isScratchEnd: sql => sql.toUpperCase()
            .includes("ROLLBACK TO SAVEPOINT RCL_SCRATCH"),

    executeDdl,
    unsupportedScript: () => ({
        script: "CREATE VIRTUAL TABLE unsupported_i USING fts5(body);"
                + " CREATE VIEW dep_v AS SELECT rowid, body FROM unsupported_i",
        dependentName: "dep_v",
    }),
    unsupportedCategory: () => "virtual",
    unsupportedCategories: () => ["virtual", "shadow"],
    atomicConstraintRebuild: () => true,
    serialColumnDdl: () => "INTEGER PRIMARY KEY AUTOINCREMENT",
    triggerScript: () => `CREATE TABLE users (id bigint, name text);
CREATE TRIGGER users_bump AFTER INSERT ON users BEGIN SELECT 1; END`,
    // SQLite 3.53+ renders DROP NOT NULL in place; default drift uses the
    // generalized table rebuild, which is destructive, and SET NOT NULL validates.
    columnAlterSupported: () => true,
    columnDefaultRebuildDestructive: () => true,
});
