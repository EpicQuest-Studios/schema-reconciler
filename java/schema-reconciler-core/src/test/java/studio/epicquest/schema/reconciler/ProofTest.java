package studio.epicquest.schema.reconciler;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.sql.Connection;
import java.sql.SQLException;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.OptionalInt;
import java.util.stream.Stream;
import org.junit.jupiter.api.Test;
import studio.epicquest.schema.reconciler.ProofReport.ProvenTable;
import studio.epicquest.schema.reconciler.fake.FakeDb;
import studio.epicquest.schema.reconciler.fake.FakeDialect;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;

/** prove() runs a plan on a copy of the target and checks what became of the rows (5.9). */
class ProofTest {

    private static final String NS = "proven";
    private static final String OLD =
            "CREATE TABLE t DEF v1; CREATE COLUMN t.code DEF text; CREATE COLUMN t.id DEF int";
    private static final String GROWN = OLD + "; CREATE COLUMN t.n DEF int";
    private static final String WITHOUT_CODE = "CREATE TABLE t DEF v1; CREATE COLUMN t.id DEF int";
    private static final ReconcilePolicy DEFAULTS = ReconcilePolicy.defaults();
    private static final ReconcilePolicy APPROVE_ALL =
            DEFAULTS.withPrune(true).withDestructive(Decision.APPLY);
    private static final ProofOptions SEED = ProofOptions.seed("SEED");
    private static final List<Map<String, String>> TWO = List.of(row("1", "a"), row("2", "b"));

    /** Holds the rows a test wants to be read before the plan and after it. */
    private static final class RowDialect extends FakeDialect {

        private Map<String, List<Map<String, String>>> before = Map.of();
        private Map<String, List<Map<String, String>>> after = Map.of();
        private final List<String> log = new ArrayList<>();
        private RuntimeException failCreate;
        private boolean applied;

        RowDialect(FakeDb db) {
            super(db);
        }

        @Override
        public boolean supportsProof() {
            return true;
        }

        @Override
        public void createProofNamespace(Connection c, String namespace, Connection target)
                throws SQLException {
            applied = false;
            log.add("create " + namespace + " target open: " + !target.isClosed());
            if (failCreate != null) {
                throw failCreate;
            }
        }

        @Override
        public void dropProofNamespace(Connection c, String namespace) throws SQLException {
            log.add("drop " + namespace);
            FakeDb.dropAll(c, namespace);
        }

        @Override
        public List<Map<String, String>> readRows(Connection c, String namespace, ObjectId table) {
            log.add("read " + table.name());
            return (applied ? after : before).getOrDefault(table.name(), List.of());
        }

        @Override
        public void executeScript(Connection c, String script, String scratch) throws SQLException {
            if (script.startsWith("SEED")) {
                log.add("seed");
                super.executeScript(c, script.substring(4), scratch);
            } else {
                super.executeScript(c, script, scratch);
            }
        }

        /** On the copy only the plan takes the lock, so what is read later is read after it. */
        @Override
        public void acquireLock(Connection c, String namespace, Duration timeout) throws SQLException {
            super.acquireLock(c, namespace, timeout);
            applied = true;
        }
    }

    /** One target, one scratch database and the hooks that ran. */
    private static final class Fixture {

        private final FakeDb real = new FakeDb();
        private final FakeDb proof = new FakeDb();
        private final RowDialect dialect = new RowDialect(real);
        private final List<String> ran = new ArrayList<>();
        private final String script;
        private final ReconcilePolicy policy;

        Fixture(String script, ReconcilePolicy policy, String old) {
            this.script = script;
            this.policy = policy;
            real.executeDirect(NS, old);
        }

        SchemaReconciler build() {
            return build(policy);
        }

        SchemaReconciler build(ReconcilePolicy p, SchemaHook... hooks) {
            final var builder = SchemaReconciler.builder().dataSource(real.dataSource())
                    .scratchDataSource(proof.dataSource()).namespace(NS).dialect(dialect)
                    .desiredState(DesiredState.ofScript(script)).policy(p);
            Stream.of(hooks).forEach(builder::hook);
            return builder.build();
        }

        SchemaHook hook(String id, HookPhase phase) {
            return SchemaHook.of(id, phase, context -> ran.add(id));
        }

        void untouched() {
            assertTrue(proof.objectsIn(NS).isEmpty(), "the copy must be gone");
            assertFalse(proof.lockHeld(NS) || real.lockHeld(NS), "no lock may be left");
        }
    }

    private static Fixture fixture(String script) {
        return new Fixture(script, DEFAULTS, OLD);
    }

    private static Fixture fixture(String script, ReconcilePolicy policy) {
        return new Fixture(script, policy, OLD);
    }

    private static Map<String, String> row(String id, String code) {
        final var row = new HashMap<String, String>();
        row.put("id", id);
        row.put("code", code);
        return row;
    }

    private static ProofException failure(org.junit.jupiter.api.function.Executable run) {
        return assertThrows(ProofException.class, run);
    }

    private static void contains(Throwable e, String... parts) {
        for (final var part : parts) {
            assertTrue(e.getMessage().contains(part), part + " in: " + e.getMessage());
        }
    }

    private static ProvenTable table(String name, int before, int after) {
        return new ProvenTable(new ObjectId(ObjectKind.TABLE, name), before, OptionalInt.of(after));
    }

    @Test
    void aGoodPlanIsProvenOnTheCopyAndChangesNothingOnTheTarget() {
        final var f = fixture(GROWN);
        final var reconciler = f.build();
        final var plan = reconciler.plan();
        final var before = f.real.statementLog().size();
        f.dialect.before = Map.of("t", TWO);
        f.dialect.after = Map.of("t", TWO.stream().map(row -> {
            final var grown = new HashMap<>(row);
            grown.put("n", null);
            return (Map<String, String>) grown;
        }).toList());
        final var report = reconciler.prove(plan, SEED);
        assertTrue(report.seeded());
        assertEquals(List.of(table("t", 2, 2)), report.tables());
        assertEquals(List.of(), report.losses());
        assertEquals(List.of(), report.hooksNotRun());
        assertEquals(1, report.result().applied().size());
        assertEquals(before, f.real.statementLog().size(), "no statement may run on the target");
        assertEquals("create " + NS + " target open: true", f.dialect.log.getFirst());
        f.untouched();
        assertTrue(reconciler.proveJson(plan.toJson(), SEED).seeded());
    }

    @Test
    void withoutASeedOnlyTheSchemaIsProvenAndTheReportSaysSo() {
        final var f = fixture(GROWN);
        final var report = f.build().prove(f.build().plan());
        assertFalse(report.seeded());
        assertEquals(List.of(), report.tables());
        assertTrue(f.dialect.log.stream().noneMatch(line -> line.startsWith("read")));
    }

    @Test
    void rowsOrValuesThatNoDestructiveChangeExplainsAlwaysFail() {
        final var cases = Map.of(
                "TABLE t: 1 row lost", TWO.subList(1, 2),
                "TABLE t: 1 row added", List.of(TWO.get(0), TWO.get(1), TWO.get(0)),
                "COLUMN t.code: 1 value changed", List.of(TWO.get(0), row("2", null)),
                "TABLE t: 2 rows changed", List.of(row("1", "b"), row("2", "a")),
                "TABLE t: 2 rows lost", List.<Map<String, String>>of());
        cases.forEach((message, after) -> {
            final var f = fixture(GROWN, APPROVE_ALL);
            f.dialect.before = Map.of("t", TWO);
            f.dialect.after = Map.of("t", after);
            final var e = failure(() -> f.build().prove(f.build().plan(), SEED));
            contains(e, message, "no approved change explains");
            assertTrue(e.report().orElseThrow().losses().stream()
                    .noneMatch(loss -> loss.planned() || loss.approved()), message);
            f.untouched();
        });
    }

    @Test
    void aPlannedLossNeedsApprovalByName() {
        final var f = fixture(WITHOUT_CODE, APPROVE_ALL);
        f.dialect.before = Map.of("t", List.of(TWO.get(0), TWO.get(1), row("3", null)));
        f.dialect.after = Map.of("t", List.of(Map.of("id", "1"), Map.of("id", "2"), Map.of("id", "3")));
        final var plan = f.build().plan();
        final var code = plan.changes().getFirst().approvalCode().orElseThrow();
        for (final var general : List.of(APPROVE_ALL,
                APPROVE_ALL.withDestructiveCategory("column:drop", Decision.APPLY))) {
            final var e = failure(() -> f.build(general).prove(plan, SEED));
            contains(e, "COLUMN t.code: 2 values lost", code);
            assertFalse(e.getMessage().contains("'a'"), "no value may be shown");
            final var loss = e.report().orElseThrow().losses().getFirst();
            assertTrue(loss.planned());
            assertFalse(loss.approved());
            assertEquals(2, loss.count());
            assertEquals(code, loss.approvalCode().orElseThrow());
        }
        final var column = new ObjectId(ObjectKind.COLUMN, "code", "t");
        for (final var named : List.of(APPROVE_ALL.withApprovedChange(code),
                APPROVE_ALL.withDestructiveObject(column, Decision.APPLY))) {
            final var losses = f.build(named).prove(plan, SEED).losses();
            assertEquals(1, losses.size());
            assertEquals(column, losses.getFirst().object());
            assertTrue(losses.getFirst().approved());
        }
    }

    @Test
    void aDroppedTableThatHeldRowsNeedsApprovalByNameAnEmptyOneDoesNot() {
        final var f = new Fixture(OLD, APPROVE_ALL, OLD + "; CREATE TABLE gone DEF v1");
        f.dialect.before = Map.of("t", TWO, "gone", List.of(Map.of("x", "1")));
        f.dialect.after = Map.of("t", TWO);
        final var e = failure(() -> f.build().prove(f.build().plan(), SEED));
        contains(e, "TABLE gone: 1 row lost");
        assertEquals(OptionalInt.empty(), e.report().orElseThrow().tables().stream()
                .filter(t -> t.table().name().equals("gone")).findFirst().orElseThrow().rowsAfter());
        f.dialect.before = Map.of("t", TWO);
        assertEquals(List.of(), f.build().prove(f.build().plan(), SEED).losses());
    }

    @Test
    void rowsAreFollowedThroughTableAndColumnRenames() {
        final var f = new Fixture("-- @reconciler rename TABLE t -> n\nCREATE TABLE n DEF v1;"
                + " CREATE COLUMN n.code DEF text; CREATE COLUMN n.id DEF int", DEFAULTS,
                "CREATE TABLE t DEF v1");
        f.dialect.before = Map.of("t", TWO);
        f.dialect.after = Map.of("n", TWO);
        final var report = f.build().prove(f.build().plan(), SEED);
        assertEquals(List.of(), report.losses());
        assertEquals(List.of(table("n", 2, 2)), report.tables());
    }

    @Test
    void aHookThePlanMayDependOnFailsTheProofUntilTheSeedAnswersForIt() {
        final var changes = Map.of(OLD + "; CREATE INDEX t.u DEF unique", "INDEX t.u",
                WITHOUT_CODE, "COLUMN t.code");
        changes.forEach((script, change) -> {
            for (final var phase : List.of(HookPhase.PRE_APPLY, HookPhase.POST_APPLY)) {
                final var f = fixture(script, APPROVE_ALL);
                final var reconciler = f.build(APPROVE_ALL, f.hook("fill", phase));
                final var plan = reconciler.plan();
                contains(failure(() -> reconciler.prove(plan)), "'fill'", change, "hooksInSeed");
                assertEquals(List.of(), f.dialect.log, "refused before the copy is made");
                final var report = reconciler.prove(plan,
                        ProofOptions.schemaOnly().withHooksInSeed("fill"));
                assertEquals(List.of("fill"), report.hooksNotRun());
                assertEquals(List.of(), f.ran);
            }
        });
    }

    @Test
    void otherHooksAreListedAndAnUnknownHookIsRefused() {
        final var f = fixture(OLD + "; CREATE VIEW v DEF q");
        final var listed = f.build(DEFAULTS, f.hook("fill", HookPhase.PRE_APPLY),
                f.hook("tell", HookPhase.POST_COMMIT));
        final var plan = listed.plan();
        assertEquals(List.of("fill", "tell"), listed.prove(plan).hooksNotRun());
        assertEquals(List.of(), f.ran);
        contains(assertThrows(ConfigurationException.class, () -> listed.prove(plan,
                ProofOptions.schemaOnly().withHooksInSeed("fil"))), "'fil'");
        final var other = fixture(OLD + "; CREATE INDEX t.i DEF x");
        final var late = other.build(DEFAULTS, other.hook("tell", HookPhase.POST_COMMIT));
        assertEquals(List.of("tell"), late.prove(late.plan()).hooksNotRun());
    }

    @Test
    void aCopyThatIsNotIdenticalIsRefusedByName() {
        final var f = fixture(GROWN);
        f.real.putObject(NS, FakeDb.externalDependent(new ObjectId(ObjectKind.VIEW, "other.v"),
                new ObjectId(ObjectKind.TABLE, "t")));
        contains(failure(() -> f.build().prove(f.build().plan())), "missing VIEW other.v");
        f.untouched();
    }

    @Test
    void aSeedThatFailsChangesTheSchemaOrInsertsNothingIsRefused() {
        final var f = fixture(GROWN);
        final var plan = f.build().plan();
        contains(failure(() -> f.build().prove(plan, ProofOptions.seed("SEED nonsense"))),
                "seed script failed");
        f.untouched();
        f.dialect.before = Map.of("t", TWO);
        contains(failure(() -> f.build().prove(plan, ProofOptions.seed("SEED CREATE TABLE x DEF v"))),
                "seed script changed the schema: ", "TABLE x");
        f.untouched();
        f.dialect.before = Map.of();
        contains(failure(() -> f.build().prove(plan, SEED)), "inserted no rows");
        f.untouched();
    }

    @Test
    void aPlanThatFailsOnTheCopyFailsTheProof() {
        final var f = fixture(GROWN);
        final var plan = f.build().plan();
        f.proof.failOn(NS, "CREATE COLUMN t.n", "duplicate key");
        contains(failure(() -> f.build().prove(plan)),
                "failed on the copy at CREATE COLUMN t.n: ", "duplicate key");
        f.untouched();
    }

    @Test
    void whatTheRealRunRefusesIsRefusedBeforeACopyIsMade() {
        final var f = fixture(WITHOUT_CODE, APPROVE_ALL);
        final var plan = f.build().plan();
        final var reason = plan.changes().getFirst().reason();
        final var edited = plan.toJson().replace(reason, "harmless");
        assertThrows(StalePlanException.class,
                () -> f.build().proveJson(edited, ProofOptions.schemaOnly()));
        assertThrows(PolicyViolationException.class,
                () -> f.build(DEFAULTS.withPrune(true)).prove(plan));
        f.real.executeDirect(NS, "CREATE TABLE late DEF v1");
        assertThrows(StalePlanException.class, () -> f.build().prove(plan));
        assertEquals(List.of(), f.dialect.log);
    }

    @Test
    void changesThePolicyOnlyReportsMayBeLeft() {
        final var f = fixture(WITHOUT_CODE + "; CREATE VIEW v DEF q",
                DEFAULTS.withPrune(true).withDestructive(Decision.REPORT));
        final var reported = f.build().prove(f.build().plan()).result().reported();
        assertEquals(List.of("COLUMN t.code"),
                reported.stream().map(change -> change.target().toString()).toList());
    }

    @Test
    void proveNeedsAScratchDatabaseADialectThatSupportsItAndAFreeNamespace() {
        final var f = fixture(OLD);
        final var plan = f.build().plan();
        final var without = SchemaReconciler.builder().dataSource(f.real.dataSource()).namespace(NS)
                .dialect(f.dialect).desiredState(DesiredState.ofScript(OLD)).build();
        contains(assertThrows(ConfigurationException.class, () -> without.prove(plan)),
                "scratchDataSource");
        f.dialect.failCreate = new ConfigurationException("already has content");
        contains(assertThrows(ConfigurationException.class, () -> f.build().prove(plan)),
                "already has content", "namespace '" + NS + "'");
        assertTrue(f.dialect.log.stream().noneMatch(line -> line.startsWith("drop")),
                "never drops what it did not create");
        f.untouched();
        final var plain = SchemaReconciler.builder().dataSource(f.real.dataSource())
                .scratchDataSource(new FakeDb().dataSource()).namespace(NS)
                .dialect(new FakeDialect(f.real)).desiredState(DesiredState.ofScript(OLD)).build();
        contains(assertThrows(ConfigurationException.class, () -> plain.prove(plan)),
                "does not support prove");
    }
}
