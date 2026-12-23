package studio.epicquest.schema.reconciler.internal;

import java.util.ArrayDeque;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.stream.Collectors;
import studio.epicquest.schema.reconciler.Decision;
import studio.epicquest.schema.reconciler.DestructiveAction;
import studio.epicquest.schema.reconciler.PolicyViolationException;
import studio.epicquest.schema.reconciler.ReconcilePolicy;
import studio.epicquest.schema.reconciler.model.ChangeAction;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.DifferenceType;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectIds;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.ReconcilePlan;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.spi.Dialect;

/**
 * Policy evaluation of spec 3.3, in the spec's exact order: fail check,
 * recreate pairing, then prerequisite closure to a fixed point.
 */
final class PolicyEvaluator {

    /** Decisions per change, and which object blocked each demoted change. */
    record Evaluation(
            Map<PlannedChange, Decision> decisions,
            Map<PlannedChange, ObjectId> demotedBy) { }

    /** How many refused changes and objects the error message names. */
    private static final int MAX_REFUSED = 10;

    private final ReconcilePolicy policy;
    private final Dialect dialect;

    PolicyEvaluator(Dialect dialect, ReconcilePolicy policy) {
        this.dialect = dialect;
        this.policy = policy;
    }

    Evaluation evaluate(ReconcilePlan plan, SchemaSnapshot actual, SchemaSnapshot desired) {
        final var byTarget = ApprovalCodes.byTarget(plan.changes());

        final var decisions = new LinkedHashMap<PlannedChange, Decision>();
        final var refused = new LinkedHashSet<String>();
        for (final var change : plan.changes()) {
            var decision = decisionFor(change, byTarget.get(change.target()));
            if (change.isManual() && decision == Decision.APPLY) {
                decision = Decision.FAIL;
            }
            decisions.put(change, decision);
            if (decision == Decision.FAIL) {
                refused.add(describe(change, byTarget.get(change.target())));
            }
        }
        plan.differences().stream()
                .filter(d -> d.type() == DifferenceType.UNSUPPORTED
                        && policy.unsupportedDecision(d) == Decision.FAIL)
                .forEach(d -> refused.add("unsupported " + d.id()));
        if (!refused.isEmpty()) {
            final var more = refused.size() - MAX_REFUSED;
            throw new PolicyViolationException(
                    "namespace '" + plan.targetNamespace()
                            + "': plan contains changes or unsupported differences mapped to FAIL: "
                            + refused.stream().limit(MAX_REFUSED).collect(Collectors.joining(", "))
                            + (more > 0 ? " and " + more + " more" : ""),
                    plan);
        }

        final var blocked = new HashSet<ObjectId>();
        decisions.forEach((c, d) -> {
            if (d != Decision.APPLY) {
                blocked.add(c.target());
            }
        });
        plan.differences().stream()
                .filter(d -> d.type() == DifferenceType.UNSUPPORTED
                        && !equalInActual(d, actual))
                .map(Difference::id)
                .forEach(blocked::add);

        final var demotedBy = new LinkedHashMap<PlannedChange, ObjectId>();
        final var actualDeps = Dependencies.prerequisitesOf(dialect, actual);
        final var actualDependents = Dependencies.reverse(actualDeps);
        final var desiredDeps = Dependencies.withPreserved(plan.changes(),
                Dependencies.prerequisitesOf(dialect, desired), actualDeps);
        var changed = true;
        while (changed) {
            changed = false;
            for (final var change : plan.changes()) {
                if (decisions.get(change) != Decision.APPLY) {
                    continue;
                }
                final var standalone = change.action() == ChangeAction.DROP
                        && !desired.objects().containsKey(change.target());
                var blocker = standalone ? null
                        : blockedPrerequisite(change.target(), desiredDeps, blocked);
                if (blocker == null) {
                    blocker = blockedUser(change, actualDependents, blocked);
                }
                if (blocker == null) {
                    continue;
                }
                for (final var half : byTarget.getOrDefault(change.target(), List.of(change))) {
                    if (decisions.get(half) == Decision.APPLY) {
                        decisions.put(half, Decision.REPORT);
                        demotedBy.putIfAbsent(half, blocker);
                    }
                }
                blocked.add(change.target());
                changed = true;
            }
        }
        return new Evaluation(decisions, demotedBy);
    }

    /** An approved code decides first; else the entries for the object the change answers for. */
    private Decision decisionFor(PlannedChange change, List<PlannedChange> siblings) {
        if (change.safety() != ChangeSafety.DESTRUCTIVE) {
            return policy.decisionFor(change.safety());
        }
        return change.approvalCode().filter(policy.approvedChanges()::contains).isPresent()
                ? Decision.APPLY
                : policy.destructiveDecision(dialect.approvalTarget(change),
                        ApprovalCodes.action(dialect, change, siblings));
    }

    /** A refused change in the error message: never its statements. */
    private String describe(PlannedChange change, List<PlannedChange> siblings) {
        final var recreated = change.safety() == ChangeSafety.DESTRUCTIVE
                && ApprovalCodes.action(dialect, change, siblings) == DestructiveAction.RECREATE;
        return (recreated ? "RECREATE" : change.action().name()) + " " + change.target()
                + (change.isManual() ? " (manual: " + change.reason() + ")"
                        : change.approvalCode().map(code -> " (approval code " + code + ")").orElse(""));
    }

    private static boolean equalInActual(Difference difference, SchemaSnapshot actual) {
        return actual.object(difference.id())
                .flatMap(o -> difference.expected().map(e -> e.equals(o.definition())))
                .orElse(false);
    }

    /**
     * A drop needs every change that ends a use of its target, and an
     * alteration those of the dependents that are rebuilt around it.
     */
    private ObjectId blockedUser(PlannedChange change,
            Map<ObjectId, Set<ObjectId>> actualDependents, Set<ObjectId> blocked) {
        return actualDependents.getOrDefault(change.target(), Set.of()).stream()
                .filter(blocked::contains)
                .filter(id -> change.action() == ChangeAction.DROP
                        ? !dialect.keepsObject(change) : dialect.mustRebuildAround(change, id))
                .min(ObjectIds.ORDER).orElse(null);
    }

    /** The first blocked object reachable from {@code target} over desired deps, if any. */
    private static ObjectId blockedPrerequisite(
            ObjectId target, Map<ObjectId, Set<ObjectId>> desiredDeps, Set<ObjectId> blocked) {
        final var stack = new ArrayDeque<ObjectId>();
        final var seen = new HashSet<ObjectId>();
        stack.addAll(desiredDeps.getOrDefault(target, Set.of()));
        while (!stack.isEmpty()) {
            final var id = stack.pop();
            if (!seen.add(id) || id.equals(target)) {
                continue;
            }
            if (blocked.contains(id)) {
                return id;
            }
            stack.addAll(desiredDeps.getOrDefault(id, Set.of()));
        }
        return null;
    }
}
