import assert from "node:assert/strict";
import test from "node:test";
import { ConfigurationException } from "../src/ConfigurationException.ts";
import { Decision } from "../src/Decision.ts";
import { DesiredState } from "../src/DesiredState.ts";
import { PolicyViolationException } from "../src/PolicyViolationException.ts";
import { ProofException } from "../src/ProofException.ts";
import type { ProofOptions } from "../src/ProofOptions.ts";
import { ReconcilePolicy } from "../src/ReconcilePolicy.ts";
import { SchemaReconciler } from "../src/SchemaReconciler.ts";
import { StalePlanException } from "../src/StalePlanException.ts";
import type { HookPhase } from "../src/HookPhase.ts";
import { ObjectId } from "../src/model/ObjectId.ts";
import { ObjectKind } from "../src/model/ObjectKind.ts";
import type { SqlConnection } from "../src/spi/Sql.ts";
import { FakeConnection, FakeDb } from "./fake/FakeDb.ts";
import { FakeDialect } from "./fake/FakeDialect.ts";

/** prove() runs a plan on a copy of the target and checks what became of the rows (5.9). */
const NS = "proven";
type Rows = Record<string, Record<string, string | null>[]>;

/** Holds the rows a test wants to be read before the plan and after it. */
class RowDialect extends FakeDialect {
    before: Rows = {};
    after: Rows = {};
    readonly log: string[] = [];
    failCreate: Error | undefined;
    private applied = false;

    async createProofNamespace(_c: SqlConnection, namespace: string, target: SqlConnection) {
        this.applied = false;
        this.log.push("create " + namespace + " target open: " + !(target as FakeConnection).closed);
        if (this.failCreate !== undefined) throw this.failCreate;
    }

    async dropProofNamespace(c: SqlConnection, namespace: string) {
        this.log.push("drop " + namespace);
        const db = (c as FakeConnection).db;
        for (const id of [...db.objectsIn(namespace).keys()]) {
            db.executeDirect(namespace, FakeDb.dropStatement(id));
        }
    }

    async readRows(_c: SqlConnection, _namespace: string, table: ObjectId) {
        const rows = this.applied ? this.after : this.before;
        this.log.push("read " + table.name);
        return (rows[table.name] ?? []).map(row => new Map(Object.entries(row)));
    }

    override async executeScript(c: SqlConnection, script: string, scratch: string) {
        if (script.startsWith("SEED")) {
            this.log.push("seed");
            script = script.slice(4);
        }
        await super.executeScript(c, script, scratch);
    }

    async validateApplied() {
        this.applied = true;
    }
}

const OLD = "CREATE TABLE t DEF v1; CREATE COLUMN t.code DEF text; CREATE COLUMN t.id DEF int";
const approveAll = ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY);

function fixture(script: string, policy = ReconcilePolicy.defaults(), old = OLD) {
    const real = new FakeDb();
    const proof = new FakeDb();
    real.executeDirect(NS, old);
    const dialect = new RowDialect(real);
    const ran: string[] = [];
    const build = (p = policy, ...hooks: [string, HookPhase][]) => {
        const builder = SchemaReconciler.builder().dataSource(real.dataSource())
                .scratchDataSource(proof.dataSource()).namespace(NS).dialect(dialect)
                .desiredState(DesiredState.ofScript(script)).policy(p);
        for (const [id, phase] of hooks) {
            builder.hook({ id, phase, run: () => { ran.push(id); } });
        }
        return builder.build();
    };
    const untouched = () => {
        assert.equal(proof.objectsIn(NS).size, 0, "the copy must be gone");
        assert.ok(!proof.lockHeld(NS) && !real.lockHeld(NS), "no lock may be left");
    };
    return { real, proof, dialect, build, ran, untouched };
}

async function failure(run: Promise<unknown>): Promise<ProofException> {
    try {
        await run;
    } catch (e) {
        assert.ok(e instanceof ProofException, String((e as Error).stack));
        return e;
    }
    assert.fail("expected the proof to fail");
}

const seed: ProofOptions = { seed: "SEED" };
const two = [{ id: "1", code: "a" }, { id: "2", code: "b" }];

test("a good plan is proven on the copy and changes nothing on the target", async () => {
    const { real, dialect, build, untouched } = fixture(OLD + "; CREATE COLUMN t.n DEF int");
    const reconciler = build();
    const plan = await reconciler.plan();
    const before = real.statementLog().length;
    dialect.before = { t: two };
    dialect.after = { t: two.map(row => ({ ...row, n: null })) };
    const report = await reconciler.prove(plan, seed);
    assert.equal(report.seeded, true);
    assert.deepEqual(report.tables.map(t => [t.table.name, t.rowsBefore, t.rowsAfter]), [["t", 2, 2]]);
    assert.deepEqual(report.losses, []);
    assert.deepEqual(report.hooksNotRun, []);
    assert.equal(report.result.applied.length, 1);
    assert.equal(real.statementLog().length, before, "no statement may run on the target");
    assert.equal(dialect.log[0], "create " + NS + " target open: true");
    untouched();
    assert.equal((await reconciler.proveJson(plan.toJson(), seed)).seeded, true);
});

test("without a seed only the schema is proven, and the report says so", async () => {
    const { dialect, build } = fixture(OLD + "; CREATE COLUMN t.n DEF int");
    const report = await build().prove(await build().plan());
    assert.equal(report.seeded, false);
    assert.deepEqual(report.tables, []);
    assert.ok(!dialect.log.some(line => line.startsWith("read")));
});

test("rows or values that no destructive change explains always fail", async () => {
    const cases: [string, Rows, RegExp][] = [
        ["a lost row", { t: two.slice(1) }, /TABLE t: 1 row lost/],
        ["an extra row", { t: [...two, two[0]!] }, /TABLE t: 1 row added/],
        ["a changed value", { t: [two[0]!, { id: "2", code: null }] }, /COLUMN t\.code: 1 value changed/],
        ["values swapped between rows", { t: [{ id: "1", code: "b" }, { id: "2", code: "a" }] },
            /TABLE t: 2 rows changed/],
        ["every row lost", { t: [] }, /TABLE t: 2 rows lost/],
    ];
    for (const [name, after, message] of cases) {
        const { dialect, build, untouched } = fixture(OLD + "; CREATE COLUMN t.n DEF int", approveAll);
        dialect.before = { t: two };
        dialect.after = after;
        const e = await failure(build().prove(await build().plan(), seed));
        assert.match(e.message, message, name);
        assert.match(e.message, /no approved change explains/, name);
        assert.equal(e.report?.losses.every(loss => !loss.planned && !loss.approved), true, name);
        untouched();
    }
});

test("a planned loss needs approval by name", async () => {
    const without = "CREATE TABLE t DEF v1; CREATE COLUMN t.id DEF int";
    const { dialect, build } = fixture(without, approveAll);
    dialect.before = { t: [...two, { id: "3", code: null }] };
    dialect.after = { t: [{ id: "1" }, { id: "2" }, { id: "3" }] };
    const plan = await build().plan();
    const code = plan.changes[0]!.approvalCode!;
    const kind = approveAll.withDestructiveCategory("column:drop", Decision.APPLY);
    for (const general of [approveAll, kind]) {
        const e = await failure(build(general).prove(plan, seed));
        assert.match(e.message, /COLUMN t\.code: 2 values lost/);
        assert.ok(e.message.includes(code), e.message);
        assert.ok(!e.message.includes("'a'"), "no value may be shown");
        const [loss] = e.report!.losses;
        assert.deepEqual([loss!.planned, loss!.approved, loss!.count, loss!.approvalCode],
                [true, false, 2, code]);
    }
    const column = new ObjectId(ObjectKind.COLUMN, "code", "t");
    for (const named of [approveAll.withApprovedChange(code),
        approveAll.withDestructiveObject(column, Decision.APPLY)]) {
        const report = await build(named).prove(plan, seed);
        assert.deepEqual(report.losses.map(l => [String(l.object), l.approved]), [["COLUMN t.code", true]]);
    }
});

test("a dropped table that held rows needs approval by name, an empty one does not", async () => {
    const old = OLD + "; CREATE TABLE gone DEF v1";
    const { dialect, build } = fixture(OLD, approveAll, old);
    dialect.before = { t: two, gone: [{ x: "1" }] };
    dialect.after = { t: two };
    const e = await failure(build().prove(await build().plan(), seed));
    assert.match(e.message, /TABLE gone: 1 row lost/);
    assert.equal(e.report!.tables.find(t => t.table.name === "gone")!.rowsAfter, undefined);
    dialect.before = { t: two };
    assert.deepEqual((await build().prove(await build().plan(), seed)).losses, []);
});

test("rows are followed through table and column renames", async () => {
    const script = "-- @reconciler rename TABLE t -> n\nCREATE TABLE n DEF v1;"
            + " CREATE COLUMN n.code DEF text; CREATE COLUMN n.id DEF int";
    const { real, dialect, build } = fixture(script, ReconcilePolicy.defaults(), "CREATE TABLE t DEF v1");
    void real;
    dialect.before = { t: two };
    dialect.after = { n: two };
    const report = await build().prove(await build().plan(), seed);
    assert.deepEqual(report.losses, []);
    assert.deepEqual(report.tables.map(t => [t.table.name, t.rowsBefore, t.rowsAfter]), [["n", 2, 2]]);
});

test("a hook the plan may depend on fails the proof until the seed answers for it", async () => {
    const index = OLD + "; CREATE INDEX t.u DEF unique";
    const drop = "CREATE TABLE t DEF v1; CREATE COLUMN t.id DEF int";
    for (const [script, change] of [[index, "INDEX t.u"], [drop, "COLUMN t.code"]] as const) {
        for (const phase of ["PRE_APPLY", "POST_APPLY"] as const) {
            const { dialect, build, ran } = fixture(script, approveAll);
            const reconciler = build(approveAll, ["fill", phase]);
            const plan = await reconciler.plan();
            const e = await failure(reconciler.prove(plan));
            assert.match(e.message, /'fill'/);
            assert.ok(e.message.includes(change) && e.message.includes("hooksInSeed"), e.message);
            assert.deepEqual(dialect.log, [], "refused before the copy is made");
            const report = await reconciler.prove(plan, { hooksInSeed: ["fill"] });
            assert.deepEqual(report.hooksNotRun, ["fill"]);
            assert.deepEqual(ran, []);
        }
    }
});

test("other hooks are listed, and an unknown hook is refused", async () => {
    const { build, ran } = fixture(OLD + "; CREATE VIEW v DEF q");
    const listed = build(undefined, ["fill", "PRE_APPLY"], ["tell", "POST_COMMIT"]);
    const plan = await listed.plan();
    assert.deepEqual((await listed.prove(plan)).hooksNotRun, ["fill", "tell"]);
    assert.deepEqual(ran, []);
    await assert.rejects(listed.prove(plan, { hooksInSeed: ["fil"] }), (e: Error) =>
            e instanceof ConfigurationException && e.message.includes("'fil'"));
    const { build: other } = fixture(OLD + "; CREATE INDEX t.i DEF x");
    const late = other(undefined, ["tell", "POST_COMMIT"]);
    assert.deepEqual((await late.prove(await late.plan())).hooksNotRun, ["tell"]);
});

test("a copy that is not identical is refused by name", async () => {
    const { real, build, untouched } = fixture(OLD + "; CREATE COLUMN t.n DEF int");
    real.putObject(NS, FakeDb.externalDependent(new ObjectId(ObjectKind.VIEW, "other.v"),
            new ObjectId(ObjectKind.TABLE, "t")));
    const e = await failure(build().prove(await build().plan()));
    assert.match(e.message, /missing VIEW other\.v/);
    untouched();
});

test("a seed that fails, changes the schema or inserts nothing is refused", async () => {
    const { dialect, build, untouched } = fixture(OLD + "; CREATE COLUMN t.n DEF int");
    const plan = await build().plan();
    assert.match((await failure(build().prove(plan, { seed: "SEED nonsense" }))).message, /seed script failed/);
    untouched();
    dialect.before = { t: two };
    const changed = await failure(build().prove(plan, { seed: "SEED CREATE TABLE x DEF v" }));
    assert.match(changed.message, /seed script changed the schema: .*TABLE x/);
    untouched();
    dialect.before = {};
    assert.match((await failure(build().prove(plan, seed))).message, /inserted no rows/);
    untouched();
});

test("a plan that fails or does not finish on the copy fails the proof", async () => {
    const { dialect, build, untouched } = fixture(OLD + "; CREATE COLUMN t.n DEF int");
    const plan = await build().plan();
    dialect.validateApplied = async () => { throw new Error("duplicate key"); };
    const e = await failure(build().prove(plan));
    assert.match(e.message, /failed on the copy: .*duplicate key/);
    untouched();
});

test("what the real run refuses is refused before a copy is made", async () => {
    const { real, dialect, build } = fixture("CREATE TABLE t DEF v1; CREATE COLUMN t.id DEF int", approveAll);
    const plan = await build().plan();
    const edited = JSON.parse(plan.toJson()) as { changes: { reason: string }[] };
    edited.changes[0]!.reason = "harmless";
    await assert.rejects(build().proveJson(JSON.stringify(edited)), StalePlanException);
    await assert.rejects(build(ReconcilePolicy.defaults().withPrune(true)).prove(plan),
            PolicyViolationException);
    real.executeDirect(NS, "CREATE TABLE late DEF v1");
    await assert.rejects(build().prove(plan), StalePlanException);
    assert.deepEqual(dialect.log, []);
});

test("changes the policy only reports may be left", async () => {
    const { build } = fixture("CREATE TABLE t DEF v1; CREATE COLUMN t.id DEF int; CREATE VIEW v DEF q",
            ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.REPORT));
    const report = await build().prove(await build().plan());
    assert.deepEqual(report.result.reported.map(c => String(c.target)), ["COLUMN t.code"]);
});

test("prove needs a scratch database, a dialect that supports it and a free namespace", async () => {
    const { real, dialect, build, untouched } = fixture(OLD);
    const plan = await build().plan();
    const without = SchemaReconciler.builder().dataSource(real.dataSource()).namespace(NS)
            .dialect(dialect).desiredState(DesiredState.ofScript(OLD)).build();
    await assert.rejects(without.prove(plan), (e: Error) =>
            e instanceof ConfigurationException && e.message.includes("scratchDataSource"));
    dialect.failCreate = new ConfigurationException("already has content");
    await assert.rejects(build().prove(plan), (e: Error) => e instanceof ConfigurationException
            && e.message.includes("already has content") && e.message.includes("namespace '" + NS + "'"));
    assert.ok(!dialect.log.some(line => line.startsWith("drop")), "never drops what it did not create");
    untouched();
    const plain = SchemaReconciler.builder().dataSource(real.dataSource())
            .scratchDataSource(new FakeDb().dataSource()).namespace(NS).dialect(new FakeDialect(real))
            .desiredState(DesiredState.ofScript(OLD)).build();
    await assert.rejects(plain.prove(plan), (e: Error) =>
            e instanceof ConfigurationException && e.message.includes("does not support prove"));
});
