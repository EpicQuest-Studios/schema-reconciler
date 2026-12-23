import { Decision } from "./Decision.ts";
import { IllegalArgumentError } from "./IllegalArgumentError.ts";
import { ChangeSafety } from "./model/ChangeSafety.ts";
import type { Difference } from "./model/Difference.ts";
import type { ObjectId } from "./model/ObjectId.ts";
import { ObjectKind } from "./model/ObjectKind.ts";
import { ObjectMap } from "./model/ObjectMap.ts";

/** What a {@code DESTRUCTIVE} change does to its target (spec 3.3). */
export type DestructiveAction = "create" | "alter" | "drop" | "recreate";

const DESTRUCTIVE_CATEGORY = new RegExp("^(" + Object.values(ObjectKind)
        .filter(kind => kind !== ObjectKind.OTHER).map(kind => kind.toLowerCase()).join("|")
        + ")(:(create|alter|drop|recreate))?$");

const APPROVAL_CODE = /^[0-9a-f]{32}$/;

/**
 * Policy governing what a plan may do with each safety class of change, and
 * with {@code UNSUPPORTED} differences (spec 3.3). {@code unsupported} governs
 * differences, not changes; {@code APPLY} is not permitted for it.
 * {@code unsupportedCategories} overrides {@code unsupported} per difference
 * category: for {@link ObjectKind#OTHER} objects the category is the dialect's
 * name prefix before {@code ':'} (for example {@code "extension"},
 * {@code "comment"}, {@code "policy"}; a name without a prefix is
 * {@code "relation"}), for other kinds it is the lowercased
 * {@link ObjectKind} name.
 *
 * {@code destructive} can be narrowed: {@code destructiveObjects} decides for
 * one object, {@code destructiveCategories} for a kind and action
 * ({@code "column:alter"}) or a whole kind ({@code "column"}). The most
 * specific entry wins. These approvals stay valid for every later change they
 * describe. {@code approvedChanges} approves single changes instead, by the
 * {@code approvalCode} the plan shows, and comes before all of them.
 */
export class ReconcilePolicy {
    readonly additive: Decision;
    readonly rebuild: Decision;
    readonly destructive: Decision;
    readonly unsupported: Decision;
    readonly unsupportedCategories: ReadonlyMap<string, Decision>;
    /** Opt-in deletion of objects absent from the desired state (spec 5.5). */
    readonly prune: boolean;
    /** Overrides of {@code destructive} per {@code <kind>} or {@code <kind>:<action>}. */
    readonly destructiveCategories: ReadonlyMap<string, Decision>;
    /** The {@code approvalCode} of every change that is approved on its own. */
    readonly approvedChanges: ReadonlySet<string>;
    private readonly destructiveObjects_: ObjectMap<Decision>;

    constructor(additive: Decision, rebuild: Decision, destructive: Decision,
                unsupported: Decision,
                unsupportedCategories?: ReadonlyMap<string, Decision>,
                prune = false,
                destructiveCategories?: ReadonlyMap<string, Decision>,
                destructiveObjects?: Iterable<readonly [ObjectId, Decision]>,
                approvedChanges?: Iterable<string>) {
        for (const [name, v] of Object.entries({ additive, rebuild, destructive, unsupported })) {
            if (v == null) {
                throw new TypeError(name + " is required");
            }
        }
        if (unsupported === Decision.APPLY) {
            throw new IllegalArgumentError("unsupported must not be APPLY");
        }
        const categories = new Map(unsupportedCategories ?? []);
        for (const v of categories.values()) {
            if (v === Decision.APPLY) {
                throw new IllegalArgumentError("unsupported categories must not be APPLY");
            }
        }
        const approvals = new Map(destructiveCategories ?? []);
        for (const [category, decision] of approvals) {
            // a misspelt category must not silently leave its changes to the fallback
            if (!DESTRUCTIVE_CATEGORY.test(category)) {
                throw new IllegalArgumentError("unknown destructive category '" + category
                        + "', expected <kind> or <kind>:<create|alter|drop|recreate>");
            }
            if (decision == null) {
                throw new TypeError("decision is required");
            }
        }
        const codes = new Set(approvedChanges ?? []);
        for (const code of codes) {
            if (!APPROVAL_CODE.test(code)) {
                throw new IllegalArgumentError("invalid approval code '" + code
                        + "', expected 32 lowercase hexadecimal digits");
            }
        }
        this.additive = additive;
        this.rebuild = rebuild;
        this.destructive = destructive;
        this.unsupported = unsupported;
        this.unsupportedCategories = categories;
        this.prune = prune;
        this.destructiveCategories = approvals;
        this.approvedChanges = codes;
        this.destructiveObjects_ = new ObjectMap(
                [...(destructiveObjects ?? [])].map(([id, d]): [ObjectId, Decision] => [id, d]));
        Object.freeze(this);
    }

    static defaults(): ReconcilePolicy {
        return new ReconcilePolicy(Decision.APPLY, Decision.APPLY, Decision.FAIL, Decision.FAIL);
    }

    static reportOnly(): ReconcilePolicy {
        return new ReconcilePolicy(Decision.REPORT, Decision.REPORT,
                Decision.REPORT, Decision.REPORT);
    }

    /** The overrides of {@code destructive} for single objects. */
    get destructiveObjects(): Iterable<readonly [ObjectId, Decision]> {
        return [...this.destructiveObjects_];
    }

    private with(changed: Partial<ReconcilePolicy>): ReconcilePolicy {
        const p = { ...this, destructiveObjects: this.destructiveObjects, ...changed };
        return new ReconcilePolicy(p.additive, p.rebuild, p.destructive, p.unsupported,
                p.unsupportedCategories, p.prune, p.destructiveCategories, p.destructiveObjects,
                p.approvedChanges);
    }

    withAdditive(decision: Decision): ReconcilePolicy {
        return this.with({ additive: required(decision) });
    }

    withRebuild(decision: Decision): ReconcilePolicy {
        return this.with({ rebuild: required(decision) });
    }

    withDestructive(decision: Decision): ReconcilePolicy {
        return this.with({ destructive: required(decision) });
    }

    /**
     * Overrides {@code destructive} for one category of change: a lowercased
     * {@link ObjectKind} name, optionally with an action, for example
     * {@code "column:alter"} or {@code "table:drop"}.
     */
    withDestructiveCategory(category: string, decision: Decision): ReconcilePolicy {
        return this.with({ destructiveCategories: new Map(this.destructiveCategories)
                .set(category, required(decision)) });
    }

    /** Overrides {@code destructive} for the changes to one object. */
    withDestructiveObject(id: ObjectId, decision: Decision): ReconcilePolicy {
        if (id == null) {
            throw new TypeError("id is required");
        }
        return this.with({ destructiveObjects: [...this.destructiveObjects_,
                [id, required(decision)]] });
    }

    /**
     * Approves one exact {@code DESTRUCTIVE} change by its
     * {@code PlannedChange.approvalCode}, whatever the other entries say. A
     * change from or to another definition has another code.
     */
    withApprovedChange(approvalCode: string): ReconcilePolicy {
        return this.with({ approvedChanges: new Set([...this.approvedChanges, approvalCode]) });
    }

    withUnsupported(decision: Decision): ReconcilePolicy {
        return this.with({ unsupported: required(decision) });
    }

    /** Overrides the {@code unsupported} decision for one difference category. */
    withUnsupportedCategory(category: string, decision: Decision): ReconcilePolicy {
        if (category == null) {
            throw new TypeError("category is required");
        }
        return this.with({ unsupportedCategories: new Map(this.unsupportedCategories)
                .set(category, required(decision)) });
    }

    /** Opt-in deletion of {@code UNEXPECTED} objects (spec 5.5). */
    withPrune(prune: boolean): ReconcilePolicy {
        return this.with({ prune });
    }

    /** The decision governing a change of the given safety class. */
    decisionFor(safety: ChangeSafety): Decision {
        switch (safety) {
            case ChangeSafety.ADDITIVE: return this.additive;
            case ChangeSafety.REBUILD: return this.rebuild;
            case ChangeSafety.DESTRUCTIVE: return this.destructive;
        }
    }

    /** The decision governing a {@code DESTRUCTIVE} change: object, then kind and action, then kind. */
    destructiveDecision(target: ObjectId, action: DestructiveAction): Decision {
        const kind = target.kind.toLowerCase();
        return this.destructiveObjects_.get(target)
                ?? this.destructiveCategories.get(kind + ":" + action)
                ?? this.destructiveCategories.get(kind)
                ?? this.destructive;
    }

    /** The decision governing an {@code UNSUPPORTED} difference, per category override. */
    unsupportedDecision(difference: Difference): Decision {
        return this.unsupportedCategories.get(categoryOf(difference)) ?? this.unsupported;
    }
}

function required(decision: Decision): Decision {
    if (decision == null) {
        throw new TypeError("decision is required");
    }
    return decision;
}

/** The policy category of a difference's object: OTHER name prefix, else kind name. */
function categoryOf(difference: Difference): string {
    const id = difference.id;
    if (id.kind === ObjectKind.OTHER) {
        const colon = id.name.indexOf(":");
        return colon < 0 ? "relation" : id.name.substring(0, colon);
    }
    return id.kind.toLowerCase();
}
