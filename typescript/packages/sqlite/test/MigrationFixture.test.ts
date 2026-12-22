import assert from "node:assert/strict";
import { test } from "node:test";
import { DatabaseSync } from "node:sqlite";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { Decision, DesiredState, ObjectId, ObjectKind, ReconcilePolicy, SchemaReconciler }
        from "@epicquest-studios/schema-reconciler-core";
import { SqliteDataSource, SqliteDialect } from "../src/index.ts";

/** The shared migrations: each starts at "actual" and must converge on "desired". */
const FIXTURE = readFileSync(new URL(
        "../../../../java/fixtures/migrations/sqlite.sql", import.meta.url), "utf8");
const POLICY = ReconcilePolicy.defaults().withPrune(true).withAdditive(Decision.APPLY)
        .withRebuild(Decision.APPLY).withDestructive(Decision.APPLY).withUnsupported(Decision.FAIL);

function idOf(kind: string, name: string): ObjectId {
    const dot = name.indexOf(".");
    return dot < 0 ? new ObjectId(kind as ObjectKind, name)
            : new ObjectId(kind as ObjectKind, name.substring(dot + 1), name.substring(0, dot));
}

for (const block of FIXTURE.split(/^-- case: /m).slice(1)) {
    const [head, rest] = block.split(/^-- actual$/m) as [string, string];
    const [actual, desired] = rest.split(/^-- desired$/m) as [string, string];
    const lines = head.trim().split("\n");
    test(lines[0]!, async () => {
        const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
        const file = join(dir, "test.db");
        try {
            const seed = new DatabaseSync(file);
            seed.exec(actual);
            seed.close();
            const run = () => {
                const builder = SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
                        .namespace("main").dialect(new SqliteDialect()).policy(POLICY)
                        .desiredState(DesiredState.ofScript(desired));
                for (const line of lines) {
                    const hint = /^-- rename: (\S+) (\S+) -> (\S+)$/.exec(line);
                    if (hint !== null) {
                        builder.rename(idOf(hint[1]!, hint[2]!), idOf(hint[1]!, hint[3]!));
                    }
                }
                return builder.build().reconcile();
            };
            assert.equal((await run()).outcome, "RECONCILED");
            assert.deepEqual((await run()).applied.map(c => c.reason), []);
            const check = new DatabaseSync(file);
            for (const line of lines) {
                const expectation = /^-- check: (.*) => (.*)$/.exec(line);
                if (expectation !== null) {
                    const row = check.prepare(expectation[1]!).get()!;
                    assert.equal(String(Object.values(row)[0]), expectation[2]!);
                }
            }
            check.close();
        } finally {
            rmSync(dir, { recursive: true, force: true });
        }
    });
}

test("the shared schema has the shared fingerprint", async () => {
    const fixture = (name: string) => readFileSync(new URL(
            "../../../../java/fixtures/fingerprint/" + name, import.meta.url), "utf8");
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    try {
        const plan = await SchemaReconciler.builder()
                .dataSource(new SqliteDataSource(join(dir, "test.db"))).namespace("main")
                .dialect(new SqliteDialect())
                .desiredState(DesiredState.ofScript(fixture("sqlite-schema.sql"))).build().plan();
        assert.equal(plan.desiredFingerprint, fixture("sqlite-expected.txt").trim());
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
});

test("a rebuild copies the columns in name order", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    try {
        const file = join(dir, "test.db");
        const seed = new DatabaseSync(file);
        seed.exec("CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT)");
        seed.close();
        const plan = await SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
                .namespace("main").dialect(new SqliteDialect()).desiredState(DesiredState.ofScript(
                        "CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER)")).build().plan();
        assert.match(plan.toSql(), /INSERT OR ABORT INTO [^(]* \("a", "id"\) SELECT "a", "id"/);
        const replaced = await SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
                .namespace("main").dialect(new SqliteDialect()).desiredState(DesiredState.ofScript(
                        "CREATE TABLE t (d INTEGER, c INTEGER)")).policy(POLICY).build().plan();
        assert.match(replaced.changes[0]!.reason, /drops column a, id\)$/);
        assert.match(replaced.toSql(), /INSERT OR ABORT INTO [^(]* \(rowid\) SELECT rowid FROM/);
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
});

test("a saved plan with a rename and a rebuild keeps the renamed column's data", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rcl-sqlite-"));
    try {
        const file = join(dir, "test.db");
        const seed = new DatabaseSync(file);
        seed.exec("CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT, b TEXT);"
                + " INSERT INTO t VALUES (1, 'kept', '7')");
        seed.close();
        const build = () => SchemaReconciler.builder().dataSource(new SqliteDataSource(file))
                .namespace("main").dialect(new SqliteDialect())
                // approves rebuilding the table, not dropping a column
                .policy(ReconcilePolicy.defaults()
                        .withDestructiveCategory("table:alter", Decision.APPLY))
                .rename(idOf("COLUMN", "t.a"), idOf("COLUMN", "t.c"))
                .desiredState(DesiredState.ofScript(
                        "CREATE TABLE t (id INTEGER PRIMARY KEY, c TEXT, b INTEGER)")).build();
        const saved = (await build().plan()).toJson();
        assert.equal((await build().applyJson(saved)).outcome, "RECONCILED");
        const check = new DatabaseSync(file);
        assert.deepEqual({ ...check.prepare("SELECT * FROM t").get() }, { id: 1, c: "kept", b: 7 });
        check.close();
    } finally {
        rmSync(dir, { recursive: true, force: true });
    }
});
