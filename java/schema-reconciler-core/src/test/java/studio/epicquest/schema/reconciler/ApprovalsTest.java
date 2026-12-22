package studio.epicquest.schema.reconciler;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.sql.Connection;
import java.sql.SQLException;
import java.sql.SQLTimeoutException;
import java.time.Duration;
import java.util.List;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.Test;
import studio.epicquest.schema.reconciler.fake.FakeDb;
import studio.epicquest.schema.reconciler.fake.FakeDialect;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;

/**
 * Destructive approvals (spec 3.3) and the DDL lock timeout (spec 5.1) on
 * {@link FakeDb}: the Java port of the 0.12 block of NewFeatures.test.ts.
 */
class ApprovalsTest {

    private static final String NS = "featx";
    private static final String SCRIPT = "CREATE TABLE t DEF x";

    private final FakeDb db = new FakeDb();

    private SchemaReconciler.Builder reconciler(String script, ReconcilePolicy policy) {
        return SchemaReconciler.builder().dataSource(db.dataSource()).namespace(NS)
                .desiredState(DesiredState.ofScript(script)).dialect(new FakeDialect(db))
                .policy(policy);
    }

    // ---- approvals ----------------------------------------------------------

    @Test
    void theMostSpecificApprovalWins() {
        final var id = new ObjectId(ObjectKind.COLUMN, "c", "t");
        final var other = new ObjectId(ObjectKind.COLUMN, "d", "t");
        final var policy = ReconcilePolicy.defaults()
                .withDestructiveCategory("column", Decision.REPORT)
                .withDestructiveCategory("column:alter", Decision.APPLY)
                .withDestructiveObject(other, Decision.FAIL);
        assertEquals(Decision.APPLY, policy.destructiveDecision(id, DestructiveAction.ALTER));
        assertEquals(Decision.REPORT, policy.destructiveDecision(id, DestructiveAction.DROP));
        assertEquals(Decision.FAIL, policy.destructiveDecision(other, DestructiveAction.ALTER));
        assertEquals(Decision.FAIL, policy.destructiveDecision(
                new ObjectId(ObjectKind.TABLE, "t"), DestructiveAction.DROP));
        // later edits keep the approvals
        assertEquals(Decision.APPLY, policy.withPrune(true).withRebuild(Decision.REPORT)
                .destructiveDecision(id, DestructiveAction.ALTER));
    }

    @Test
    void unknownCategoriesAreRejected() {
        for (final var bad : List.of("colum", "COLUMN", "column:remove", "column:", ":drop",
                "other", "")) {
            assertThrows(IllegalArgumentException.class, () -> ReconcilePolicy.defaults()
                    .withDestructiveCategory(bad, Decision.FAIL), bad);
        }
        ReconcilePolicy.defaults().withDestructiveCategory("materialized_view:recreate", Decision.APPLY);
    }

    @Test
    void anApprovedTableDropLeavesOtherDropsRefused() {
        db.executeDirect(NS, "CREATE TABLE a DEF a; CREATE TABLE b DEF b; CREATE TABLE keep DEF k");
        final var policy = ReconcilePolicy.defaults().withPrune(true)
                .withDestructiveObject(new ObjectId(ObjectKind.TABLE, "a"), Decision.APPLY);
        assertThrows(PolicyViolationException.class,
                () -> reconciler("CREATE TABLE keep DEF k", policy).build().reconcile());
        final var report = reconciler("CREATE TABLE keep DEF k",
                policy.withDestructive(Decision.REPORT)).build().reconcile();
        assertEquals(List.of("a"), names(report.applied()));
        assertEquals(List.of("b"), names(report.reported()));
    }

    private static List<String> names(List<PlannedChange> changes) {
        return changes.stream().map(c -> c.target().name()).toList();
    }

    @Test
    void aDestructiveRecreateIsApprovedAsRecreateInBothHalves() {
        db.executeDirect(NS, "CREATE TABLE t DEF old");
        for (final var half : List.of("table:drop", "table:create", "table:alter")) {
            assertThrows(PolicyViolationException.class, () -> reconciler(SCRIPT,
                    ReconcilePolicy.defaults().withDestructiveCategory(half, Decision.APPLY))
                    .build().reconcile(), half);
        }
        assertEquals(2, reconciler(SCRIPT, ReconcilePolicy.defaults()
                .withDestructiveCategory("table:recreate", Decision.APPLY))
                .build().reconcile().applied().size());
    }

    /** An approval never turns a manual change into an executable one. */
    @Test
    void anApprovedManualChangeStillFails() {
        db.executeDirect(NS, "CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF old");
        assertThrows(PolicyViolationException.class, () -> reconciler(
                "CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF new",
                ReconcilePolicy.defaults().withDestructiveObject(
                        new ObjectId(ObjectKind.COLUMN, "c", "t"), Decision.APPLY))
                .build().reconcile());
    }

    // ---- DDL lock timeout ---------------------------------------------------

    /** Counts the attempts it bounds and commits the change named {@code first} ahead. */
    private static final class BusyDialect extends FakeDialect {
        private int timeouts;
        private String first;

        BusyDialect(FakeDb db) {
            super(db);
        }

        @Override
        public boolean supportsDdlLockTimeout() {
            return true;
        }

        @Override
        public void ddlLockTimeout(Connection connection, Duration timeout) {
            timeouts++;
        }

        @Override
        public boolean isLockTimeout(SQLException error) {
            return error instanceof SQLTimeoutException;
        }

        @Override
        public boolean commitsFirst(PlannedChange change, List<PlannedChange> applying) {
            return change.target().name().equals(first);
        }
    }

    private final BusyDialect busy = new BusyDialect(db);

    /** A hook that hits a lock timeout {@code failures} times. */
    private static SchemaHook lockedOut(int failures) {
        final var left = new AtomicInteger(failures);
        return SchemaHook.of("busy", HookPhase.POST_APPLY, ctx -> {
            if (left.getAndDecrement() > 0) {
                throw new SQLTimeoutException("canceling statement due to lock timeout");
            }
        });
    }

    private SchemaReconciler busyRun(String script, int retries, SchemaHook hook) {
        return reconciler(script, ReconcilePolicy.defaults()).dialect(busy).hook(hook)
                .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(retries).build();
    }

    @Test
    void aLockTimeoutRollsBackAndRunsAgain() {
        assertEquals(ReconcileOutcome.RECONCILED,
                busyRun(SCRIPT, 2, lockedOut(2)).reconcile().outcome());
        // one bound per transaction the run changes something in
        assertEquals(3, busy.timeouts);
        assertFalse(db.lockHeld(NS));
    }

    @Test
    void aLockTimeoutFailsOnceRetriesAreUsedUp() {
        assertThrows(ApplyException.class, () -> busyRun(SCRIPT, 1, lockedOut(2)).reconcile());
        assertEquals(2, busy.timeouts);
        assertTrue(db.objectsIn(NS).isEmpty());
    }

    @Test
    void applyRetriesALockTimeoutWithTheSamePlan() {
        final var r = busyRun(SCRIPT, 1, lockedOut(1));
        assertEquals(ReconcileOutcome.RECONCILED, r.apply(r.plan()).outcome());
    }

    @Test
    void otherFailuresAreNotRetried() {
        final var calls = new AtomicInteger();
        assertThrows(ApplyException.class, () -> busyRun(SCRIPT, 3,
                SchemaHook.of("boom", HookPhase.POST_APPLY, ctx -> {
                    calls.incrementAndGet();
                    throw new SQLException("boom");
                })).reconcile());
        assertEquals(1, calls.get());
    }

    @Test
    void nothingIsRetriedAfterAPartialCommit() {
        busy.first = "a";
        final var calls = new AtomicInteger();
        assertThrows(ApplyException.class, () -> busyRun(
                "CREATE TABLE a DEF x; CREATE TABLE b DEF x", 3,
                SchemaHook.of("busy", HookPhase.POST_APPLY, ctx -> {
                    calls.incrementAndGet();
                    throw new SQLTimeoutException("lock timeout");
                })).reconcile());
        assertEquals(1, calls.get());
        assertEquals(1, db.objectsIn(NS).size());
    }

    @Test
    void anInterruptEndsTheWaitBeforeARetry() {
        final var hook = SchemaHook.of("busy", HookPhase.POST_APPLY, ctx -> {
            Thread.currentThread().interrupt();
            throw new SQLTimeoutException("lock timeout");
        });
        assertThrows(ApplyException.class, () -> busyRun(SCRIPT, 10, hook).reconcile());
        assertTrue(Thread.interrupted(), "the interrupt must be kept for the caller");
        assertEquals(1, busy.timeouts);
    }

    @Test
    void ddlLockSettingsAreValidated() {
        final var policy = ReconcilePolicy.defaults();
        assertThrows(ConfigurationException.class, () -> reconciler(SCRIPT, policy)
                .ddlLockTimeout(Duration.ZERO).build());
        assertThrows(ConfigurationException.class, () -> reconciler(SCRIPT, policy)
                .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(-1).build());
        assertThrows(ConfigurationException.class, () -> reconciler(SCRIPT, policy)
                .ddlLockRetries(1).build());
        // the plain fake cannot bound lock waits
        assertThrows(ConfigurationException.class, () -> reconciler(SCRIPT, policy)
                .ddlLockTimeout(Duration.ofMillis(5)).build().reconcile());
    }

    @Test
    void multiNamespaceForwardsDdlLockSettings() {
        final var multi = MultiNamespaceReconciler.builder().dataSource(db.dataSource()).dialect(busy)
                .ddlLockTimeout(Duration.ofMillis(5)).ddlLockRetries(0).stagedConstraints(true)
                .namespace(NS, DesiredState.ofScript(SCRIPT)).build();
        assertEquals(ReconcileOutcome.RECONCILED, multi.reconcile().outcome());
        assertEquals(1, busy.timeouts);
    }
}
