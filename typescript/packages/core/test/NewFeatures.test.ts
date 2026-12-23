import assert from "node:assert/strict";
import test from "node:test";
import { ApplyException } from "../src/ApplyException.ts";
import { ConfigurationException } from "../src/ConfigurationException.ts";
import { Decision } from "../src/Decision.ts";
import { DesiredState } from "../src/DesiredState.ts";
import { DesiredStateException } from "../src/DesiredStateException.ts";
import { Duration } from "../src/Duration.ts";
import { IllegalArgumentError } from "../src/IllegalArgumentError.ts";
import { PlanningException } from "../src/PlanningException.ts";
import { PolicyViolationException } from "../src/PolicyViolationException.ts";
import { ReconcileOutcome } from "../src/ReconcileOutcome.ts";
import { ReconcilePolicy } from "../src/ReconcilePolicy.ts";
import { SchemaReconciler } from "../src/SchemaReconciler.ts";
import { VerificationException } from "../src/VerificationException.ts";
import { parseDirectives } from "../src/internal/RenameHints.ts";
import { ChangeAction } from "../src/model/ChangeAction.ts";
import { ChangeHazard } from "../src/model/ChangeHazard.ts";
import { ChangeSafety } from "../src/model/ChangeSafety.ts";
import { Definition } from "../src/model/Definition.ts";
import { DifferenceType } from "../src/model/DifferenceType.ts";
import { LockLevel } from "../src/model/LockLevel.ts";
import { ObjectId } from "../src/model/ObjectId.ts";
import { ObjectKind } from "../src/model/ObjectKind.ts";
import { PlannedChange } from "../src/model/PlannedChange.ts";
import { ReconcilePlan } from "../src/model/ReconcilePlan.ts";
import { SchemaObject } from "../src/model/SchemaObject.ts";
import { Dialect } from "../src/spi/Dialect.ts";
import { FakeDb } from "./fake/FakeDb.ts";
import { FakeDialect } from "./fake/FakeDialect.ts";

/**
 * Unit coverage for the spec 5.5–5.6 and serialisation features on
 * {@link FakeDb}: the prune policy, JSON plans, hazard metadata,
 * concurrent indexes and rename hints.
 */
const NS = "featx";

function fixture() {
    const db = new FakeDb();
    const dialect = new FakeDialect(db);
    return { db, dialect };
}

async function rejected(promise: Promise<unknown>): Promise<unknown> {
    try {
        await promise;
    } catch (e) {
        return e;
    }
    assert.fail("expected rejection");
}

function reconciler(db: FakeDb, dialect: FakeDialect, script: string,
                    policy?: ReconcilePolicy) {
    const b = SchemaReconciler.builder()
            .dataSource(db.dataSource())
            .namespace(NS)
            .desiredState(DesiredState.ofScript(script))
            .dialect(dialect);
    if (policy !== undefined) {
        b.policy(policy);
    }
    return b;
}

// ---- prune (5.5) ------------------------------------------------------

test("pruneOffLeavesUnexpectedObjectsAlone", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k")
            .build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.UP_TO_DATE);
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "extra")));
});

test("pruneDropsAnUnexpectedTableDestructively", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY)).build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.ok(!db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "extra")));
    const drop = report.applied.find(c => c.action === ChangeAction.DROP
            && c.target.name === "extra");
    assert.ok(drop !== undefined);
    assert.equal(drop.safety, ChangeSafety.DESTRUCTIVE);
});

test("pruneDropsAnUnexpectedViewAsRebuild", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k;"
            + " CREATE VIEW stray REQUIRES TABLE:keep DEF v");
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withPrune(true)).build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.ok(!db.objectsIn(NS).has(new ObjectId(ObjectKind.VIEW, "stray")));
    const drop = report.applied.find(c => c.action === ChangeAction.DROP
            && c.target.kind === ObjectKind.VIEW);
    assert.ok(drop !== undefined);
    assert.equal(drop.safety, ChangeSafety.REBUILD);
});

test("theWarningNamesOnlyUnexpectedObjectsThatAreStillThere", async t => {
    const warn = t.mock.method(console, "warn", () => {});
    for (const [before, after, prune, drop, left] of [
        ["CREATE TABLE keep DEF k; CREATE TABLE gone DEF g; CREATE TABLE guarded DEF s",
            "CREATE TABLE keep DEF k", true, true, ["TABLE guarded"]],
        ["CREATE TABLE keep DEF k; CREATE TABLE gone DEF g",
            "CREATE TABLE keep DEF k", true, false, ["TABLE gone"]],
        ["CREATE TABLE keep DEF k; CREATE TABLE extra DEF e",
            "CREATE TABLE keep DEF k; CREATE TABLE added DEF a", false, false, ["TABLE extra"]],
        ["CREATE TABLE keep DEF k; CREATE TABLE extra DEF e",
            "CREATE TABLE keep DEF k", false, false, ["TABLE extra"]],
        ["CREATE TABLE old DEF v",
            "-- @reconciler rename TABLE old -> new\nCREATE TABLE new DEF v", false, false, []],
    ] as const) {
        warn.mock.resetCalls();
        const { db, dialect } = fixture();
        db.executeDirect(NS, before);
        await reconciler(db, dialect, after, ReconcilePolicy.defaults().withPrune(prune)
                .withDestructive(drop ? Decision.APPLY : Decision.REPORT))
                .pruneFilter(id => id.name !== "guarded").build().reconcile();
        assert.deepEqual(warn.mock.calls.flatMap(c =>
                /unexpected object (.*) is not/.exec(String(c.arguments[0]))?.[1] ?? []), left, before);
    }
});

test("anUnexpectedObjectThatOnlyRestatesTheDefaultsIsNoDifference", async () => {
    const { db, dialect } = fixture();
    const id = new ObjectId(ObjectKind.PRIVILEGES, "t");
    db.putObject(NS, new SchemaObject(id, new Definition("defaults"), new Set(),
            new Map([[Dialect.IMPLICIT_ATTRIBUTE, "true"]])));
    const absent = await reconciler(db, dialect, "").build().plan();
    assert.deepEqual(absent.differences, []);
    const drifted = await reconciler(db, dialect, "CREATE PRIVILEGES t DEF more").build().plan();
    assert.deepEqual(drifted.differences.map(d => d.type), [DifferenceType.DRIFTED]);
});

test("pruneSuppressesChildDropsCoveredByAnUnexpectedParent", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k;"
            + " CREATE TABLE stray DEF s; CREATE COLUMN stray.c DEF c");
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY)).build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    const drops = report.plan.changes.filter(c => c.action === ChangeAction.DROP);
    assert.equal(drops.length, 1, "the table's drop covers its column");
    assert.equal(drops[0]!.target.kind, ObjectKind.TABLE);
});

test("pruneColumnOnExpectedTableRendersDropColumn", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE COLUMN keep.c DEF c");
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY)).build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.ok(!db.objectsIn(NS).has(new ObjectId(ObjectKind.COLUMN, "c", "keep")));
    const drop = report.applied.find(c => c.action === ChangeAction.DROP);
    assert.ok(drop !== undefined);
    assert.equal(drop.target.kind, ObjectKind.COLUMN);
    assert.equal(drop.safety, ChangeSafety.DESTRUCTIVE);
});


test("pruneDropsOrdinaryDependentsInReverseDependencyOrder", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k;"
            + " CREATE TABLE victim DEF v; CREATE VIEW dependent REQUIRES TABLE:victim DEF d");
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY)).build().reconcile();
    const viewAt = report.plan.changes.findIndex(c => c.action === ChangeAction.DROP
            && c.target.kind === ObjectKind.VIEW && c.target.name === "dependent");
    const tableAt = report.plan.changes.findIndex(c => c.action === ChangeAction.DROP
            && c.target.kind === ObjectKind.TABLE && c.target.name === "victim");
    assert.ok(viewAt >= 0 && tableAt >= 0,
            "dependent and victim must both have standalone drops");
    assert.ok(viewAt < tableAt, "dependent drop must precede prerequisite drop");
});

test("pruneStillFailsOnExternalDependent", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE victim DEF v");
    db.putObject(NS, FakeDb.externalDependent(
            new ObjectId(ObjectKind.OTHER, "foreign.obj"),
            new ObjectId(ObjectKind.TABLE, "victim")));
    await assert.rejects(() => reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY)).build().reconcile(),
            PlanningException);
});

test("pruneStillFailsOnUnprunableOtherDependent", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE victim DEF v;"
            + " CREATE OTHER sticky REQUIRES TABLE:victim DEF o");
    await assert.rejects(() => reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY)).build().reconcile(),
            PlanningException);
});

// ---- machine-readable plans (JSON) -------------------------------------

test("planJsonRoundTripsAndApplyJsonApplies", async () => {
    const { db, dialect } = fixture();
    const planned = await reconciler(db, dialect, "CREATE TABLE t DEF v1")
            .build().plan();
    const json = planned.toJson();
    const restored = ReconcilePlan.fromJson(json);
    assert.equal(restored.differences.length, planned.differences.length);
    assert.equal(restored.changes.length, planned.changes.length);
    assert.equal(restored.toJson(), json, "serialisation is stable");

    const report = await reconciler(db, dialect, "CREATE TABLE t DEF v1")
            .build().applyJson(json);
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "t")));
});

test("fromJsonRejectsInvalidDocuments", () => {
    for (const bad of [
            "", "{}", "[]", "null", "42",
            JSON.stringify({ schemaVersion: 2 }),
            JSON.stringify({ schemaVersion: 1, targetNamespace: "x" }),
            JSON.stringify({ schemaVersion: 1, targetNamespace: "x",
                    dialectId: "fake", actualFingerprint: "fp",
                    desiredFingerprint: "fp2", differences: {},
                    changes: [] }),
            JSON.stringify({ schemaVersion: 1, targetNamespace: "x",
                    dialectId: "fake", actualFingerprint: "fp",
                    desiredFingerprint: "fp2", differences: [],
                    changes: [{ order: "1" }] })]) {
        assert.throws(() => ReconcilePlan.fromJson(bad), IllegalArgumentError,
                "input: " + bad);
    }
});

test("applyJsonRejectsAStalePlan", async () => {
    const { db, dialect } = fixture();
    const planned = await reconciler(db, dialect, "CREATE TABLE t DEF v1")
            .build().plan();
    db.executeDirect(NS, "CREATE TABLE other DEF o");
    const e = await rejected(reconciler(db, dialect, "CREATE TABLE t DEF v1")
            .build().applyJson(planned.toJson()));
    assert.ok(e instanceof Error);
});

// ---- hazard metadata ---------------------------------------------------

test("hazardDefaultsAreTrivial", () => {
    const c = new PlannedChange(1, new ObjectId(ObjectKind.TABLE, "t"),
            ChangeAction.CREATE, ChangeSafety.ADDITIVE, [], undefined, "r");
    assert.equal(c.nonTransactional, false);
    assert.ok(c.hazard.isTrivial);
    assert.equal(ChangeHazard.NONE.lockLevel, LockLevel.NONE);
});

test("planSqlHeadersCarryNonTrivialHazards", async () => {
    const { db, dialect } = fixture();
    const planned = await reconciler(db, dialect,
            "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1")
            .concurrentIndexes(true).build().plan();
    const sql = planned.toSql();
    assert.ok(sql.includes("hazard: lock SHARE_UPDATE_EXCLUSIVE"),
            sql);
    assert.ok(sql.includes("non-transactional"), sql);
    // a hazard-aware change surfaces its lock in the header
    const hazard = new PlannedChange(1, new ObjectId(ObjectKind.TABLE, "x"),
            ChangeAction.ALTER, ChangeSafety.REBUILD, ["ALTER TABLE x"], undefined,
            "r", false, new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE,
                    true, false, ["heavy"]));
    assert.ok(hazard.hazard.rewritesTable);
    assert.equal(hazard.hazard.lockLevel, LockLevel.ACCESS_EXCLUSIVE);
});

// ---- concurrent indexes (5.6) -------------------------------------------

test("concurrentIndexesRunsTheIndexCreateNonTransactionally", async () => {
    const { db, dialect } = fixture();
    const report = await reconciler(db, dialect,
            "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1")
            .concurrentIndexes(true).build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    const index = report.applied.find(c => c.target.kind === ObjectKind.INDEX);
    assert.ok(index !== undefined);
    assert.equal(index.nonTransactional, true);
    assert.equal(index.hazard.lockLevel, LockLevel.SHARE_UPDATE_EXCLUSIVE);
    // a second run stays converged
    const again = await reconciler(db, dialect,
            "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1")
            .concurrentIndexes(true).build().reconcile();
    assert.equal(again.outcome, ReconcileOutcome.UP_TO_DATE);
});

test("concurrentIndexesOffKeepsIndexCreatesTransactional", async () => {
    const { db, dialect } = fixture();
    const report = await reconciler(db, dialect,
            "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1").build().reconcile();
    const index = report.applied.find(c => c.target.kind === ObjectKind.INDEX);
    assert.ok(index !== undefined);
    assert.equal(index.nonTransactional, false);
});

// ---- rename hints (5.5.1) -------------------------------------------------

test("builderRenameTurnsDropCreateIntoARename", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE old DEF v1");
    const report = await reconciler(db, dialect, "CREATE TABLE new DEF v1")
            .rename(new ObjectId(ObjectKind.TABLE, "old"),
                    new ObjectId(ObjectKind.TABLE, "new"))
            .build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "new")));
    assert.ok(!db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "old")));
    const rename = report.applied.find(c => c.target.name === "new");
    assert.ok(rename !== undefined);
    assert.equal(rename.action, ChangeAction.ALTER);
    assert.ok(rename.statements[0]!.startsWith("RENAME TABLE old TO new"));
    // no drop+create pair survived
    assert.ok(report.applied.every(c => c.action !== ChangeAction.DROP));
});

test("scriptRenameDirectiveIsPickedUp", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE old DEF v1");
    const script = "-- @reconciler rename TABLE old -> new\n"
            + "CREATE TABLE new DEF v1";
    const report = await reconciler(db, dialect, script).build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "new")));
    assert.ok(!db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "old")));
});

test("renameWithDriftAppliesTheFollowUpChange", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k;"
            + " CREATE VIEW old REQUIRES TABLE:keep DEF v1");
    const report = await reconciler(db, dialect,
            "CREATE TABLE keep DEF k; CREATE VIEW new REQUIRES TABLE:keep DEF v2")
            .rename(new ObjectId(ObjectKind.VIEW, "old"),
                    new ObjectId(ObjectKind.VIEW, "new"))
            .build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    const renamed = db.objectsIn(NS).get(new ObjectId(ObjectKind.VIEW, "new"));
    assert.equal(renamed!.definition.canonical, "v2");
    // the rename ran before the recreate pair
    const rename = report.applied.find(c => c.action === ChangeAction.ALTER)!;
    assert.ok(rename.statements[0]!.startsWith("RENAME VIEW old TO new"));
});

test("aRenamedTableKeepsTheChangesInsideIt", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE old DEF t; CREATE COLUMN old.a DEF v1;"
            + " CREATE COLUMN old.b DEF b; CREATE INDEX old.i DEF v1");
    const planned = async (script: string) => (await reconciler(db, dialect,
            "-- @reconciler rename TABLE old -> new\n" + script).build().plan())
            .changes.map(c => c.action + " " + c.target);
    const [rename, ...rest] = await planned("CREATE TABLE new DEF t; CREATE COLUMN new.a DEF v2;"
            + " CREATE COLUMN new.b DEF b; CREATE COLUMN new.c DEF c; CREATE INDEX new.i DEF v2");
    assert.equal(rename, "ALTER TABLE new");
    assert.deepEqual(rest.sort(), ["ALTER COLUMN new.a", "CREATE COLUMN new.c",
        "CREATE INDEX new.i", "DROP INDEX new.i"]);
    assert.deepEqual(await planned("CREATE TABLE new DEF t; CREATE COLUMN new.a DEF v1;"
            + " CREATE COLUMN new.b DEF b; CREATE INDEX new.i DEF v1"), ["ALTER TABLE new"]);
});

test("aRenameBringsAlongTheNamesMadeFromIt", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE old DEF t; CREATE COLUMN old.v DEF c; CREATE COLUMN old.v_id DEF c;"
            + " CREATE INDEX old.old_v_idx DEF v1; CREATE INDEX old.old_v_id_idx DEF v1;"
            + " CREATE INDEX old.old_v_key DEF v1; CREATE INDEX old.mine DEF v1");
    const plan = await reconciler(db, dialect, "-- @reconciler rename TABLE old -> new\n"
            + "-- @reconciler rename COLUMN old.v -> new.w\n"
            + "CREATE TABLE new DEF t; CREATE COLUMN new.w DEF c; CREATE COLUMN new.v_id DEF c;"
            + " CREATE INDEX new.new_w_idx DEF v1; CREATE INDEX new.new_v_id_idx DEF v1;"
            + " CREATE INDEX new.new_w_key DEF v2; CREATE INDEX new.mine DEF v1").build().plan();
    // new_w_key has another definition, so it is not the old one under a new name
    assert.deepEqual(plan.changes.map(c => c.action + " " + c.target).sort(), ["ALTER COLUMN new.w", "ALTER INDEX new.new_v_id_idx", "ALTER INDEX new.new_w_idx",
        "ALTER TABLE new", "CREATE INDEX new.new_w_key"]);
});

test("aDialectMayRenderNothingForWhatARenameBringsAlong", async () => {
    const { db, dialect } = fixture();
    const render = dialect.render.bind(dialect);
    dialect.render = (difference, ...rest) =>
            difference.id.kind === ObjectKind.INDEX ? [] : render(difference, ...rest);
    db.executeDirect(NS, "CREATE TABLE t DEF t; CREATE COLUMN t.v DEF c; CREATE INDEX t.i DEF v1");
    const renamed = reconciler(db, dialect, "-- @reconciler rename COLUMN t.v -> w\n"
            + "CREATE TABLE t DEF t; CREATE COLUMN t.w DEF c; CREATE INDEX t.i DEF w1").build();
    const plan = await renamed.plan();
    assert.deepEqual(plan.changes.map(c => c.action + " " + c.target), ["ALTER COLUMN t.w"]);
    assert.deepEqual(plan.differences, []);
    // the fake database leaves the index as it was, which must not go unnoticed
    const error = await rejected(renamed.reconcile());
    assert.ok(error instanceof VerificationException, String(error));
    assert.deepEqual(error.remaining.map(d => d.id.toString()), ["INDEX t.i"]);
    assert.ok(await rejected(reconciler(db, dialect, "CREATE TABLE t DEF t;"
            + " CREATE COLUMN t.v DEF c; CREATE INDEX t.i DEF w1").build().plan())
            instanceof PlanningException);
});

test("aRenamedTableWithAColumnTheScriptDoesNotListIsRefused", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE old DEF t; CREATE COLUMN old.a DEF a; CREATE COLUMN old.z DEF z");
    const r = reconciler(db, dialect, "-- @reconciler rename TABLE old -> new\n"
            + "CREATE TABLE new DEF t; CREATE COLUMN new.a DEF a").build();
    assert.deepEqual((await r.plan()).changes.filter(c => c.statements.length === 0)
            .map(c => c.target + ": " + c.reason), ["TABLE new: unexpected column z"]);
    assert.ok(await rejected(r.reconcile()) instanceof PolicyViolationException);
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "old")));
});

test("directivesTakeQuotedNamesWithSpaces", () => {
    const { renameHints, retireTargets } = parseDirectives(
            '-- @reconciler rename INDEX "my table"."an ""old"" one" -> "the new one"\n'
            + '-- @reconciler retire VIEW "last year"\n');
    assert.deepEqual(renameHints.map(h => [h.from.parent, h.from.name, h.to.parent, h.to.name]),
            [["my table", 'an "old" one', "my table", "the new one"]]);
    assert.deepEqual(retireTargets.map(t => t.name), ["last year"]);
    assert.throws(() => parseDirectives('-- @reconciler rename TABLE "a -> b'), DesiredStateException);
});

test("anAlreadyAppliedRenameHintIsAnIdempotentNoOp", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE new DEF v1");
    const report = await reconciler(db, dialect, "CREATE TABLE new DEF v1")
            .rename(new ObjectId(ObjectKind.TABLE, "old"),
                    new ObjectId(ObjectKind.TABLE, "new"))
            .build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.UP_TO_DATE);
});

test("renameWithBothSidesPresentIsAPlanningError", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE old DEF v1; CREATE TABLE new DEF v2");
    const e = await rejected(reconciler(db, dialect, "CREATE TABLE new DEF v2")
            .rename(new ObjectId(ObjectKind.TABLE, "old"),
                    new ObjectId(ObjectKind.TABLE, "new"))
            .build().reconcile());
    assert.ok(e instanceof PlanningException, String(e));
});


test("planJsonStrictFields", () => {
    const valid = JSON.stringify({ schemaVersion: 1, targetNamespace: "x",
            dialectId: "fake", actualFingerprint: "fp", desiredFingerprint: "fp2",
            differences: [], changes: [{ order: 1,
                    target: { kind: "TABLE", name: "t", parent: null },
                    action: "CREATE", safety: "ADDITIVE", statements: [],
                    expected: "x", reason: "r", nonTransactional: false,
                    hazard: { lockLevel: "NONE", rewritesTable: false,
                            validatesRows: false, notes: [] } }] });
    for (const mutate of [
            (o: any) => { o.changes[0].expected = 42; },
            (o: any) => { delete o.changes[0].hazard; },
            (o: any) => { o.changes[0].order = 2; },
            (o: any) => { o.differences = [{ id: { kind: "TABLE", name: "t", parent: null },
                    type: "MISSING", expected: 42, actual: null }]; }]) {
        const doc = JSON.parse(valid);
        mutate(doc);
        assert.throws(() => ReconcilePlan.fromJson(JSON.stringify(doc)),
                IllegalArgumentError);
    }
});

// ---- 0.11 targeted retirement, scoped prune and hooks -------------------

test("retireDropsWithoutPruneAndRejectsContradictions", async () => {
    const { db, dialect } = fixture();
    const old = new ObjectId(ObjectKind.TABLE, "old");
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE old DEF o");
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
            .retire(old).build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.ok(!db.objectsIn(NS).has(old));
    assert.ok(report.applied.some(c => c.action === ChangeAction.DROP
            && c.target.equals(old) && c.reason.includes("retired")));

    await assert.rejects(() => reconciler(db, dialect, "CREATE TABLE old DEF o")
            .retire(old).build().plan(), PlanningException);
    assert.throws(() => reconciler(db, dialect, "CREATE TABLE keep DEF k")
            .retire(new ObjectId(ObjectKind.OTHER, "x")), IllegalArgumentError);
});

test("pruneFilterProtectsAContainerTreeButKeepsItVisible", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE stray DEF s;"
            + " CREATE COLUMN stray.c DEF c");
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k",
            ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY))
            .pruneFilter(id => id.name !== "stray")
            .build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.UP_TO_DATE);
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.TABLE, "stray")));
    assert.ok(db.objectsIn(NS).has(new ObjectId(ObjectKind.COLUMN, "c", "stray")));
    assert.ok(report.unexpected.some(d => d.id.name === "stray"));
    assert.ok(report.unexpected.some(d => d.id.kind === ObjectKind.COLUMN
            && d.id.parent === "stray"));
    assert.ok(!report.plan.changes.some(c => c.action === ChangeAction.DROP));
});

test("hooksRunInDeterministicOrderButNeverDuringPlanning", async () => {
    const { db, dialect } = fixture();
    const events: string[] = [];
    const r = reconciler(db, dialect, "CREATE TABLE t DEF v")
            .hook({ id: "b-pre", phase: "PRE_APPLY", order: 2, run: () => { events.push("b"); } })
            .hook({ id: "c-post", phase: "POST_APPLY", order: 0, run: () => { events.push("c"); } })
            .hook({ id: "a-pre", phase: "PRE_APPLY", order: 1, run: () => { events.push("a"); } })
            .build();
    const report = await r.reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.deepEqual(events, ["a", "b", "c"]);
    const count = events.length;
    await r.plan();
    assert.equal(events.length, count, "plan() must not run hooks");

    assert.throws(() => reconciler(db, dialect, "CREATE TABLE x DEF v")
            .hook({ id: "x", phase: "PRE_APPLY", runOnce: true, run: () => {} })
            .build(), /runOnce/);
    assert.throws(() => reconciler(db, dialect, "CREATE TABLE x DEF v")
            .hook({ id: "x", phase: "PRE_APPLY", run: () => {} })
            .hook({ id: "x", phase: "POST_APPLY", run: () => {} })
            .build(), /duplicate/);
});

// ---- destructive approvals (3.3) ---------------------------------------

test("destructiveApprovalsPickTheMostSpecificDecision", () => {
    const id = new ObjectId(ObjectKind.COLUMN, "c", "t");
    const other = new ObjectId(ObjectKind.COLUMN, "d", "t");
    const policy = ReconcilePolicy.defaults()
            .withDestructiveCategory("column", Decision.REPORT)
            .withDestructiveCategory("column:alter", Decision.APPLY)
            .withDestructiveObject(other, Decision.FAIL);
    assert.equal(policy.destructiveDecision(id, "alter"), Decision.APPLY);
    assert.equal(policy.destructiveDecision(id, "drop"), Decision.REPORT);
    assert.equal(policy.destructiveDecision(other, "alter"), Decision.FAIL);
    assert.equal(policy.destructiveDecision(
            new ObjectId(ObjectKind.TABLE, "t"), "drop"), Decision.FAIL);
    // later edits keep the approvals
    assert.equal(policy.withPrune(true).withRebuild(Decision.REPORT)
            .destructiveDecision(id, "alter"), Decision.APPLY);
});

test("destructiveCategoryRejectsUnknownNames", () => {
    for (const bad of ["colum", "COLUMN", "column:remove", "column:", ":drop", "other", ""]) {
        assert.throws(() => ReconcilePolicy.defaults()
                .withDestructiveCategory(bad, Decision.FAIL), IllegalArgumentError, bad);
    }
    ReconcilePolicy.defaults().withDestructiveCategory("materialized_view:recreate", Decision.APPLY);
});

test("anApprovedTableDropLeavesOtherDropsRefused", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE a DEF a; CREATE TABLE b DEF b; CREATE TABLE keep DEF k");
    const policy = ReconcilePolicy.defaults().withPrune(true)
            .withDestructiveObject(new ObjectId(ObjectKind.TABLE, "a"), Decision.APPLY);
    const e = await rejected(reconciler(db, dialect, "CREATE TABLE keep DEF k", policy)
            .build().reconcile());
    assert.ok(e instanceof PolicyViolationException);
    const report = await reconciler(db, dialect, "CREATE TABLE keep DEF k",
            policy.withDestructive(Decision.REPORT)).build().reconcile();
    assert.deepEqual(report.applied.map(c => c.target.name), ["a"]);
    assert.deepEqual(report.reported.map(c => c.target.name), ["b"]);
});

test("aDestructiveRecreateIsApprovedAsRecreateInBothHalves", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE t DEF old");
    for (const half of ["table:drop", "table:create", "table:alter"]) {
        assert.ok(await rejected(reconciler(db, dialect, "CREATE TABLE t DEF new",
                ReconcilePolicy.defaults().withDestructiveCategory(half, Decision.APPLY))
                .build().reconcile()) instanceof PolicyViolationException, half);
    }
    const report = await reconciler(db, dialect, "CREATE TABLE t DEF new",
            ReconcilePolicy.defaults().withDestructiveCategory("table:recreate", Decision.APPLY))
            .build().reconcile();
    assert.equal(report.applied.length, 2);
});

// an approval never turns a manual change into an executable one
test("anApprovedManualChangeStillFails", async () => {
    const { db, dialect } = fixture();
    db.executeDirect(NS, "CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF old");
    assert.ok(await rejected(reconciler(db, dialect,
            "CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF new",
            ReconcilePolicy.defaults().withDestructiveObject(
                    new ObjectId(ObjectKind.COLUMN, "c", "t"), Decision.APPLY))
            .build().reconcile()) instanceof PolicyViolationException);
});

// ---- DDL lock timeout (5.1) ---------------------------------------------

class LockedOut extends Error {}

/** A dialect whose applied statements hit a lock timeout `failures` times. */
class BusyDialect extends FakeDialect {
    failures: number;
    timeouts = 0;
    constructor(db: FakeDb, failures: number) {
        super(db);
        this.failures = failures;
    }
    async ddlLockTimeout(): Promise<void> {
        this.timeouts++;
    }
    isLockTimeout(error: unknown): boolean {
        return error instanceof LockedOut;
    }
    async validateChange(): Promise<void> {
        if (this.failures > 0) {
            this.failures--;
            throw new LockedOut("canceling statement due to lock timeout");
        }
    }
}

test("aLockTimeoutRollsBackAndRunsAgain", async () => {
    const db = new FakeDb();
    const dialect = new BusyDialect(db, 2);
    const report = await reconciler(db, dialect, "CREATE TABLE t DEF x")
            .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(2).build().reconcile();
    assert.equal(report.outcome, ReconcileOutcome.RECONCILED);
    assert.equal(dialect.timeouts, 3);
    assert.ok(!db.lockHeld(NS));
});

test("aLockTimeoutFailsOnceRetriesAreUsedUp", async () => {
    const db = new FakeDb();
    const dialect = new BusyDialect(db, 2);
    const e = await rejected(reconciler(db, dialect, "CREATE TABLE t DEF x")
            .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(1).build().reconcile());
    assert.ok(e instanceof ApplyException);
    assert.equal(dialect.timeouts, 2);
    assert.equal(db.objectsIn(NS).size, 0);
});

test("applyRetriesALockTimeoutWithTheSamePlan", async () => {
    const db = new FakeDb();
    const dialect = new BusyDialect(db, 1);
    const r = reconciler(db, dialect, "CREATE TABLE t DEF x")
            .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(1).build();
    assert.equal((await r.apply(await r.plan())).outcome, ReconcileOutcome.RECONCILED);
});

test("otherFailuresAreNotRetried", async () => {
    const db = new FakeDb();
    const dialect = new BusyDialect(db, 0);
    let calls = 0;
    dialect.validateChange = async () => {
        calls++;
        throw new Error("boom");
    };
    await rejected(reconciler(db, dialect, "CREATE TABLE t DEF x")
            .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(3).build().reconcile());
    assert.equal(calls, 1);
});

test("nothingIsRetriedAfterAPartialCommit", async () => {
    const db = new FakeDb();
    const dialect = new BusyDialect(db, 0);
    const seen: string[] = [];
    dialect.validateChange = async (...args: unknown[]) => {
        const change = args[1] as PlannedChange;
        seen.push(change.target.name);
        if (change.target.name === "b") {
            throw new LockedOut("lock timeout");
        }
    };
    (dialect as Dialect).commitsFirst = change => change.target.name === "a";
    const e = await rejected(reconciler(db, dialect, "CREATE TABLE a DEF x; CREATE TABLE b DEF x")
            .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(3).build().reconcile());
    assert.ok(e instanceof ApplyException);
    assert.deepEqual(seen, ["a", "b"]);
});

test("ddlLockSettingsAreValidated", async () => {
    const { db, dialect } = fixture();
    const script = "CREATE TABLE t DEF x";
    assert.throws(() => reconciler(db, dialect, script)
            .ddlLockTimeout(Duration.ZERO).build(), ConfigurationException);
    assert.throws(() => reconciler(db, dialect, script)
            .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(-1).build(), ConfigurationException);
    assert.throws(() => reconciler(db, dialect, script)
            .ddlLockRetries(1).build(), ConfigurationException);
    // the plain fake cannot bound lock waits
    assert.ok(await rejected(reconciler(db, dialect, script)
            .ddlLockTimeout(Duration.ofMillis(5)).build().reconcile())
            instanceof ConfigurationException);
});
