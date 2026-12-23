import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { DatabaseSync } from "node:sqlite";
import test from "node:test";
import { Decision, DesiredState, ProofException, ReconcilePolicy, SchemaReconciler }
        from "@epicquest-studios/schema-reconciler-core";
import type { ProofReport, SqlDataSource } from "@epicquest-studios/schema-reconciler-core";
import { SqliteConnection, SqliteDataSource, SqliteDialect } from "../src/index.ts";

/** What prove() finds on SQLite beyond the shared scenarios: type conversions, rebuilds, files. */
const ANY = ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY);
const T = "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT)";

/** One in-memory database behind every connection of the target. */
function target(schema: string): SqlDataSource {
    const db = new DatabaseSync(":memory:");
    db.exec(schema);
    return {
        connect: async () => {
            const connection = new SqliteConnection(db);
            connection.close = () => connection.rollback();
            return connection;
        },
    };
}

async function prove(old: string, script: string, seed: string, policy = ANY,
        scratch: SqlDataSource = SqliteDataSource.memory()): Promise<ProofReport> {
    const reconciler = SchemaReconciler.builder().dataSource(target(old)).scratchDataSource(scratch)
            .namespace("main").dialect(new SqliteDialect()).policy(policy)
            .desiredState(DesiredState.ofScript(script)).build();
    return reconciler.proveJson((await reconciler.plan()).toJson(), { seed });
}

const refused = (message: RegExp) => (e: Error) => {
    assert.ok(e instanceof ProofException, String(e.stack));
    assert.match(e.message, message);
    return true;
};

test("a type conversion fails the proof only when it changes a value", async () => {
    const script = "CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER)";
    await assert.rejects(prove(T, script, "INSERT INTO t VALUES (1, '007'), (2, '42'), (3, NULL)"),
            refused(/COLUMN t\.a: 1 value changed as planned, but not approved by name/));
    await assert.rejects(prove(T, script, "INSERT INTO t VALUES (1, '12345678901234567890')"),
            refused(/COLUMN t\.a: 1 value changed/));
    assert.deepEqual((await prove(T, script, "INSERT INTO t VALUES (1, '7'), (2, 'x')")).losses, []);
});

test("rows that do not fit the new schema fail the proof", async () => {
    await assert.rejects(prove(T, "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT NOT NULL)",
            "INSERT INTO t VALUES (1, NULL)"), refused(/failed on the copy at \w+ (TABLE t|COLUMN t\.a): .*constraint failed/));
    await assert.rejects(prove(T, T + "; CREATE UNIQUE INDEX u ON t(a)",
            "INSERT INTO t VALUES (1, 'x'), (2, 'x')"), refused(/failed on the copy at CREATE INDEX t\.u: /));
});

test("every storage class survives a table rebuild", async () => {
    const report = await prove("CREATE TABLE t(a, b VARCHAR(5), g AS (a || b)); CREATE TABLE w(k TEXT"
            + " PRIMARY KEY, v BLOB) WITHOUT ROWID", "CREATE TABLE t(a, b VARCHAR(9), g AS (a || b), CHECK (b"
            + " <> '')); CREATE TABLE w(k TEXT PRIMARY KEY, v BLOB, CHECK (k <> '')) WITHOUT ROWID",
            "INSERT INTO t(a, b) VALUES (x'00ff', 'é'), (1.5, NULL), (9007199254740993, 'x'), ('', 'y');"
            + " INSERT INTO w VALUES ('k', x'')");
    assert.deepEqual(report.losses, []);
    assert.deepEqual(report.tables.map(t => [t.table.name, t.rowsBefore, t.rowsAfter]),
            [["t", 4, 4], ["w", 1, 1]]);
});

test("a schema with virtual tables can be copied", async () => {
    const fts = "; CREATE VIRTUAL TABLE f USING fts5(a, content='t', content_rowid='id');"
            + " CREATE VIRTUAL TABLE r USING rtree(id, x0, x1)";
    const report = await prove(T + fts, T.replace("a TEXT", "a TEXT, n INT") + fts,
            "INSERT INTO t VALUES (1, 'x')");
    assert.equal(report.result.applied.length, 1);
});

test("a scratch file is left empty, and one with content or the target's own is refused", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-proof-"));
    try {
        const file = join(dir, "scratch.db");
        const more = "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, a TEXT, n INT);"
                + " CREATE VIEW v AS SELECT a FROM t";
        const old = more.replace(", n INT", "");
        for (let i = 0; i < 2; i++) {
            await prove(old, more, "INSERT INTO t(a) VALUES ('x')", ANY, new SqliteDataSource(file));
        }
        await assert.rejects(prove(old, more, "INSERT INTO nothing VALUES (1)", ANY,
                new SqliteDataSource(file)), refused(/seed script failed/));
        const db = new DatabaseSync(file);
        assert.deepEqual(db.prepare("SELECT name FROM sqlite_schema WHERE name NOT LIKE 'sqlite%'").all(), []);
        db.exec("CREATE TABLE mine(x); INSERT INTO mine VALUES (1)");
        await assert.rejects(prove(T, T, "", ANY, new SqliteDataSource(file)),
                /the scratch database already holds 1 object \(table mine\); prove\(\) needs an empty one/);
        assert.equal(db.prepare("SELECT count(*) AS n FROM mine").get()!["n"], 1);
        db.close();
        const same = SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
                .scratchDataSource(new SqliteDataSource(file)).namespace("main").dialect(new SqliteDialect())
                .desiredState(DesiredState.ofScript("CREATE TABLE mine(x)")).build();
        await assert.rejects(same.prove(await same.plan()),
                /scratchDataSource points to the same database as the target/);
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
});
