import assert from "node:assert/strict";
import { test } from "node:test";
import { DatabaseSync } from "node:sqlite";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { ApplyException, Decision, DesiredState, DesiredStateException, Duration,
        ObjectId, ObjectKind, PlanningException, PolicyViolationException, ReconcilePolicy, SchemaReconciler }
        from "@epicquest-studios/schema-reconciler-core";
import { SqliteConnection, SqliteDataSource, SqliteDialect, sqliteScriptCheck,
        anchorSqliteScript }
        from "../src/index.ts";
import { rebuildTableConstraint } from "../src/internal/SqliteConstraintRewrite.ts";
import { scratchName } from "../src/internal/SqliteIdentifiers.ts";
import { replaceNamespaceRefs } from "../src/internal/SqliteSql.ts";

const dialect = new SqliteDialect();
const engine = new DatabaseSync(":memory:");
const VERSION = (engine.prepare("SELECT sqlite_version() AS v").get() as { v: string }).v;
engine.close();

function engineAtLeast(...wanted: number[]): boolean {
    const have = VERSION.split(".").map(Number);
    const i = wanted.findIndex((n, at) => n !== (have[at] ?? 0));
    return i < 0 || (have[i] ?? 0) > wanted[i]!;
}
const reconciler = (script: string) => SchemaReconciler.builder()
        .dataSource(SqliteDataSource.memory()).namespace("main").dialect(dialect)
        .desiredState(DesiredState.ofScript(script)).build();

async function thrown<T>(promise: Promise<T>): Promise<Error> {
    try {
        await promise;
    } catch (e) {
        return e as Error;
    }
    throw new Error("expected the operation to fail");
}

const EXPECTED_VERSION = process.env.RECONCILER_SQLITE_VERSION ?? "";
test("runs on the SQLite version CI asked for", { skip: EXPECTED_VERSION === "" }, () => {
    assert.equal(VERSION, EXPECTED_VERSION);
});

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

test("DROP NOT NULL converges, in place on SQLite 3.53+", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT NOT NULL)");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const report = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE ${namespace}.users(id integer primary key, name text)"))
            .policy(engineAtLeast(3, 53) ? ReconcilePolicy.defaults()
                    : ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
            .build().reconcile();
    assert.equal(report.outcome, "RECONCILED");
    assert.equal(report.applied.some(c => c.statements.some(s => s.includes("DROP NOT NULL"))),
            engineAtLeast(3, 53));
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
            < sql.indexOf("INSERT OR ABORT INTO \"main\".\"__rcl_new_users\"")
            && sql.indexOf("INSERT OR ABORT INTO \"main\".\"__rcl_new_users\"")
            < sql.indexOf("DROP TABLE \"main\".\"users\"")
            && sql.indexOf("DROP TABLE \"main\".\"users\"")
            < sql.indexOf("RENAME TO \"users\""));
    assert.match(change.hazard.notes.join(), /foreign_key_check/);
});


test("unqualified desired scripts are lexically anchored without a placeholder", async () => {
    const report = await reconciler(
            "CREATE TABLE users(id integer primary key, name text);"
            + "CREATE INDEX users_name_idx ON users(name);").reconcile();
    assert.equal(report.outcome, "RECONCILED");
    assert.equal(report.applied.length, 2);
});

test("rebuild planning rejects an unexpected dependent index when prune is false", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT);"
            + "CREATE INDEX keep_idx ON users(name)");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const e = await thrown(SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE users(id integer primary key, name blob)"))
            .build().reconcile());
    assert.ok(e instanceof PlanningException, String(e));
    assert.match(e.message, /keep_idx/);
    const check = await ds.connect();
    const rows = await check.query<{ count: number }>(
            "SELECT count(*) AS count FROM sqlite_schema WHERE type = 'index' AND name = 'keep_idx'");
    assert.equal(Number(rows[0]!.count), 1, "the unexpected index must survive");
    await check.close();
});

test("rebuild recreates desired indexes triggers and views atomically", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT);"
            + "CREATE INDEX users_name_idx ON users(name);"
            + "CREATE TRIGGER users_tr AFTER INSERT ON users BEGIN SELECT 1; END;"
            + "CREATE VIEW v_users AS SELECT name FROM users");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const script = "CREATE TABLE users(id integer primary key, name blob);"
            + "CREATE INDEX users_name_idx ON users(name);"
            + "CREATE TRIGGER users_tr AFTER INSERT ON users BEGIN SELECT 1; END;"
            + "CREATE VIEW v_users AS SELECT name FROM users";
    const policy = ReconcilePolicy.defaults().withDestructive(Decision.APPLY);
    const report = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(script))
            .policy(policy).build().reconcile();
    assert.equal(report.outcome, "RECONCILED");
    assert.equal(report.applied.length, 1,
            "dependent recreates must be inside the one atomic rebuild");
    const check = await ds.connect();
    const rows = await check.query<{ type: string; name: string }>(
            "SELECT type, name FROM sqlite_schema WHERE name IN"
            + " ('users_name_idx', 'users_tr', 'v_users') ORDER BY name");
    assert.deepEqual(rows.map(r => r.type + ":" + r.name).sort(), [
            "index:users_name_idx", "trigger:users_tr", "view:v_users"]);
    await check.close();
    const second = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(script))
            .policy(policy).build().reconcile();
    assert.equal(second.outcome, "UP_TO_DATE");
});

test("foreign_key_check violations fail a table rebuild", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE parent(id INTEGER PRIMARY KEY);"
            + "CREATE TABLE child(id INTEGER PRIMARY KEY, parent_id INTEGER);"
            + "INSERT INTO child VALUES (1, 999)");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const policy = ReconcilePolicy.defaults().withDestructive(Decision.APPLY);
    const e = await thrown(SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE parent(id integer primary key);"
                    + "CREATE TABLE child(id integer primary key, parent_id integer,"
                    + "CONSTRAINT child_parent_fk FOREIGN KEY(parent_id) REFERENCES parent(id))"))
            .policy(policy).build().reconcile());
    assert.ok(e instanceof ApplyException, String(e));
    assert.match(e.message, /foreign_key_check/);
    const check = await ds.connect();
    const rows = await check.query<{ count: number }>("PRAGMA foreign_key_list(child)");
    assert.equal(rows.length, 0, "the transaction must roll back the added foreign key");
    await check.close();
});

test("a reused pooled connection has no detached scratch schema leaks", async () => {
    const real = SqliteConnection.memory();
    const pooledConnection: {
        metadata: typeof real.metadata;
        execute: typeof real.execute;
        query: typeof real.query;
        getAutoCommit: typeof real.getAutoCommit;
        setAutoCommit: typeof real.setAutoCommit;
        commit: typeof real.commit;
        rollback: typeof real.rollback;
        deferDetach: typeof real.deferDetach;
        close: () => Promise<void>;
    } = {
        metadata: () => real.metadata(),
        execute: (sql: string) => real.execute(sql),
        query: <R,>(sql: string, params: readonly unknown[] = []) => real.query<R>(sql, params),
        getAutoCommit: () => real.getAutoCommit(),
        setAutoCommit: (on: boolean) => real.setAutoCommit(on),
        commit: () => real.commit(),
        rollback: () => real.rollback(),
        deferDetach: (schema: string) => real.deferDetach(schema),
        close: () => Promise.resolve(),
    };
    const pooled = { connect: () => Promise.resolve(pooledConnection) };
    try {
        const report = await SchemaReconciler.builder().dataSource(pooled).namespace("main")
                .dialect(dialect).desiredState(DesiredState.ofScript("CREATE TABLE t(id integer)"))
                .build().reconcile();
        assert.equal(report.outcome, "RECONCILED");
        const rows = await real.query<{ name: string }>("PRAGMA database_list");
        assert.equal(rows.filter(r => r.name.includes("__rcl_")).length, 0,
                "scratch schemas must not remain attached: " + JSON.stringify(rows));
    } finally {
        await real.close();
    }
});

test("namespace normalization is token-aware across quoting forms", () => {
    const input = "SELECT 'main.not_sql', main.a, `main`.b, [main].c, \"main\".d";
    assert.equal(replaceNamespaceRefs(input, "main"),
            "SELECT 'main.not_sql', ${namespace}.a, ${namespace}.b, ${namespace}.c, ${namespace}.d");
});

test("lowercase generated collate and autoincrement syntax converges", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE users(id INTEGER PRIMARY KEY AUTOINCREMENT,"
            + " name TEXT COLLATE NOCASE,"
            + " upper_name TEXT GENERATED ALWAYS AS (upper(name)) VIRTUAL)");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const report = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE users(id integer primary key autoincrement,"
                    + " name text collate nocase,"
                    + " upper_name text generated always as (upper(name)) virtual)"))
            .build().reconcile();
    assert.equal(report.outcome, "UP_TO_DATE");
});

test("dump anchors ordinary and virtual table creates with the namespace token", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE ordinary_t(id INTEGER);"
            + "CREATE VIRTUAL TABLE docs USING fts5(body)");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const dump = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).build().dump();
    assert.match(dump, /CREATE TABLE \$\{namespace\}\.ordinary_t/);
    assert.match(dump, /CREATE VIRTUAL TABLE \$\{namespace\}\.docs/);
});

test("dialect support fails closed below SQLite 3.37 and without exact metadata", () => {
    const meta: { databaseProductName: string; databaseMajorVersion: number;
        sqliteVersion?: string } = { databaseProductName: "SQLite", databaseMajorVersion: 3 };
    const sqlite336 = { ...meta, sqliteVersion: "3.36.3" };
    const sqlite337 = { ...meta, sqliteVersion: "3.37.0" };
    assert.equal(dialect.supports(sqlite336), false);
    assert.equal(dialect.supports(sqlite337), true);
    assert.equal(dialect.supports(meta), false);
});

test("scratch constraint rewrite preserves indexes and triggers", async () => {
    const c = SqliteConnection.memory();
    try {
        await c.execute("ATTACH DATABASE ':memory:' AS s;"
                + "CREATE TABLE s.t(id INTEGER, name TEXT);"
                + "INSERT INTO s.t VALUES (1, 'a');"
                + "CREATE INDEX s.t_name_idx ON t(name);"
                + "CREATE TRIGGER s.t_tr AFTER INSERT ON t BEGIN SELECT 1; END");
        await rebuildTableConstraint(c, "s", "t", undefined,
                { name: "t_name_uk", clause: "UNIQUE(name)" });
        const rows = await c.query<{ type: string; name: string }>(
                "SELECT type, name FROM s.sqlite_schema"
                + " WHERE name IN ('t_name_idx', 't_tr') ORDER BY name");
        assert.deepEqual(rows.map(r => r.type + ":" + r.name).sort(),
                ["index:t_name_idx", "trigger:t_tr"]);
    } finally {
        await c.close();
    }
});


test("pruned children of a renamed table drop through the new parent name", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    const seed = await ds.connect();
    await seed.execute("CREATE TABLE old_t(id INTEGER PRIMARY KEY, extra TEXT)");
    await seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const report = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE new_t(id integer primary key)"))
            .rename(new ObjectId(ObjectKind.TABLE, "old_t"),
                    new ObjectId(ObjectKind.TABLE, "new_t"))
            .policy(ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY))
            .build().reconcile();
    assert.equal(report.outcome, "RECONCILED");
    assert.ok(report.applied.some(c => c.statements.some(sql =>
            sql.includes('DROP COLUMN') && sql.includes('"new_t"'))),
            "the unexpected child must drop through the renamed parent: "
            + JSON.stringify(report.applied));
    const check = await ds.connect();
    const rows = await check.query<{ name: string }>("PRAGMA table_info(new_t)");
    assert.deepEqual(rows.map(r => r.name), ["id"]);
    await check.close();
});

test("long scratch names truncate cleanly at 200 characters", () => {
    const name = scratchName("x".repeat(300), 0x1234);
    assert.equal(name.length, 200);
    assert.match(name, /__rcl_000000001234$/);
});


test("rowid-alias column add and drop converge, with a table rebuild on SQLite 3.54+", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const file = join(dir, "test.db");
    const seed = new DatabaseSync(file);
    seed.exec("CREATE TABLE t(x INTEGER); INSERT INTO t VALUES(7)");
    seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const ds = new SqliteDataSource(file);
    const policy = ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY);
    const add = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE t(x INTEGER, rowid TEXT)"))
            .policy(policy).build().reconcile();
    assert.equal(add.outcome, "RECONCILED");
    assert.ok(!engineAtLeast(3, 54)
            || add.applied.some(c => c.statements.some(sql => sql.includes("__rcl_new_t"))),
            "ADD COLUMN rowid must not render on SQLite 3.54+");
    const drop = await SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript("CREATE TABLE t(x INTEGER)"))
            .policy(policy).build().reconcile();
    assert.equal(drop.outcome, "RECONCILED");
    assert.ok(!engineAtLeast(3, 54)
            || drop.applied.some(c => c.statements.some(sql => sql.includes("__rcl_new_t"))),
            "DROP COLUMN rowid must not render on SQLite 3.54+");
    const check = new DatabaseSync(file);
    assert.deepEqual(check.prepare("SELECT x FROM t").all().map(r => (r as {x:number}).x), [7]);
    check.close();
});

test("unnamed CHECK constraints use rebuilds; only declared names use native DROP CONSTRAINT", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const file = join(dir, "test.db");
    const seed = new DatabaseSync(file);
    seed.exec("CREATE TABLE t(x INTEGER CHECK(x > 0)); CREATE TABLE u(x INTEGER CONSTRAINT u_ck CHECK(x > 0))");
    seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const policy = ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY);
    const report = await SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
            .namespace("main").dialect(dialect)
            .desiredState(DesiredState.ofScript(
                    "CREATE TABLE t(x INTEGER); CREATE TABLE u(x INTEGER)"))
            .policy(policy).build().reconcile();
    assert.equal(report.outcome, "RECONCILED");
    const unnamed = report.applied.find(c => c.target.parent === "t");
    const named = report.applied.find(c => c.target.parent === "u");
    assert.ok(unnamed?.statements.some(sql => sql.includes("__rcl_new_t")),
            "an unnamed CHECK has no catalog name SQLite can drop natively");
    assert.equal(named?.statements.some(sql => sql.includes("DROP CONSTRAINT")),
            engineAtLeast(3, 53, 1),
            "a declared CHECK name uses native DDL from SQLite 3.53.1 on");
});

test("schema-wide foreign_key_check catches incoming-reference mismatch after rebuild", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const file = join(dir, "test.db");
    const seed = new DatabaseSync(file);
    seed.exec("PRAGMA foreign_keys=OFF;"
            + "CREATE TABLE parent(id INTEGER PRIMARY KEY);"
            + "CREATE TABLE child(pid INTEGER REFERENCES parent(id));"
            + "INSERT INTO parent VALUES(1); INSERT INTO child VALUES(1)");
    seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const ds = new SqliteDataSource(() => {
        const db = new DatabaseSync(file);
        db.exec("PRAGMA foreign_keys=OFF");
        return db;
    });
    const e = await thrown(SchemaReconciler.builder().dataSource(ds).namespace("main")
            .dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE parent(id INTEGER);"
                    + "CREATE TABLE child(pid INTEGER REFERENCES parent(id))"))
            .policy(ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY))
            .build().reconcile());
    assert.ok(e instanceof ApplyException, String(e));
    assert.match(e.message, /foreign key mismatch|foreign_key_check/i);
});

test("uppercase schema spelling still reads table_list classification case-insensitively", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const rec = SchemaReconciler.builder().dataSource(new SqliteDataSource(join(dir, "test.db")))
            .namespace("MAIN").dialect(dialect)
            .desiredState(DesiredState.ofScript("CREATE TABLE t(x INTEGER) STRICT")).build();
    assert.equal((await rec.reconcile()).outcome, "RECONCILED");
    assert.equal((await rec.reconcile()).outcome, "UP_TO_DATE");
});

test("SQLite ADD COLUMN restrictions fall back to a rebuild", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const file = join(dir, "test.db");
    const seed = new DatabaseSync(file);
    seed.exec("CREATE TABLE t(x INTEGER); INSERT INTO t VALUES(7)");
    seed.close();
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const report = await SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
            .namespace("main").dialect(dialect).desiredState(DesiredState.ofScript(
                    "CREATE TABLE t(x INTEGER, y TEXT DEFAULT (hex(randomblob(4)))\n"
                    + ", z INTEGER GENERATED ALWAYS AS (x + 1) STORED)"))
            .policy(ReconcilePolicy.defaults().withDestructive(Decision.APPLY)).build().reconcile();
    assert.equal(report.outcome, "RECONCILED");
    assert.ok(report.applied.some(c => c.statements.some(sql => sql.includes("__rcl_new_t")
            && !sql.includes(" ADD COLUMN "))));
});

test("temporary objects are rejected by the SQLite script check", () => {
    assert.throws(() => sqliteScriptCheck("CREATE TEMP TRIGGER tr AFTER INSERT ON t BEGIN SELECT 1; END", "s"),
            DesiredStateException);
});

const PARENT = "CREATE TABLE p(id INTEGER PRIMARY KEY, v TEXT);";
const PARENT_REBUILT = "CREATE TABLE p(id INTEGER PRIMARY KEY, v INTEGER);";
const childOf = (onDelete: string) =>
        "CREATE TABLE c(id INTEGER PRIMARY KEY, p_id INTEGER REFERENCES p(id) " + onDelete + ");";

/** One shared database whose connections survive close(), like a pool of one. */
function pooledDatabase(setup: string, path = ":memory:"): { db: DatabaseSync, ds: SqliteDataSource } {
    const db = new DatabaseSync(path);
    db.exec(setup);
    const ds = new SqliteDataSource(() => db);
    const connect = ds.connect.bind(ds);
    ds.connect = async () => {
        const connection = await connect();
        connection.close = async () => {};
        return connection;
    };
    return { db, ds };
}

const destructive = (ds: SqliteDataSource, script: string) => SchemaReconciler.builder()
        .dataSource(ds).namespace("main").dialect(dialect)
        .policy(ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
        .desiredState(DesiredState.ofScript(script));

const foreignKeys = (db: DatabaseSync) =>
        (db.prepare("PRAGMA foreign_keys").get() as { foreign_keys: number }).foreign_keys;

for (const action of ["ON DELETE CASCADE", "ON DELETE SET NULL", "ON DELETE SET DEFAULT", ""]) {
    test("rebuilding a parent keeps rows of children declared "
            + (action === "" ? "without an action" : action), async () => {
        const { db, ds } = pooledDatabase(PARENT + childOf(action)
                + "INSERT INTO p VALUES(1, '5'); INSERT INTO c VALUES(10, 1);");
        const report = await destructive(ds, PARENT_REBUILT + childOf(action)).build().reconcile();
        assert.equal(report.outcome, "RECONCILED");
        assert.deepEqual({ ...db.prepare("SELECT id, p_id FROM c").get() }, { id: 10, p_id: 1 });
        assert.equal(foreignKeys(db), 1, "enforcement must be restored");
    });
}

test("foreign key enforcement is restored after a failed run", async () => {
    const { db, ds } = pooledDatabase(PARENT + childOf("ON DELETE CASCADE"));
    await thrown(destructive(ds, "CREATE TABLE broken(").build().reconcile());
    assert.equal(foreignKeys(db), 1);
});

test("a connection with foreign keys disabled stays disabled", async () => {
    const { db, ds } = pooledDatabase("PRAGMA foreign_keys = OFF;" + PARENT);
    await destructive(ds, PARENT_REBUILT).build().reconcile();
    assert.equal(foreignKeys(db), 0);
});

test("POST_COMMIT hooks run with foreign keys enforced again", async () => {
    const { ds } = pooledDatabase(PARENT);
    let enforced: unknown;
    await destructive(ds, PARENT_REBUILT).hook({ id: "probe", phase: "POST_COMMIT",
            run: async ctx => {
                enforced = (await ctx.connection.query<{ foreign_keys: number }>(
                        "PRAGMA foreign_keys"))[0]!.foreign_keys;
            } }).build().reconcile();
    assert.equal(enforced, 1);
});

test("a hook that orphans child rows fails the run and rolls back", async () => {
    const script = PARENT + childOf("ON DELETE CASCADE");
    const { db, ds } = pooledDatabase(script
            + "INSERT INTO p VALUES(1, '5'); INSERT INTO c VALUES(10, 1);");
    const e = await thrown(destructive(ds, script).hook({ id: "orphan", phase: "PRE_APPLY",
            run: async ctx => { await ctx.connection.execute("DELETE FROM p"); } })
            .build().reconcile());
    assert.match(String((e as { cause?: unknown }).cause), /foreign key/i);
    assert.equal((db.prepare("SELECT count(*) AS n FROM p").get() as { n: number }).n, 1);
    assert.equal(foreignKeys(db), 1);
});

test("a rebuild keeps the AUTOINCREMENT high-water mark", async () => {
    const { db, ds } = pooledDatabase("CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT);"
            + "INSERT INTO t(v) VALUES('1'), ('2'); DELETE FROM t;");
    await destructive(ds, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, v INTEGER);")
            .build().reconcile();
    db.exec("INSERT INTO t(v) VALUES(3)");
    assert.equal((db.prepare("SELECT id FROM t").get() as { id: number }).id, 3);
});

test("pruning a parent that child rows still reference fails and rolls back", async () => {
    const { db, ds } = pooledDatabase(PARENT + childOf("ON DELETE CASCADE")
            + "INSERT INTO p VALUES(1, '5'); INSERT INTO c VALUES(10, 1);");
    await thrown(SchemaReconciler.builder().dataSource(ds).namespace("main").dialect(dialect)
            .policy(ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY))
            .desiredState(DesiredState.ofScript(childOf("ON DELETE CASCADE"))).build().reconcile());
    assert.equal((db.prepare("SELECT count(*) AS n FROM c JOIN p ON p.id = c.p_id").get() as
            { n: number }).n, 1);
    assert.equal(foreignKeys(db), 1);
});

test("a wrapper without suspendForeignKeys still keeps child rows", async () => {
    const { db, ds } = pooledDatabase(PARENT + childOf("ON DELETE CASCADE")
            + "INSERT INTO p VALUES(1, '5'); INSERT INTO c VALUES(10, 1);");
    const connect = ds.connect.bind(ds);
    ds.connect = async () => {
        const connection = await connect();
        Object.defineProperty(connection, "suspendForeignKeys", { value: undefined });
        return connection;
    };
    await destructive(ds, PARENT_REBUILT + childOf("ON DELETE CASCADE")).build().reconcile();
    assert.equal((db.prepare("SELECT count(*) AS n FROM c").get() as { n: number }).n, 1);
    assert.equal(foreignKeys(db), 1);
});

/** A database file another connection is reading; COMMIT must wait for that reader. */
function busyDatabase(): { ds: SqliteDataSource, db: DatabaseSync, release: () => void } {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    const path = join(dir, "busy.db");
    const { db, ds } = pooledDatabase("CREATE TABLE seed(id integer); PRAGMA busy_timeout = 7",
            path);
    const reader = new DatabaseSync(path);
    reader.exec("BEGIN; SELECT count(*) FROM sqlite_schema");
    const release = () => { if (reader.isOpen) reader.close(); };
    test.after(() => { release(); db.close(); rmSync(dir, { recursive: true, force: true }); });
    return { ds, db, release };
}

const reconcileWithin = (ds: SqliteDataSource, millis: number) => SchemaReconciler.builder()
        .dataSource(ds).namespace("main").dialect(dialect).lockTimeout(Duration.ofMillis(millis))
        .desiredState(DesiredState.ofScript("CREATE TABLE seed(id integer); CREATE TABLE t(id integer)"))
        .build().reconcile();

const tables = (db: DatabaseSync) => (db.prepare(
        "SELECT count(*) AS n FROM sqlite_schema WHERE name = 't'").get() as { n: number }).n;
const busyTimeout = (db: DatabaseSync) =>
        Object.values(db.prepare("PRAGMA busy_timeout").get()!)[0];

test("commit waits for another connection's reader without blocking the event loop", async () => {
    const { ds, db, release } = busyDatabase();
    setTimeout(release, 300);
    assert.equal((await reconcileWithin(ds, 10_000)).outcome, "RECONCILED");
    assert.equal(tables(db), 1);
    assert.equal(busyTimeout(db), 7);
});

test("commit gives up after the lock timeout and rolls back", async () => {
    const { ds, db, release } = busyDatabase();
    const start = performance.now();
    const e = await thrown(reconcileWithin(ds, 300));
    assert.match(String((e as { cause?: unknown }).cause), /locked/);
    assert.ok(performance.now() - start >= 250, "gave up before the lock timeout");
    release();
    assert.equal(tables(db), 0);
    assert.equal(busyTimeout(db), 7);
});

/** A file database holding the seed, removed after the test run. */
async function seeded(seed: string): Promise<SqliteDataSource> {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const ds = new SqliteDataSource(join(dir, "test.db"));
    await run(ds, seed);
    return ds;
}

async function run(ds: SqliteDataSource, sql: string): Promise<void> {
    const c = await ds.connect();
    try {
        for (const statement of sql.split(";")) {
            if (statement.trim() !== "") {
                await c.execute(statement);
            }
        }
    } finally {
        await c.close();
    }
}

function approving(ds: SqliteDataSource, script: string, policy: ReconcilePolicy) {
    return SchemaReconciler.builder().dataSource(ds).namespace("main").dialect(dialect)
            .policy(policy).desiredState(DesiredState.ofScript(script)).build();
}

/** Runs a script against a seeded file and hands back the report and the database. */
async function migrate(seedSql: string, desired: string, policy: ReconcilePolicy) {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const file = join(dir, "test.db");
    const seed = new DatabaseSync(file);
    seed.exec(seedSql);
    seed.close();
    const outcome = await SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
            .namespace("main").dialect(dialect).desiredState(DesiredState.ofScript(desired))
            .policy(policy).build().reconcile().then(report => ({ report, error: undefined }),
                    error => ({ report: undefined, error: error as Error }));
    const query = (sql: string) => {
        const db = new DatabaseSync(file);
        try {
            return db.prepare(sql).all().map(r => Object.values(r));
        } finally {
            db.close();
        }
    };
    return { ...outcome, query };
}

const APPLY_ALL = ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY);

for (const clause of ["IGNORE", "REPLACE"]) {
    test("ON CONFLICT " + clause + " in a new constraint never discards rows", async () => {
        const { error, query } = await migrate(
                "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT); INSERT INTO t VALUES (1,'x'),(2,'x')",
                "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, UNIQUE(a) ON CONFLICT " + clause + ")",
                APPLY_ALL);
        assert.ok(error instanceof ApplyException, String(error));
        assert.deepEqual(query("SELECT * FROM t"), [[1, "x"], [2, "x"]]);
    });
}

test("a table rename alone needs no rebuild", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    test.after(() => rmSync(dir, { recursive: true, force: true }));
    const file = join(dir, "test.db");
    const seed = new DatabaseSync(file);
    seed.exec("CREATE TABLE a(id INTEGER PRIMARY KEY, x TEXT UNIQUE)");
    seed.close();
    const plan = await SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
            .namespace("main").dialect(dialect)
            .desiredState(DesiredState.ofScript("CREATE TABLE b(id INTEGER PRIMARY KEY, x TEXT UNIQUE)"))
            .rename(new ObjectId(ObjectKind.TABLE, "a"), new ObjectId(ObjectKind.TABLE, "b"))
            .build().plan();
    assert.deepEqual(plan.changes.map(c => c.statements), [['ALTER TABLE "main"."a" RENAME TO "b"']]);
});

test("a rebuild that drops a column needs approval for that drop too", async () => {
    const seed = "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b TEXT UNIQUE)";
    const want = "CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER)";
    const alterOnly = ReconcilePolicy.defaults().withPrune(true)
            .withDestructiveCategory("table:alter", Decision.APPLY);
    const refused = await migrate(seed, want, alterOnly);
    assert.ok(refused.error instanceof PolicyViolationException, String(refused.error));
    const done = await migrate(seed, want,
            alterOnly.withDestructiveCategory("column:drop", Decision.APPLY));
    assert.equal(done.report?.outcome, "RECONCILED");
    assert.match(done.report!.applied[0]!.reason, /drops column b/);
});

test("a nullable column with a reference is additive", async () => {
    const { report } = await migrate(
            "CREATE TABLE u(id INTEGER PRIMARY KEY); CREATE TABLE t(id INTEGER PRIMARY KEY)",
            "CREATE TABLE u(id INTEGER PRIMARY KEY);"
            + "CREATE TABLE t(id INTEGER PRIMARY KEY, uid INTEGER REFERENCES u(id))",
            ReconcilePolicy.defaults());
    assert.deepEqual(report?.applied.map(c => c.statements),
            [['ALTER TABLE "main"."t" ADD COLUMN uid INTEGER REFERENCES u(id)']]);
});

test("legacy_alter_table is restored after success and after a failed rebuild", async () => {
    for (const setting of [0, 1]) {
        for (const row of ["(1, 'x')", "(1, NULL)"]) {
            const real = SqliteConnection.memory();
            const pooled = { connect: () => Promise.resolve(new Proxy(real, {
                get: (target, key) => {
                    if (key === "close") return () => target.rollback();
                    const value = Reflect.get(target, key) as unknown;
                    return typeof value === "function" ? value.bind(target) as unknown : value;
                } })) };
            await real.execute("CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT);"
                    + "INSERT INTO t VALUES " + row + "; PRAGMA legacy_alter_table = " + setting);
            const run = SchemaReconciler.builder().dataSource(pooled).namespace("main")
                    .dialect(dialect).policy(APPLY_ALL).desiredState(DesiredState.ofScript(
                            "CREATE TABLE t(id INTEGER PRIMARY KEY, a BLOB NOT NULL)")).build().reconcile();
            await run.then(() => assert.match(row, /x/), () => assert.match(row, /NULL/));
            assert.deepEqual(await real.query("PRAGMA legacy_alter_table"),
                    [{ __proto__: null, legacy_alter_table: setting }]);
            await real.close();
        }
    }
});

test("a NOT NULL column without a default is added to an empty table once approved", async () => {
    const script = "CREATE TABLE t(a INTEGER, must TEXT NOT NULL)";
    const ds = await seeded("CREATE TABLE t(a INTEGER); INSERT INTO t VALUES (1)");
    const approved = ReconcilePolicy.defaults()
            .withDestructiveCategory("column:create", Decision.APPLY);
    assert.ok(await thrown(approving(ds, script, ReconcilePolicy.defaults()).reconcile())
            instanceof PolicyViolationException);
    assert.ok(await thrown(approving(ds, script, approved).reconcile()) instanceof ApplyException);
    await run(ds, "DELETE FROM t");
    assert.equal((await approving(ds, script, approved).reconcile()).outcome, "RECONCILED");
    assert.equal((await approving(ds, script, approved).reconcile()).outcome, "UP_TO_DATE");
});

test("a table rebuild is approved through its table, not the column that needs it", async () => {
    const script = "CREATE TABLE t(a TEXT, b INTEGER)";
    const ds = await seeded("CREATE TABLE t(a INTEGER, b INTEGER)");
    const column = ReconcilePolicy.defaults().withDestructiveCategory("column", Decision.APPLY)
            .withDestructiveObject(new ObjectId(ObjectKind.COLUMN, "a", "t"), Decision.APPLY);
    assert.ok(await thrown(approving(ds, script, column).reconcile())
            instanceof PolicyViolationException);
    const table = ReconcilePolicy.defaults()
            .withDestructiveObject(new ObjectId(ObjectKind.TABLE, "t"), Decision.APPLY);
    assert.equal((await approving(ds, script, table).reconcile()).outcome, "RECONCILED");
});

test("a constraint dropped by a rebuild is approved through its table", async () => {
    const script = "CREATE TABLE t(a INTEGER, b INTEGER)";
    const ds = await seeded("CREATE TABLE t(a INTEGER, b INTEGER, UNIQUE (a))");
    const prune = ReconcilePolicy.defaults().withPrune(true);
    assert.ok(await thrown(approving(ds, script, prune
            .withDestructiveCategory("unique", Decision.APPLY)).reconcile())
            instanceof PolicyViolationException);
    assert.equal((await approving(ds, script, prune
            .withDestructiveCategory("table:alter", Decision.APPLY)).reconcile()).outcome, "RECONCILED");
});

/** The one approval code of a plan. */
async function approvalCode(ds: SqliteDataSource, script: string, policy: ReconcilePolicy): Promise<string> {
    const codes = (await approving(ds, script, policy).plan()).changes
            .flatMap(c => c.approvalCode === undefined ? [] : [c.approvalCode]);
    assert.equal(codes.length, 1);
    return codes[0]!;
}

test("an approval code allows one rebuild and no later one of the same table", async () => {
    const ds = await seeded("CREATE TABLE t(v TEXT, w TEXT, x TEXT); INSERT INTO t VALUES ('007', 'a', 'b')");
    const first = "CREATE TABLE t(v INTEGER, w TEXT)";
    const prune = ReconcilePolicy.defaults().withPrune(true);
    const approved = prune.withApprovedChange(await approvalCode(ds, first, prune));
    // the same new table, but it would convert or drop something else as well
    for (const other of ["CREATE TABLE t(v INTEGER, w INTEGER)", "CREATE TABLE t(v INTEGER)",
            "CREATE TABLE t(v INTEGER, w TEXT NOT NULL)", "CREATE TABLE t(v INTEGER, w TEXT) STRICT"]) {
        assert.ok(await thrown(approving(ds, other, approved).reconcile())
                instanceof PolicyViolationException, other);
    }
    // the code covers the column that the rebuild drops
    assert.match((await approving(ds, first, approved).reconcile()).applied[0]!.reason, /drops column x/);
    const refused = await thrown(approving(ds, "CREATE TABLE t(v INTEGER, w INTEGER)", approved).reconcile());
    assert.match(refused.message, /ALTER COLUMN t\.w \(approval code [0-9a-f]{32}\)$/);
});

test("an approval code of a rebuild depends on the old definition of what it changes", async () => {
    const want = "CREATE TABLE t(v INTEGER, w INTEGER)";
    const codes = [];
    for (const old of ["v TEXT, w TEXT", "v TEXT, w REAL", "v TEXT, w INTEGER", "v TEXT, w TEXT, UNIQUE (w)"]) {
        codes.push(await approvalCode(await seeded("CREATE TABLE t(" + old + ")"), want,
                ReconcilePolicy.defaults().withPrune(true)));
    }
    assert.equal(new Set(codes).size, codes.length, codes.join("\n"));
});

const GAPS = "CREATE TABLE t(a TEXT, b TEXT); INSERT INTO t VALUES ('x', '1'), ('y', '2'), ('z', '3');"
        + " DELETE FROM t WHERE a = 'x';";
for (const [name, seed, desired, query, rows] of [
    ["keeps row ids", GAPS, "CREATE TABLE t(a TEXT, b INTEGER)",
        "SELECT rowid, a, b FROM t", [[2, "y", 2], [3, "z", 3]]],
    ["fills an added INTEGER PRIMARY KEY from the row ids", GAPS,
        "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b TEXT)",
        "SELECT id, a, b FROM t", [[2, "y", "2"], [3, "z", "3"]]],
    ["keeps the ids of a dropped INTEGER PRIMARY KEY as row ids",
        "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT); INSERT INTO t VALUES (5, 'x'), (9, 'y')",
        "CREATE TABLE t(a TEXT)", "SELECT rowid, a FROM t", [[5, "x"], [9, "y"]]],
    ["keeps row ids beside an INTEGER PRIMARY KEY DESC",
        "CREATE TABLE t(id INTEGER PRIMARY KEY DESC, a TEXT);"
        + " INSERT INTO t VALUES (7, 'x'), (8, 'y'); DELETE FROM t WHERE id = 7",
        "CREATE TABLE t(id INTEGER PRIMARY KEY DESC, a BLOB)",
        "SELECT rowid, id, a FROM t", [[2, 8, "y"]]],
    ["keeps row ids when INTEGER PRIMARY KEY becomes BIGINT PRIMARY KEY",
        "CREATE TABLE t(id INTEGER PRIMARY KEY); INSERT INTO t VALUES (5), (9)",
        "CREATE TABLE t(id BIGINT PRIMARY KEY)",
        "SELECT rowid AS r, id FROM t ORDER BY id", [[5, 5], [9, 9]]],
    ["takes the ids of a BIGINT PRIMARY KEY that becomes INTEGER PRIMARY KEY",
        "CREATE TABLE t(id BIGINT PRIMARY KEY); INSERT INTO t VALUES (5), (9)",
        "CREATE TABLE t(id INTEGER PRIMARY KEY)", "SELECT rowid AS r, id FROM t", [[5, 5], [9, 9]]],
    ["keeps row ids beside a column named rowid",
        "CREATE TABLE t(rowid TEXT, b TEXT); INSERT INTO t VALUES ('x', '1'), ('y', '2');"
        + " DELETE FROM t WHERE b = '1'",
        "CREATE TABLE t(rowid TEXT, b INTEGER)", "SELECT _rowid_ AS r, rowid, b FROM t", [[2, "y", 2]]],
    ["picks the row id's name for each table",
        "CREATE TABLE t(rowid TEXT, b TEXT); INSERT INTO t VALUES ('x', '1'), ('y', '2');"
        + " DELETE FROM t WHERE b = '1'",
        "CREATE TABLE t(_RowId_ TEXT, b TEXT)", "SELECT rowid, _rowid_, b FROM t", [[2, null, "2"]]],
    ["keeps row ids when no column is kept", GAPS, "CREATE TABLE t(z INTEGER DEFAULT 7)",
        "SELECT rowid, z FROM t", [[2, 7], [3, 7]]],
    ["converts to WITHOUT ROWID", "CREATE TABLE t(a TEXT PRIMARY KEY, b TEXT);"
        + " INSERT INTO t VALUES ('x', '1')",
        "CREATE TABLE t(a TEXT PRIMARY KEY, b TEXT) WITHOUT ROWID",
        "SELECT a, b FROM t", [["x", "1"]]],
    ["converts from WITHOUT ROWID", "CREATE TABLE t(a TEXT PRIMARY KEY, b TEXT) WITHOUT ROWID;"
        + " INSERT INTO t VALUES ('x', '1')",
        "CREATE TABLE t(a TEXT PRIMARY KEY, b TEXT)", "SELECT rowid, a, b FROM t", [[1, "x", "1"]]],
] as const) {
    test("a rebuild " + name, async () => {
        const done = await migrate(seed, desired, APPLY_ALL);
        assert.equal(done.report?.outcome, "RECONCILED", String(done.error));
        assert.deepEqual(done.query(query), rows);
    });
}

test("a full-text index over a table still finds its rows after a rebuild", async () => {
    const fts = "CREATE VIRTUAL TABLE f USING fts5(a, content='t');";
    const done = await migrate(GAPS + fts + " INSERT INTO f(f) VALUES ('rebuild');",
            "CREATE TABLE t(a TEXT, b INTEGER); " + fts, APPLY_ALL);
    assert.equal(done.report?.outcome, "RECONCILED", String(done.error));
    assert.deepEqual(done.query("SELECT a FROM f WHERE f MATCH 'z'"), [["z"]]);
});

async function planned(seed: string, script: string) {
    return approving(await seeded(seed), script, APPLY_ALL).plan();
}

test("a rebuild that cannot reach the row ids says so", async () => {
    const columns = "rowid TEXT, _rowid_ TEXT, oid TEXT, ";
    const [change] = (await planned("CREATE TABLE t(" + columns + "v VARCHAR(5))",
            "CREATE TABLE t(" + columns + "v VARCHAR(9))")).changes;
    assert.equal(change!.safety, "DESTRUCTIVE");
    assert.ok(change!.hazard.notes.includes("row ids are renumbered:"
            + " columns are named rowid, _rowid_ and oid"), change!.hazard.notes.join());
});

for (const [from, to, options, note] of [
    ["TEXT", "INTEGER", "", "from TEXT to INTEGER ('007' becomes 7)"],
    ["TEXT", "DECIMAL(10,2)", "", "from TEXT to NUMERIC ('007' becomes 7)"],
    ["TEXT", "REAL", "", "from TEXT to REAL ('007' becomes 7.0)"],
    ["", "INTEGER", "", "from BLOB to INTEGER ('007' becomes 7)"],
    ["INTEGER", "TEXT", "", "from INTEGER to TEXT (7 becomes '7')"],
    ["REAL", "VARCHAR(9)", "", "from REAL to TEXT (7.0 becomes '7.0')"],
    ["INTEGER", "DOUBLE", "", "from INTEGER to REAL (7 becomes 7.0, and large integers lose digits)"],
    ["REAL", "INT", "", "from REAL to INTEGER (7.0 becomes 7)"],
    ["TEXT", "INTEGER", " STRICT",
        "from TEXT to INTEGER ('007' becomes 7; the run fails on a value that does not fit)"],
    ["TEXT", "ANY", " STRICT", null],
    ["ANY", "TEXT", " STRICT",
        "from BLOB to TEXT (7 becomes '7'; the run fails on a value that does not fit)"],
    ["TEXT", "BLOB", "", null],
    ["INTEGER", "", "", null],
    ["INTEGER", "DECIMAL(10,2)", "", null],
    ["VARCHAR(5)", "TEXT", "", null],
] as const) {
    test("a rebuild from '" + from + "' to '" + to + "'" + options + (note === null
            ? " mentions no conversion" : " names the conversion"), async () => {
        const table = (type: string) =>
                "CREATE TABLE t(id INTEGER PRIMARY KEY, v " + type + ")" + options;
        const [change] = (await planned(table(from), table(to))).changes;
        const converts = change!.hazard.notes.filter(n => n.startsWith("converts"));
        assert.deepEqual(converts, note === null ? [] : ["converts stored values of v " + note]);
        assert.equal(change!.reason, "drifted COLUMN t.v (atomic table rebuild"
                + (note === null ? "" : "; converts stored values of v " + note) + ")");
    });
}

for (const [from, to] of [
    ["CREATE TABLE t(v VARCHAR(50))", "CREATE TABLE t(v VARCHAR(100))"],
    ["CREATE TABLE t(v INT)", "CREATE TABLE t(v BIGINT)"],
    ["CREATE TABLE t(v VARCHAR(50) PRIMARY KEY) WITHOUT ROWID",
        "CREATE TABLE t(v VARCHAR(100) PRIMARY KEY) WITHOUT ROWID"],
] as const) {
    test("a type change that alters no value needs no approval: " + to, async () => {
        const done = await migrate(from + "; INSERT INTO t VALUES (7)", to,
                ReconcilePolicy.defaults());
        assert.equal(done.report?.outcome, "RECONCILED", String(done.error));
        assert.equal(done.report!.applied[0]!.safety, "REBUILD");
        assert.equal(done.query("SELECT v FROM t").length, 1);
    });
}

for (const [from, to] of [
    ["CREATE TABLE t(v VARCHAR(50))", "CREATE TABLE t(v VARCHAR(100) NOT NULL)"],
    ["CREATE TABLE t(v VARCHAR(50), w INT)", "CREATE TABLE t(v VARCHAR(100), w INT, UNIQUE (w))"],
    ["CREATE TABLE t(v VARCHAR(50))", "CREATE TABLE t(v VARCHAR(100), w INT)"],
    ["CREATE TABLE t(v VARCHAR(50), w INT)", "CREATE TABLE t(v VARCHAR(100))"],
    ["CREATE TABLE t(v INT) STRICT", "CREATE TABLE t(v INTEGER) STRICT"],
    ["CREATE TABLE t(v INTEGER PRIMARY KEY)", "CREATE TABLE t(v BIGINT PRIMARY KEY)"],
    ["CREATE TABLE t(v BIGINT PRIMARY KEY)", "CREATE TABLE t(v INTEGER PRIMARY KEY)"],
] as const) {
    test("a rebuild for more than a harmless type change needs approval: " + from + " to " + to,
            async () => {
        const { error } = await migrate(from, to, ReconcilePolicy.defaults());
        assert.ok(error instanceof PolicyViolationException, String(error));
    });
}

test("spaces around a type's length are no difference", async () => {
    const plan = await planned("CREATE TABLE t(a decimal(10, 2), b VARCHAR (50))",
            "CREATE TABLE t(a DECIMAL( 10,2 ), b varchar(50))");
    assert.deepEqual(plan.changes, []);
});

for (const [before, after, changes] of [
    ["CREATE TABLE a (v INTEGER PRIMARY KEY, k TEXT UNIQUE CHECK (k <> 'k')); CREATE TABLE b (r INT REFERENCES a (v), FOREIGN KEY (r) REFERENCES a (v))",
        "-- @reconciler rename COLUMN a.v -> w\n-- @reconciler rename COLUMN a.k -> l\nCREATE TABLE a (w INTEGER PRIMARY KEY, l TEXT UNIQUE CHECK (l <> 'k')); CREATE TABLE b (r INT REFERENCES a (w), FOREIGN KEY (r) REFERENCES a (w))", 2],
    ["CREATE TABLE a (v TEXT, key INT, PRIMARY KEY (key, v)); CREATE INDEX i ON a (v, key); CREATE UNIQUE INDEX j ON a (lower(v)) WHERE v <> 'v'",
        "-- @reconciler rename COLUMN a.v -> w\n-- @reconciler rename COLUMN a.key -> kind\nCREATE TABLE a (w TEXT, kind INT, PRIMARY KEY (kind, w)); CREATE INDEX i ON a (w, kind); CREATE UNIQUE INDEX j ON a (lower(w)) WHERE w <> 'v'", 2],
    ["CREATE TABLE a (v INT, k INT, g INT GENERATED ALWAYS AS (v * 2) STORED, CONSTRAINT u UNIQUE (k, v), CONSTRAINT c CHECK (v > 0))",
        "-- @reconciler rename COLUMN a.v -> w\nCREATE TABLE a (w INT, k INT, g INT GENERATED ALWAYS AS (w * 2) STORED, CONSTRAINT u UNIQUE (k, w), CONSTRAINT c CHECK (w > 0))", 1],
    ["CREATE TABLE a (\"v\" INT, x INT, UNIQUE (\"v\")); CREATE INDEX i ON a (\"v\")",
        "-- @reconciler rename COLUMN a.v -> \"My w\"\nCREATE TABLE a (\"My w\" INT, x INT, UNIQUE (\"My w\")); CREATE INDEX i ON a (\"My w\")", 1],
    ["CREATE TABLE a (lower TEXT, x INT, CHECK (lower(lower) <> 'x'))",
        "-- @reconciler rename COLUMN a.lower -> l\nCREATE TABLE a (l TEXT, x INT, CHECK (lower(l) <> 'x'))", 1],
    ["CREATE TABLE a (v INT); CREATE TABLE p (id INTEGER PRIMARY KEY, k INT, r INT REFERENCES p (id)); CREATE INDEX i ON p (k); CREATE TABLE c (x INT REFERENCES p, y INT, CONSTRAINT f FOREIGN KEY (y) REFERENCES p (id))",
        "-- @reconciler rename TABLE p -> q\n-- @reconciler rename COLUMN p.id -> q.key\nCREATE TABLE a (v INT); CREATE TABLE q (key INTEGER PRIMARY KEY, k INT, r INT REFERENCES q (key)); CREATE INDEX i ON q (k); CREATE TABLE c (x INT REFERENCES q, y INT, CONSTRAINT f FOREIGN KEY (y) REFERENCES q (key))", 2],
    ["CREATE TABLE a (v INT); CREATE TABLE p (id INTEGER PRIMARY KEY, k INT, r INT REFERENCES p (id)); CREATE INDEX i ON p (k); CREATE TABLE c (x INT REFERENCES p, y INT, CONSTRAINT f FOREIGN KEY (y) REFERENCES p (id))",
        "-- @reconciler rename TABLE p -> \"My q\"\nCREATE TABLE a (v INT); CREATE TABLE \"My q\" (id INTEGER PRIMARY KEY, k INT, r INT REFERENCES \"My q\" (id)); CREATE INDEX i ON \"My q\" (k); CREATE TABLE c (x INT REFERENCES \"My q\", y INT, CONSTRAINT f FOREIGN KEY (y) REFERENCES \"My q\" (id))", 1],
    ["CREATE TABLE a (Val INT); CREATE INDEX i ON a (val)",
        "-- @reconciler rename COLUMN a.Val -> Num\nCREATE TABLE a (Num INT); CREATE INDEX i ON a (num)", 1],
    ["CREATE TABLE a (v INT, k INT); CREATE INDEX i ON a (v); CREATE INDEX j ON a (k, v)",
        "-- @reconciler rename COLUMN a.v -> w\nCREATE TABLE a (w INT, k INT); CREATE INDEX i ON a (\"w\"); CREATE INDEX j ON a (k, w)", 3],
] as const) {
    for (const prune of [false, true]) {
        test("what uses a renamed column is not built again" + (prune ? " under prune: " : ": ")
                + after, async () => {
            const { report, error, query } = await migrate(before + "; INSERT INTO a DEFAULT VALUES",
                    after, ReconcilePolicy.defaults().withPrune(prune));
            assert.equal(report?.applied.length, changes, String(error
                    ?? report!.applied.map(c => c.statements).join("\n")));
            assert.deepEqual(report!.unexpected, []);
            const sql = query("SELECT group_concat(sql, '; ') FROM sqlite_schema")[0]![0] as string;
            assert.deepEqual((await planned(sql, after)).changes, []);
        });
    }
}

test("a new column warns of a table rewrite exactly when there is one", async t => {
    const page = 4096;
    for (const [definition, rewrites, validates] of [
        ["int", false, false],
        ["int DEFAULT 5", false, false],
        ["text NOT NULL DEFAULT 'x'", false, false],
        ["int REFERENCES t(id)", false, false],
        ["int GENERATED ALWAYS AS (id * 2) VIRTUAL", false, false],
        ["int CHECK (c > 0)", false, true],
        ["int NOT NULL DEFAULT 1 CHECK (c > 0)", false, true],
        ["int GENERATED ALWAYS AS (id * 2) VIRTUAL NOT NULL", false, true],
        ["int GENERATED ALWAYS AS (id * 2) STORED", true, false],
        ["text DEFAULT CURRENT_TIMESTAMP", true, false],
    ] as const) {
        const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
        t.after(() => rmSync(dir, { recursive: true, force: true }));
        const file = join(dir, "test.db");
        const seed = new DatabaseSync(file);
        seed.exec("PRAGMA page_size = " + page + "; CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT);"
                + " WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM n WHERE x < 5000)"
                + " INSERT INTO t SELECT x, 'padding padding padding ' || x FROM n");
        seed.close();
        const before = readFileSync(file);
        const run = SchemaReconciler.builder().dataSource(new SqliteDataSource(file)).namespace("main")
                .dialect(dialect).policy(ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                .desiredState(DesiredState.ofScript(
                        "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, c " + definition + ")")).build();
        const plan = await run.plan();
        await run.apply(plan);
        const after = readFileSync(file);
        let changed = 0;
        for (let at = 0; at < before.length; at += page) {
            changed += before.subarray(at, at + page).equals(after.subarray(at, at + page)) ? 0 : 1;
        }
        assert.equal(changed > before.length / page / 2 || after.length > before.length * 1.5,
                rewrites, definition + ": " + changed + " pages changed");
        assert.equal(plan.changes.some(c => c.hazard.rewritesTable), rewrites, definition);
        assert.equal(plan.changes.some(c => c.hazard.validatesRows), validates, definition);
    }
});

test("any other change warns of a table rewrite exactly when there is one", async t => {
    const page = 4096;
    for (const [name, desired, checks] of [
        ["rename a table",
            "CREATE TABLE u(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
        ["rename a column",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, q TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
        ["set NOT NULL",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT NOT NULL, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            true],
        ["drop NOT NULL",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
        ["add a check",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0), CONSTRAINT j CHECK (n > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            true],
        ["change a check",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id >= 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            true],
        ["drop a check",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
        ["change an index",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(b); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
        ["drop an index",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT);  CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
        ["change a view",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT b FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
        ["change a trigger",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 2; END;",
            false],
        ["drop a table",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0));",
            false],
        ["drop a virtual column",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
        ["drop a column",
            "CREATE TABLE t(id INTEGER PRIMARY KEY, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
            false],
    ] as const) {
        const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
        t.after(() => rmSync(dir, { recursive: true, force: true }));
        const file = join(dir, "test.db");
        const seed = new DatabaseSync(file);
        seed.exec("PRAGMA page_size = " + page + "; CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;"
                + " WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM n WHERE x < 5000)"
                + " INSERT INTO t SELECT x, 'padding padding padding ' || x, 1 FROM n");
        seed.close();
        const before = readFileSync(file);
        const builder = SchemaReconciler.builder().dataSource(new SqliteDataSource(file)).namespace("main")
                .dialect(dialect).desiredState(DesiredState.ofScript(desired))
                .policy(ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY));
        if (name === "rename a table") {
            builder.rename(new ObjectId(ObjectKind.TABLE, "t"), new ObjectId(ObjectKind.TABLE, "u"));
        } else if (name === "rename a column") {
            builder.rename(new ObjectId(ObjectKind.COLUMN, "p", "t"), new ObjectId(ObjectKind.COLUMN, "q", "t"));
        }
        const run = builder.build();
        const plan = await run.plan();
        await run.apply(plan);
        const after = readFileSync(file);
        let changed = 0;
        for (let at = 0; at < before.length; at += page) {
            changed += before.subarray(at, at + page).equals(after.subarray(at, at + page)) ? 0 : 1;
        }
        // an older SQLite rebuilds the table for NOT NULL and CHECK
        const rewrites = changed > before.length / page / 2 || after.length > before.length * 1.5;
        assert.equal(plan.changes.some(c => c.hazard.rewritesTable), rewrites,
                name + ": " + changed + " pages changed");
        assert.equal(plan.changes.some(c => c.hazard.validatesRows), checks && !rewrites, name);
        if (name === "drop a column" || name.startsWith("rename")) {
            assert.equal(rewrites, name === "drop a column", name);
        }
    }
});
