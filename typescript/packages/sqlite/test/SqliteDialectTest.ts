import assert from "node:assert/strict";
import { test } from "node:test";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { DesiredState, DesiredStateException, SchemaReconciler }
        from "@epicquest-studios/schema-reconciler-core";
import { SqliteDataSource, SqliteDialect, sqliteScriptCheck, anchorSqliteScript }
        from "../src/index.ts";

const dialect = new SqliteDialect();
const reconciler = (script: string) => SchemaReconciler.builder()
        .dataSource(SqliteDataSource.memory()).namespace("main").dialect(dialect)
        .desiredState(DesiredState.ofScript(script)).build();

test("script check rejects connection and transaction control", () => {
    assert.throws(() => sqliteScriptCheck("ATTACH ':memory:' AS x", "s"), DesiredStateException);
    assert.throws(() => sqliteScriptCheck("CREATE TABLE x.t(a)", "s"), DesiredStateException);
    assert.doesNotThrow(() => sqliteScriptCheck("CREATE TABLE s.t(a); CREATE INDEX i ON t(a)", "s"));
});

test("script anchoring qualifies created objects and alter targets", () => {
    const anchored = anchorSqliteScript("CREATE TABLE t(a); CREATE INDEX i ON t(a); ALTER TABLE t ADD COLUMN b INT", "s");
    assert.match(anchored, /CREATE TABLE "s"\.t/);
    assert.match(anchored, /CREATE INDEX "s"\.i ON t/);
    assert.match(anchored, /ALTER TABLE "s"\.t/);
});

test("reconciles a table and index into an in-memory database", async () => {
    const report = await reconciler(
            "CREATE TABLE ${namespace}.users(id bigint primary key, name text not null);"
            + "CREATE INDEX ${namespace}.ix ON users(name);").reconcile();
    assert.equal(report.outcome, "RECONCILED");
    assert.equal(report.applied.length, 2);
});

test("native ALTER COLUMN DROP NOT NULL converges on SQLite 3.53+", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT NOT NULL)");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const report = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE ${namespace}.users(id integer primary key, name text)"))
            .build().reconcile();
    assert.equal(report.outcome, "RECONCILED");
    assert.ok(report.applied.some(c => c.statements.some(s => s.includes("DROP NOT NULL"))));
});

test("column type drift renders the documented rebuild order", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT)");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const plan = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE ${namespace}.users(id integer primary key, name blob)"))
            .build().plan();
    const change = plan.changes.find(c => c.target.kind === "COLUMN" && c.statements.length > 0);
    assert.ok(change);
    const sql = change.statements.join("\n");
    assert.ok(sql.indexOf("CREATE TABLE \"main\".\"__rcl_new_users\"")
            < sql.indexOf("INSERT INTO \"main\".\"__rcl_new_users\"")
            && sql.indexOf("INSERT INTO \"main\".\"__rcl_new_users\"")
            < sql.indexOf("DROP TABLE \"main\".\"users\"")
            && sql.indexOf("DROP TABLE \"main\".\"users\"")
            < sql.indexOf("RENAME TO \"users\""));
    assert.match(sql, /foreign_key_check/);
});
