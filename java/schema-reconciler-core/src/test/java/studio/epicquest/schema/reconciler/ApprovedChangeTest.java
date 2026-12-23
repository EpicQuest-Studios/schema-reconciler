package studio.epicquest.schema.reconciler;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.util.EnumSet;
import java.util.HashSet;
import java.util.List;
import java.util.Optional;
import java.util.Set;
import java.util.stream.Collectors;
import java.util.stream.IntStream;
import org.junit.jupiter.api.Test;
import studio.epicquest.schema.reconciler.fake.FakeDb;
import studio.epicquest.schema.reconciler.fake.FakeDialect;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.ReconcilePlan;

/**
 * Approval of one exact destructive change by its code (3.3, 5.7): the Java
 * port of Approvals.test.ts.
 */
class ApprovedChangeTest {

    private static final String NS = "approvals";
    private static final ReconcilePolicy PRUNE = ReconcilePolicy.defaults().withPrune(true);
    private static final String KEEP = "CREATE TABLE keep DEF k";
    private static final String EXTRA = KEEP
            + "; CREATE TABLE extra DEF e; CREATE COLUMN extra.c REQUIRES TABLE:extra DEF int";
    /** The drop of {@code extra} in {@link #EXTRA}: every implementation must compute this code. */
    private static final String PINNED = "4afd0114a58f08cb21054aad2121579e";
    private static final ObjectId EXTRA_TABLE = new ObjectId(ObjectKind.TABLE, "extra");

    private FakeDb db;

    private SchemaReconciler on(String actual, String script, ReconcilePolicy policy, String namespace) {
        db = new FakeDb();
        db.executeDirect(namespace, actual);
        final var supported = EnumSet.complementOf(EnumSet.of(ObjectKind.AGGREGATE));
        return SchemaReconciler.builder().dataSource(db.dataSource()).namespace(namespace)
                .desiredState(DesiredState.ofScript(script))
                .dialect(new FakeDialect(db, supported)).policy(policy).build();
    }

    private SchemaReconciler on(String actual, String script, ReconcilePolicy policy) {
        return on(actual, script, policy, NS);
    }

    private String code(String actual, String script, String namespace) {
        final var change = on(actual, script, PRUNE, namespace).plan().changes().stream()
                .filter(c -> c.target().kind() != ObjectKind.COLUMN).findFirst().orElseThrow();
        assertTrue(change.approvalCode().orElse("none").matches("[0-9a-f]{32}"));
        return change.approvalCode().orElseThrow();
    }

    private String code(String actual, String script) {
        return code(actual, script, NS);
    }

    private String codeOf(String actual, String script, String name) {
        return on(actual, script, PRUNE).plan().changes().stream()
                .filter(c -> c.target().name().equals(name)).findFirst().orElseThrow()
                .approvalCode().orElseThrow();
    }

    private String refusal(String actual, String script, ReconcilePolicy policy) {
        return assertThrows(PolicyViolationException.class,
                () -> on(actual, script, policy).reconcile()).getMessage();
    }

    private static List<String> names(List<PlannedChange> changes) {
        return changes.stream().map(c -> c.target().name()).toList();
    }

    @Test
    void theCodeIsTheSameInEveryImplementation() {
        assertEquals(PINNED, code(EXTRA, KEEP));
    }

    @Test
    void theCodeBindsWhatTheChangeDestroys() {
        final var codes = List.of(PINNED,
                code(EXTRA.replace("DEF e", "DEF e2"), KEEP),
                code(EXTRA.replace("DEF int", "DEF text"), KEEP),
                code(EXTRA + "; CREATE COLUMN extra.d REQUIRES TABLE:extra DEF int", KEEP),
                code(KEEP + "; CREATE TABLE extra DEF e", KEEP),
                code(EXTRA, KEEP + "; CREATE TABLE extra DEF e2"),
                code(EXTRA, KEEP + "; CREATE TABLE extra DEF e3"),
                code("CREATE SEQUENCE s DEF a", "CREATE SEQUENCE s DEF b"),
                code("CREATE SEQUENCE s DEF a", "CREATE SEQUENCE s DEF c"));
        assertEquals(codes.size(), new HashSet<>(codes).size(), String.join("\n", codes));
    }

    @Test
    void theCodeIgnoresTheNamespaceAnnotationsAndUnrelatedChanges() {
        assertEquals(PINNED, code(EXTRA, KEEP, "elsewhere"));
        assertEquals(PINNED,
                code(EXTRA + "; CREATE COMMENT extra.c REQUIRES TABLE:extra DEF hello", KEEP));
        assertEquals(PINNED, codeOf(EXTRA, KEEP + "; CREATE TABLE more DEF m", "extra"));
        final var columns = "CREATE TABLE t; CREATE COLUMN t.a REQUIRES TABLE:t DEF int;"
                + " CREATE COLUMN t.b REQUIRES TABLE:t DEF int";
        assertEquals(codeOf(columns, "CREATE TABLE t", "a"), codeOf(columns,
                "CREATE TABLE t; CREATE COLUMN t.b REQUIRES TABLE:t DEF int", "a"));
    }

    @Test
    void onlyExecutableDestructiveChangesHaveACode() {
        final var changes = on("CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF old;"
                + " CREATE VIEW v DEF old", "CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF new;"
                + " CREATE VIEW v DEF new; CREATE TABLE added DEF a", PRUNE).plan().changes();
        assertEquals(4, changes.size());
        changes.forEach(c -> assertEquals(Optional.empty(), c.approvalCode(), c::toString));
    }

    @Test
    void anApprovedChangeRunsAndLeavesOtherDropsRefused() {
        final var two = EXTRA + "; CREATE TABLE other DEF o";
        final var policy = PRUNE.withApprovedChange(PINNED);
        final var message = refusal(two, KEEP, policy);
        assertTrue(message.matches(".*DROP TABLE other \\(approval code [0-9a-f]{32}\\)"), message);
        assertFalse(message.contains("extra"), message);
        final var report = on(two, KEEP, policy.withDestructive(Decision.REPORT)).reconcile();
        assertEquals(List.of("extra"), names(report.applied()));
        assertEquals(List.of("other"), names(report.reported()));
    }

    @Test
    void oneCodeCoversBothHalvesOfARecreate() {
        final var changes = on("CREATE TABLE t DEF old", "CREATE TABLE t DEF new", PRUNE).plan().changes();
        assertEquals(changes.get(0).approvalCode(), changes.get(1).approvalCode());
        final var policy = ReconcilePolicy.defaults()
                .withApprovedChange(changes.get(0).approvalCode().orElseThrow());
        assertEquals(2, on("CREATE TABLE t DEF old", "CREATE TABLE t DEF new", policy)
                .reconcile().applied().size());
        refusal("CREATE TABLE t DEF old", "CREATE TABLE t DEF newer", policy);
    }

    @Test
    void aCodeIsTheMostSpecificDecision() {
        final var policy = PRUNE.withDestructiveObject(EXTRA_TABLE, Decision.FAIL)
                .withDestructiveCategory("table", Decision.REPORT).withApprovedChange(PINNED);
        assertEquals(1, on(EXTRA, KEEP, policy).reconcile().applied().size());
        // later edits keep it, and it never turns pruning on
        final var edited = policy.withAdditive(Decision.APPLY).withRebuild(Decision.REPORT)
                .withDestructive(Decision.FAIL).withDestructiveCategory("view", Decision.FAIL)
                .withDestructiveObject(EXTRA_TABLE, Decision.REPORT).withUnsupported(Decision.FAIL)
                .withUnsupportedCategory("extension", Decision.REPORT).withPrune(false);
        assertEquals(Set.of(PINNED), edited.approvedChanges());
        assertEquals(0, on(EXTRA, KEEP, edited).reconcile().applied().size());
    }

    @Test
    void malformedCodesAreRejected() {
        for (final var bad : List.of("", "abc", PINNED.toUpperCase(java.util.Locale.ROOT), PINNED + "0",
                " " + PINNED, PINNED + "\n", "g".repeat(32))) {
            assertThrows(IllegalArgumentException.class, () -> PRUNE.withApprovedChange(bad), bad);
        }
    }

    @Test
    void theRefusalNamesWhatWasRefused() {
        assertEquals("namespace 'approvals': plan contains changes or unsupported differences mapped to FAIL: "
                + "DROP TABLE extra (approval code " + PINNED + "), RECREATE TABLE t (approval code "
                + code("CREATE TABLE t DEF old", "CREATE TABLE t DEF new")
                + "), ALTER COLUMN keep.c (manual: drifted column requires manual change)",
                refusal(EXTRA + "; CREATE TABLE t DEF old; CREATE COLUMN keep.c REQUIRES TABLE:keep DEF old",
                        KEEP + "; CREATE TABLE t DEF new; CREATE COLUMN keep.c REQUIRES TABLE:keep DEF new;"
                                + " CREATE VIEW v DEF fine", PRUNE));
        final var many = IntStream.range(10, 23).mapToObj(i -> "CREATE TABLE t" + i + " DEF x")
                .collect(Collectors.joining("; "));
        final var message = refusal(KEEP + "; " + many, KEEP, PRUNE);
        assertTrue(message.matches(".*DROP TABLE t19 \\([^)]*\\) and 3 more"), message);
        final var unsupported = refusal(KEEP, KEEP + "; CREATE AGGREGATE a DEF x", PRUNE);
        assertTrue(unsupported.endsWith(": unsupported AGGREGATE a"), unsupported);
    }

    @Test
    void aPlanShowsItsCodesAndKeepsThemInJson() {
        final var plan = on(EXTRA, KEEP + "; CREATE TABLE more DEF m", PRUNE).plan();
        assertTrue(plan.toSql().contains("-- unexpected TABLE extra\n-- approval code: " + PINNED + "\n"));
        assertEquals(2, plan.toSql().split("approval code", -1).length);
        final var json = plan.toJson();
        assertTrue(json.contains("\"approvalCode\":\"" + PINNED + "\""), json);
        assertTrue(json.contains("\"approvalCode\":null"), json);
        assertEquals(json, ReconcilePlan.fromJson(json).toJson());
        // a plan saved before the codes existed still parses
        assertEquals(Optional.empty(), ReconcilePlan.fromJson(
                json.replaceAll(",\"approvalCode\":[^}]*", "")).changes().get(0).approvalCode());
        assertThrows(IllegalArgumentException.class,
                () -> ReconcilePlan.fromJson(json.replace("\"" + PINNED + "\"", "7")));
    }

    @Test
    void aSavedPlanWithAnEditedCodeIsRefused() {
        final var harmless = code(KEEP + "; CREATE TABLE empty DEF e", KEEP);
        final var json = on(EXTRA, KEEP, PRUNE).plan().toJson().replace(PINNED, harmless);
        final var reconciler = on(EXTRA, KEEP, PRUNE.withApprovedChange(harmless));
        assertThrows(StalePlanException.class, () -> reconciler.applyJson(json));
        assertTrue(db.objectsIn(NS).containsKey(EXTRA_TABLE));
    }
}
