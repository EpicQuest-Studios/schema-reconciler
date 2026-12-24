import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { describe, it } from "node:test";
import { Decision, DesiredState, DesiredStateException, DifferenceType, Duration,
        IllegalArgumentError, LockLevel, MultiNamespaceReconciler,
        ObjectId, ObjectKind,
        PlanningException, ApplyException, PolicyViolationException,
        ReconcileOutcome, ReconcilePolicy,
        ReconcilePlan, SchemaReconciler,
        StalePlanException, ChangeAction, ChangeSafety,
        type SqlConnection, type SqlDataSource }
        from "@epicquest-studios/schema-reconciler-core";
import { PostgreSqlDialect } from "../src/PostgreSqlDialect.ts";
import { PgHookStore } from "../src/PgHookStore.ts";
import * as PgQueries from "../src/internal/PgQueries.ts";
import { PgTestDataSource, available, database, execute } from "./PgTestDatabase.ts";

/**
 * End-to-end coverage of the spec 5.5/5.6 features on a live PostgreSQL:
 * the prune policy, JSON plans and applyJson, hazard metadata, concurrent
 * index builds and rename hints — plus 3.7 multi-namespace reconcile and
 * the namespace's own nspacl/nspowner objects (A.5).
 */

const dbUp = await available();
const ds = new PgTestDataSource();
const dialect = new PostgreSqlDialect();

const RUN_ID = process.hrtime.bigint().toString(16);
let sequence = 0;

async function namespace(): Promise<string> {
    const name = "feat_" + RUN_ID + "_" + (++sequence);
    await execute(ds, "CREATE SCHEMA " + dialect.quoteIdentifier(name));
    return name;
}

async function drop(ns: string): Promise<void> {
    try {
        await execute(ds, "DROP SCHEMA " + dialect.quoteIdentifier(ns)
                + " CASCADE");
    } catch { /* cleanup best effort */ }
}

function reconciler(ns: string, script: string,
        policy = ReconcilePolicy.defaults()) {
    return SchemaReconciler.builder().dataSource(ds).namespace(ns)
            .desiredState(DesiredState.ofScript(script)).dialect(dialect)
            .policy(policy);
}

async function rejects(p: Promise<unknown>,
        ctor: new (...a: never[]) => Error): Promise<Error> {
    try {
        await p;
    } catch (e) {
        assert.ok(e instanceof ctor, "expected " + ctor.name + ", got " + e);
        return e;
    }
    assert.fail("expected " + ctor.name);
}

async function tableExists(ns: string, name: string): Promise<boolean> {
    const c = await ds.connect();
    try {
        const rows = await c.query<{ ok: boolean }>(
                "SELECT to_regclass($1) IS NOT NULL AS ok",
                [dialect.quoteIdentifier(ns) + "."
                        + dialect.quoteIdentifier(name)]);
        return rows[0]!.ok;
    } finally {
        await c.close();
    }
}

async function columnExists(ns: string, table: string,
        column: string): Promise<boolean> {
    const c = await ds.connect();
    try {
        const rows = await c.query<{ ok: boolean }>(
                "SELECT EXISTS (SELECT 1 FROM pg_attribute a"
                        + " JOIN pg_class r ON r.oid = a.attrelid"
                        + " JOIN pg_namespace n ON n.oid = r.relnamespace"
                        + " WHERE n.nspname = $1 AND r.relname = $2"
                        + " AND a.attname = $3 AND NOT a.attisdropped) AS ok",
                [ns, table, column]);
        return rows[0]!.ok;
    } finally {
        await c.close();
    }
}

describe("FeatureE2ETest", {
    skip: !dbUp ? "no PostgreSQL test database" : false,
}, () => {

    // ---- 5.5 prune --------------------------------------------------------

    it("prune drops an unexpected table", async () => {
        const ns = await namespace();
        try {
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".keep (id int); CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".stray (id int)");
            const script = "CREATE TABLE ${namespace}.keep (id int)";
            const policy = ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY);
            const report = await reconciler(ns, script, policy)
                    .build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(!(await tableExists(ns, "stray")));
            assert.ok(report.applied.some(c => c.action === ChangeAction.DROP
                    && c.target.kind === ObjectKind.TABLE
                    && c.target.name === "stray"
                    && c.safety === ChangeSafety.DESTRUCTIVE));
        } finally {
            await drop(ns);
        }
    });

    it("prune renders DROP COLUMN for an unexpected column on an"
            + " expected table", async () => {
        const ns = await namespace();
        try {
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".t (a int, b text)");
            const script = "CREATE TABLE ${namespace}.t (a int)";
            const policy = ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY);
            const report = await reconciler(ns, script, policy)
                    .build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(!(await columnExists(ns, "t", "b")));
            const drop = report.applied.find(c => c.action === ChangeAction.DROP
                    && c.target.kind === ObjectKind.COLUMN);
            assert.ok(drop !== undefined);
            assert.ok(drop.statements[0]!.includes("DROP COLUMN"),
                    String(drop.statements[0]));
        } finally {
            await drop(ns);
        }
    });

    it("without prune an unexpected table is only reported", async () => {
        const ns = await namespace();
        try {
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".stray (id int)");
            const script = "CREATE TABLE ${namespace}.keep (id int)";
            const report = await reconciler(ns, script).build().reconcile();
            assert.ok(await tableExists(ns, "stray"));
            assert.ok(report.unexpected.some(d => d.id.name === "stray"));
        } finally {
            await drop(ns);
        }
    });

    // ---- machine-readable plans ---------------------------------------------

    it("toJson/fromJson round-trips and applyJson applies", async () => {
        const ns = await namespace();
        try {
            const script = "CREATE TABLE ${namespace}.t (id int)";
            const plan = await reconciler(ns, script).build().plan();
            const json = plan.toJson();
            const restored = ReconcilePlan.fromJson(json);
            assert.equal(restored.toJson(), json);
            const report = await reconciler(ns, script).build()
                    .applyJson(json);
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(await tableExists(ns, "t"));
        } finally {
            await drop(ns);
        }
    });

    it("applyJson rejects a stale plan", async () => {
        const ns = await namespace();
        try {
            const script = "CREATE TABLE ${namespace}.t (id int)";
            const plan = await reconciler(ns, script).build().plan();
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".later (id int)");
            await rejects(reconciler(ns, script).build()
                    .applyJson(plan.toJson()), StalePlanException as never);
        } finally {
            await drop(ns);
        }
    });

    it("fromJson rejects malformed input", () => {
        assert.throws(() => ReconcilePlan.fromJson("not json"),
                IllegalArgumentError);
        assert.throws(() => ReconcilePlan.fromJson("{}"),
                IllegalArgumentError);
    });

    // ---- 5.6 concurrent indexes ----------------------------------------------

    it("concurrentIndexes emits CREATE INDEX CONCURRENTLY"
            + " non-transactionally", async () => {
        const ns = await namespace();
        try {
            const script = "CREATE TABLE ${namespace}.t (id int);"
                    + " CREATE INDEX i ON ${namespace}.t (id)";
            const report = await reconciler(ns, script)
                    .concurrentIndexes(true).build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            const index = report.applied.find(
                    c => c.target.kind === ObjectKind.INDEX);
            assert.ok(index !== undefined);
            assert.equal(index.nonTransactional, true);
            assert.equal(index.hazard.lockLevel,
                    LockLevel.SHARE_UPDATE_EXCLUSIVE);
            assert.ok(index.statements[0]!.includes("INDEX CONCURRENTLY"),
                    String(index.statements[0]));
            assert.equal((await reconciler(ns, script)
                    .concurrentIndexes(true).build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    it("an index on a partitioned parent stays transactional", async () => {
        const ns = await namespace();
        try {
            const script = "CREATE TABLE p (id int) PARTITION BY RANGE (id);"
                    + " CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (1) TO (10);"
                    + " CREATE INDEX i ON p (id)";
            const report = await reconciler(ns, script).concurrentIndexes(true)
                    .build().reconcile();
            const index = report.applied.find(c => c.target.kind === ObjectKind.INDEX);
            assert.ok(index !== undefined);
            assert.equal(index.nonTransactional, false);
            assert.ok(!index.statements[0]!.includes("CONCURRENTLY"));
            assert.equal((await reconciler(ns, script).concurrentIndexes(true)
                    .build().reconcile()).outcome, ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    it("concurrentIndexes off keeps plain CREATE INDEX", async () => {
        const ns = await namespace();
        try {
            const script = "CREATE TABLE ${namespace}.t (id int);"
                    + " CREATE INDEX i ON ${namespace}.t (id)";
            const report = await reconciler(ns, script).build().reconcile();
            const index = report.applied.find(
                    c => c.target.kind === ObjectKind.INDEX);
            assert.ok(index !== undefined);
            assert.equal(index.nonTransactional, false);
            assert.ok(!index.statements[0]!.includes("CONCURRENTLY"));
        } finally {
            await drop(ns);
        }
    });


    it("an invalid index is detected as drifted and rebuilt concurrently",
            async () => {
        const ns = await namespace();
        try {
            const qNs = dialect.quoteIdentifier(ns);
            await execute(ds, "CREATE TABLE " + qNs + ".t (x int);"
                    + " INSERT INTO " + qNs + ".t VALUES (1), (1)");
            await assert.rejects(() => execute(ds,
                    "CREATE UNIQUE INDEX CONCURRENTLY idx ON " + qNs + ".t (x)"));
            const invalid = await ds.connect();
            try {
                const rows = await invalid.query<{ valid: boolean }>(
                        "SELECT i.indisvalid AS valid FROM pg_index i"
                                + " JOIN pg_class c ON c.oid = i.indexrelid"
                                + " JOIN pg_namespace n ON n.oid = c.relnamespace"
                                + " WHERE n.nspname = $1 AND c.relname = 'idx'",
                        [ns]);
                assert.equal(rows[0]?.valid, false,
                        "the failed concurrent build must leave an invalid index");
            } finally {
                await invalid.close();
            }
            // make the unique build possible again; the invalid index itself
            // does not enforce anything
            await execute(ds, "DELETE FROM " + qNs + ".t WHERE ctid IN"
                    + " (SELECT ctid FROM " + qNs + ".t LIMIT 1)");

            const script = "CREATE TABLE ${namespace}.t (x int);"
                    + " CREATE UNIQUE INDEX idx ON ${namespace}.t (x)";
            const plan = await reconciler(ns, script)
                    .concurrentIndexes(true).build().plan();
            const difference = plan.differences.find(d =>
                    d.id.kind === ObjectKind.INDEX && d.id.name === "idx");
            assert.ok(difference !== undefined, "index difference missing");
            assert.equal(difference.type, DifferenceType.DRIFTED);

            const report = await reconciler(ns, script)
                    .concurrentIndexes(true).build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(report.applied.some(c => c.target.kind === ObjectKind.INDEX
                    && c.action === ChangeAction.DROP && c.nonTransactional));
            assert.ok(report.applied.some(c => c.target.kind === ObjectKind.INDEX
                    && c.action === ChangeAction.CREATE && c.nonTransactional));
            const valid = await ds.connect();
            try {
                const rows = await valid.query<{ valid: boolean }>(
                        "SELECT i.indisvalid AS valid FROM pg_index i"
                                + " JOIN pg_class c ON c.oid = i.indexrelid"
                                + " JOIN pg_namespace n ON n.oid = c.relnamespace"
                                + " WHERE n.nspname = $1 AND c.relname = 'idx'",
                        [ns]);
                assert.equal(rows[0]?.valid, true);
            } finally {
                await valid.close();
            }
            assert.equal((await reconciler(ns, script)
                    .concurrentIndexes(true).build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    it("the session advisory lock survives the concurrent-index commit",
            async () => {
        const ns = await namespace();
        const lockAvailable = async (): Promise<boolean> => {
            const c = await ds.connect();
            try {
                const keySql = "hashtextextended("
                        + "'studio.epicquest.schema.reconciler:'"
                        + " || current_database() || ':' || $1, 0)";
                const tried = await c.query<{ ok: boolean }>(
                        "SELECT pg_try_advisory_lock(" + keySql + ") AS ok",
                        [ns]);
                const available = tried[0]!.ok;
                if (available) {
                    await c.query("SELECT pg_advisory_unlock(" + keySql + ")",
                            [ns]);
                }
                return available;
            } finally {
                await c.close();
            }
        };
        try {
            let availableDuringConcurrentPhase: boolean | undefined;
            const script = "CREATE TABLE ${namespace}.t (id int);"
                    + " CREATE INDEX i ON ${namespace}.t (id)";
            const report = await reconciler(ns, script)
                    .concurrentIndexes(true)
                    .listener({
                        applying: async change => {
                            if (change.target.kind === ObjectKind.INDEX
                                    && change.action === ChangeAction.CREATE
                                    && change.nonTransactional) {
                                availableDuringConcurrentPhase =
                                        await lockAvailable();
                            }
                        },
                    })
                    .build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.equal(availableDuringConcurrentPhase, false,
                    "the namespace lock must still be held after the"
                    + " intermediate commit");
            assert.equal(await lockAvailable(), true,
                    "the namespace lock must be released when the run ends");
        } finally {
            await drop(ns);
        }
    });

    // ---- 5.5.1 rename hints ---------------------------------------------------

    it("builder rename turns a drop+create into ALTER ... RENAME",
            async () => {
        const ns = await namespace();
        try {
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".old (id int)");
            const script = "CREATE TABLE ${namespace}.new (id int)";
            const report = await reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.TABLE, "old"),
                            new ObjectId(ObjectKind.TABLE, "new"))
                    .build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(await tableExists(ns, "new"));
            assert.ok(!(await tableExists(ns, "old")));
            assert.ok(report.applied.some(c => c.action === ChangeAction.ALTER
                    && c.statements[0]!.includes("RENAME TO")));
            assert.equal((await reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.TABLE, "old"),
                            new ObjectId(ObjectKind.TABLE, "new"))
                    .build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    for (const [what, before, script] of [
        ["column", "CREATE TABLE a (id serial, v int)",
            "-- @reconciler rename COLUMN a.id -> ident\nCREATE TABLE a (ident serial, v int)"],
        ["table", "CREATE TABLE a (id serial PRIMARY KEY, v int)",
            "-- @reconciler rename TABLE a -> b\nCREATE TABLE b (id serial PRIMARY KEY, v int)"],
    ] as const) {
        it("a " + what + " rename brings its automatic names along, and ids go on", async () => {
            const ns = await namespace();
            try {
                await reconciler(ns, before).build().reconcile();
                await execute(ds, `INSERT INTO "${ns}".a (v) VALUES (1), (2)`);
                assert.equal((await reconciler(ns, script).build().reconcile()).outcome, ReconcileOutcome.RECONCILED);
                assert.equal((await reconciler(ns, script).build().reconcile()).outcome,
                        ReconcileOutcome.UP_TO_DATE);
                const table = what === "table" ? "b" : "a";
                const c = await ds.connect();
                try {
                    const [row] = await c.query<{ id: number }>(`INSERT INTO "${ns}".${table} (v)`
                            + ` VALUES (3) RETURNING ${what === "table" ? "id" : "ident"} AS id`);
                    assert.equal(row!.id, 3);
                } finally {
                    await c.close();
                }
            } finally {
                await drop(ns);
            }
        });
    }

    it("a table rename names the hint that an automatic name with another definition needs", async () => {
        const ns = await namespace();
        try {
            await reconciler(ns, "CREATE TABLE a (id int PRIMARY KEY, v int NOT NULL)").build().reconcile();
            const e = await rejects(reconciler(ns, "-- @reconciler rename TABLE a -> b\n"
                    + "CREATE TABLE b (id int, v int, PRIMARY KEY (id, v))").build().plan(), PlanningException);
            assert.match(e.message, /add "-- @reconciler rename PRIMARY_KEY a\.a_pkey -> b\.b_pkey"$/);
        } finally {
            await drop(ns);
        }
    });

    it("a table rename names the hint for a sequence that its column does not own", async () => {
        const table = (t: string, owned: boolean) => owned ? `CREATE TABLE ${t} (id serial, v int)`
                : `CREATE SEQUENCE ${t}_id_seq AS integer;`
                        + ` CREATE TABLE ${t} (id int NOT NULL DEFAULT nextval('${t}_id_seq'), v int)`;
        const policy = ReconcilePolicy.defaults().withDestructive(Decision.APPLY);
        for (const [before, after] of [[true, false], [false, true], [false, false]] as const) {
            for (const [answer, id] of [["rename SEQUENCE a_id_seq -> b_id_seq", 3], ["retire SEQUENCE a_id_seq", 1]] as const) {
                const ns = await namespace();
                try {
                    await reconciler(ns, table("a", before)).build().reconcile();
                    await execute(ds, `INSERT INTO "${ns}".a (v) VALUES (1), (2)`);
                    const script = "-- @reconciler rename TABLE a -> b\n" + table("b", after);
                    const e = await rejects(reconciler(ns, script).build().plan(), PlanningException);
                    assert.match(e.message, /add "-- @reconciler rename SEQUENCE a_id_seq -> b_id_seq"$/);
                    const answered = "-- @reconciler " + answer + "\n" + script;
                    await reconciler(ns, answered, policy).build().reconcile();
                    assert.equal((await reconciler(ns, table("b", after)).build().reconcile()).outcome,
                            ReconcileOutcome.UP_TO_DATE);
                    const c = await ds.connect();
                    try {
                        const [row] = await c.query<{ id: number }>(
                                `INSERT INTO "${ns}".b (v) VALUES (3) RETURNING id`);
                        assert.equal(row!.id, id, answer);
                    } finally {
                        await c.close();
                    }
                } finally {
                    await drop(ns);
                }
            }
        }
    });

    it("a renamed index that also changes keeps a comment the script does not have", async () => {
        for (const [script, index] of [
            ["-- @reconciler rename INDEX t.i -> j\nCREATE TABLE t (a int, b int); CREATE INDEX j ON t (a, b)", "j"],
            ["-- @reconciler rename TABLE t -> u\nCREATE TABLE u (a int, b int); CREATE INDEX i ON u (a, b)", "i"],
        ] as const) {
            const ns = await namespace();
            try {
                await reconciler(ns, "CREATE TABLE t (a int, b int); CREATE INDEX i ON t (a);"
                        + " COMMENT ON INDEX i IS 'kept'").build().reconcile();
                assert.equal((await reconciler(ns, script).build().reconcile()).outcome,
                        ReconcileOutcome.RECONCILED);
                const c = await ds.connect();
                try {
                    const [row] = await c.query<{ comment: string }>(
                            `SELECT obj_description('"${ns}".${index}'::regclass) AS comment`);
                    assert.equal(row!.comment, "kept");
                } finally {
                    await c.close();
                }
            } finally {
                await drop(ns);
            }
        }
    });

    it("texts that name a renamed table are changed with it", async () => {
        const ns = await namespace();
        const after = "-- @reconciler rename TABLE a -> b\n-- @reconciler rename ROUTINE f() -> g()\n"
                + "CREATE TABLE b (id int); COMMENT ON TABLE b IS 'see ${namespace}.b';"
                + " CREATE FUNCTION g() RETURNS bigint LANGUAGE sql AS 'SELECT count(*) FROM ${namespace}.b'";
        try {
            await reconciler(ns, "CREATE TABLE a (id int); COMMENT ON TABLE a IS 'see ${namespace}.a';"
                    + " CREATE FUNCTION f() RETURNS bigint LANGUAGE sql AS 'SELECT count(*) FROM ${namespace}.a'").build().reconcile();
            assert.equal((await reconciler(ns, after).build().reconcile()).outcome,
                    ReconcileOutcome.RECONCILED);
            assert.equal((await reconciler(ns, after).build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    it("what uses a renamed column is not built again", async () => {
        for (const [before, after, changes] of [
            ["CREATE TABLE t (v text, \"My c\" int); CREATE INDEX i ON t (v); CREATE UNIQUE INDEX j ON t (lower(v), \"My c\") WHERE v <> 'v'",
                "-- @reconciler rename COLUMN t.v -> \"$w\"\n-- @reconciler rename COLUMN t.\"My c\" -> c\nCREATE TABLE t (\"$w\" text, c int); CREATE INDEX i ON t (\"$w\"); CREATE UNIQUE INDEX j ON t (lower(\"$w\"), c) WHERE \"$w\" <> 'v'", 2],
            ["CREATE TABLE t (v int, k int, r int4range, CONSTRAINT p PRIMARY KEY (v), CONSTRAINT u UNIQUE (k, v), CONSTRAINT c CHECK (v > 0), CONSTRAINT x EXCLUDE USING gist (r WITH &&)); CREATE TABLE s (v int, CONSTRAINT f FOREIGN KEY (v) REFERENCES t (v))",
                "-- @reconciler rename COLUMN t.v -> w\n-- @reconciler rename COLUMN t.r -> q\nCREATE TABLE t (w int, k int, q int4range, CONSTRAINT p PRIMARY KEY (w), CONSTRAINT u UNIQUE (k, w), CONSTRAINT c CHECK (w > 0), CONSTRAINT x EXCLUDE USING gist (q WITH &&)); CREATE TABLE s (v int, CONSTRAINT f FOREIGN KEY (v) REFERENCES t (w))", 2],
            ["CREATE TABLE t (btree int); CREATE INDEX i ON t (btree)",
                "-- @reconciler rename COLUMN t.btree -> b\nCREATE TABLE t (b int); CREATE INDEX i ON t (b)", 1],
            ["CREATE TABLE t (v int, g int GENERATED ALWAYS AS (v * 2) STORED)",
                "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int, g int GENERATED ALWAYS AS (w * 2) STORED)", 1],
            ["CREATE TABLE t (v int, k int) PARTITION BY RANGE (v); CREATE TABLE p PARTITION OF t FOR VALUES FROM (0) TO (9) PARTITION BY LIST (k); CREATE TABLE q PARTITION OF p FOR VALUES IN (1); CREATE INDEX i ON p (k, v)",
                "-- @reconciler rename COLUMN t.v -> w\n-- @reconciler rename COLUMN t.k -> l\nCREATE TABLE t (w int, l int) PARTITION BY RANGE (w); CREATE TABLE p PARTITION OF t FOR VALUES FROM (0) TO (9) PARTITION BY LIST (l); CREATE TABLE q PARTITION OF p FOR VALUES IN (1); CREATE INDEX i ON p (l, w)", 2],
            ["CREATE TABLE t (v int UNIQUE, CHECK (v > 0)); CREATE TABLE s (r int REFERENCES t (v))",
                "-- @reconciler rename TABLE t -> u\n-- @reconciler rename COLUMN t.v -> u.w\n-- @reconciler rename UNIQUE t.t_v_key -> u.u_w_key\n-- @reconciler rename CHECK t.t_v_check -> u.u_w_check\nCREATE TABLE u (w int UNIQUE, CHECK (w > 0)); CREATE TABLE s (r int REFERENCES u (w))", 4],
            ["CREATE TABLE t (v int, k int); CREATE TABLE b (v int, q int); CREATE MATERIALIZED VIEW m AS SELECT v, k FROM t WHERE v > 0; CREATE UNIQUE INDEX i ON m (v); CREATE VIEW o AS SELECT m.v, b.q FROM m JOIN b ON m.v = b.v; CREATE VIEW n AS SELECT k FROM t WHERE v > 1",
                "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int, k int); CREATE TABLE b (v int, q int); CREATE MATERIALIZED VIEW m AS SELECT w, k FROM t WHERE w > 0; CREATE UNIQUE INDEX i ON m (w); CREATE VIEW o AS SELECT m.w, b.q FROM m JOIN b ON m.w = b.v; CREATE VIEW n AS SELECT k FROM t WHERE w > 1", 3],
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v) ON o TO PUBLIC",
                "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int, k int); CREATE VIEW o AS SELECT w, k FROM t; GRANT SELECT (w) ON o TO PUBLIC", 3],
            ["CREATE TABLE t (v int); CREATE VIEW o AS SELECT s.v FROM (SELECT v FROM t) s",
                "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int); CREATE VIEW o AS SELECT s.w FROM (SELECT w FROM t) s", 3],
            ["CREATE TABLE t (v int, k int); CREATE TABLE b (v int); CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN new; END'; CREATE TRIGGER g BEFORE UPDATE OF v, k ON t FOR EACH ROW WHEN (old.v <> new.v) EXECUTE FUNCTION f('v'); CREATE POLICY p ON t USING (v > 0 AND EXISTS (SELECT 1 FROM b WHERE b.v = t.v)); CREATE STATISTICS s ON k, v FROM t; CREATE STATISTICS x ON k, (k + v) FROM t",
                "-- @reconciler rename COLUMN t.v -> a\nCREATE TABLE t (a int, k int); CREATE TABLE b (v int); CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN new; END'; CREATE TRIGGER g BEFORE UPDATE OF a, k ON t FOR EACH ROW WHEN (old.a <> new.a) EXECUTE FUNCTION f('v'); CREATE POLICY p ON t USING (a > 0 AND EXISTS (SELECT 1 FROM b WHERE b.v = t.a)); CREATE STATISTICS s ON k, a FROM t; CREATE STATISTICS x ON k, (k + a) FROM t", 1],
            ["CREATE TABLE t (id serial PRIMARY KEY, v int UNIQUE CHECK (v > 0) REFERENCES t (id), k int, UNIQUE (v, k)); CREATE INDEX ON t (k, v)",
                "-- @reconciler rename TABLE t -> u\n-- @reconciler rename COLUMN t.v -> u.w\nCREATE TABLE u (id serial PRIMARY KEY, w int UNIQUE CHECK (w > 0) REFERENCES u (id), k int, UNIQUE (w, k)); CREATE INDEX ON u (k, w)", 9],
            ["CREATE TABLE t (v int UNIQUE)",
                "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int UNIQUE)", 2],
            ["CREATE TABLE t (v int, k int); CREATE INDEX i ON t (v); CREATE INDEX j ON t (k, v)",
                "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int, k int); CREATE UNIQUE INDEX i ON t (w); CREATE INDEX j ON t (k, w)", 3],
            ["CREATE TABLE t (a int, b int); CREATE STATISTICS s ON a, b FROM t",
                "-- @reconciler rename COLUMN t.a -> z\n-- @reconciler rename STATISTICS s -> \"R\"\nCREATE TABLE t (z int, b int); CREATE STATISTICS \"R\" ON z, b FROM t", 2],
            ["CREATE TABLE t (a int, b int); CREATE STATISTICS t_a_b_stat (mcv) ON a, b FROM t",
                "-- @reconciler rename COLUMN t.a -> z\nCREATE TABLE t (z int, b int); CREATE STATISTICS t_z_b_stat (mcv) ON z, b FROM t", 2],
            ["CREATE TABLE t (a int, b int); CREATE STATISTICS t_a_expr_stat ON a, (b + 1) FROM t",
                "-- @reconciler rename TABLE t -> u\n-- @reconciler rename COLUMN t.a -> u.c\nCREATE TABLE u (c int, b int); CREATE STATISTICS u_c_expr_stat ON c, (b + 1) FROM u", 3],
        ] as const) {
            const ns = await namespace();
            try {
                await reconciler(ns, before).build().reconcile();
                const { applied } = await reconciler(ns, after).build().reconcile();
                assert.equal(applied.length, changes, applied.map(c => c.statements).join("\n"));
                assert.equal((await reconciler(ns, after).build().reconcile()).outcome,
                        ReconcileOutcome.UP_TO_DATE);
            } finally {
                await drop(ns);
            }
        }
    });

    it("a new column warns of a table rewrite exactly when there is one", async () => {
        const ns = await namespace();
        try {
            const q = dialect.quoteIdentifier(ns);
            const cases: [string, boolean][] = [
                ["int", false],
                ["int DEFAULT 1", false],
                ["timestamptz DEFAULT now()", false],
                ["text DEFAULT lower('X')", false],
                ["int NOT NULL DEFAULT 1", false],
                ["plain_d", false],
                ["default_d", false],
                ["uuid DEFAULT gen_random_uuid()", true],
                ["timestamptz DEFAULT clock_timestamp()", true],
                ["bigint DEFAULT nextval('sq')", true],
                ["float8 DEFAULT 1 + random()", true],
                ["int GENERATED ALWAYS AS (id * 2) STORED", true],
                ["checked_d", true],
                ["checked_d NOT NULL DEFAULT 1", true],
                ["nested_d", true],
                ["volatile_d", true],
            ];
            const c = await ds.connect();
            try {
                if ((await c.metadata()).databaseMajorVersion >= 18) {
                    cases.push(["int GENERATED ALWAYS AS (id * 2) VIRTUAL", false]);
                }
                const types = "CREATE SEQUENCE sq;"
                        + "CREATE DOMAIN plain_d AS int;"
                        + "CREATE DOMAIN default_d AS int DEFAULT 5;"
                        + "CREATE DOMAIN checked_d AS int CHECK (VALUE > 0);"
                        + "CREATE DOMAIN nested_d AS checked_d;"
                        + "CREATE DOMAIN volatile_d AS float8 DEFAULT random();";
                const files = async () => new Map((await c.query<{ name: string, file: string }>(
                        "SELECT relname AS name, relfilenode::text AS file FROM pg_class"
                                + " WHERE relnamespace = $1::regnamespace AND relkind = 'r'", [q]))
                        .map(r => [r.name, r.file]));
                await c.execute("SET search_path = " + q + ";" + types
                        + cases.map((_, i) => "CREATE TABLE t" + i + " (id int);"
                                + "INSERT INTO t" + i + " VALUES (1), (2);").join(""));
                const before = await files();
                const run = reconciler(ns, types + cases.map(([def], i) =>
                        "CREATE TABLE t" + i + " (id int, c " + def + ");").join("")).build();
                const plan = await run.plan();
                await run.apply(plan);
                const after = await files();
                for (const [i, [def, rewrites]] of cases.entries()) {
                    const change = plan.changes.find(x => x.target.parent === "t" + i)!;
                    assert.equal(before.get("t" + i) !== after.get("t" + i), rewrites, def);
                    assert.equal(change.hazard.rewritesTable, rewrites, def);
                }
            } finally {
                await c.close();
            }
        } finally {
            await drop(ns);
        }
    });

    it("the relations query does not scan pg_type for every relation", async () => {
        const c = await ds.connect();
        try {
            // pg_type has no index on typrelid, so a lookup by it reads the whole table
            const plan = await c.query("EXPLAIN " + PgQueries.get("relations")
                    .replaceAll("$1", "'pg_catalog'"));
            assert.doesNotMatch(JSON.stringify(plan), /pg_type/);
        } finally {
            await c.close();
        }
    });

    it("column grants follow a recreated view and a renamed column", async () => {
        for (const [before, after, prune, grants] of [
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v, k) ON o TO PUBLIC",
                "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k FROM t", false, ["PRIVILEGES o.k"]],
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v, k) ON o TO PUBLIC",
                "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k FROM t", true, []],
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v) ON o TO PUBLIC",
                "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k AS \"x, \"\"v\"\", v int\" FROM t", false, []],
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v AS \"a \"\", b\", k FROM t; GRANT SELECT (\"a \"\", b\") ON o TO PUBLIC",
                "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k, v AS \"a \"\", b\" FROM t", false, ["PRIVILEGES o.a \", b"]],
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; CREATE VIEW p AS SELECT v, k FROM o; GRANT SELECT (v) ON p TO PUBLIC",
                "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k FROM t; CREATE VIEW p AS SELECT k FROM o", false, []],
            ["CREATE TABLE t (v int, k int); CREATE MATERIALIZED VIEW o AS SELECT v, k FROM t; GRANT SELECT (v) ON o TO PUBLIC",
                "CREATE TABLE t (v int, k int); CREATE MATERIALIZED VIEW o AS SELECT k FROM t; GRANT SELECT (k) ON o TO PUBLIC", true, []],
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v) ON o TO PUBLIC",
                "-- @reconciler rename VIEW o -> n\nCREATE TABLE t (v int, k int); CREATE VIEW n AS SELECT v, k FROM t", true, []],
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v AS o, k FROM t; GRANT SELECT (o, k) ON o TO PUBLIC",
                "-- @reconciler rename VIEW o -> n\nCREATE TABLE t (v int, k int); CREATE VIEW n AS SELECT v AS o FROM t", false, ["PRIVILEGES n.o"]],
            ["CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v AS o, k FROM t; GRANT SELECT (o, k) ON o TO PUBLIC",
                "-- @reconciler rename VIEW o -> n\nCREATE TABLE t (v int, k int); CREATE VIEW n AS SELECT v AS o FROM t", true, []],
            ["CREATE TABLE o (o int, k int); GRANT SELECT (o) ON o TO PUBLIC; COMMENT ON COLUMN o.o IS 'c'",
                "-- @reconciler rename COLUMN o.o -> p\nCREATE TABLE o (p int, k int)", true, []],
        ] as const) {
            const ns = await namespace();
            const policy = ReconcilePolicy.defaults().withDestructive(Decision.APPLY).withPrune(prune);
            try {
                await reconciler(ns, before).build().reconcile();
                await reconciler(ns, after).policy(policy).build().reconcile();
                const again = await reconciler(ns, after).policy(policy).build().plan();
                assert.deepEqual(again.changes, []);
                assert.deepEqual(again.differences.map(d => d.id.toString()), grants, after);
            } finally {
                await drop(ns);
            }
        }
    });

    it("the warning names only unexpected objects that are still there", async t => {
        const warn = t.mock.method(console, "warn", () => {});
        for (const [before, after, left] of [
            ["GRANT USAGE ON SCHEMA ${namespace} TO pg_monitor; CREATE TABLE t (v int); "
                    + "CREATE VIEW w AS SELECT 1 AS a; CREATE SEQUENCE q; "
                    + "CREATE TYPE e AS ENUM ('a'); "
                    + "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'; "
                    + "GRANT SELECT ON t, w, q TO PUBLIC; GRANT USAGE ON TYPE e TO pg_monitor; "
                    + "GRANT EXECUTE ON FUNCTION f() TO pg_monitor; CREATE TABLE gone (c int); "
                    + "CREATE VIEW s AS SELECT 1 AS a",
                "CREATE TABLE t (v int); CREATE VIEW w AS SELECT 1 AS a; CREATE SEQUENCE q; "
                    + "CREATE TYPE e AS ENUM ('a'); "
                    + "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'", ["VIEW s"]],
            ["CREATE TABLE t (v int, k int); CREATE INDEX i ON t (k); GRANT SELECT ON t TO PUBLIC",
                "-- @reconciler rename TABLE t -> u\nCREATE TABLE u (v int, k int)", ["INDEX u.i"]],
        ] as const) {
            const ns = await namespace();
            try {
                await reconciler(ns, before).build().reconcile();
                for (const outcome of [ReconcileOutcome.RECONCILED, ReconcileOutcome.UP_TO_DATE]) {
                    warn.mock.resetCalls();
                    const report = await reconciler(ns, after, ReconcilePolicy.defaults().withPrune(true)
                            .withDestructive(Decision.APPLY))
                            .pruneFilter(id => id.name !== "s" && id.name !== "i").build().reconcile();
                    assert.equal(report.outcome, outcome);
                    assert.deepEqual(warn.mock.calls.flatMap(c =>
                            /unexpected object (.*) is not/.exec(String(c.arguments[0]))?.[1] ?? []), left);
                }
            } finally {
                await drop(ns);
            }
        }
    });

    it("a renamed index is not built again", async () => {
        for (const [before, after, from, to, changes] of [
            ["CREATE TABLE t (a int); CREATE INDEX i ON t (a)",
                "-- @reconciler rename INDEX t.i -> j\nCREATE TABLE t (a int); CREATE INDEX j ON"
                    + " t (a)",
                "i", "j", 1],
            ["CREATE TABLE t (a int); CREATE INDEX i ON t (a)",
                "-- @reconciler rename TABLE t -> u\n-- @reconciler rename INDEX t.i ->"
                    + " u.j\nCREATE TABLE u (a int); CREATE INDEX j ON u (a)",
                "i", "j", 2],
            ["CREATE TABLE t (a text); CREATE UNIQUE INDEX \"My i\" ON t (lower(a)) WHERE a"
                    + " <> 'My i'",
                "-- @reconciler rename INDEX t.\"My i\" -> \"$j\"\nCREATE TABLE t (a text);"
                    + " CREATE UNIQUE INDEX \"$j\" ON t (lower(a)) WHERE a <> 'My i'",
                "\"My i\"", "\"$j\"", 1],
            ["CREATE TABLE t (a int NOT NULL); CREATE UNIQUE INDEX i ON t (a); ALTER TABLE t"
                    + " REPLICA IDENTITY USING INDEX i",
                "-- @reconciler rename INDEX t.i -> j\nCREATE TABLE t (a int NOT NULL); CREATE"
                    + " UNIQUE INDEX j ON t (a); ALTER TABLE t REPLICA IDENTITY USING INDEX j",
                "i", "j", undefined],
        ] as const) {
            const ns = await namespace();
            const oid = async (index: string) => {
                const c = await ds.connect();
                try {
                    return (await c.query<{ oid: string }>(
                            `SELECT '"${ns}".${index}'::regclass::oid::text AS oid`))[0]!.oid;
                } finally {
                    await c.close();
                }
            };
            try {
                await reconciler(ns, before).build().reconcile();
                const index = await oid(from);
                const { applied } = await reconciler(ns, after).build().reconcile();
                assert.equal(await oid(to), index, applied.map(c => c.statements).join("\n"));
                assert.equal(applied.length, changes ?? applied.length);
                assert.equal((await reconciler(ns, after).build().reconcile()).outcome,
                        ReconcileOutcome.UP_TO_DATE);
            } finally {
                await drop(ns);
            }
        }
    });

    it("comments and grants move with what is renamed, and prune drops them there", async () => {
        const renamed = "-- @reconciler rename TABLE a -> b\n"
                + "-- @reconciler rename COLUMN a.v -> b.w\nCREATE TABLE b (id int, w int); CREATE INDEX i ON b (id);";
        for (const [annotations, changes] of [
            [" COMMENT ON TABLE b IS 't2'; COMMENT ON COLUMN b.w IS 'v'; COMMENT ON INDEX i IS 'i'; GRANT SELECT ON b TO PUBLIC", 3],
            ["", 6]] as const) {
            const ns = await namespace();
            const pruning = ReconcilePolicy.defaults().withPrune(true);
            try {
                await reconciler(ns, "CREATE TABLE a (id int, v int); CREATE INDEX i ON a (id); COMMENT ON TABLE a IS 't';"
                        + " COMMENT ON COLUMN a.v IS 'v'; COMMENT ON INDEX i IS 'i'; GRANT SELECT ON a TO PUBLIC").build().reconcile();
                const report = await reconciler(ns, renamed + annotations, pruning).build().reconcile();
                assert.equal(report.applied.length, changes, report.applied.map(c => c.statements).join("\n"));
                assert.equal((await reconciler(ns, renamed + annotations, pruning).build().reconcile()).outcome,
                        ReconcileOutcome.UP_TO_DATE);
            } finally {
                await drop(ns);
            }
        }
    });

    it("a renamed column can become serial", async () => {
        for (const script of ["-- @reconciler rename COLUMN a.id -> ident\nCREATE TABLE a (ident serial)",
            "-- @reconciler rename TABLE a -> b\nCREATE TABLE b (id serial)"]) {
            const ns = await namespace();
            try {
                await reconciler(ns, "CREATE TABLE a (id int NOT NULL)").build().reconcile();
                assert.equal((await reconciler(ns, script).build().reconcile()).outcome,
                        ReconcileOutcome.RECONCILED);
                assert.equal((await reconciler(ns, script).build().reconcile()).outcome,
                        ReconcileOutcome.UP_TO_DATE);
            } finally {
                await drop(ns);
            }
        }
    });

    it("a table rename carries its index along", async () => {
        const ns = await namespace();
        try {
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".old (id int); CREATE INDEX i ON "
                    + dialect.quoteIdentifier(ns) + ".old (id)");
            const script = "CREATE TABLE ${namespace}.new (id int);"
                    + " CREATE INDEX i ON ${namespace}.new (id)";
            const report = await reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.TABLE, "old"),
                            new ObjectId(ObjectKind.TABLE, "new"))
                    .build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            // the carried index needed no create of its own — a
            // CREATE INDEX i would collide with the renamed-away index
            assert.ok(!report.applied.some(c => c.action === ChangeAction.CREATE
                    && c.target.kind === ObjectKind.INDEX));
        } finally {
            await drop(ns);
        }
    });

    it("the script rename directive is picked up", async () => {
        const ns = await namespace();
        try {
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".old (id int)");
            const script = "-- @reconciler rename TABLE old -> new\n"
                    + "CREATE TABLE ${namespace}.new (id int)";
            const report = await reconciler(ns, script).build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(await tableExists(ns, "new"));
        } finally {
            await drop(ns);
        }
    });

    it("a rename with drift converges through the follow-up change",
            async () => {
        const ns = await namespace();
        try {
            await execute(ds, "CREATE VIEW " + dialect.quoteIdentifier(ns)
                    + ".old AS SELECT 1 AS one");
            const script = "CREATE VIEW ${namespace}.new AS SELECT 2 AS two";
            const report = await reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.VIEW, "old"),
                            new ObjectId(ObjectKind.VIEW, "new"))
                    .build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.equal((await reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.VIEW, "old"),
                            new ObjectId(ObjectKind.VIEW, "new"))
                    .build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    it("both sides present is a PlanningException", async () => {
        const ns = await namespace();
        try {
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".old (id int); CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".new (id int, x int)");
            const script = "CREATE TABLE ${namespace}.new (id int, x int)";
            await rejects(reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.TABLE, "old"),
                            new ObjectId(ObjectKind.TABLE, "new"))
                    .build().reconcile(), PlanningException as never);
        } finally {
            await drop(ns);
        }
    });

    // ---- 3.7 multi-namespace -------------------------------------------------

    it("MultiNamespaceReconciler reconciles two schemas in order with a"
            + " cross-schema foreign key", async () => {
        const nsB = await namespace();
        const nsA = await namespace();
        try {
            const scriptB = "CREATE TABLE ${namespace}.customers"
                    + " (id int PRIMARY KEY)";
            // nsA.orders references nsB.customers — a foreign-schema
            // REFERENCES is a legitimate external dependency (5.8.3)
            const scriptA = "CREATE TABLE ${namespace}.orders"
                    + " (id int PRIMARY KEY, cid int REFERENCES "
                    + dialect.quoteIdentifier(nsB) + ".customers(id))";
            const multi = MultiNamespaceReconciler.builder()
                    .dataSource(ds).dialect(dialect)
                    .namespace(nsB, DesiredState.ofScript(scriptB))
                    .namespace(nsA, DesiredState.ofScript(scriptA))
                    .build();
            const report = await multi.reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.deepEqual([...report.reports.keys()], [nsB, nsA]);
            assert.equal(report.reports.get(nsB)!.outcome,
                    ReconcileOutcome.RECONCILED);
            assert.equal(report.reports.get(nsA)!.outcome,
                    ReconcileOutcome.RECONCILED);
            assert.equal((await multi.reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);

            const plans = await multi.plan();
            assert.deepEqual([...plans.keys()], [nsB, nsA]);
            assert.equal(plans.get(nsB)!.changes.length, 0);
            assert.equal(plans.get(nsA)!.changes.length, 0);

            const dumps = await multi.dump();
            assert.deepEqual([...dumps.keys()], [nsB, nsA]);
            assert.ok(dumps.get(nsB)!.includes(
                    "CREATE TABLE ${namespace}.\"customers\""),
                    dumps.get(nsB)!);
            assert.ok(dumps.get(nsA)!.includes(
                    "CREATE TABLE ${namespace}.\"orders\""),
                    dumps.get(nsA)!);
            // the foreign-schema reference stays literal — only the
            // reconcile unit's own namespace is neutralised
            assert.ok(dumps.get(nsA)!.includes(nsB + "."), dumps.get(nsA)!);
        } finally {
            await drop(nsA);
            await drop(nsB);
        }
    });

    // ---- A.5: the namespace's own acl and owner -------------------------------

    it("GRANT ... ON SCHEMA ${namespace} round-trips through nspacl",
            async () => {
        const ns = await namespace();
        try {
            // the default acl already grants PUBLIC USAGE, so the script
            // also declares CREATE to land a real acl row
            const script = "GRANT USAGE, CREATE ON SCHEMA ${namespace}"
                    + " TO PUBLIC";
            const report = await reconciler(ns, script).build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.equal((await reconciler(ns, script).build().reconcile())
                    .outcome, ReconcileOutcome.UP_TO_DATE);

            const dump = await SchemaReconciler.builder().dataSource(ds)
                    .namespace(ns).dialect(dialect).build().dump();
            assert.ok(dump.includes(
                    "GRANT CREATE ON SCHEMA ${namespace} TO PUBLIC;"),
                    dump);
            assert.ok(dump.includes(
                    "GRANT USAGE ON SCHEMA ${namespace} TO PUBLIC;"),
                    dump);
            assert.equal((await reconciler(ns, dump).build().reconcile())
                    .outcome, ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    it("a schema-level grant to a named role loads as the namespace"
            + " PRIVILEGES object", async (t) => {
        const role = "feat_grant_" + RUN_ID;
        const c = await ds.connect();
        let ok = false;
        try {
            const rows = await c.query<{ ok: boolean }>(
                    "SELECT rolsuper OR rolcreaterole AS ok FROM pg_roles"
                    + " WHERE rolname = current_user");
            ok = rows.length > 0 && rows[0]!.ok;
            if (ok) {
                await c.execute("DROP ROLE IF EXISTS "
                        + dialect.quoteIdentifier(role));
                await c.execute("CREATE ROLE "
                        + dialect.quoteIdentifier(role));
            }
        } finally {
            await c.close();
        }
        if (!ok) {
            t.skip("connecting role cannot create a grantee role");
            return;
        }
        const ns = await namespace();
        try {
            const script = "GRANT USAGE ON SCHEMA ${namespace} TO "
                    + dialect.quoteIdentifier(role);
            const report = await reconciler(ns, script).build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(report.applied.some(ch =>
                    ch.target.kind === ObjectKind.PRIVILEGES
                            && ch.target.name === "<namespace>"));
            assert.equal((await reconciler(ns, script).build().reconcile())
                    .outcome, ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
            await execute(ds, "DROP ROLE " + dialect.quoteIdentifier(role));
        }
    });

    it("ALTER SCHEMA ${namespace} OWNER TO round-trips through nspowner",
            async (t) => {
        const role = "feat_owner_" + RUN_ID;
        const c = await ds.connect();
        try {
            const rows = await c.query<{ ok: boolean }>(
                    "SELECT rolsuper OR rolcreaterole AS ok FROM pg_roles"
                    + " WHERE rolname = current_user");
            if (rows.length === 0 || !rows[0]!.ok) {
                t.skip("connecting role cannot create a target owner role");
                return;
            }
            const u = await c.query<{ current_user: string }>(
                    "SELECT current_user");
            await c.execute("DROP ROLE IF EXISTS "
                    + dialect.quoteIdentifier(role));
            await c.execute("CREATE ROLE " + dialect.quoteIdentifier(role));
            // ALTER ... OWNER TO needs membership in the target role
            await c.execute("GRANT " + dialect.quoteIdentifier(role)
                    + " TO " + dialect.quoteIdentifier(u[0]!.current_user));
        } finally {
            await c.close();
        }
        const ns = await namespace();
        try {
            const script = "ALTER SCHEMA ${namespace} OWNER TO "
                    + dialect.quoteIdentifier(role);
            const report = await reconciler(ns, script).build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(report.applied.some(ch =>
                    ch.target.kind === ObjectKind.OWNERSHIP
                            && ch.target.name === "<namespace>"
                            && ch.statements[0]!.includes("OWNER TO")));
            assert.equal((await reconciler(ns, script).build().reconcile())
                    .outcome, ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
            await execute(ds, "DROP OWNED BY " + dialect.quoteIdentifier(role)
                    + "; DROP ROLE " + dialect.quoteIdentifier(role));
        }
    });

    it("a table grant to a quoted comma-containing role round-trips",
            async (t) => {
        const role = "rcl,comma_feat_" + RUN_ID;
        const c = await ds.connect();
        try {
            const rows = await c.query<{ ok: boolean }>(
                    "SELECT rolsuper OR rolcreaterole AS ok FROM pg_roles"
                    + " WHERE rolname = current_user");
            if (rows.length === 0 || !rows[0]!.ok) {
                t.skip("connecting role cannot create the grantee role");
                return;
            }
            await c.execute("DROP ROLE IF EXISTS "
                    + dialect.quoteIdentifier(role));
            await c.execute("CREATE ROLE "
                    + dialect.quoteIdentifier(role));
        } finally {
            await c.close();
        }
        const ns = await namespace();
        try {
            const script = "CREATE TABLE ${namespace}.acl_t (id int);"
                    + " GRANT SELECT ON ${namespace}.acl_t TO "
                    + dialect.quoteIdentifier(role);
            assert.equal((await reconciler(ns, script).build().reconcile())
                    .outcome, ReconcileOutcome.RECONCILED);
            assert.equal((await reconciler(ns, script).build().reconcile())
                    .outcome, ReconcileOutcome.UP_TO_DATE);

            const dump = await SchemaReconciler.builder().dataSource(ds)
                    .namespace(ns).dialect(dialect).build().dump();
            assert.ok(dump.includes("GRANT SELECT"), dump);
            assert.ok(dump.includes(dialect.quoteIdentifier(role)), dump);
            assert.equal((await reconciler(ns, dump).build().reconcile())
                    .outcome, ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
            await execute(ds, "DROP ROLE " + dialect.quoteIdentifier(role));
        }
    });

    it("managed partitioned indexes reconcile, stay transactional, dump and rename", async () => {
        const ns = await namespace();
        try {
            const script = "CREATE FUNCTION usage_day(timestamptz) RETURNS date"
                    + " LANGUAGE sql IMMUTABLE AS $$ SELECT $1::date $$;"
                    + " CREATE TABLE usage_records (tenant_account_id bigint,"
                    + " created_at timestamptz NOT NULL,"
                    + " CONSTRAINT usage_records_pkey PRIMARY KEY (created_at, tenant_account_id),"
                    + " CONSTRAINT usage_records_tenant_key UNIQUE (tenant_account_id, created_at))"
                    + " PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE usage_records_p2026_11 PARTITION OF usage_records"
                    + " FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');"
                    + " CREATE INDEX usage_records_tenant_idx ON usage_records (tenant_account_id)"
                    + " WHERE tenant_account_id IS NOT NULL;"
                    + " CREATE UNIQUE INDEX usage_records_tenant_created_uq"
                    + " ON usage_records (tenant_account_id, created_at);"
                    + " CREATE INDEX usage_records_day_idx ON usage_records (usage_day(created_at));"
                    + " COMMENT ON INDEX usage_records_tenant_idx IS 'tenant index'";
            const first = await reconciler(ns, script).concurrentIndexes(true)
                    .build().reconcile();
            assert.equal(first.outcome, ReconcileOutcome.RECONCILED);
            const indexCreates = first.applied.filter(c =>
                    c.target.kind === ObjectKind.INDEX);
            assert.ok(indexCreates.length >= 2, JSON.stringify(first.applied));
            assert.ok(indexCreates.every(c => !c.nonTransactional
                    && !c.statements.some(sql => sql.includes("CONCURRENTLY"))));
            assert.equal((await reconciler(ns, script).build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
            const dump = await SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .dialect(dialect).build().dump();
            assert.ok(dump.includes("CREATE INDEX usage_records_tenant_idx ON ${namespace}.usage_records"), dump);
            assert.ok(!dump.includes("ON ONLY"), dump);

            const renamed = script.replaceAll("usage_records_tenant_idx",
                    "usage_records_tenant_new_idx")
                    + "\n-- @reconciler rename INDEX usage_records.usage_records_tenant_idx -> usage_records_tenant_new_idx";
            const rename = await reconciler(ns, renamed).build().reconcile();
            assert.equal(rename.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(rename.applied.some(c => c.action === ChangeAction.ALTER
                    && c.target.kind === ObjectKind.INDEX
                            && c.target.name === "usage_records_tenant_new_idx"));
            assert.equal(await tableExists(ns, "usage_records_tenant_new_idx"), true);
            assert.equal((await reconciler(ns, renamed).build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    it("an invalid ON ONLY partitioned index recovers to valid", async () => {
        const ns = await namespace();
        try {
            const base = "CREATE TABLE usage_records (tenant_account_id bigint,"
                    + " created_at timestamptz NOT NULL) PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE usage_records_p2026_11 PARTITION OF usage_records"
                    + " FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');";
            const invalid = base + " CREATE INDEX usage_records_tenant_idx"
                    + " ON ONLY usage_records (tenant_account_id)";
            assert.equal((await reconciler(ns, invalid).build().reconcile()).outcome,
                    ReconcileOutcome.RECONCILED);
            const valid = base + " CREATE INDEX usage_records_tenant_idx"
                    + " ON usage_records (tenant_account_id)";
            const recovered = await reconciler(ns, valid).build().reconcile();
            assert.equal(recovered.outcome, ReconcileOutcome.RECONCILED);
            const c = await ds.connect();
            try {
                const rows = await c.query<{ valid: boolean }>(
                        "SELECT i.indisvalid AS valid FROM pg_index i"
                        + " JOIN pg_class x ON x.oid = i.indexrelid"
                        + " JOIN pg_namespace n ON n.oid = x.relnamespace"
                        + " WHERE n.nspname = $1 AND x.relname = 'usage_records_tenant_idx'", [ns]);
                assert.equal(rows[0]!.valid, true);
            } finally {
                await c.close();
            }
            assert.equal((await reconciler(ns, valid).build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });

    it("external partitions coexist through reconcile, plan/apply, dump and prune", async () => {
        const ns = await namespace();
        try {
            const base = "CREATE TABLE usage_records (tenant_account_id bigint,"
                    + " created_at timestamptz NOT NULL) PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE usage_records_default PARTITION OF usage_records DEFAULT";
            const build = (script: string, prune = false) => reconciler(ns, script,
                    ReconcilePolicy.defaults().withDestructive(Decision.APPLY).withPrune(prune))
                    .externalPartitions("usage_records", "usage_records_p");
            assert.equal((await build(base).build().reconcile()).outcome,
                    ReconcileOutcome.RECONCILED);
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".usage_records_p2026_11 PARTITION OF " + dialect.quoteIdentifier(ns)
                    + ".usage_records FOR VALUES FROM ('2026-11-01') TO ('2026-12-01')");
            const upToDate = await build(base, true).build().reconcile();
            assert.equal(upToDate.outcome, ReconcileOutcome.UP_TO_DATE);
            assert.equal(upToDate.unexpected.length, 0, JSON.stringify(upToDate.unexpected));

            const withIndex = base + "; CREATE INDEX usage_records_tenant_idx"
                    + " ON usage_records (tenant_account_id)";
            const plan = await build(withIndex).build().plan();
            await execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".usage_records_p2026_12 PARTITION OF " + dialect.quoteIdentifier(ns)
                    + ".usage_records FOR VALUES FROM ('2026-12-01') TO ('2027-01-01')");
            const applied = await build(withIndex).build().apply(plan);
            assert.equal(applied.outcome, ReconcileOutcome.RECONCILED);
            const dump = await SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .dialect(dialect).externalPartitions("usage_records", "usage_records_p")
                    .build().dump();
            assert.ok(!dump.includes("usage_records_p2026_"), dump);
            assert.ok(dump.includes("usage_records_default"), dump);
        } finally {
            await drop(ns);
        }
    });

    it("retire drops a targeted constraint and pruneFilter protects a migration table tree", async () => {
        const ns = await namespace();
        try {
            const q = (name: string) => dialect.quoteIdentifier(ns) + "." + dialect.quoteIdentifier(name);
            await execute(ds, "CREATE TABLE " + q("router_models")
                    + " (id bigint PRIMARY KEY, slug text NOT NULL, tenant_id bigint NOT NULL);"
                    + " ALTER TABLE " + q("router_models")
                    + " ADD CONSTRAINT router_models_slug_key UNIQUE (slug);"
                    + " CREATE TABLE " + q("goose_db_version")
                    + " (id bigserial PRIMARY KEY, version bigint NOT NULL)");
            const script = "CREATE TABLE router_models (id bigint PRIMARY KEY,"
                    + " slug text NOT NULL, tenant_id bigint NOT NULL,"
                    + " CONSTRAINT router_models_global_slug_uq UNIQUE (slug),"
                    + " CONSTRAINT router_models_tenant_slug_uq UNIQUE (tenant_id, slug));"
                    + "\n-- @reconciler retire UNIQUE router_models.router_models_slug_key";
            const report = await reconciler(ns, script).build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(report.applied.some(c => c.action === ChangeAction.DROP
                    && c.target.kind === ObjectKind.UNIQUE
                    && c.target.name === "router_models_slug_key"
                    && c.reason.includes("retired")), JSON.stringify(report.applied));
            assert.equal(await tableExists(ns, "goose_db_version"), true);
            assert.equal((await reconciler(ns, script).build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);

            await execute(ds, "ALTER TABLE " + q("router_models")
                    + " ADD CONSTRAINT router_models_obsolete_uq UNIQUE (id, slug)");
            const prunePolicy = ReconcilePolicy.defaults()
                    .withDestructive(Decision.APPLY).withPrune(true);
            const prune = await reconciler(ns, script, prunePolicy)
                    .pruneFilter(id => id.name !== "goose_db_version")
                    .build().reconcile();
            assert.equal(prune.outcome, ReconcileOutcome.RECONCILED);
            assert.equal(await tableExists(ns, "goose_db_version"), true);
            assert.equal(await tableExists(ns, "goose_db_version_id_seq"), true);
            assert.equal(prune.unexpected.some(d => d.id.name === "goose_db_version"), true,
                    "protected objects remain visible as unexpected");
        } finally {
            await drop(ns);
        }
    });

    it("schema hooks order, backfill atomically, roll back, and run once", async () => {
        const ns = await namespace();
        try {
            const q = (name: string) => dialect.quoteIdentifier(ns) + "." + dialect.quoteIdentifier(name);
            await execute(ds, "CREATE TABLE " + q("accounts")
                    + " (id bigint PRIMARY KEY, slug text);"
                    + " INSERT INTO " + q("accounts") + " (id, slug) VALUES (1, NULL)");
            const events: string[] = [];
            const store = PgHookStore.inSchema(ns);
            const script = "CREATE TABLE accounts (id bigint PRIMARY KEY, slug text NOT NULL);"
                    + " CREATE TABLE hook_audit (id int)";
            const hookRun = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .desiredState(DesiredState.ofScript(script)).dialect(dialect)
                    .policy(ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                    .hookStore(store)
                    .hook({ id: "z-post", phase: "POST_COMMIT", order: 2,
                            run: async ctx => { events.push("z:" + ctx.applied.length); } })
                    .hook({ id: "a-pre", phase: "PRE_APPLY", order: 1,
                            run: async ctx => { events.push("a");
                                await ctx.connection.execute("UPDATE accounts SET slug = 'x' WHERE slug IS NULL"); } })
                    .hook({ id: "m-once", phase: "POST_APPLY", order: 0, runOnce: true,
                            checksum: "v1",
                            run: async ctx => { events.push("m");
                                await ctx.connection.execute("INSERT INTO hook_audit (id) VALUES (1)"); } })
                    .build();
            const first = await hookRun.reconcile();
            assert.equal(first.outcome, ReconcileOutcome.RECONCILED);
            assert.deepEqual(events.map(e => e[0]), ["a", "m", "z"]);
            const eventCount = events.length;
            assert.equal((await hookRun.reconcile()).outcome, ReconcileOutcome.UP_TO_DATE);
            assert.equal(events.length, eventCount + 2,
                    "run-once hook skips but always-run hooks still run on an up-to-date apply");
            assert.equal(events.filter(e => e.startsWith("m")).length, 1);
            assert.equal(await tableExists(ns, "schema_reconciler_hooks"), true);
            const changed = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .desiredState(DesiredState.ofScript(script)).dialect(dialect)
                    .hookStore(store)
                    .hook({ id: "m-once", phase: "POST_APPLY", runOnce: true,
                            checksum: "v2", run: () => {} })
                    .build();
            await assert.rejects(() => changed.reconcile(), ApplyException);

            const failing = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .desiredState(DesiredState.ofScript(
                            "CREATE TABLE rollback_probe (id int)"))
                    .dialect(dialect)
                    .hook({ id: "fail", phase: "POST_APPLY", run: async ctx => {
                        await ctx.connection.execute("INSERT INTO rollback_probe (id) VALUES (1)");
                        throw new Error("boom");
                    } })
                    .build();
            await assert.rejects(() => failing.reconcile(), ApplyException);
            assert.equal(await tableExists(ns, "rollback_probe"), false,
                    "POST_APPLY failure rolls back the DDL transaction");
        } finally {
            await drop(ns);
        }
    });
    it("external partitions remain visible when their parent is pruned", async () => {
        const ns = await namespace();
        try {
            const q = (n: string) => dialect.quoteIdentifier(ns) + "." + dialect.quoteIdentifier(n);
            await execute(ds, "CREATE TABLE " + q("usage_records") + " (id bigint, created_at timestamptz) PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE " + q("usage_records_p2026_11") + " PARTITION OF " + q("usage_records")
                    + " FOR VALUES FROM ('2026-11-01') TO ('2026-12-01')");
            const report = await reconciler(ns, "", ReconcilePolicy.defaults()
                    .withPrune(true).withDestructive(Decision.APPLY))
                    .externalPartitions("usage_records", "usage_records_p").build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            const drops = report.applied.filter(c => c.action === ChangeAction.DROP);
            assert.ok(drops.some(c => c.target.kind === ObjectKind.PARTITION
                    && c.target.name === "usage_records_p2026_11"), JSON.stringify(drops));
            assert.ok(drops.some(c => c.target.kind === ObjectKind.TABLE
                    && c.target.name === "usage_records"));
        } finally { await drop(ns); }
    });

    it("retire edge cases cover columns, destructive policy and dependents", async () => {
        const ns = await namespace();
        try {
            const q = (n: string) => dialect.quoteIdentifier(ns) + "." + dialect.quoteIdentifier(n);
            await execute(ds, "CREATE TABLE " + q("t") + " (id int, old text)");
            const column = await reconciler(ns, "CREATE TABLE t (id int)",
                    ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                    .retire(new ObjectId(ObjectKind.COLUMN, "old", "t")).build().reconcile();
            assert.equal(column.outcome, ReconcileOutcome.RECONCILED);
            assert.ok(column.applied.some(c => c.target.kind === ObjectKind.COLUMN
                    && c.safety === ChangeSafety.DESTRUCTIVE
                    && c.statements.some(sql => sql.includes("DROP COLUMN"))));
            assert.equal(await columnExists(ns, "t", "old"), false);

            await execute(ds, "CREATE TABLE " + q("victim") + " (id int)");
            await rejects(reconciler(ns, "CREATE TABLE t (id int)")
                    .retire(new ObjectId(ObjectKind.TABLE, "victim")).build().reconcile(),
                    PolicyViolationException);

            await execute(ds, "CREATE VIEW " + q("dependent") + " AS SELECT id FROM " + q("victim"));
            await rejects(reconciler(ns, "CREATE TABLE t (id int)",
                    ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                    .retire(new ObjectId(ObjectKind.TABLE, "victim")).build().reconcile(),
                    PlanningException);
        } finally { await drop(ns); }
    });

    it("hooks skip reported-only plans and post-commit failures carry applied changes", async () => {
        const ns = await namespace();
        try {
            const events: string[] = [];
            const hook = (phase: "PRE_APPLY" | "POST_APPLY" | "POST_COMMIT") => ({
                    id: phase, phase, run: () => { events.push(phase); } });
            const reported = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .desiredState(DesiredState.ofScript("CREATE TABLE later (id int)"))
                    .dialect(dialect).policy(ReconcilePolicy.reportOnly())
                    .hook(hook("PRE_APPLY")).hook(hook("POST_APPLY")).hook(hook("POST_COMMIT"))
                    .build();
            assert.equal((await reported.reconcile()).outcome, ReconcileOutcome.REPORTED_ONLY);
            assert.deepEqual(events, []);

            const failing = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .desiredState(DesiredState.ofScript("CREATE TABLE later (id int)"))
                    .dialect(dialect)
                    .hook({ id: "boom", phase: "POST_COMMIT", run: () => { throw new Error("boom"); } })
                    .build();
            const error = await rejects(failing.reconcile(), ApplyException) as ApplyException;
            assert.ok(error.applied.some(c => c.target.name === "later"),
                    "post-commit context/error carries prior applied changes");
        } finally { await drop(ns); }
    });

    it("PgHookStore works in a dedicated schema and sub-partition indexes stay transactional", async () => {
        const ns = await namespace();
        const internal = "_reconciler_internal_" + RUN_ID + "_" + (++sequence);
        await execute(ds, "CREATE SCHEMA " + dialect.quoteIdentifier(internal));
        try {
            let runs = 0;
            const store = PgHookStore.inSchema(internal);
            const r = reconciler(ns, "CREATE TABLE hooked (id int)")
                    .hookStore(store)
                    .hook({ id: "once", phase: "POST_COMMIT", runOnce: true, checksum: "v1",
                            run: () => { runs++; } }).build();
            assert.equal((await r.reconcile()).outcome, ReconcileOutcome.RECONCILED);
            assert.equal((await r.reconcile()).outcome, ReconcileOutcome.UP_TO_DATE);
            assert.equal(runs, 1);

            const sub = "CREATE TABLE measurement (city_id int, logdate date) PARTITION BY RANGE (logdate);"
                    + " CREATE TABLE measurement_2026 PARTITION OF measurement"
                    + " FOR VALUES FROM ('2026-01-01') TO ('2027-01-01') PARTITION BY LIST (city_id);"
                    + " CREATE TABLE measurement_2026_x PARTITION OF measurement_2026 FOR VALUES IN (1);"
                    + " CREATE INDEX measurement_city_idx ON measurement_2026 (city_id)";
            const applied = await reconciler(ns, sub).concurrentIndexes(true).build().reconcile();
            const idx = applied.applied.filter(c => c.target.kind === ObjectKind.INDEX
                    && c.target.name === "measurement_city_idx");
            assert.ok(idx.length > 0 && idx.every(c => !c.nonTransactional));
        } finally { await drop(ns); await drop(internal); }
    });

    it("MultiNamespaceReconciler forwards 0.11 options", async () => {
        const ns = await namespace();
        try {
            const q = (n: string) => dialect.quoteIdentifier(ns) + "." + dialect.quoteIdentifier(n);
            await execute(ds, "CREATE TABLE " + q("usage_records") + " (id bigint, created_at timestamptz) PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE " + q("usage_records_p2026_11") + " PARTITION OF " + q("usage_records")
                    + " FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');"
                    + " CREATE TABLE " + q("goose_db_version") + " (id int)");
            let runs = 0;
            const multi = MultiNamespaceReconciler.builder().dataSource(ds).dialect(dialect)
                    .policy(ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY))
                    .externalPartitions("usage_records", "usage_records_p")
                    .pruneFilter(id => id.name !== "goose_db_version")
                    .hookStore(PgHookStore.inSchema(ns))
                    .namespace(ns, DesiredState.ofScript(
                            "CREATE TABLE usage_records (id bigint, created_at timestamptz)"
                            + " PARTITION BY RANGE (created_at)"),
                            b => { b.hook({ id: "once", phase: "POST_COMMIT", runOnce: true,
                                    checksum: "v1", run: () => { runs++; } }); })
                    .build();
            const report = await multi.reconcile();
            assert.equal(report.reports.get(ns)!.outcome, ReconcileOutcome.UP_TO_DATE);
            assert.equal(await tableExists(ns, "goose_db_version"), true);
            assert.equal(runs, 1);
            assert.equal(await tableExists(ns, "schema_reconciler_hooks"), true);
        } finally { await drop(ns); }
    });

    // ---- 5.1: statementTimeout after the commit --------------------------------

    // The limit also covers catalog reads, and a concurrent build waits for other
    // transactions of the database, so both waits are far from the limit.
    const SLOW = "CREATE FUNCTION slow(int) RETURNS boolean IMMUTABLE LANGUAGE plpgsql"
            + " AS 'BEGIN PERFORM pg_sleep($1); RETURN true; END'; CREATE TABLE t (v int";

    /** Runs `run` on one reused session and checks the statement_timeout it leaves behind. */
    async function onBoundSession(run: (pool: SqlDataSource) => Promise<void>): Promise<void> {
        const connection = await ds.connect();
        const close = connection.close.bind(connection);
        connection.close = async () => {};
        try {
            await connection.execute("SET statement_timeout = '7min'");
            await run({ connect: async () => connection });
            assert.deepEqual(await connection.query("SHOW statement_timeout"), [{ statement_timeout: "7min" }]);
        } finally {
            await close();
        }
    }

    for (const [what, script] of [
        ["constraint validation", SLOW + ", CONSTRAINT c CHECK (slow(v)))"],
        ["concurrent index build", SLOW + "); CREATE INDEX i ON t (slow(v))"],
    ] as const) {
        it("statementTimeout bounds a " + what + ", and a later run completes it", async () => {
            const ns = await namespace();
            try {
                await reconciler(ns, SLOW + ")").build().reconcile();
                await execute(ds, `INSERT INTO "${ns}".t VALUES (60)`);
                const run = (pool: SqlDataSource, seconds: number) => reconciler(ns, script).dataSource(pool)
                        .stagedConstraints(true).concurrentIndexes(true)
                        .statementTimeout(Duration.ofSeconds(seconds)).build().reconcile();
                await onBoundSession(async pool => {
                    const e = await rejects(run(pool, 5), ApplyException);
                    assert.match(e.message, /statement timeout/);
                });
                await execute(ds, `UPDATE "${ns}".t SET v = 0`);
                await onBoundSession(async pool => {
                    assert.equal((await run(pool, 120)).outcome, ReconcileOutcome.RECONCILED);
                });
                assert.equal((await reconciler(ns, script).build().reconcile()).outcome,
                        ReconcileOutcome.UP_TO_DATE);
            } finally { await drop(ns); }
        });
    }

    it("statementTimeout bounds the check after the commit and POST_COMMIT hooks", async () => {
        const ns = await namespace();
        try {
            await reconciler(ns, "CREATE TABLE t (v int)").build().reconcile();
            const seen: unknown[] = [];
            const run = (pool: SqlDataSource, script: string, using: PostgreSqlDialect) =>
                    reconciler(ns, script).dataSource(pool).dialect(using).stagedConstraints(true)
                    .statementTimeout(Duration.ofSeconds(5))
                    .hook({ id: "look", phase: "POST_COMMIT", run: async context => {
                        seen.push(...await context.connection.query("SHOW statement_timeout"));
                    } }).build().reconcile();
            await onBoundSession(async pool => {
                await run(pool, "CREATE TABLE t (v int, CONSTRAINT c CHECK (v > 0))", dialect);
            });
            assert.deepEqual(seen, [{ statement_timeout: "5s" }]);
            const slow = new class extends PostgreSqlDialect {
                override async readSnapshot(connection: SqlConnection, name: string) {
                    await connection.execute("SELECT pg_sleep(60) FROM pg_constraint"
                            + ` WHERE conrelid = to_regclass('"${ns}".t') AND conname = 'd' AND convalidated`);
                    return super.readSnapshot(connection, name);
                }
            }();
            await onBoundSession(async pool => {
                const e = await rejects(run(pool, "CREATE TABLE t (v int, CONSTRAINT c CHECK (v > 0),"
                        + " CONSTRAINT d CHECK (v > 1))", slow), Error);
                assert.match(String((e.cause as Error | undefined)?.message ?? e.message), /statement timeout/);
            });
        } finally { await drop(ns); }
    });

    // ---- A.6 apply-time ordering -----------------------------------------------

    const moods = (labels: string, column: string) =>
            "CREATE TYPE mood AS ENUM (" + labels + ");"
            + " CREATE TABLE t (id int, v int, m mood DEFAULT " + column + ")";

    it("an appended enum label is usable by another change of the same run", async () => {
        const ns = await namespace();
        try {
            await reconciler(ns, moods("'a'", "'a'")).build().reconcile();
            const next = reconciler(ns, moods("'a', 'it''s'", "'it''s'"))
                    .statementTimeout(Duration.ofSeconds(30)).build();
            assert.equal((await next.reconcile()).outcome, ReconcileOutcome.RECONCILED);
            assert.equal((await next.reconcile()).outcome, ReconcileOutcome.UP_TO_DATE);
        } finally { await drop(ns); }
    });

    it("an appended enum label nothing uses rolls back with the run", async () => {
        const ns = await namespace();
        try {
            await reconciler(ns, moods("'a'", "'a'")).build().reconcile();
            await execute(ds, "INSERT INTO " + dialect.quoteIdentifier(ns) + ".t VALUES (1, -1)");
            await rejects(reconciler(ns, moods("'a', 'b'", "'a'")
                    + "; ALTER TABLE t ADD CONSTRAINT positive CHECK (v > 0)")
                    .build().reconcile(), ApplyException);
            const plan = await reconciler(ns, moods("'a', 'b'", "'a'")).build().plan();
            assert.deepEqual(plan.changes.map(c => c.target.toString()), ["TYPE mood"]);
        } finally { await drop(ns); }
    });

    it("SQL functions may call functions created later in the plan", async () => {
        const ns = await namespace();
        try {
            const script = "CREATE FUNCTION zz() RETURNS int LANGUAGE sql AS 'SELECT 1';"
                    + " CREATE FUNCTION aa() RETURNS int LANGUAGE sql AS 'SELECT zz()'";
            const r = reconciler(ns, script).build();
            assert.equal((await r.reconcile()).outcome, ReconcileOutcome.RECONCILED);
            assert.equal((await r.reconcile()).outcome, ReconcileOutcome.UP_TO_DATE);
        } finally { await drop(ns); }
    });

    it("an invalid SQL function body is still rejected by the scratch load", async () => {
        const ns = await namespace();
        try {
            await rejects(reconciler(ns, "CREATE FUNCTION f() RETURNS int"
                    + " LANGUAGE sql AS 'SELECT missing()'").build().reconcile(),
                    DesiredStateException);
        } finally { await drop(ns); }
    });

    it("applyJson rejects a plan made from another desired state", async () => {
        const ns = await namespace();
        try {
            const json = (await reconciler(ns, "CREATE TABLE ${namespace}.a (id int)")
                    .build().plan()).toJson();
            const e = await rejects(reconciler(ns, "CREATE TABLE ${namespace}.b (id int)")
                    .build().applyJson(json), StalePlanException);
            assert.match(e.message, /desired state/);
            assert.equal(await tableExists(ns, "a"), false);
        } finally { await drop(ns); }
    });

    it("5.7 the fingerprint matches the cross-language fixture", async () => {
        const ns = await namespace();
        try {
            const dir = new URL("../../../../java/fixtures/fingerprint/", import.meta.url);
            const script = await readFile(new URL("schema.sql", dir), "utf8");
            const plan = await reconciler(ns, script).build().plan();
            assert.equal(plan.desiredFingerprint,
                    (await readFile(new URL("expected.txt", dir), "utf8")).trim());
        } finally { await drop(ns); }
    });

    // ---- 0.12: changes that used to be refused -----------------------------

    const APPROVE_ALL = ReconcilePolicy.defaults().withDestructive(Decision.APPLY);

    /** Runs `sql` with the namespace as search_path. */
    async function setup(ns: string, sql: string): Promise<void> {
        await execute(ds, "SET search_path = " + dialect.quoteIdentifier(ns) + "; "
                + sql + "; RESET search_path");
    }

    async function rows(ns: string, sql: string): Promise<Record<string, unknown>[]> {
        const c = await ds.connect();
        try {
            return await c.query(sql.replaceAll("$ns", dialect.quoteIdentifier(ns)));
        } finally {
            await c.close();
        }
    }

    async function inNamespace(body: (ns: string) => Promise<void>): Promise<void> {
        const ns = await namespace();
        try {
            await body(ns);
        } finally {
            await drop(ns);
        }
    }

    async function converges(ns: string, script: string,
            policy = ReconcilePolicy.defaults()) {
        const report = await reconciler(ns, script, policy).build().reconcile();
        assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
        assert.equal((await reconciler(ns, script, policy).build().reconcile()).outcome,
                ReconcileOutcome.UP_TO_DATE);
        return report;
    }

    it("adds a NOT NULL DEFAULT now() column to a table with rows under the"
            + " default policy", () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (id int); INSERT INTO t VALUES (1), (2)");
        await converges(ns, "CREATE TABLE t (id int, at timestamptz NOT NULL DEFAULT now())");
        assert.equal((await rows(ns, "SELECT id FROM $ns.t WHERE at IS NOT NULL")).length, 2);
    }));

    it("adds a NOT NULL column with a volatile default once approved",
            () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (id int); INSERT INTO t VALUES (1), (2)");
        const script = "CREATE TABLE t (id int, u uuid NOT NULL DEFAULT gen_random_uuid())";
        await rejects(reconciler(ns, script).build().reconcile(), PolicyViolationException);
        await converges(ns, script, APPROVE_ALL);
        assert.equal((await rows(ns, "SELECT DISTINCT u FROM $ns.t")).length, 2);
    }));

    it("adds a NOT NULL column without a default to an empty table once"
            + " approved, and fails cleanly on a filled one", () => inNamespace(async ns => {
        const script = "CREATE TABLE t (id int, must int NOT NULL)";
        await setup(ns, "CREATE TABLE t (id int); INSERT INTO t VALUES (1)");
        await rejects(reconciler(ns, script, APPROVE_ALL).build().reconcile(), ApplyException);
        assert.ok(!(await columnExists(ns, "t", "must")));
        assert.equal((await rows(ns, "SELECT * FROM $ns.t")).length, 1);
        await setup(ns, "DELETE FROM t");
        await converges(ns, script, APPROVE_ALL);
    }));

    it("adds serial and identity columns to a table with rows",
            () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (a int); INSERT INTO t VALUES (1), (2)");
        await converges(ns, "CREATE TABLE t (a int, s bigserial,"
                + " i bigint GENERATED ALWAYS AS IDENTITY)", APPROVE_ALL);
        assert.equal((await rows(ns, "SELECT DISTINCT s, i FROM $ns.t")).length, 2);
        await setup(ns, "INSERT INTO t (a) VALUES (3)");
    }));

    it("adds a nullable column that owns its sequence", () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (a int)");
        await converges(ns, "CREATE TABLE t (a int, id bigint);"
                + " CREATE SEQUENCE s OWNED BY t.id;"
                + " ALTER TABLE t ALTER id SET DEFAULT nextval('s')");
    }));

    const PARTITIONED = "CREATE TABLE p (k int, note text) PARTITION BY RANGE (k);"
            + " CREATE INDEX p_k ON p (k);";

    it("moves partition bounds without losing rows or dependents",
            () => inNamespace(async ns => {
        await setup(ns, PARTITIONED
                + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (10);"
                + " CREATE TABLE b PARTITION OF p FOR VALUES FROM (10) TO (20);"
                + " CREATE INDEX a_note ON a (note);"
                + " INSERT INTO p SELECT g, 'x' FROM generate_series(0, 4) g;"
                + " INSERT INTO p VALUES (17, 'x')");
        // the shared border moves, so neither side fits before the other left
        const script = PARTITIONED
                + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (15);"
                + " CREATE TABLE b PARTITION OF p FOR VALUES FROM (15) TO (20);"
                + " CREATE INDEX a_note ON a (note);";
        await rejects(reconciler(ns, script).build().reconcile(), PolicyViolationException);
        const report = await converges(ns, script, APPROVE_ALL);
        assert.equal((await rows(ns, "SELECT * FROM $ns.p")).length, 6);
        assert.deepEqual([...new Set(report.applied.map(c => c.target.toString()))].sort(),
                ["PARTITION p.a", "PARTITION p.b"]);
    }));

    it("splits a partition into the space it leaves", () => inNamespace(async ns => {
        await setup(ns, PARTITIONED
                + " CREATE TABLE b PARTITION OF p FOR VALUES FROM (0) TO (20);"
                + " INSERT INTO p VALUES (15, 'x')");
        await converges(ns, PARTITIONED
                + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (10);"
                + " CREATE TABLE b PARTITION OF p FOR VALUES FROM (10) TO (20);", APPROVE_ALL);
        assert.equal((await rows(ns, "SELECT * FROM $ns.b")).length, 1);
    }));

    it("keeps every row when a narrower bound does not fit them",
            () => inNamespace(async ns => {
        await setup(ns, PARTITIONED
                + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (10);"
                + " INSERT INTO p VALUES (9, 'x')");
        await rejects(reconciler(ns, PARTITIONED
                + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (5);", APPROVE_ALL)
                .build().reconcile(), ApplyException);
        assert.equal((await rows(ns, "SELECT * FROM $ns.p")).length, 1);
    }));

    it("keeps a sub-partitioned partition's whole subtree", () => inNamespace(async ns => {
        const parent = "CREATE TABLE p (k int, j int) PARTITION BY RANGE (k);";
        const leaf = " CREATE TABLE cc PARTITION OF c FOR VALUES FROM (0) TO (10);";
        await setup(ns, parent + " CREATE TABLE c PARTITION OF p FOR VALUES FROM (0) TO (10)"
                + " PARTITION BY RANGE (j);" + leaf + " INSERT INTO p VALUES (1, 1)");
        await converges(ns, parent + " CREATE TABLE c PARTITION OF p FOR VALUES FROM (0) TO (20)"
                + " PARTITION BY RANGE (j);" + leaf, APPROVE_ALL);
        assert.equal((await rows(ns, "SELECT * FROM $ns.cc")).length, 1);
    }));

    const VIEW_SETUP = "CREATE TABLE t (a int, b int); CREATE VIEW v AS SELECT a FROM t;";
    const VIEW_WANTED = "CREATE TABLE t (a int, b int); CREATE VIEW v AS SELECT a, b FROM t;";

    it("changes a view and keeps the grants, owner and comment the script"
            + " does not mention", () => inNamespace(async ns => {
        const role = "rcl_keep_" + RUN_ID + "_" + sequence;
        const state = "SELECT relowner::regrole::text AS o, relacl::text AS acl,"
                + " obj_description(oid) AS d, (SELECT attacl::text FROM pg_attribute"
                + " WHERE attrelid = pg_class.oid AND attname = 'a') AS col"
                + " FROM pg_class WHERE oid = '$ns.v'::regclass";
        await execute(ds, "CREATE ROLE " + role);
        try {
            await execute(ds, "GRANT ALL ON SCHEMA " + dialect.quoteIdentifier(ns) + " TO " + role);
            await setup(ns, VIEW_SETUP + " GRANT SELECT ON v TO PUBLIC;"
                    + " GRANT SELECT (a) ON v TO PUBLIC;"
                    + " COMMENT ON VIEW v IS 'by hand'; ALTER VIEW v OWNER TO " + role
                    + "; GRANT SELECT ON t TO " + role);
            const before = await rows(ns, state);
            const report = await reconciler(ns, VIEW_WANTED).build().reconcile();
            assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
            assert.deepEqual(await rows(ns, state), before);
            assert.equal((await reconciler(ns, VIEW_WANTED).build().reconcile()).outcome,
                    ReconcileOutcome.UP_TO_DATE);
        } finally {
            await execute(ds, "DROP OWNED BY " + role + " CASCADE; DROP ROLE " + role);
        }
    }));

    it("changes a view whose grant and comment are in the script",
            () => inNamespace(async ns => {
        const notes = " GRANT SELECT ON v TO PUBLIC; COMMENT ON VIEW v IS 'x'";
        await setup(ns, VIEW_SETUP + notes);
        await converges(ns, VIEW_WANTED + notes);
    }));

    it("changes a view and its grant in the same run", () => inNamespace(async ns => {
        await setup(ns, VIEW_SETUP + " GRANT SELECT ON v TO PUBLIC");
        await converges(ns, VIEW_WANTED + " GRANT SELECT, INSERT ON v TO PUBLIC");
    }));

    it("applies a preserving plan issued by another reconciler", () => inNamespace(async ns => {
        await setup(ns, VIEW_SETUP + " GRANT SELECT ON v TO PUBLIC");
        const plan = await reconciler(ns, VIEW_WANTED).build().plan();
        const report = await reconciler(ns, VIEW_WANTED).build().applyJson(plan.toJson());
        assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
        assert.equal((await rows(ns, "SELECT 1 FROM pg_class WHERE oid = '$ns.v'::regclass"
                + " AND relacl IS NOT NULL")).length, 1);
    }));

    it("creates and recreates a function PUBLIC may not execute",
            () => inNamespace(async ns => {
        const revoke = "; REVOKE ALL ON FUNCTION f() FROM PUBLIC";
        await converges(ns, "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'select 1'" + revoke);
        await converges(ns, "CREATE FUNCTION f() RETURNS bigint LANGUAGE sql"
                + " AS 'select 1::bigint'" + revoke);
        // and when the script no longer mentions it
        await converges(ns, "CREATE FUNCTION f() RETURNS smallint LANGUAGE sql"
                + " AS 'select 1::smallint'");
        assert.equal((await rows(ns, "SELECT 1 FROM pg_proc WHERE oid = '$ns.f'::regproc"
                + " AND NOT has_function_privilege('pg_monitor', oid, 'EXECUTE')")).length, 1);
    }));

    // ---- 0.12: approvals ---------------------------------------------------

    it("an approval for one kind of change does not cover another",
            () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (id int, old int); INSERT INTO t VALUES (1, 1)");
        const alterOnly = ReconcilePolicy.defaults().withPrune(true)
                .withDestructiveCategory("column:alter", Decision.APPLY);
        await converges(ns, "CREATE TABLE t (id int NOT NULL, old int)", alterOnly);
        await rejects(reconciler(ns, "CREATE TABLE t (id int NOT NULL)", alterOnly)
                .build().reconcile(), PolicyViolationException);
        await converges(ns, "CREATE TABLE t (id int NOT NULL)", ReconcilePolicy.defaults()
                .withPrune(true).withDestructiveObject(
                        new ObjectId(ObjectKind.COLUMN, "old", "t"), Decision.APPLY));
    }));

    it("a moved partition bound is approved as an alteration", () => inNamespace(async ns => {
        await setup(ns, PARTITIONED + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (10)");
        await converges(ns, PARTITIONED + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (20)",
                ReconcilePolicy.defaults().withDestructiveCategory("partition:alter", Decision.APPLY));
    }));

    /** The approval code of the change to one object. */
    async function codeOf(ns: string, script: string, name: string): Promise<string> {
        const plan = await reconciler(ns, script, ReconcilePolicy.defaults().withPrune(true))
                .build().plan();
        return plan.changes.find(c => c.target.name === name)!.approvalCode!;
    }

    it("an approval code of a refilled view depends on the view that changed",
            () => inNamespace(async ns => {
        const script = (type: string) => "CREATE TABLE t (id int);"
                + " CREATE VIEW v AS SELECT id::" + type + " AS id FROM t;"
                + " CREATE MATERIALIZED VIEW m AS SELECT id FROM v";
        await converges(ns, script("int"));
        const approved = ReconcilePolicy.defaults()
                .withApprovedChange(await codeOf(ns, script("bigint"), "m"));
        await rejects(reconciler(ns, script("text"), approved).build().reconcile(),
                PolicyViolationException);
        await converges(ns, script("bigint"), approved);
    }));

    it("an approval code allows its drop next to a rename and nothing more",
            () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE old (id int, gone int, kept int)");
        const rename = "-- @reconciler rename TABLE old -> t\n-- @reconciler rename COLUMN old.id -> t.key\n";
        const script = rename + "CREATE TABLE t (key int, kept int)";
        const prune = ReconcilePolicy.defaults().withPrune(true);
        const approved = prune.withApprovedChange(await codeOf(ns, script, "gone"));
        await rejects(reconciler(ns, rename + "CREATE TABLE t (key int)", approved)
                .build().reconcile(), PolicyViolationException);
        await converges(ns, script, approved);
    }));

    // ---- 0.12: DDL lock timeout --------------------------------------------

    /** Runs `body` while another session holds an ACCESS SHARE lock on `t`. */
    async function whileReading(ns: string,
            body: (release: () => Promise<void>) => Promise<void>): Promise<void> {
        const c = await ds.connect();
        await c.setAutoCommit(false);
        await c.query("SELECT * FROM " + dialect.quoteIdentifier(ns) + ".t");
        try {
            await body(() => c.rollback());
        } finally {
            await c.rollback();
            await c.close();
        }
    }

    it("ddlLockTimeout retries the run until the lock is free",
            () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (id int)");
        await whileReading(ns, async release => {
            const run = reconciler(ns, "CREATE TABLE t (id int, extra int)")
                    .ddlLockTimeout(Duration.ofMillis(100)).ddlLockRetries(20)
                    .build().reconcile();
            await new Promise(r => setTimeout(r, 600));
            await release();
            assert.equal((await run).outcome, ReconcileOutcome.RECONCILED);
        });
        assert.ok(await columnExists(ns, "t", "extra"));
    }));

    it("ddlLockTimeout fails with ApplyException once its retries are used up",
            () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (id int)");
        await whileReading(ns, async release => {
            // without a bound the statement would wait for the reader, then succeed
            const unblock = setTimeout(() => void release(), 30000);
            try {
                await rejects(reconciler(ns, "CREATE TABLE t (id int, extra int)")
                        .ddlLockTimeout(Duration.ofMillis(100)).ddlLockRetries(1)
                        .build().reconcile(), ApplyException);
            } finally {
                clearTimeout(unblock);
            }
        });
        assert.ok(!(await columnExists(ns, "t", "extra")));
    }));

    // ---- 0.12: staged constraints ------------------------------------------

    const STAGED = "CREATE TABLE r (id int PRIMARY KEY);"
            + " CREATE TABLE t (id int, r int, CONSTRAINT c CHECK (id > 0),"
            + " CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id));";

    it("stagedConstraints adds NOT VALID, commits, then validates",
            () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE r (id int PRIMARY KEY); CREATE TABLE t (id int, r int);"
                + " INSERT INTO t VALUES (1, NULL)");
        const report = await reconciler(ns, STAGED).stagedConstraints(true).build().reconcile();
        assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
        const validations = report.applied.filter(c =>
                c.statements.join().includes("VALIDATE CONSTRAINT"));
        assert.equal(report.applied.filter(c =>
                c.statements.join().endsWith(" NOT VALID")).length, 2);
        assert.equal(validations.length, 2);
        assert.ok(validations.every(c => c.nonTransactional && c.hazard.validatesRows
                && c.hazard.lockLevel === LockLevel.SHARE_UPDATE_EXCLUSIVE));
        assert.deepEqual(report.plan.changes.filter(c => c.target.name === "c")
                .map(c => c.action), [ChangeAction.CREATE, ChangeAction.ALTER]);
        assert.equal((await reconciler(ns, STAGED).build().reconcile()).outcome,
                ReconcileOutcome.UP_TO_DATE);
    }));

    it("a staged constraint that rows violate stays NOT VALID and is finished"
            + " by a later run", () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE r (id int PRIMARY KEY); CREATE TABLE t (id int, r int);"
                + " INSERT INTO t VALUES (-1, NULL)");
        await rejects(reconciler(ns, STAGED).stagedConstraints(true).build().reconcile(),
                ApplyException);
        await setup(ns, "UPDATE t SET id = 1");
        const report = await converges(ns, STAGED);
        assert.ok(report.applied.length > 0);
        assert.ok(report.applied.every(c => c.safety === ChangeSafety.REBUILD
                && c.statements.join().includes("VALIDATE CONSTRAINT")));
    }));

    it("a table created in the run gets its constraints in one step",
            () => inNamespace(async ns => {
        const report = await reconciler(ns, STAGED).stagedConstraints(true).build().reconcile();
        assert.ok(report.applied.every(c => !c.nonTransactional));
    }));

    it("stagedConstraints leaves what PostgreSQL cannot stage in one step",
            () => inNamespace(async ns => {
        const partitioned = " CREATE TABLE p (id int, r int";
        await setup(ns, "CREATE TABLE r (id int PRIMARY KEY);" + partitioned
                + ") PARTITION BY RANGE (id)");
        const report = await reconciler(ns, "CREATE TABLE r (id int PRIMARY KEY);"
                + " ALTER TABLE r ADD CONSTRAINT nv CHECK (id > 0) NOT VALID;" + partitioned
                + ", CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id)) PARTITION BY RANGE (id)")
                .stagedConstraints(true).build().reconcile();
        assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
        assert.ok(report.applied.every(c => !c.nonTransactional));
    }));

    it("stagedConstraints adds a sub-partitioned partition's foreign key in one step",
            () => inNamespace(async ns => {
        const script = (fk: string) => "CREATE TABLE r (id int PRIMARY KEY);"
                + " CREATE TABLE p (id int, r int) PARTITION BY RANGE (id); CREATE TABLE c"
                + " PARTITION OF p" + fk + " FOR VALUES FROM (0) TO (9) PARTITION BY RANGE (r)";
        await setup(ns, script(""));
        const wanted = script(" (CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id))");
        const report = await reconciler(ns, wanted).stagedConstraints(true).build().reconcile();
        assert.deepEqual(report.applied.map(c => c.nonTransactional), [false]);
    }));

    // ---- 6.4: namespace of the non-transactional phase ------------------------

    const INDEXED = "CREATE TABLE t (name text); CREATE FUNCTION up(text) RETURNS text"
            + " IMMUTABLE LANGUAGE sql AS 'SELECT upper($1)'; CREATE UNIQUE INDEX i ON t (up(name))";

    /** Runs on one reused session; returns the error, if any, and the search_path left behind. */
    async function onPooledSession(ns: string): Promise<{ error: unknown; path: unknown }> {
        const connection = await ds.connect();
        const close = connection.close.bind(connection);
        connection.close = async () => {};
        try {
            await connection.execute("SET search_path = pg_catalog, \"$user\"");
            const error = await reconciler(ns, INDEXED).concurrentIndexes(true)
                    .dataSource({ connect: async () => connection }).build().reconcile()
                    .then(() => undefined, (e: unknown) => e);
            const [row] = await connection.query("SELECT current_setting('search_path') AS path");
            return { error, path: row!["path"] };
        } finally {
            await close();
        }
    }

    it("a concurrent index may call a function of the namespace",
            () => inNamespace(async ns => {
        assert.deepEqual(await onPooledSession(ns),
                { error: undefined, path: 'pg_catalog, "$user"' });
        assert.equal((await reconciler(ns, INDEXED).build().reconcile()).outcome,
                ReconcileOutcome.UP_TO_DATE);
    }));

    it("a failed concurrent index restores the session's search_path",
            () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (name text); INSERT INTO t VALUES ('a'), ('A')");
        const { error, path } = await onPooledSession(ns);
        assert.ok(error instanceof ApplyException);
        assert.match(String((error.cause as Error).message), /could not create unique index/);
        assert.equal(path, 'pg_catalog, "$user"');
    }));

    // ---- A.5: definitions are the same whatever the session's settings --------

    it("a snapshot does not depend on the session's settings", () => inNamespace(async ns => {
        await setup(ns, "CREATE TABLE t (id int, at timestamptz DEFAULT '2020-01-01 00:00:00+00', d date DEFAULT '2020-02-01', i interval DEFAULT '1 day 02:03', f float8 DEFAULT 0.1)");
        const connection = await ds.connect();
        try {
            const read = async (settings: string) => {
                await connection.execute("BEGIN; " + settings);
                const { fingerprint } = await dialect.readSnapshot(connection, ns);
                const [row] = await connection.query("SELECT current_setting('TimeZone') AS zone,"
                        + " current_setting('DateStyle') AS dates");
                await connection.execute("ROLLBACK");
                return { fingerprint, ...row };
            };
            const plain = await read("SET LOCAL TimeZone = 'UTC'");
            assert.deepEqual(await read("SET LOCAL TimeZone = 'Asia/Tokyo';"
                    + " SET LOCAL DateStyle = 'German, DMY'; SET LOCAL IntervalStyle = 'iso_8601';"
                    + " SET LOCAL extra_float_digits = -15; SET LOCAL quote_all_identifiers = on"),
                    { fingerprint: plain.fingerprint, zone: "Asia/Tokyo", dates: "German, DMY" });
        } finally {
            await connection.close();
        }
    }));

    it("a dump keeps column storage and partitioning", () => inNamespace(async ns => {
        const script = "CREATE TABLE t (id int, body text COMPRESSION pglz);"
                + " ALTER TABLE t ALTER COLUMN body SET STORAGE EXTERNAL;"
                + " CREATE TABLE p (id int, d int) PARTITION BY RANGE (id);"
                + " CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10)";
        await converges(ns, script);
        const dump = await reconciler(ns, script).build().dump();
        await inNamespace(async copy => {
            await converges(copy, dump);
            assert.deepEqual((await rows(copy, "SELECT attstorage AS storage FROM pg_attribute"
                    + " WHERE attrelid = '$ns.t'::regclass AND attname = 'body'"))
                    .map(r => r.storage), ["e"]);
            assert.deepEqual((await rows(copy, "SELECT relkind AS kind FROM pg_class"
                    + " WHERE oid = '$ns.p'::regclass")).map(r => r.kind), ["p"]);
        });
    }));

    it("a dump keeps revoked and default privileges", () => inNamespace(async ns => {
        await execute(ds, `SET search_path = ${ns}; CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1';`
                + " REVOKE EXECUTE ON FUNCTION f() FROM PUBLIC; CREATE TYPE e AS ENUM ('a');"
                + " REVOKE USAGE ON TYPE e FROM PUBLIC; CREATE TABLE t (a int);"
                + " GRANT SELECT ON t TO PUBLIC; REVOKE SELECT ON t FROM PUBLIC;"
                + ` ALTER DEFAULT PRIVILEGES IN SCHEMA ${ns} GRANT SELECT ON TABLES TO PUBLIC; RESET search_path`);
        const dump = await reconciler(ns, "").build().dump();
        assert.doesNotMatch(dump, /-- unsupported/);
        assert.match(dump, /REVOKE EXECUTE ON FUNCTION .*f"?\(\) FROM PUBLIC/);
        assert.match(dump, /REVOKE USAGE ON TYPE .* FROM PUBLIC/);
        assert.match(dump, /REVOKE ALL PRIVILEGES ON .*"t" FROM PUBLIC/);
        assert.match(dump, /ALTER DEFAULT PRIVILEGES .* GRANT SELECT ON TABLES TO PUBLIC/);
        assert.equal((await reconciler(ns, dump).build().plan()).differences.length, 0);
    }));

    it("an extension is created before what uses it", async () => {
        const name = "feat_ext_" + RUN_ID;
        await execute(ds, "CREATE DATABASE " + name);
        const own = database(name);
        try {
            await execute(own, "CREATE SCHEMA n");
            const result = await reconciler("n", "CREATE EXTENSION IF NOT EXISTS citext SCHEMA ${namespace};"
                    + " CREATE DOMAIN d AS citext; CREATE TABLE t (a d, b citext[]);"
                    + " CREATE VIEW v AS SELECT 'x'::citext AS c").dataSource(own).build().reconcile();
            assert.equal(result.outcome, ReconcileOutcome.RECONCILED);
        } finally {
            await execute(ds, "DROP DATABASE " + name);
        }
    });

    it("a saved plan with a rename, a retirement, a kept grant and late phases applies", async () => {
        const ns = await namespace();
        try {
            const before = "CREATE TABLE r (id int CONSTRAINT r_pk PRIMARY KEY);"
                    + "CREATE TABLE old_name (id int CONSTRAINT u_pk PRIMARY KEY, email text, r_id int);"
                    + "CREATE VIEW v AS SELECT id FROM old_name; GRANT SELECT ON v TO PUBLIC;"
                    + "CREATE TABLE gone (id int)";
            const after = "-- @reconciler rename TABLE old_name -> users\n"
                    + "-- @reconciler retire TABLE gone\n"
                    + "CREATE TABLE r (id int CONSTRAINT r_pk PRIMARY KEY);"
                    + "CREATE TABLE users (id int CONSTRAINT u_pk PRIMARY KEY, email text, r_id int,"
                    + " CONSTRAINT users_r_fk FOREIGN KEY (r_id) REFERENCES r (id));"
                    + "CREATE INDEX users_email_idx ON users (email);"
                    + "CREATE VIEW v AS SELECT id, email FROM users WHERE id > 0";
            await reconciler(ns, before).build().reconcile();
            const build = () => reconciler(ns, after,
                    ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                    .concurrentIndexes(true).stagedConstraints(true).build();
            const json = (await build().plan()).toJson();
            assert.equal((await build().applyJson(json)).outcome, ReconcileOutcome.RECONCILED);
            assert.equal((await build().reconcile()).outcome, ReconcileOutcome.UP_TO_DATE);
        } finally {
            await drop(ns);
        }
    });
});
