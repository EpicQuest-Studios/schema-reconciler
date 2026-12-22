import { Decision } from "../Decision.ts";
import { PolicyViolationException } from "../PolicyViolationException.ts";
import type { DestructiveAction, ReconcilePolicy } from "../ReconcilePolicy.ts";
import { ChangeAction } from "../model/ChangeAction.ts";
import { ChangeSafety } from "../model/ChangeSafety.ts";
import type { Difference } from "../model/Difference.ts";
import { DifferenceType } from "../model/DifferenceType.ts";
import type { ObjectId } from "../model/ObjectId.ts";
import { ObjectKind } from "../model/ObjectKind.ts";
import type { PlannedChange } from "../model/PlannedChange.ts";
import type { ReconcilePlan } from "../model/ReconcilePlan.ts";
import type { SchemaSnapshot } from "../model/SchemaSnapshot.ts";
import { ObjectMap } from "../model/ObjectMap.ts";
import { ObjectSet } from "../model/ObjectSet.ts";
import type { Dialect } from "../spi/Dialect.ts";
import { Dependencies } from "./Dependencies.ts";
import type { Coverage } from "./PlanBuilder.ts";

/** Decisions per change, and which object blocked each demoted change. */
export interface Evaluation {
    readonly decisions: Map<PlannedChange, Decision>;
    readonly demotedBy: Map<PlannedChange, ObjectId>;
}

/**
 * Policy evaluation of spec 3.3, in the spec's exact order: fail check,
 * recreate pairing, then prerequisite closure to a fixed point.
 */
export class PolicyEvaluator {

    private readonly dialect: Dialect;
    private readonly policy: ReconcilePolicy;

    constructor(dialect: Dialect, policy: ReconcilePolicy) {
        this.dialect = dialect;
        this.policy = policy;
    }

    evaluate(plan: ReconcilePlan, actual: SchemaSnapshot, desired: SchemaSnapshot,
             covered: Coverage = new ObjectMap()): Evaluation {
        const byTarget = new ObjectMap<PlannedChange[]>();
        for (const c of plan.changes) {
            let list = byTarget.get(c.target);
            if (list === undefined) {
                list = [];
                byTarget.set(c.target, list);
            }
            list.push(c);
        }

        const decisions = new Map<PlannedChange, Decision>();
        let fail = false;
        for (const change of plan.changes) {
            let decision = this.decisionFor(change, byTarget.get(change.target)!);
            // a compound change that also drops columns needs their approval too
            for (const [id, expected] of covered.get(change.target) ?? []) {
                if (id.kind === ObjectKind.COLUMN && expected === undefined
                        && !id.equals(change.target)) {
                    decision = stricter(decision, this.policy.destructiveDecision(id, "drop"));
                }
            }
            if (change.isManual && decision === Decision.APPLY) {
                decision = Decision.FAIL;
            }
            decisions.set(change, decision);
            if (decision === Decision.FAIL) {
                fail = true;
            }
        }
        const unsupported = plan.differences.some(d => d.type === DifferenceType.UNSUPPORTED
                && this.policy.unsupportedDecision(d) === Decision.FAIL);
        if (fail || unsupported) {
            throw new PolicyViolationException(
                    "namespace '" + plan.targetNamespace
                            + "': plan contains changes or unsupported differences mapped to FAIL",
                    plan);
        }

        const blocked = new ObjectSet();
        for (const [c, d] of decisions) {
            if (d !== Decision.APPLY) {
                blocked.add(c.target);
            }
        }
        for (const d of plan.differences) {
            if (d.type === DifferenceType.UNSUPPORTED && !equalInActual(d, actual)) {
                blocked.add(d.id);
            }
        }

        const demotedBy = new Map<PlannedChange, ObjectId>();
        const actualDeps = Dependencies.prerequisitesOf(this.dialect, actual);
        const actualDependents = Dependencies.reverse(actualDeps);
        const desiredDeps = Dependencies.withPreserved(plan.changes,
                Dependencies.prerequisitesOf(this.dialect, desired), actualDeps);
        let changed = true;
        while (changed) {
            changed = false;
            for (const change of plan.changes) {
                if (decisions.get(change) !== Decision.APPLY) {
                    continue;
                }
                const users = [...actualDependents.get(change.target) ?? []]
                        .filter(id => blocked.has(id));
                const standalone = change.action === ChangeAction.DROP
                        && !desired.objects.has(change.target);
                // a drop needs every change that ends a use of its target, and an
                // alteration those of the dependents that are rebuilt around it
                const blocker = (standalone ? undefined
                                : blockedPrerequisite(change.target, desiredDeps, blocked))
                        ?? users.find(id => change.action === ChangeAction.DROP
                                ? this.dialect.keepsObject?.(change) !== true
                                : this.dialect.mustRebuildAround?.(change, id) === true);
                if (blocker === undefined) {
                    continue;
                }
                for (const half of byTarget.get(change.target) ?? [change]) {
                    if (decisions.get(half) === Decision.APPLY) {
                        decisions.set(half, Decision.REPORT);
                        if (!demotedBy.has(half)) {
                            demotedBy.set(half, blocker);
                        }
                    }
                }
                blocked.add(change.target);
                changed = true;
            }
        }
        return { decisions, demotedBy };
    }

    /**
     * A {@code DESTRUCTIVE} change answers to the object it really affects:
     * both halves of a recreate share one action, a pair that keeps the object
     * alters it, and a compound change is approved through its owner.
     */
    private decisionFor(change: PlannedChange, siblings: readonly PlannedChange[]): Decision {
        if (change.safety !== ChangeSafety.DESTRUCTIVE) {
            return this.policy.decisionFor(change.safety);
        }
        const target = this.dialect.approvalTarget?.(change) ?? change.target;
        const drop = siblings.find(c => c.action === ChangeAction.DROP);
        let action = change.action.toLowerCase() as DestructiveAction;
        if (!target.equals(change.target)
                || (drop !== undefined && this.dialect.keepsObject?.(drop) === true)) {
            action = "alter";
        } else if (change.action !== ChangeAction.ALTER && drop !== undefined
                && siblings.some(c => c.action === ChangeAction.CREATE)) {
            action = "recreate";
        }
        return this.policy.destructiveDecision(target, action);
    }
}

const STRICTNESS = [Decision.APPLY, Decision.REPORT, Decision.FAIL];

function stricter(a: Decision, b: Decision): Decision {
    return STRICTNESS.indexOf(b) > STRICTNESS.indexOf(a) ? b : a;
}

function equalInActual(difference: Difference, actual: SchemaSnapshot): boolean {
    const object = actual.object(difference.id);
    return object !== undefined && difference.expected !== undefined
            && difference.expected.equals(object.definition);
}

/** The first blocked object reachable from {@code target} over desired deps, if any. */
function blockedPrerequisite(
        target: ObjectId, desiredDeps: ObjectMap<ObjectSet>, blocked: ObjectSet)
        : ObjectId | undefined {
    const stack = [...(desiredDeps.get(target) ?? [])];
    const seen = new ObjectSet();
    while (stack.length > 0) {
        const id = stack.pop()!;
        if (seen.has(id) || id.equals(target)) {
            continue;
        }
        seen.add(id);
        if (blocked.has(id)) {
            return id;
        }
        stack.push(...(desiredDeps.get(id) ?? []));
    }
    return undefined;
}
