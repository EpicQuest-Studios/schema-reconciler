import assert from "node:assert/strict";
import test from "node:test";
import { Decision } from "../src/Decision.ts";
import { DesiredState } from "../src/DesiredState.ts";
import { ReconcileOutcome } from "../src/ReconcileOutcome.ts";
import { ReconcilePolicy } from "../src/ReconcilePolicy.ts";
import { SchemaReconciler } from "../src/SchemaReconciler.ts";
import { StalePlanException } from "../src/StalePlanException.ts";
import { ObjectId } from "../src/model/ObjectId.ts";
import { ObjectKind } from "../src/model/ObjectKind.ts";
import { FakeDb } from "./fake/FakeDb.ts";
import { FakeDialect } from "./fake/FakeDialect.ts";

/** A plan another reconciler issued is applied only when it is the plan this one computes (5.7). */
const NS = "saved";
const TWO = "CREATE TABLE a DEF v1; CREATE TABLE b DEF v1";
const INDEXED = "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1";

function fixture() {
    const db = new FakeDb();
    const dialect = new FakeDialect(db);
    return (script: string, policy = ReconcilePolicy.defaults()) => ({
        db,
        builder: SchemaReconciler.builder().dataSource(db.dataSource()).namespace(NS)
                .desiredState(DesiredState.ofScript(script)).dialect(dialect).policy(policy),
    });
}

/** The document types only what the edits below touch. */
interface PlanDocument {
    changes: { order: number, safety: string, reason: string, statements: string[] }[];
    differences: unknown[];
}

function edit(json: string, change: (plan: PlanDocument) => void): string {
    const document = JSON.parse(json) as PlanDocument;
    change(document);
    return JSON.stringify(document);
}

test("an edited plan is refused and names where it differs", async () => {
    const on = fixture();
    const json = (await on(TWO).builder.build().plan()).toJson();
    const edits: [RegExp, (plan: PlanDocument) => void][] = [
        [/change 2 \(TABLE b\)/, p => p.changes[1]!.statements.push("CREATE TABLE c DEF v1")],
        [/change 2 \(TABLE b\)/, p => p.changes.pop()],
        [/change 1 \(TABLE a\)/, p => { p.changes = []; }],
        [/change 3 \(TABLE b\)/, p => p.changes.push({ ...p.changes[1]!, order: 3 })],
        [/change 1 \(TABLE a\)/, p => { p.changes[0]!.reason = "harmless"; }],
        [/differences/, p => { p.differences = []; }],
    ];
    for (const [where, change] of edits) {
        const { db, builder } = on(TWO);
        await assert.rejects(builder.build().applyJson(edit(json, change)), (e: Error) => {
            assert.ok(e instanceof StalePlanException, String(e));
            assert.match(e.message, where);
            return true;
        });
        assert.equal(db.objectsIn(NS).size, 0);
    }
});

test("relabelling a destructive change does not get it past the policy", async () => {
    const on = fixture();
    const pruning = ReconcilePolicy.defaults().withPrune(true);
    const { db, builder } = on("CREATE TABLE keep DEF k", pruning);
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
    const json = edit((await builder.build().plan()).toJson(),
            p => p.changes.forEach(c => { c.safety = "ADDITIVE"; }));
    await assert.rejects(on("CREATE TABLE keep DEF k", pruning).builder.build().applyJson(json),
            StalePlanException);
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "extra")));
});

test("a plan made with other planning settings is refused", async () => {
    const on = fixture();
    const { db, builder } = on("CREATE TABLE keep DEF k", ReconcilePolicy.defaults().withPrune(true));
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
    const pruned = (await builder.build().plan()).toJson();
    await assert.rejects(on("CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withDestructive(Decision.APPLY)).builder.build()
            .applyJson(pruned), StalePlanException);
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "extra")));

    const other = fixture();
    const concurrent = (await other(INDEXED).builder.concurrentIndexes(true).build().plan()).toJson();
    await assert.rejects(other(INDEXED).builder.build().applyJson(concurrent), StalePlanException);
    assert.equal((await other(INDEXED).builder.concurrentIndexes(true).build()
            .applyJson(concurrent)).outcome, ReconcileOutcome.RECONCILED);
});

test("the applying side may approve what the planning side did not", async () => {
    const on = fixture();
    const pruning = ReconcilePolicy.defaults().withPrune(true);
    const { db, builder } = on("CREATE TABLE keep DEF k", pruning);
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
    const json = (await builder.build().plan()).toJson();
    const report = await on("CREATE TABLE keep DEF k", pruning.withDestructive(Decision.APPLY))
            .builder.build().applyJson(json);
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.ok(!db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "extra")));
});

test("a refused plan reaches neither listeners nor hooks", async () => {
    const on = fixture();
    const json = (await on(TWO).builder.build().plan()).toJson();
    const events: string[] = [];
    const { builder } = on(TWO);
    const applier = builder.listener({ planned() { events.push("planned"); } })
            .hook({ id: "h", phase: "PRE_APPLY", run: () => { events.push("hook"); } }).build();
    await assert.rejects(applier.applyJson(edit(json, p => p.changes.pop())), StalePlanException);
    assert.deepEqual(events, []);
    await applier.applyJson(json);
    assert.deepEqual(events, ["planned", "hook"]);
});

test("a plan object from another reconciler is checked too", async () => {
    const on = fixture();
    const plan = await on(INDEXED).builder.concurrentIndexes(true).build().plan();
    await assert.rejects(on(INDEXED).builder.build().apply(plan), StalePlanException);
    assert.equal((await on(INDEXED).builder.concurrentIndexes(true).build().apply(plan)).outcome,
            ReconcileOutcome.RECONCILED);
});

test("saved plans with renames and retirements still apply", async () => {
    const id = (name: string) => new ObjectId(ObjectKind.TABLE, name);
    const on = fixture();
    const make = () => on("CREATE TABLE new DEF v2",
            ReconcilePolicy.defaults().withDestructive(Decision.APPLY));
    const { db } = make();
    db.executeDirect(NS, "CREATE TABLE old DEF v1; CREATE TABLE gone DEF g");
    const build = () => make().builder.rename(id("old"), id("new")).retire(id("gone")).build();
    const report = await build().applyJson((await build().plan()).toJson());
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.deepEqual([...db.objectsIn(NS).keys()].map(o => o.name), ["new"]);
});
