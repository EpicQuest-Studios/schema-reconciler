import assert from "node:assert/strict";
import test from "node:test";
import { Decision } from "../src/Decision.ts";
import { DesiredState } from "../src/DesiredState.ts";
import { IllegalArgumentError } from "../src/IllegalArgumentError.ts";
import { PolicyViolationException } from "../src/PolicyViolationException.ts";
import { ReconcilePolicy } from "../src/ReconcilePolicy.ts";
import { SchemaReconciler } from "../src/SchemaReconciler.ts";
import { StalePlanException } from "../src/StalePlanException.ts";
import { ObjectId } from "../src/model/ObjectId.ts";
import { ObjectKind } from "../src/model/ObjectKind.ts";
import type { PlannedChange } from "../src/model/PlannedChange.ts";
import { ReconcilePlan } from "../src/model/ReconcilePlan.ts";
import { FakeDb } from "./fake/FakeDb.ts";
import { FakeDialect } from "./fake/FakeDialect.ts";

/** Approval of one exact destructive change by its code (3.3, 5.7). */
const PRUNE = ReconcilePolicy.defaults().withPrune(true);
const KEEP = "CREATE TABLE keep DEF k";
const EXTRA = KEEP + "; CREATE TABLE extra DEF e; CREATE COLUMN extra.c REQUIRES TABLE:extra DEF int";
/** The drop of `extra` in {@link EXTRA}: every implementation must compute this code. */
const PINNED = "4afd0114a58f08cb21054aad2121579e";

const SUPPORTED = Object.values(ObjectKind).filter(kind => kind !== ObjectKind.AGGREGATE);

function on(actual: string, script: string, policy = PRUNE, namespace = "approvals") {
    const db = new FakeDb();
    db.executeDirect(namespace, actual);
    return { db, reconciler: SchemaReconciler.builder().dataSource(db.dataSource())
            .namespace(namespace).desiredState(DesiredState.ofScript(script))
            .dialect(new FakeDialect(db, SUPPORTED)).policy(policy).build() };
}

async function changes(actual: string, script: string, namespace?: string): Promise<readonly PlannedChange[]> {
    return (await on(actual, script, PRUNE, namespace).reconciler.plan()).changes;
}

async function code(actual: string, script: string, namespace?: string): Promise<string> {
    const change = (await changes(actual, script, namespace)).find(c => c.target.kind !== ObjectKind.COLUMN);
    assert.match(change!.approvalCode ?? "none", /^[0-9a-f]{32}$/);
    return change!.approvalCode!;
}

async function refusal(actual: string, script: string, policy = PRUNE): Promise<string> {
    let message = "";
    await assert.rejects(on(actual, script, policy).reconciler.reconcile(), (e: Error) => {
        assert.ok(e instanceof PolicyViolationException, String(e));
        message = e.message;
        return true;
    });
    return message;
}

test("the approval code of a fixed change is the same in every implementation", async () => {
    assert.equal(await code(EXTRA, KEEP), PINNED);
});

test("the approval code binds what the change destroys", async () => {
    const codes = [PINNED,
        await code(EXTRA.replace("DEF e", "DEF e2"), KEEP),
        await code(EXTRA.replace("DEF int", "DEF text"), KEEP),
        await code(EXTRA + "; CREATE COLUMN extra.d REQUIRES TABLE:extra DEF int", KEEP),
        await code(KEEP + "; CREATE TABLE extra DEF e", KEEP),
        await code(EXTRA, KEEP + "; CREATE TABLE extra DEF e2"),
        await code(EXTRA, KEEP + "; CREATE TABLE extra DEF e3"),
        await code("CREATE SEQUENCE s DEF a", "CREATE SEQUENCE s DEF b"),
        await code("CREATE SEQUENCE s DEF a", "CREATE SEQUENCE s DEF c")];
    assert.equal(new Set(codes).size, codes.length, codes.join("\n"));
});

test("the approval code ignores the namespace, annotations and unrelated changes", async () => {
    assert.equal(await code(EXTRA, KEEP, "elsewhere"), PINNED);
    assert.equal(await code(EXTRA + "; CREATE COMMENT extra.c REQUIRES TABLE:extra DEF hello", KEEP), PINNED);
    const other = (await changes(EXTRA, KEEP + "; CREATE TABLE more DEF m"))
            .find(c => c.target.name === "extra");
    assert.equal(other!.approvalCode, PINNED);

    const columns = "CREATE TABLE t; CREATE COLUMN t.a REQUIRES TABLE:t DEF int;"
            + " CREATE COLUMN t.b REQUIRES TABLE:t DEF int";
    const drop = async (script: string) => (await changes(columns, script))
            .find(c => c.target.name === "a")!.approvalCode;
    assert.equal(await drop("CREATE TABLE t; CREATE COLUMN t.b REQUIRES TABLE:t DEF int"),
            await drop("CREATE TABLE t"));
});

test("only executable destructive changes have an approval code", async () => {
    assert.deepEqual((await changes("CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF old;"
            + " CREATE VIEW v DEF old", "CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF new;"
            + " CREATE VIEW v DEF new; CREATE TABLE added DEF a")).map(c => c.approvalCode),
            Array(4).fill(undefined));
});

test("an approved change runs and leaves other drops refused", async () => {
    const two = EXTRA + "; CREATE TABLE other DEF o";
    const policy = PRUNE.withApprovedChange(PINNED);
    const message = await refusal(two, KEEP, policy);
    assert.match(message, /DROP TABLE other \(approval code [0-9a-f]{32}\)$/);
    assert.doesNotMatch(message, /extra/);
    const { db, reconciler } = on(two, KEEP, policy.withDestructive(Decision.REPORT));
    const report = await reconciler.reconcile();
    assert.deepEqual(report.applied.map(c => c.target.name), ["extra"]);
    assert.deepEqual(report.reported.map(c => c.target.name), ["other"]);
    assert.ok(db.objectsIn("approvals").has(new ObjectId(ObjectKind.TABLE, "other")));
});

test("one approval code covers both halves of a recreate", async () => {
    const [drop, create] = await changes("CREATE TABLE t DEF old", "CREATE TABLE t DEF new");
    assert.equal(drop!.approvalCode, create!.approvalCode);
    const report = await on("CREATE TABLE t DEF old", "CREATE TABLE t DEF new",
            ReconcilePolicy.defaults().withApprovedChange(drop!.approvalCode!)).reconciler.reconcile();
    assert.equal(report.applied.length, 2);
    await refusal("CREATE TABLE t DEF old", "CREATE TABLE t DEF newer",
            PRUNE.withApprovedChange(drop!.approvalCode!));
});

test("an approval code is the most specific decision", async () => {
    const extra = new ObjectId(ObjectKind.TABLE, "extra");
    const policy = PRUNE.withDestructiveObject(extra, Decision.FAIL)
            .withDestructiveCategory("table", Decision.REPORT).withApprovedChange(PINNED);
    assert.equal((await on(EXTRA, KEEP, policy).reconciler.reconcile()).applied.length, 1);
    // later edits keep it, and it never turns pruning on
    const edited = policy.withRebuild(Decision.REPORT).withDestructive(Decision.FAIL);
    assert.deepEqual([...edited.approvedChanges], [PINNED]);
    assert.deepEqual([...PRUNE.approvedChanges], []);
    assert.equal((await on(EXTRA, KEEP, edited.withPrune(false)).reconciler.reconcile()).applied.length, 0);
});

test("a malformed approval code is rejected", () => {
    for (const bad of ["", "abc", PINNED.toUpperCase(), PINNED + "0", " " + PINNED, "g".repeat(32)]) {
        assert.throws(() => PRUNE.withApprovedChange(bad), IllegalArgumentError, bad);
    }
});

test("the refusal names what was refused", async () => {
    assert.equal(await refusal(EXTRA + "; CREATE TABLE t DEF old; CREATE COLUMN keep.c REQUIRES TABLE:keep DEF old",
            KEEP + "; CREATE TABLE t DEF new; CREATE COLUMN keep.c REQUIRES TABLE:keep DEF new;"
                    + " CREATE VIEW v DEF fine"),
            "namespace 'approvals': plan contains changes or unsupported differences mapped to FAIL: "
            + "DROP TABLE extra (approval code " + PINNED + "), RECREATE TABLE t (approval code "
            + await code("CREATE TABLE t DEF old", "CREATE TABLE t DEF new")
            + "), ALTER COLUMN keep.c (manual: drifted column requires manual change)");
    const many = Array.from({ length: 13 }, (_, i) => "CREATE TABLE t" + (10 + i) + " DEF x").join("; ");
    const message = await refusal(KEEP + "; " + many, KEEP);
    assert.match(message, /DROP TABLE t19 \([^)]*\) and 3 more$/);
    assert.match(await refusal(KEEP, KEEP + "; CREATE AGGREGATE a DEF x"), /: unsupported AGGREGATE a$/);
});

test("a plan shows its approval codes and keeps them in JSON", async () => {
    const { reconciler } = on(EXTRA, KEEP + "; CREATE TABLE more DEF m");
    const plan = await reconciler.plan();
    assert.match(plan.toSql(), new RegExp("-- unexpected TABLE extra\n-- approval code: " + PINNED + "\n"));
    assert.equal(plan.toSql().match(/approval code/g)!.length, 1);
    assert.match(plan.toJson(), new RegExp('"approvalCode":"' + PINNED + '"'));
    assert.match(plan.toJson(), /"approvalCode":null/);
    assert.equal(ReconcilePlan.fromJson(plan.toJson()).toJson(), plan.toJson());
    // a plan saved before the codes existed still parses
    assert.equal(ReconcilePlan.fromJson(plan.toJson().replaceAll(/,"approvalCode":[^}]*/g, ""))
            .changes[0]!.approvalCode, undefined);
    assert.throws(() => ReconcilePlan.fromJson(plan.toJson().replace('"' + PINNED + '"', "7")),
            IllegalArgumentError);
});

test("a saved plan with an edited approval code is refused", async () => {
    const harmless = await code(KEEP + "; CREATE TABLE empty DEF e", KEEP);
    const policy = PRUNE.withApprovedChange(harmless);
    const json = (await on(EXTRA, KEEP).reconciler.plan()).toJson().replace(PINNED, harmless);
    const { db, reconciler } = on(EXTRA, KEEP, policy);
    await assert.rejects(reconciler.applyJson(json), StalePlanException);
    assert.ok(db.objectsIn("approvals").has(new ObjectId(ObjectKind.TABLE, "extra")));
});
