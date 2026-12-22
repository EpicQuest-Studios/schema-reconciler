package studio.epicquest.schema.reconciler.internal;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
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

    private final ReconcilePolicy policy;
    private final Dialect dialect;

    PolicyEvaluator(Dialect dialect, ReconcilePolicy policy) {
        this.dialect = dialect;
        this.policy = policy;
    }

    Evaluation evaluate(ReconcilePlan plan, SchemaSnapshot actual, SchemaSnapshot desired) {
        final var byTarget = new HashMap<ObjectId, List<PlannedChange>>();
        plan.changes().forEach(c -> byTarget.computeIfAbsent(c.target(), k -> new ArrayList<>()).add(c));

        final var decisions = new LinkedHashMap<PlannedChange, Decision>();
        var fail = false;
        for (final var change : plan.changes()) {
            var decision = decisionFor(change, byTarget.get(change.target()));
            if (change.isManual() && decision == Decision.APPLY) {
                decision = Decision.FAIL;
            }
            decisions.put(change, decision);
            if (decision == Decision.FAIL) {
                fail = true;
            }
        }
        final var unsupported = plan.differences().stream()
                .anyMatch(d -> d.type() == DifferenceType.UNSUPPORTED
                        && policy.unsupportedDecision(d) == Decision.FAIL);
        if (fail || unsupported) {
            throw new PolicyViolationException(
                    "namespace '" + plan.targetNamespace()
                            + "': plan contains changes or unsupported differences mapped to FAIL",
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

    /**
     * A {@code DESTRUCTIVE} change answers to the object it really affects:
     * both halves of a recreate share one action, a pair that keeps the object
     * alters it, and a compound change is approved through its owner.
     */
    private Decision decisionFor(PlannedChange change, List<PlannedChange> siblings) {
        if (change.safety() != ChangeSafety.DESTRUCTIVE) {
            return policy.decisionFor(change.safety());
        }
        final var target = dialect.approvalTarget(change);
        final var drop = siblings.stream().filter(c -> c.action() == ChangeAction.DROP).findFirst();
        final DestructiveAction action;
        if (!target.equals(change.target()) || drop.filter(dialect::keepsObject).isPresent()) {
            action = DestructiveAction.ALTER;
        } else if (change.action() != ChangeAction.ALTER && drop.isPresent()
                && siblings.stream().anyMatch(c -> c.action() == ChangeAction.CREATE)) {
            action = DestructiveAction.RECREATE;
        } else {
            action = DestructiveAction.valueOf(change.action().name());
        }
        return policy.destructiveDecision(target, action);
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
