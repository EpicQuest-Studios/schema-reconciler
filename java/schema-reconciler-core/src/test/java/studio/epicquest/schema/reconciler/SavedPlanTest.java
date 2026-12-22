package studio.epicquest.schema.reconciler;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.util.ArrayList;
import java.util.List;
import java.util.Set;
import org.junit.jupiter.api.Test;
import studio.epicquest.schema.reconciler.fake.FakeDb;
import studio.epicquest.schema.reconciler.fake.FakeDialect;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.ReconcilePlan;

/** A plan another reconciler issued is applied only when it is the plan this one computes (5.7). */
class SavedPlanTest {

    private static final String NS = "saved";
    private static final String TWO = "CREATE TABLE a DEF v1; CREATE TABLE b DEF v1";
    private static final String INDEXED = "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1";
    private static final ReconcilePolicy DEFAULTS = ReconcilePolicy.defaults();

    private final FakeDb db = new FakeDb();
    private final FakeDialect dialect = new FakeDialect(db);

    private SchemaReconciler.Builder reconciler(String script, ReconcilePolicy policy) {
        return SchemaReconciler.builder().dataSource(db.dataSource()).namespace(NS)
                .desiredState(DesiredState.ofScript(script)).dialect(dialect).policy(policy);
    }

    private static ObjectId table(String name) {
        return new ObjectId(ObjectKind.TABLE, name);
    }

    private static String json(ReconcilePlan plan, List<Difference> differences,
                               List<PlannedChange> changes) {
        return new ReconcilePlan(plan.targetNamespace(), plan.dialectId(), plan.actualFingerprint(),
                plan.desiredFingerprint(), differences, changes).toJson();
    }

    private static PlannedChange edited(PlannedChange c, int order, ChangeSafety safety,
                                        List<String> statements, String reason) {
        return new PlannedChange(order, c.target(), c.action(), safety, statements, c.expected(),
                reason, c.nonTransactional(), c.hazard());
    }

    private void refused(String where, String json) {
        final var e = assertThrows(StalePlanException.class,
                () -> reconciler(TWO, DEFAULTS).build().applyJson(json), where);
        assertTrue(e.getMessage().contains(where), e.getMessage());
        assertTrue(db.objectsIn(NS).isEmpty(), where);
    }

    @Test
    void anEditedPlanIsRefusedAndNamesWhereItDiffers() {
        final var plan = reconciler(TWO, DEFAULTS).build().plan();
        final var a = plan.changes().get(0);
        final var b = plan.changes().get(1);
        final var smuggled = new ArrayList<>(b.statements());
        smuggled.add("CREATE TABLE c DEF v1");
        final var diffs = plan.differences();
        refused("change 2 (TABLE b)", json(plan, diffs,
                List.of(a, edited(b, 2, b.safety(), smuggled, b.reason()))));
        refused("change 2 (TABLE b)", json(plan, diffs, List.of(a)));
        refused("change 1 (TABLE a)", json(plan, diffs, List.of()));
        refused("change 3 (TABLE b)", json(plan, diffs,
                List.of(a, b, edited(b, 3, b.safety(), b.statements(), b.reason()))));
        refused("change 1 (TABLE a)", json(plan, diffs,
                List.of(edited(a, 1, a.safety(), a.statements(), "harmless"), b)));
        refused("differences", json(plan, List.of(), plan.changes()));
    }

    @Test
    void relabellingADestructiveChangeDoesNotGetItPastThePolicy() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
        final var pruning = DEFAULTS.withPrune(true);
        final var plan = reconciler("CREATE TABLE keep DEF k", pruning).build().plan();
        final var json = json(plan, plan.differences(), plan.changes().stream().map(c ->
                edited(c, c.order(), ChangeSafety.ADDITIVE, c.statements(), c.reason())).toList());
        assertThrows(StalePlanException.class,
                () -> reconciler("CREATE TABLE keep DEF k", pruning).build().applyJson(json));
        assertTrue(db.objectsIn(NS).containsKey(table("extra")));
    }

    @Test
    void aPlanMadeWithAnotherPruneSettingIsRefused() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
        final var json = reconciler("CREATE TABLE keep DEF k", DEFAULTS.withPrune(true))
                .build().plan().toJson();
        assertThrows(StalePlanException.class, () -> reconciler("CREATE TABLE keep DEF k",
                DEFAULTS.withDestructive(Decision.APPLY)).build().applyJson(json));
        assertTrue(db.objectsIn(NS).containsKey(table("extra")));
    }

    @Test
    void aPlanMadeWithAnotherIndexSettingIsRefused() {
        final var json = reconciler(INDEXED, DEFAULTS).concurrentIndexes(true)
                .build().plan().toJson();
        assertThrows(StalePlanException.class,
                () -> reconciler(INDEXED, DEFAULTS).build().applyJson(json));
        assertEquals(ReconcileOutcome.RECONCILED, reconciler(INDEXED, DEFAULTS)
                .concurrentIndexes(true).build().applyJson(json).outcome());
    }

    @Test
    void theApplyingSideMayApproveWhatThePlanningSideDidNot() {
        db.executeDirect(NS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e");
        final var pruning = DEFAULTS.withPrune(true);
        final var json = reconciler("CREATE TABLE keep DEF k", pruning).build().plan().toJson();
        assertEquals(ReconcileOutcome.RECONCILED, reconciler("CREATE TABLE keep DEF k",
                pruning.withDestructive(Decision.APPLY)).build().applyJson(json).outcome());
        assertFalse(db.objectsIn(NS).containsKey(table("extra")));
    }

    @Test
    void aRefusedPlanReachesNeitherListenersNorHooks() {
        final var plan = reconciler(TWO, DEFAULTS).build().plan();
        final var events = new ArrayList<String>();
        final var applier = reconciler(TWO, DEFAULTS).listener(new ReconcileListener() {
            @Override
            public void planned(ReconcilePlan planned) {
                events.add("planned");
            }
        }).hook(SchemaHook.of("h", HookPhase.PRE_APPLY, ctx -> events.add("hook"))).build();
        assertThrows(StalePlanException.class, () -> applier.applyJson(
                json(plan, plan.differences(), List.of(plan.changes().getFirst()))));
        assertEquals(List.of(), events);
        applier.applyJson(plan.toJson());
        assertEquals(List.of("planned", "hook"), events);
    }

    @Test
    void aPlanObjectFromAnotherReconcilerIsCheckedToo() {
        final var plan = reconciler(INDEXED, DEFAULTS).concurrentIndexes(true).build().plan();
        assertThrows(StalePlanException.class,
                () -> reconciler(INDEXED, DEFAULTS).build().apply(plan));
        assertEquals(ReconcileOutcome.RECONCILED, reconciler(INDEXED, DEFAULTS)
                .concurrentIndexes(true).build().apply(plan).outcome());
    }

    @Test
    void savedPlansWithRenamesAndRetirementsStillApply() {
        db.executeDirect(NS, "CREATE TABLE old DEF v1; CREATE TABLE gone DEF g");
        final var builder = reconciler("CREATE TABLE new DEF v2",
                DEFAULTS.withDestructive(Decision.APPLY))
                .rename(table("old"), table("new")).retire(table("gone"));
        final var json = builder.build().plan().toJson();
        assertEquals(ReconcileOutcome.RECONCILED, builder.build().applyJson(json).outcome());
        assertEquals(Set.of(table("new")), db.objectsIn(NS).keySet());
    }
}
