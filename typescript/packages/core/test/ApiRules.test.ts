import assert from "node:assert/strict";
import test from "node:test";
import { ConfigurationException } from "../src/ConfigurationException.ts";
import { Decision } from "../src/Decision.ts";
import { DesiredState } from "../src/DesiredState.ts";
import { Duration } from "../src/Duration.ts";
import { IllegalArgumentError } from "../src/IllegalArgumentError.ts";
import { MultiReconcileReport } from "../src/MultiReconcileReport.ts";
import { ReconcileOutcome } from "../src/ReconcileOutcome.ts";
import { ReconcilePlan } from "../src/model/ReconcilePlan.ts";
import { ReconcilePolicy } from "../src/ReconcilePolicy.ts";
import { SchemaReconciler } from "../src/SchemaReconciler.ts";
import { Definition } from "../src/model/Definition.ts";
import { ObjectId } from "../src/model/ObjectId.ts";
import { ObjectKind } from "../src/model/ObjectKind.ts";
import { SchemaSnapshot } from "../src/model/SchemaSnapshot.ts";
import { FakeDb } from "./fake/FakeDb.ts";
import { FakeDialect } from "./fake/FakeDialect.ts";

/** The general API rules of spec 2.3 and the message rule of spec 7. */

const NS = "corex";

test("publicEntryPointsRejectNull", () => {
    const builder = SchemaReconciler.builder();
    assert.throws(() => builder.dataSource(null!), TypeError);
    assert.throws(() => builder.namespace(null!), TypeError);
    assert.throws(() => builder.desiredState(null!), TypeError);
    assert.throws(() => builder.dialect(null!), TypeError);
    assert.throws(() => builder.scratchDataSource(null!), TypeError);
    assert.throws(() => builder.policy(null!), TypeError);
    assert.throws(() => builder.lockTimeout(null!), TypeError);
    assert.throws(() => builder.statementTimeout(null!), TypeError);
    assert.throws(() => builder.listener(null!), TypeError);
    assert.throws(() => builder.filter(null!), TypeError);
    assert.throws(() => DesiredState.ofScript(null!), TypeError);
    assert.throws(() => DesiredState.ofPath(null!), TypeError);
    assert.throws(() => new Definition(null!), TypeError);
    assert.throws(() => new ObjectId(ObjectKind.TABLE, null!), TypeError);
    assert.throws(() => new ReconcilePlan(null!, "d", "a", "b", [], []), TypeError);
    assert.throws(() => SchemaSnapshot.of(null!), TypeError);
});

test("policyRejectsAMissingDecision", () => {
    const policy = ReconcilePolicy.defaults();
    for (const missing of [null!, undefined!] as Decision[]) {
        assert.throws(() => policy.withAdditive(missing), TypeError);
        assert.throws(() => policy.withRebuild(missing), TypeError);
        assert.throws(() => policy.withDestructive(missing), TypeError);
        assert.throws(() => policy.withUnsupported(missing), TypeError);
        assert.throws(() => policy.withUnsupportedCategory("comment", missing), TypeError);
        assert.throws(() => policy.withDestructiveCategory("column:drop", missing), TypeError);
        assert.throws(() => policy.withDestructiveObject(new ObjectId(ObjectKind.TABLE, "t"), missing),
                TypeError);
    }
});

test("recordsCopyTheirCollections", () => {
    const changes: any[] = [];
    const plan = new ReconcilePlan("ns", "d", "a", "b", [], changes);
    changes.push(null);
    assert.equal(plan.changes.length, 0);
    assert.throws(() => (plan.changes as any).push(null), TypeError);
});

test("builderMessagesNameTheOffendingProperty", () => {
    const db = new FakeDb();
    try {
        SchemaReconciler.builder().namespace(NS)
                .desiredState(DesiredState.ofScript("")).build();
        assert.fail("expected ConfigurationException");
    } catch (e: any) {
        assert.ok(e instanceof ConfigurationException);
        assert.match(e.message, /dataSource/);
    }
    try {
        SchemaReconciler.builder().dataSource(db.dataSource()).namespace(NS)
                .desiredState(DesiredState.ofScript("")).dialect(new FakeDialect(db))
                .lockTimeout(Duration.ZERO).build();
        assert.fail("expected ConfigurationException");
    } catch (e: any) {
        assert.match(e.message, /lockTimeout/);
    }
    try {
        SchemaReconciler.builder().dataSource(db.dataSource()).namespace(NS)
                .desiredState(DesiredState.ofScript("")).dialect(new FakeDialect(db))
                .statementTimeout(Duration.ofMillis(-1)).build();
        assert.fail("expected ConfigurationException");
    } catch (e: any) {
        assert.match(e.message, /statementTimeout/);
    }
});

test("runMessagesRaisedBelowTheEngineNameTheNamespace", async () => {
    const db = new FakeDb();
    const unsupported = new class extends FakeDialect {
        override supports(): boolean {
            return false;
        }
    }(db);
    const reconciler = SchemaReconciler.builder().dataSource(db.dataSource())
            .namespace(NS).desiredState(DesiredState.ofScript("CREATE TABLE t DEF v"))
            .dialect(unsupported).build();
    let e: unknown;
    try {
        await reconciler.plan();
    } catch (x) {
        e = x;
    }
    assert.ok(e instanceof ConfigurationException);
    assert.match((e as Error).message, new RegExp("namespace '" + NS + "'"));
});

test("policyRejectsApplyForUnsupported", () => {
    assert.throws(() => ReconcilePolicy.defaults().withUnsupported(Decision.APPLY),
            IllegalArgumentError);
    assert.throws(() => ReconcilePolicy.defaults()
            .withUnsupportedCategory("extension", Decision.APPLY), IllegalArgumentError);
});

test("policyRejectsAnUnknownDecision", () => {
    const policy = ReconcilePolicy.defaults();
    const id = new ObjectId(ObjectKind.TABLE, "t");
    for (const bad of ["aply", "apply", "", 1, {}] as unknown as Decision[]) {
        for (const build of [
            () => policy.withAdditive(bad), () => policy.withRebuild(bad),
            () => policy.withDestructive(bad), () => policy.withUnsupported(bad),
            () => policy.withDestructiveCategory("table:drop", bad),
            () => policy.withDestructiveObject(id, bad),
            () => policy.withUnsupportedCategory("comment", bad),
            () => new ReconcilePolicy(bad, Decision.APPLY, Decision.FAIL, Decision.FAIL),
            () => new ReconcilePolicy(Decision.APPLY, Decision.APPLY, Decision.FAIL, Decision.FAIL,
                    new Map([["comment", bad]])),
            () => new ReconcilePolicy(Decision.APPLY, Decision.APPLY, Decision.FAIL, Decision.FAIL,
                    undefined, false, new Map([["table", bad]])),
            () => new ReconcilePolicy(Decision.APPLY, Decision.APPLY, Decision.FAIL, Decision.FAIL,
                    undefined, false, undefined, [[id, bad]]),
        ]) {
            assert.throws(build, IllegalArgumentError, build + " with " + JSON.stringify(bad));
        }
    }
});

test("policyAndReportCannotBeChangedThroughTheirCollections", () => {
    const id = new ObjectId(ObjectKind.TABLE, "t");
    const code = "0".repeat(32);
    const policy = ReconcilePolicy.defaults().withDestructiveCategory("table", Decision.FAIL)
            .withUnsupportedCategory("comment", Decision.FAIL);
    (policy.destructiveCategories as Map<string, Decision>).set("table", Decision.APPLY);
    (policy.unsupportedCategories as Map<string, Decision>).set("comment", Decision.APPLY);
    (policy.approvedChanges as Set<string>).add(code);
    assert.deepEqual([...policy.destructiveCategories], [["table", Decision.FAIL]]);
    assert.deepEqual([...policy.unsupportedCategories], [["comment", Decision.FAIL]]);
    assert.equal(policy.approvedChanges.size, 0);
    assert.equal(policy.destructiveDecision(id, "drop"), Decision.FAIL);
    const internals = policy as unknown as Record<string, { set?: unknown; add?: unknown } | undefined>;
    for (const name of Object.keys(policy)) {
        assert.ok(internals[name]?.set === undefined && internals[name]?.add === undefined, name);
    }

    const report = new MultiReconcileReport(ReconcileOutcome.UP_TO_DATE, new Map(), Duration.ofMillis(1));
    (report.reports as Map<string, unknown>).set("x", undefined);
    assert.equal(report.reports.size, 0);
});

test("objectIdEnforcesParentAndNameRules", () => {
    assert.throws(() => new ObjectId(ObjectKind.COLUMN, "c"), IllegalArgumentError);
    assert.throws(() => new ObjectId(ObjectKind.TABLE, "t", "p"), IllegalArgumentError);
    assert.throws(() => new ObjectId(ObjectKind.TABLE, ""), IllegalArgumentError);
    assert.throws(() => new ObjectId(ObjectKind.COLUMN, "c", ""), IllegalArgumentError);
    new ObjectId(ObjectKind.INDEX, "i", "t");
    new ObjectId(ObjectKind.TRIGGER, "tr", "t");
    new ObjectId(ObjectKind.CHECK, "ck", "t");
});

test("buildOpensNoConnection", () => {
    const db = new FakeDb();
    const failing = {
        connect() {
            throw new Error("build() must not connect");
        },
    };
    SchemaReconciler.builder().dataSource(failing).namespace("corex")
            .desiredState(DesiredState.ofScript("")).dialect(new FakeDialect(db)).build();
});
