import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { describe, it } from "node:test";
import { Decision, DesiredState, ReconcileOutcome, ReconcilePolicy, SchemaReconciler }
        from "@epicquest-studios/schema-reconciler-core";
import { PostgreSqlDialect } from "../src/PostgreSqlDialect.ts";
import { PgTestDataSource, available, execute } from "./PgTestDatabase.ts";

/** The shared migrations in `java/fixtures/migrations/postgresql.sql`. */

const dbUp = await available();
const ds = new PgTestDataSource();
const RUN_ID = process.hrtime.bigint().toString(16);

const cases = readFileSync(new URL("../../../../java/fixtures/migrations/postgresql.sql",
        import.meta.url), "utf8").split("\n-- case: ").slice(1).map(text => {
    const [head, rest] = text.split("\n-- actual\n") as [string, string];
    const [name, flags = ""] = head.split("\n-- flags: ") as [string, string?];
    const [actual, desired] = rest.split("\n-- desired\n") as [string, string];
    return { name, flags, actual, desired };
});

describe("MigrationFixtureTest", {
    skip: !dbUp ? "no PostgreSQL test database" : false,
}, () => {
    for (const [i, { name, flags, actual, desired }] of cases.entries()) {
        it(name, async () => {
            const ns = "mig_" + RUN_ID + "_" + i;
            await execute(ds, "CREATE SCHEMA " + ns + "; SET search_path = " + ns + "; " + actual);
            try {
                const policy = ReconcilePolicy.defaults().withPrune(true)
                        .withDestructive(Decision.APPLY)
                        .withUnsupported(flags.includes("unsupported") ? Decision.REPORT : Decision.FAIL);
                const run = () => SchemaReconciler.builder().dataSource(ds).namespace(ns)
                        .desiredState(DesiredState.ofScript(desired)).dialect(new PostgreSqlDialect())
                        .policy(policy).concurrentIndexes(flags.includes("concurrent"))
                        .build().reconcile();
                assert.equal((await run()).outcome, ReconcileOutcome.RECONCILED);
                const again = await run();
                assert.deepEqual(again.plan.changes.map(c => c.statements), []);
            } finally {
                await execute(ds, "DROP SCHEMA " + ns + " CASCADE");
            }
        });
    }
});
