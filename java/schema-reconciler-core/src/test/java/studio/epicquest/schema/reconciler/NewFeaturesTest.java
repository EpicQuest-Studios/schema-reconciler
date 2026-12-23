package studio.epicquest.schema.reconciler;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.logging.Handler;
import java.util.logging.LogRecord;
import java.util.logging.Logger;
import java.util.logging.SimpleFormatter;
import java.util.regex.Pattern;
import org.junit.jupiter.api.Test;
import studio.epicquest.schema.reconciler.fake.FakeDb;
import studio.epicquest.schema.reconciler.fake.FakeDialect;
import studio.epicquest.schema.reconciler.internal.Json;
import studio.epicquest.schema.reconciler.model.ChangeAction;
import studio.epicquest.schema.reconciler.model.ChangeHazard;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.Definition;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.DifferenceType;
import studio.epicquest.schema.reconciler.model.LockLevel;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.ReconcilePlan;
import studio.epicquest.schema.reconciler.model.SchemaObject;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.spi.Dialect;
import studio.epicquest.schema.reconciler.spi.RenderOptions;

/**
 * Unit coverage for the spec 5.5–5.6 and serialisation features on
 * {@link FakeDb}: the prune policy, JSON plans, hazard metadata,
 * concurrent indexes and rename hints.
 */
class NewFeaturesTest {

    private static final String NS = "featx";

    private final FakeDb db = new FakeDb();
    private final FakeDialect dialect = new FakeDialect(db);

    private SchemaReconciler.Builder reconciler(String script) {
        return reconciler(script, null);
    }

    private SchemaReconciler.Builder reconciler(String script, ReconcilePolicy policy) {
        final var b = SchemaReconciler.builder()
                .dataSource(db.dataSource())
                .namespace(NS)
                .desiredState(DesiredState.ofScript(script))
                .dialect(dialect);
        if (policy != null) {
            b.policy(policy);
        }
        return b;
    }

    // ---- prune (5.5) ------------------------------------------------------

    @Test
    void pruneOffLeavesUnexpectedObjectsAlone() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
        final var report = reconciler("CREATE TABLE keep DEF k")
                .build().reconcile();
        assertEquals(ReconcileOutcome.UP_TO_DATE, report.outcome());
        assertTrue(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "extra")));
    }

    @Test
    void pruneDropsAnUnexpectedTableDestructively() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
        final var report = reconciler("CREATE TABLE keep DEF k",
                ReconcilePolicy.defaults().withPrune(true)
                        .withDestructive(Decision.APPLY)).build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        assertFalse(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "extra")));
        final var drop = report.applied().stream()
                .filter(c -> c.action() == ChangeAction.DROP
                        && c.target().name().equals("extra"))
                .findFirst().orElseThrow();
        assertEquals(ChangeSafety.DESTRUCTIVE, drop.safety());
    }

    private record Left(String before, String after, boolean prune, Decision destructive, List<String> left) { }

    @Test
    void theWarningNamesOnlyUnexpectedObjectsThatAreStillThere() {
        for (final var c : List.of(
                new Left("CREATE TABLE keep DEF k; CREATE TABLE gone DEF g; CREATE TABLE guarded DEF s",
                        "CREATE TABLE keep DEF k", true, Decision.APPLY, List.of("TABLE guarded")),
                new Left("CREATE TABLE keep DEF k; CREATE TABLE gone DEF g",
                        "CREATE TABLE keep DEF k", true, Decision.REPORT, List.of("TABLE gone")),
                new Left("CREATE TABLE keep DEF k; CREATE TABLE extra DEF e",
                        "CREATE TABLE keep DEF k; CREATE TABLE added DEF a", false, Decision.REPORT, List.of("TABLE extra")),
                new Left("CREATE TABLE keep DEF k; CREATE TABLE extra DEF e",
                        "CREATE TABLE keep DEF k", false, Decision.REPORT, List.of("TABLE extra")),
                new Left("CREATE TABLE old DEF v",
                        "-- @reconciler rename TABLE old -> new\nCREATE TABLE new DEF v", false, Decision.REPORT, List.of()))) {
            final var db = new FakeDb();
            db.executeDirect(NS, c.before());
            final var reconciler = SchemaReconciler.builder().dataSource(db.dataSource()).namespace(NS)
                    .desiredState(DesiredState.ofScript(c.after())).dialect(new FakeDialect(db))
                    .policy(ReconcilePolicy.defaults().withPrune(c.prune()).withDestructive(c.destructive()))
                    .pruneFilter(id -> !id.name().equals("guarded")).build();
            assertEquals(c.left(), warnedAbout(reconciler::reconcile), c.before());
        }
    }

    /** The unexpected objects that a run warns about. */
    private static List<String> warnedAbout(Runnable run) {
        final var logger = Logger.getLogger("studio.epicquest.schema.reconciler");
        final var left = new ArrayList<String>();
        final var handler = new Handler() {
            @Override
            public void publish(LogRecord record) {
                final var message = Pattern.compile("unexpected object (.*) is not")
                        .matcher(new SimpleFormatter().formatMessage(record));
                if (message.find()) {
                    left.add(message.group(1));
                }
            }

            @Override
            public void flush() { }

            @Override
            public void close() { }
        };
        logger.addHandler(handler);
        try {
            run.run();
        } finally {
            logger.removeHandler(handler);
        }
        return left;
    }

    @Test
    void anUnexpectedObjectThatOnlyRestatesTheDefaultsIsNoDifference() {
        db.putObject(NS, new SchemaObject(new ObjectId(ObjectKind.PRIVILEGES, "t"), new Definition("defaults"),
                Set.of(), Map.of(Dialect.IMPLICIT_ATTRIBUTE, "true")));
        assertEquals(List.of(), reconciler("").build().plan().differences());
        assertEquals(List.of(DifferenceType.DRIFTED), reconciler("CREATE PRIVILEGES t DEF more").build()
                .plan().differences().stream().map(Difference::type).toList());
    }

    @Test
    void pruneDropsAnUnexpectedViewAsRebuild() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k;"
                + " CREATE VIEW stray REQUIRES TABLE:keep DEF v");
        final var report = reconciler("CREATE TABLE keep DEF k",
                ReconcilePolicy.defaults().withPrune(true)).build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        assertFalse(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.VIEW, "stray")));
        final var drop = report.applied().stream()
                .filter(c -> c.action() == ChangeAction.DROP
                        && c.target().kind() == ObjectKind.VIEW)
                .findFirst().orElseThrow();
        assertEquals(ChangeSafety.REBUILD, drop.safety());
    }

    @Test
    void pruneSuppressesChildDropsCoveredByAnUnexpectedParent() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k;"
                + " CREATE TABLE stray DEF s; CREATE COLUMN stray.c DEF c");
        final var report = reconciler("CREATE TABLE keep DEF k",
                ReconcilePolicy.defaults().withPrune(true)
                        .withDestructive(Decision.APPLY)).build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        final var drops = report.plan().changes().stream()
                .filter(c -> c.action() == ChangeAction.DROP).toList();
        assertEquals(1, drops.size(), "the table's drop covers its column");
        assertEquals(ObjectKind.TABLE, drops.get(0).target().kind());
    }

    @Test
    void pruneColumnOnExpectedTableRendersDropColumn() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE COLUMN keep.c DEF c");
        final var report = reconciler("CREATE TABLE keep DEF k",
                ReconcilePolicy.defaults().withPrune(true)
                        .withDestructive(Decision.APPLY)).build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        assertFalse(db.objectsIn(NS).containsKey(
                new ObjectId(ObjectKind.COLUMN, "c", "keep")));
        final var drop = report.applied().stream()
                .filter(c -> c.action() == ChangeAction.DROP)
                .findFirst().orElseThrow();
        assertEquals(ObjectKind.COLUMN, drop.target().kind());
        assertEquals(ChangeSafety.DESTRUCTIVE, drop.safety());
    }


    @Test
    void pruneDropsOrdinaryDependentsInReverseDependencyOrder() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k;"
                + " CREATE TABLE victim DEF v; CREATE VIEW dependent REQUIRES TABLE:victim DEF d");
        final var report = reconciler("CREATE TABLE keep DEF k",
                ReconcilePolicy.defaults().withPrune(true)
                        .withDestructive(Decision.APPLY)).build().reconcile();
        final var drops = report.plan().changes().stream()
                .filter(c -> c.action() == ChangeAction.DROP).toList();
        final var viewAt = drops.indexOf(drops.stream().filter(c ->
                c.target().kind() == ObjectKind.VIEW
                        && c.target().name().equals("dependent")).findFirst().orElseThrow());
        final var tableAt = drops.indexOf(drops.stream().filter(c ->
                c.target().kind() == ObjectKind.TABLE
                        && c.target().name().equals("victim")).findFirst().orElseThrow());
        assertTrue(viewAt >= 0 && tableAt >= 0,
                "dependent and victim must both have standalone drops");
        assertTrue(viewAt < tableAt, "dependent drop must precede prerequisite drop");
    }

    @Test
    void pruneStillFailsOnExternalDependent() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE victim DEF v");
        db.putObject(NS, FakeDb.externalDependent(
                new ObjectId(ObjectKind.OTHER, "foreign.obj"),
                new ObjectId(ObjectKind.TABLE, "victim")));
        assertThrows(PlanningException.class,
                () -> reconciler("CREATE TABLE keep DEF k",
                        ReconcilePolicy.defaults().withPrune(true)
                                .withDestructive(Decision.APPLY)).build().reconcile());
    }

    @Test
    void pruneStillFailsOnUnprunableOtherDependent() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE victim DEF v;"
                + " CREATE OTHER sticky REQUIRES TABLE:victim DEF o");
        assertThrows(PlanningException.class,
                () -> reconciler("CREATE TABLE keep DEF k",
                        ReconcilePolicy.defaults().withPrune(true)
                                .withDestructive(Decision.APPLY)).build().reconcile());
    }

    // ---- machine-readable plans (JSON) -------------------------------------

    @Test
    void planJsonRoundTripsAndApplyJsonApplies() {
        final var planned = reconciler("CREATE TABLE t DEF v1").build().plan();
        final var json = planned.toJson();
        final var restored = ReconcilePlan.fromJson(json);
        assertEquals(planned.differences().size(), restored.differences().size());
        assertEquals(planned.changes().size(), restored.changes().size());
        assertEquals(json, restored.toJson(), "serialisation is stable");

        final var report = reconciler("CREATE TABLE t DEF v1")
                .build().applyJson(json);
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        assertTrue(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "t")));
    }

    @Test
    void fromJsonRejectsInvalidDocuments() {
        for (final var bad : List.of(
                "", "{}", "[]", "null", "42",
                "{\"schemaVersion\":2}",
                "{\"schemaVersion\":1,\"targetNamespace\":\"x\"}",
                "{\"schemaVersion\":1,\"targetNamespace\":\"x\","
                        + "\"dialectId\":\"fake\",\"actualFingerprint\":\"fp\","
                        + "\"desiredFingerprint\":\"fp2\",\"differences\":{},"
                        + "\"changes\":[]}",
                "{\"schemaVersion\":1,\"targetNamespace\":\"x\","
                        + "\"dialectId\":\"fake\",\"actualFingerprint\":\"fp\","
                        + "\"desiredFingerprint\":\"fp2\",\"differences\":[],"
                        + "\"changes\":[{\"order\":\"1\"}]}")) {
            assertThrows(IllegalArgumentException.class,
                    () -> ReconcilePlan.fromJson(bad), "input: " + bad);
        }
    }

    @Test
    void applyJsonRejectsAStalePlan() {
        final var planned = reconciler("CREATE TABLE t DEF v1").build().plan();
        db.executeDirect(NS, "CREATE TABLE other DEF o");
        assertThrows(Exception.class,
                () -> reconciler("CREATE TABLE t DEF v1")
                        .build().applyJson(planned.toJson()));
    }

    // ---- hazard metadata ---------------------------------------------------

    @Test
    void hazardDefaultsAreTrivial() {
        final var c = new PlannedChange(1, new ObjectId(ObjectKind.TABLE, "t"),
                ChangeAction.CREATE, ChangeSafety.ADDITIVE, List.of(),
                Optional.empty(), "r");
        assertFalse(c.nonTransactional());
        assertTrue(c.hazard().isTrivial());
        assertEquals(LockLevel.NONE, ChangeHazard.NONE.lockLevel());
    }

    @Test
    void planSqlHeadersCarryNonTrivialHazards() {
        final var planned = reconciler(
                "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1")
                .concurrentIndexes(true).build().plan();
        final var sql = planned.toSql();
        assertTrue(sql.contains("hazard: lock SHARE_UPDATE_EXCLUSIVE"), sql);
        assertTrue(sql.contains("non-transactional"), sql);
        // a hazard-aware change surfaces its lock in the header
        final var hazard = new PlannedChange(1, new ObjectId(ObjectKind.TABLE, "x"),
                ChangeAction.ALTER, ChangeSafety.REBUILD, List.of("ALTER TABLE x"),
                Optional.empty(), "r", false,
                new ChangeHazard(LockLevel.ACCESS_EXCLUSIVE, true, false,
                        List.of("heavy")));
        assertTrue(hazard.hazard().rewritesTable());
        assertEquals(LockLevel.ACCESS_EXCLUSIVE, hazard.hazard().lockLevel());
    }

    // ---- concurrent indexes (5.6) -------------------------------------------

    @Test
    void concurrentIndexesRunsTheIndexCreateNonTransactionally() {
        final var report = reconciler(
                "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1")
                .concurrentIndexes(true).build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        final var index = report.applied().stream()
                .filter(c -> c.target().kind() == ObjectKind.INDEX)
                .findFirst().orElseThrow();
        assertTrue(index.nonTransactional());
        assertEquals(LockLevel.SHARE_UPDATE_EXCLUSIVE, index.hazard().lockLevel());
        // a second run stays converged
        final var again = reconciler(
                "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1")
                .concurrentIndexes(true).build().reconcile();
        assertEquals(ReconcileOutcome.UP_TO_DATE, again.outcome());
    }

    @Test
    void concurrentIndexesOffKeepsIndexCreatesTransactional() {
        final var report = reconciler(
                "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1")
                .build().reconcile();
        final var index = report.applied().stream()
                .filter(c -> c.target().kind() == ObjectKind.INDEX)
                .findFirst().orElseThrow();
        assertFalse(index.nonTransactional());
    }

    // ---- rename hints (5.5.1) -------------------------------------------------

    @Test
    void builderRenameTurnsDropCreateIntoARename() {
        db.executeDirect(NS, "CREATE TABLE old DEF v1");
        final var report = reconciler("CREATE TABLE new DEF v1")
                .rename(new ObjectId(ObjectKind.TABLE, "old"),
                        new ObjectId(ObjectKind.TABLE, "new"))
                .build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        assertTrue(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "new")));
        assertFalse(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "old")));
        final var rename = report.applied().stream()
                .filter(c -> c.target().name().equals("new"))
                .findFirst().orElseThrow();
        assertEquals(ChangeAction.ALTER, rename.action());
        assertTrue(rename.statements().get(0).startsWith("RENAME TABLE old TO new"));
        // no drop+create pair survived
        assertTrue(report.applied().stream()
                .allMatch(c -> c.action() != ChangeAction.DROP));
    }

    @Test
    void scriptRenameDirectiveIsPickedUp() {
        db.executeDirect(NS, "CREATE TABLE old DEF v1");
        final var script = "-- @reconciler rename TABLE old -> new\n"
                + "CREATE TABLE new DEF v1";
        final var report = reconciler(script).build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        assertTrue(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "new")));
        assertFalse(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "old")));
    }

    @Test
    void renameWithDriftAppliesTheFollowUpChange() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k;"
                + " CREATE VIEW old REQUIRES TABLE:keep DEF v1");
        final var report = reconciler(
                "CREATE TABLE keep DEF k; CREATE VIEW new REQUIRES TABLE:keep DEF v2")
                .rename(new ObjectId(ObjectKind.VIEW, "old"),
                        new ObjectId(ObjectKind.VIEW, "new"))
                .build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        final var renamed = db.objectsIn(NS).get(new ObjectId(ObjectKind.VIEW, "new"));
        assertNotNull(renamed);
        assertEquals("v2", renamed.definition().canonical());
        // the rename ran before the recreate pair
        final var rename = report.applied().stream()
                .filter(c -> c.action() == ChangeAction.ALTER)
                .findFirst().orElseThrow();
        assertTrue(rename.statements().get(0).startsWith("RENAME VIEW old TO new"));
    }

    @Test
    void aRenamedTableKeepsTheChangesInsideIt() {
        db.executeDirect(NS, "CREATE TABLE old DEF t; CREATE COLUMN old.a DEF v1;"
                + " CREATE COLUMN old.b DEF b; CREATE INDEX old.i DEF v1");
        final var changed = plannedRename("CREATE TABLE new DEF t;"
                + " CREATE COLUMN new.a DEF v2; CREATE COLUMN new.b DEF b;"
                + " CREATE COLUMN new.c DEF c; CREATE INDEX new.i DEF v2");
        assertEquals("ALTER TABLE new", changed.getFirst());
        assertEquals(List.of("ALTER COLUMN new.a", "CREATE COLUMN new.c",
                        "CREATE INDEX new.i", "DROP INDEX new.i"),
                changed.stream().skip(1).sorted().toList());
        assertEquals(List.of("ALTER TABLE new"), plannedRename("CREATE TABLE new DEF t;"
                + " CREATE COLUMN new.a DEF v1; CREATE COLUMN new.b DEF b;"
                + " CREATE INDEX new.i DEF v1"));
    }

    private List<String> plannedRename(String script) {
        return reconciler("-- @reconciler rename TABLE old -> new\n" + script)
                .build().plan().changes().stream()
                .map(c -> c.action() + " " + c.target()).toList();
    }

    @Test
    void aRenameBringsAlongTheNamesMadeFromIt() {
        db.executeDirect(NS, "CREATE TABLE old DEF t; CREATE COLUMN old.v DEF c; CREATE COLUMN old.v_id DEF c;"
                + " CREATE INDEX old.old_v_idx DEF v1; CREATE INDEX old.old_v_id_idx DEF v1;"
                + " CREATE INDEX old.old_v_key DEF v1; CREATE INDEX old.mine DEF v1");
        // new_w_key has another definition, so it is not the old one under a new name
        assertEquals(List.of("ALTER COLUMN new.w", "ALTER INDEX new.new_v_id_idx", "ALTER INDEX new.new_w_idx",
                        "ALTER TABLE new", "CREATE INDEX new.new_w_key"),
                plannedRename("-- @reconciler rename COLUMN old.v -> new.w\n"
                        + "CREATE TABLE new DEF t; CREATE COLUMN new.w DEF c; CREATE COLUMN new.v_id DEF c;"
                        + " CREATE INDEX new.new_w_idx DEF v1; CREATE INDEX new.new_v_id_idx DEF v1;"
                        + " CREATE INDEX new.new_w_key DEF v2; CREATE INDEX new.mine DEF v1").stream().sorted().toList());
    }

    @Test
    void aDialectMayRenderNothingForWhatARenameBringsAlong() {
        final var skipping = new FakeDialect(db) {
            @Override
            public List<PlannedChange> render(Difference difference, SchemaSnapshot snapshot,
                                              String targetNamespace, RenderOptions options) {
                return difference.id().kind() == ObjectKind.INDEX ? List.of()
                        : super.render(difference, snapshot, targetNamespace, options);
            }
        };
        db.executeDirect(NS, "CREATE TABLE t DEF t; CREATE COLUMN t.v DEF c; CREATE INDEX t.i DEF v1");
        final var renamed = reconciler("-- @reconciler rename COLUMN t.v -> w\n"
                + "CREATE TABLE t DEF t; CREATE COLUMN t.w DEF c; CREATE INDEX t.i DEF w1")
                .dialect(skipping).build();
        final var plan = renamed.plan();
        assertEquals(List.of("COLUMN t.w"), plan.changes().stream().map(c -> c.target().toString()).toList());
        assertEquals(List.of(), plan.differences());
        // the fake database leaves the index as it was, which must not go unnoticed
        assertThrows(VerificationException.class, renamed::reconcile);
        assertThrows(PlanningException.class, () -> reconciler("CREATE TABLE t DEF t;"
                + " CREATE COLUMN t.v DEF c; CREATE INDEX t.i DEF w1").dialect(skipping).build().plan());
    }

    @Test
    void aRenamedTableWithAColumnTheScriptDoesNotListIsRefused() {
        db.executeDirect(NS, "CREATE TABLE old DEF t; CREATE COLUMN old.a DEF a; CREATE COLUMN old.z DEF z");
        final var r = reconciler("-- @reconciler rename TABLE old -> new\n"
                + "CREATE TABLE new DEF t; CREATE COLUMN new.a DEF a").build();
        assertEquals(List.of("TABLE new: unexpected column z"), r.plan().changes().stream()
                .filter(c -> c.statements().isEmpty()).map(c -> c.target() + ": " + c.reason()).toList());
        assertThrows(PolicyViolationException.class, r::reconcile);
        assertTrue(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "old")));
    }

    @Test
    void directivesTakeQuotedNamesWithSpaces() {
        db.executeDirect(NS, "CREATE TABLE t DEF t");
        final var both = assertThrows(PlanningException.class, () -> reconciler(
                "-- @reconciler rename VIEW \"an \"\"old\"\" one\" -> \"the new one\"\n"
                        + "-- @reconciler retire VIEW \"the new one\"\nCREATE TABLE t DEF t").build().plan());
        assertTrue(both.getMessage().contains("VIEW the new one is both"), both.getMessage());
        assertThrows(DesiredStateException.class, () -> reconciler(
                "-- @reconciler rename TABLE \"a -> b\nCREATE TABLE t DEF t").build().plan());
    }

    @Test
    void anAlreadyAppliedRenameHintIsAnIdempotentNoOp() {
        db.executeDirect(NS, "CREATE TABLE new DEF v1");
        final var report = reconciler("CREATE TABLE new DEF v1")
                .rename(new ObjectId(ObjectKind.TABLE, "old"),
                        new ObjectId(ObjectKind.TABLE, "new"))
                .build().reconcile();
        assertEquals(ReconcileOutcome.UP_TO_DATE, report.outcome());
    }

    @Test
    void renameWithBothSidesPresentIsAPlanningError() {
        db.executeDirect(NS, "CREATE TABLE old DEF v1; CREATE TABLE new DEF v2");
        assertThrows(PlanningException.class,
                () -> reconciler("CREATE TABLE new DEF v2")
                        .rename(new ObjectId(ObjectKind.TABLE, "old"),
                                new ObjectId(ObjectKind.TABLE, "new"))
                        .build().reconcile());
    }

    @Test
    void planJsonStrictFields() {
        final var valid = "{\"schemaVersion\":1,\"targetNamespace\":\"x\","
                + "\"dialectId\":\"fake\",\"actualFingerprint\":\"fp\","
                + "\"desiredFingerprint\":\"fp2\",\"differences\":[],"
                + "\"changes\":[{\"order\":1,\"target\":{\"kind\":\"TABLE\","
                + "\"name\":\"t\",\"parent\":null},\"action\":\"CREATE\","
                + "\"safety\":\"ADDITIVE\",\"statements\":[],\"expected\":\"x\","
                + "\"reason\":\"r\",\"nonTransactional\":false,"
                + "\"hazard\":{\"lockLevel\":\"NONE\",\"rewritesTable\":false,"
                + "\"validatesRows\":false,\"notes\":[]}}]}";
        assertThrows(IllegalArgumentException.class, () -> ReconcilePlan.fromJson(
                valid.replace("\"expected\":\"x\"", "\"expected\":42")));
        assertThrows(IllegalArgumentException.class, () -> ReconcilePlan.fromJson(
                valid.replace(",\"hazard\":{\"lockLevel\":\"NONE\",\"rewritesTable\":false,"
                        + "\"validatesRows\":false,\"notes\":[]}", "")));
        assertThrows(IllegalArgumentException.class, () -> ReconcilePlan.fromJson(
                valid.replace("\"order\":1", "\"order\":2")));
        assertThrows(IllegalArgumentException.class, () -> ReconcilePlan.fromJson(
                valid.replace("\"differences\":[]", "\"differences\":[{\"id\":{\"kind\":\"TABLE\","
                        + "\"name\":\"t\",\"parent\":null},\"type\":\"MISSING\",\"expected\":42,"
                        + "\"actual\":null}]")));
    }

    @Test
    void jsonParserRejectsRfcInvalidNumbers() {
        for (final var bad : List.of("01", "-01", "1.", "1e", "1e+")) {
            assertThrows(IllegalArgumentException.class, () -> Json.read(bad), "input: " + bad);
        }
    }

    // ---- 0.11 targeted retirement, scoped prune and hooks -------------------

    @Test
    void retireDropsWithoutPruneAndRejectsContradictions() {
        final var old = new ObjectId(ObjectKind.TABLE, "old");
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE old DEF o");
        final var report = reconciler("CREATE TABLE keep DEF k",
                ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                .retire(old).build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        assertFalse(db.objectsIn(NS).containsKey(old));
        assertTrue(report.applied().stream().anyMatch(c ->
                c.action() == ChangeAction.DROP && c.target().equals(old)
                        && c.reason().contains("retired")));

        assertThrows(PlanningException.class, () -> reconciler("CREATE TABLE old DEF o")
                .retire(old).build().plan());
        assertThrows(IllegalArgumentException.class, () -> reconciler("CREATE TABLE keep DEF k")
                .retire(new ObjectId(ObjectKind.OTHER, "x")));
    }

    @Test
    void pruneFilterProtectsAContainerTreeButKeepsItVisible() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE stray DEF s;"
                + " CREATE COLUMN stray.c DEF c");
        final var report = reconciler("CREATE TABLE keep DEF k",
                ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY))
                .pruneFilter(id -> !id.name().equals("stray"))
                .build().reconcile();
        assertEquals(ReconcileOutcome.UP_TO_DATE, report.outcome());
        assertTrue(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.TABLE, "stray")));
        assertTrue(db.objectsIn(NS).containsKey(new ObjectId(ObjectKind.COLUMN, "c", "stray")));
        assertTrue(report.unexpected().stream().anyMatch(d -> d.id().name().equals("stray")));
        assertTrue(report.unexpected().stream().anyMatch(d ->
                d.id().kind() == ObjectKind.COLUMN && d.id().parent().orElse("").equals("stray")));
        assertTrue(report.plan().changes().stream().noneMatch(c -> c.action() == ChangeAction.DROP));
    }

    @Test
    void hooksRunInDeterministicOrderButNeverDuringPlanning() {
        final var events = new java.util.ArrayList<String>();
        final var r = reconciler("CREATE TABLE t DEF v")
                .hook(SchemaHook.of("b-pre", HookPhase.PRE_APPLY, 2, ctx -> events.add("b")))
                .hook(SchemaHook.of("c-post", HookPhase.POST_APPLY, ctx -> events.add("c")))
                .hook(SchemaHook.of("a-pre", HookPhase.PRE_APPLY, 1, ctx -> events.add("a")))
                .build();
        assertEquals(ReconcileOutcome.RECONCILED, r.reconcile().outcome());
        assertEquals(List.of("a", "b", "c"), events);
        final var count = events.size();
        r.plan();
        assertEquals(count, events.size(), "plan() must not run hooks");

        assertThrows(ConfigurationException.class, () -> reconciler("CREATE TABLE x DEF v")
                .hook(SchemaHook.runOnce("x", HookPhase.PRE_APPLY, "v1", ctx -> { }))
                .build());
        assertThrows(ConfigurationException.class, () -> reconciler("CREATE TABLE x DEF v")
                .hook(SchemaHook.of("x", HookPhase.PRE_APPLY, ctx -> { }))
                .hook(SchemaHook.of("x", HookPhase.POST_APPLY, ctx -> { }))
                .build());
    }


}
