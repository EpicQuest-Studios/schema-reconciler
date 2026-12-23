import assert from "node:assert/strict";
import { after, before, describe, it } from "node:test";
import { ConfigurationException, Decision, DesiredState, ProofException, ReconcilePolicy, SchemaReconciler }
        from "@epicquest-studios/schema-reconciler-core";
import type { ProofOptions, SqlDataSource } from "@epicquest-studios/schema-reconciler-core";
import { PostgreSqlDialect } from "../src/PostgreSqlDialect.ts";
import { PgTestDataSource, available, database, execute } from "./PgTestDatabase.ts";

/** What prove() has to get right on PostgreSQL beyond the shared scenarios (5.9, A.8). */
const RUN = process.hrtime.bigint().toString(36);
const ds = new PgTestDataSource();
const [REAL, COPY] = ["rcl_real_" + RUN, "rcl_copy_" + RUN];

const real = database(REAL);
const copy = database(COPY);

async function rows(source: SqlDataSource, sql: string): Promise<Record<string, unknown>[]> {
    const connection = await source.connect();
    try {
        return await connection.query(sql);
    } finally {
        await connection.close();
    }
}

const schemas = async (source: SqlDataSource) => (await rows(source, "SELECT nspname FROM pg_namespace"
        + " WHERE nspname !~ '^pg_' AND nspname <> 'information_schema' ORDER BY 1")).map(r => r["nspname"]);

describe("ProofTest", { skip: !(await available()) ? "no PostgreSQL test database" : false }, () => {
    let sequence = 0;

    before(async () => {
        await execute(ds, "CREATE DATABASE " + REAL);
        await execute(ds, "CREATE DATABASE " + COPY);
    });

    after(async () => {
        await execute(ds, "DROP DATABASE IF EXISTS " + REAL);
        await execute(ds, "DROP DATABASE IF EXISTS " + COPY);
    });

    /** Loads the old schema into a new namespace and proves the plan for the new one. */
    async function prove(old: string, script: string, options: ProofOptions = {},
            configure = (b: ReturnType<typeof SchemaReconciler.builder>) => b,
            namespace = "p" + (++sequence)) {
        if (namespace !== "public") {
            await execute(real, "CREATE SCHEMA " + namespace);
        }
        const on = (s: string) => configure(SchemaReconciler.builder().dataSource(real)
                .scratchDataSource(copy).namespace(namespace).dialect(new PostgreSqlDialect())
                .desiredState(DesiredState.ofScript(s))).build();
        await on(old).reconcile();
        const reconciler = on(script);
        const plan = await reconciler.plan();
        return reconciler.proveJson(plan.toJson(), options);
    }

    const refused = (message: RegExp) => (e: Error) => {
        assert.ok(e instanceof ProofException, String(e.stack));
        assert.match(e.message, message);
        return true;
    };

    it("widened columns keep their values", async () => {
        const table = (n: string, c: string, v: string, i: string) => "CREATE DOMAIN money2 AS numeric(10,2);"
                + ` CREATE TABLE t (n ${n}, c ${c}, v ${v}, i ${i}, d money2, g int GENERATED ALWAYS AS (1) STORED)`;
        const report = await prove(table("numeric(6,2)", "char(3)", "varchar(5)", "int"),
                table("numeric(12,5)", "char(9)", "text", "bigint"),
                { seed: "INSERT INTO t VALUES (1.50, 'a', 'b ', 7, 1.10), (NULL, '', '', -1, 100)" });
        assert.deepEqual(report.losses, []);
        assert.equal(report.result.applied.length, 4);
        assert.deepEqual(await schemas(copy), ["public"], "the copy must be gone");
    });

    it("runs the steps that commit on the copy too", async () => {
        const old = "CREATE TYPE e AS ENUM ('a'); CREATE TABLE t (id int, e e);"
                + " CREATE TABLE p (id int PRIMARY KEY)";
        const report = await prove(old, "CREATE TYPE e AS ENUM ('a', 'b'); CREATE TABLE t (id int, e e DEFAULT 'b',"
                + " CONSTRAINT pos CHECK (id > 0)); CREATE INDEX i ON t (id); CREATE TABLE p (id int PRIMARY KEY)",
                { seed: "INSERT INTO ${namespace}.t VALUES (1, 'a')" },
                b => b.concurrentIndexes(true).stagedConstraints(true));
        assert.equal(report.tables.find(t => t.table.name === "t")!.rowsAfter, 1);
        assert.deepEqual(await schemas(copy), ["public"]);
        await assert.rejects(prove(old, old + "; CREATE UNIQUE INDEX i ON t (id)",
                { seed: "INSERT INTO t VALUES (1, 'a'), (1, 'a')" }, b => b.concurrentIndexes(true)),
                refused(/failed on the copy at CREATE INDEX t\.i: .*(duplicat|unique)/));
        assert.deepEqual(await schemas(copy), ["public"], "gone after a failure behind a commit");
    });

    it("a dropped partition explains the rows its table lost", async () => {
        const old = "CREATE TABLE m (id int) PARTITION BY RANGE (id);"
                + " CREATE TABLE m1 PARTITION OF m FOR VALUES FROM (0) TO (10);"
                + " CREATE TABLE m2 PARTITION OF m FOR VALUES FROM (10) TO (20)";
        const policy = ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY);
        let code = "";
        await assert.rejects(prove(old, old.replace(/;[^;]*$/, ""), { seed: "INSERT INTO m VALUES (1), (11), (12)" },
                b => b.policy(policy)), (e: Error) => {
            refused(/TABLE m: 2 rows lost as planned, but not approved by name/)(e);
            code = /approval code ([0-9a-f]{32})/.exec(e.message)![1]!;
            return true;
        });
        const report = await prove(old, old.replace(/;[^;]*$/, ""), { seed: "INSERT INTO m VALUES (1), (11), (12)" },
                b => b.policy(policy.withApprovedChange(code)));
        assert.deepEqual(report.losses.map(l => [l.count, l.approved]), [[2, true]]);
    });

    it("a default equal to the namespace name is ordinary text", async () => {
        const t = "CREATE TABLE t (id int, kind text DEFAULT 'shop'); COMMENT ON TABLE t IS 'see shop.t'";
        await execute(real, "CREATE SCHEMA shop; SET search_path = shop; " + t);
        const reconciler = SchemaReconciler.builder().dataSource(real).scratchDataSource(copy)
                .namespace("shop").dialect(new PostgreSqlDialect())
                .desiredState(DesiredState.ofScript("CREATE TABLE t (id int, kind text DEFAULT 'shop', n int)")).build();
        const report = await reconciler.prove(await reconciler.plan(),
                { seed: "INSERT INTO t VALUES (1, 'shop'), (2, 'mail@shop.example')" });
        assert.deepEqual(report.losses, []);
    });

    it("names what is in the way in the scratch database, and leaves it alone", async () => {
        const T = "CREATE TABLE t (id int)";
        const refuse = (message: RegExp) => (e: Error) => {
            assert.ok(e instanceof ConfigurationException, String(e.stack));
            assert.match(e.message, message);
            return true;
        };
        await assert.rejects(prove("", T, {}, b => b, "public"), refuse(new RegExp("scratch database '" + COPY
                + "' already has an empty schema \"public\", which PostgreSQL creates in every new database\\."
                + " .*DROP SCHEMA \"public\";")));
        assert.deepEqual(await schemas(copy), ["public"]);
        await execute(copy, "CREATE EXTENSION citext SCHEMA public; CREATE TABLE public.mine (id int PRIMARY KEY)");
        await assert.rejects(prove("", T, {}, b => b, "public"), refuse(
                /already has a schema "public" with 2 objects \(extension citext, table (public\.)?mine\); prove\(\) only/));
        assert.equal((await rows(copy, "SELECT 1 FROM pg_extension WHERE extname = 'citext'")).length, 1);
        await execute(copy, "DROP SCHEMA public CASCADE");
        await prove("", T, {}, b => b, "public");
        assert.deepEqual(await schemas(copy), []);
        const same = (b: ReturnType<typeof SchemaReconciler.builder>) => b.scratchDataSource(database(REAL));
        await assert.rejects(prove("", T, {}, same), (e: Error) => refuse(/points to the same database/)(e)
                && !e.message.includes("DROP"));
    });

    it("an extension that is elsewhere in the scratch database is not moved", async () => {
        await execute(copy, "CREATE SCHEMA other; CREATE EXTENSION citext SCHEMA other");
        await assert.rejects(prove("CREATE EXTENSION IF NOT EXISTS citext SCHEMA ${namespace}",
                "CREATE EXTENSION IF NOT EXISTS citext SCHEMA ${namespace}; CREATE TABLE t (id int)"),
                refused(/not identical to the target: .*EXTENSION extension:citext/));
        assert.deepEqual(await rows(copy, "SELECT extnamespace::regnamespace::text AS n FROM pg_extension"
                + " WHERE extname = 'citext'"), [{ n: "other" }]);
        await execute(copy, "DROP SCHEMA other CASCADE");
    });
});
