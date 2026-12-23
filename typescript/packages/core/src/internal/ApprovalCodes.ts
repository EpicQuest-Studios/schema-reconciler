import { createHash } from "node:crypto";
import type { DestructiveAction } from "../ReconcilePolicy.ts";
import { ChangeAction } from "../model/ChangeAction.ts";
import { ChangeSafety } from "../model/ChangeSafety.ts";
import type { ObjectId } from "../model/ObjectId.ts";
import { ObjectIds } from "../model/ObjectIds.ts";
import { ObjectMap } from "../model/ObjectMap.ts";
import { ObjectSet } from "../model/ObjectSet.ts";
import type { PlannedChange } from "../model/PlannedChange.ts";
import { type SchemaSnapshot, putField } from "../model/SchemaSnapshot.ts";
import type { Dialect } from "../spi/Dialect.ts";
import { Dependencies } from "./Dependencies.ts";
import { ANNOTATIONS, PRUNE_CONTAINED, PRUNE_CONTAINERS } from "./ObjectGroups.ts";

/** Groups changes by their target, in plan order. */
export function byTarget(changes: readonly PlannedChange[]): ObjectMap<PlannedChange[]> {
    const out = new ObjectMap<PlannedChange[]>();
    for (const c of changes) {
        const list = out.get(c.target);
        if (list === undefined) {
            out.set(c.target, [c]);
        } else {
            list.push(c);
        }
    }
    return out;
}

/**
 * What a {@code DESTRUCTIVE} change does to the object it answers for (3.3):
 * both halves of a recreate share one action, a pair that keeps the object
 * alters it, and a compound change alters its owner.
 */
export function destructiveAction(dialect: Dialect, change: PlannedChange,
                                  siblings: readonly PlannedChange[]): DestructiveAction {
    const target = dialect.approvalTarget?.(change) ?? change.target;
    const drop = siblings.find(c => c.action === ChangeAction.DROP);
    if (!target.equals(change.target)
            || (drop !== undefined && dialect.keepsObject?.(drop) === true)) {
        return "alter";
    }
    if (change.action !== ChangeAction.ALTER && drop !== undefined
            && siblings.some(c => c.action === ChangeAction.CREATE)) {
        return "recreate";
    }
    return change.action.toLowerCase() as DestructiveAction;
}

/**
 * The approval codes of spec 5.7. {@code actual} holds the objects under the
 * ids the changes use, and {@code oldNames} the former name of each renamed
 * one, which the children the script does not mention still refer to.
 */
export class ApprovalCodes {

    private readonly dialect: Dialect;
    private readonly actual: SchemaSnapshot;
    private readonly desired: SchemaSnapshot;
    private readonly covered: ObjectMap<ObjectMap<unknown>>;
    private readonly oldNames: ReadonlyMap<string, string>;
    private contents: Map<string, ObjectId[]> | undefined;
    private used: ObjectMap<ObjectSet>[] | undefined;

    constructor(dialect: Dialect, actual: SchemaSnapshot, desired: SchemaSnapshot,
                covered: ObjectMap<ObjectMap<unknown>>, oldNames: ReadonlyMap<string, string>) {
        this.dialect = dialect;
        this.actual = actual;
        this.desired = desired;
        this.covered = covered;
        this.oldNames = oldNames;
    }

    /** The code per target of an executable {@code DESTRUCTIVE} change. */
    of(changes: readonly PlannedChange[]): ObjectMap<string> {
        const out = new ObjectMap<string>();
        for (const [target, siblings] of byTarget(changes)) {
            const change = siblings.find(c => c.safety === ChangeSafety.DESTRUCTIVE);
            if (change !== undefined && !siblings.some(c => c.isManual)) {
                out.set(target, this.code(target, destructiveAction(this.dialect, change, siblings)));
            }
        }
        return out;
    }

    private code(target: ObjectId, action: DestructiveAction): string {
        const digest = createHash("sha256");
        for (const field of [this.dialect.id(), action, target.kind, target.parent ?? "", target.name]) {
            putField(digest, field);
        }
        for (const id of [...this.affected(target, action)].sort(ObjectIds.ORDER)) {
            for (const field of [id.kind, id.parent ?? "", id.name]) {
                putField(digest, field);
            }
            for (const snapshot of [this.actual, this.desired]) {
                const definition = snapshot.object(id)?.definition;
                if (definition === undefined) {
                    digest.update("-");
                } else {
                    putField(digest, definition.canonical);
                }
            }
        }
        return digest.digest("hex").substring(0, 32);
    }

    /** The target, what goes or changes with it, and else what makes it change. */
    private affected(target: ObjectId, action: DestructiveAction): ObjectSet {
        const out = new ObjectSet([target]);
        if ((action === "drop" || action === "recreate") && PRUNE_CONTAINERS.has(target.kind)) {
            for (const name of [target.name, this.oldNames.get(target.name)]) {
                for (const id of name === undefined ? [] : this.contentsOf(name)) {
                    out.add(id);
                }
            }
        }
        for (const id of this.covered.get(target)?.keys() ?? []) {
            if (!ANNOTATIONS.has(id.kind) && this.differs(id)) {
                out.add(id);
            }
        }
        if (![...out].some(id => this.differs(id))) {
            this.used ??= [this.actual, this.desired]
                    .map(snapshot => Dependencies.prerequisitesOf(this.dialect, snapshot));
            for (const edges of this.used) {
                for (const id of Dependencies.reachable(target, edges)) {
                    if (!ANNOTATIONS.has(id.kind) && this.differs(id)) {
                        out.add(id);
                    }
                }
            }
        }
        return out;
    }

    private differs(id: ObjectId): boolean {
        const old = this.actual.object(id)?.definition;
        const wanted = this.desired.object(id)?.definition;
        return old === undefined || wanted === undefined ? old !== wanted : !old.equals(wanted);
    }

    private contentsOf(parent: string): readonly ObjectId[] {
        if (this.contents === undefined) {
            this.contents = new Map();
            for (const id of [...this.actual.objects.keys(), ...this.desired.objects.keys()]) {
                if (id.parent !== undefined && PRUNE_CONTAINED.has(id.kind) && !ANNOTATIONS.has(id.kind)) {
                    const list = this.contents.get(id.parent);
                    if (list === undefined) {
                        this.contents.set(id.parent, [id]);
                    } else {
                        list.push(id);
                    }
                }
            }
        }
        return this.contents.get(parent) ?? [];
    }
}
