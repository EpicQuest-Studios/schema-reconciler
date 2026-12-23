import { IllegalArgumentError } from "../IllegalArgumentError.ts";
import { PlanningException } from "../PlanningException.ts";
import { messageOf } from "../SchemaReconcilerException.ts";
import { ChangeAction } from "../model/ChangeAction.ts";
import { ChangeSafety } from "../model/ChangeSafety.ts";
import type { Definition } from "../model/Definition.ts";
import { Difference } from "../model/Difference.ts";
import { DifferenceType } from "../model/DifferenceType.ts";
import { ObjectId } from "../model/ObjectId.ts";
import { ObjectIds, kindOrdinal } from "../model/ObjectIds.ts";
import { ObjectKind } from "../model/ObjectKind.ts";
import { ObjectMap } from "../model/ObjectMap.ts";
import { ObjectSet } from "../model/ObjectSet.ts";
import { PlannedChange } from "../model/PlannedChange.ts";
import { ReconcilePlan } from "../model/ReconcilePlan.ts";
import { RenameHint } from "../model/RenameHint.ts";
import { SchemaObject } from "../model/SchemaObject.ts";
import { SchemaSnapshot } from "../model/SchemaSnapshot.ts";
import { Dialect } from "../spi/Dialect.ts";
import type { RenderOptions } from "../spi/RenderOptions.ts";
import { renamedId, renamedSnapshot } from "../spi/RenamedSnapshot.ts";
import { ApprovalCodes } from "./ApprovalCodes.ts";
import { Dependencies } from "./Dependencies.ts";
import { MinHeap } from "./MinHeap.ts";
import { ANNOTATIONS, PRUNE_CONTAINED, PRUNE_CONTAINERS } from "./ObjectGroups.ts";

/** Result of plan building: the plan plus covered-child expectations per parent. */
export interface Built {
    readonly plan: ReconcilePlan;
    readonly coveredByParent: Coverage;
    /** The renames the plan runs, those of dependent names included. */
    readonly renames: readonly RenameHint[];
}

const TOKEN = "${namespace}";

function escaped(text: string): string {
    return text.replace(/[\\^$.*+?()[\]{}|]/g, "\\$&");
}

/** The rename that moves what an annotation describes, and the annotation's new id. */
function movedAnnotation({ id, dependsOn }: SchemaObject, newIds: ObjectMap<ObjectId>)
        : { from: ObjectId; to: ObjectId; id: ObjectId } | undefined {
    if (!ANNOTATIONS.has(id.kind) || newIds.has(id)) {
        return undefined;
    }
    const moves = [...newIds].filter(([from]) => !ANNOTATIONS.has(from.kind));
    const own = moves.find(([from]) => from.name === id.name && from.parent === id.parent);
    if (own !== undefined) {
        const [from, to] = own;
        return { from, to, id: new ObjectId(id.kind, to.name, to.parent) };
    }
    // the column of a view has no object of its own to move
    const owner = moves.find(([from]) => from.parent === undefined && from.name === id.parent
            && [...dependsOn].some(dep => dep.equals(from)));
    if (owner === undefined) {
        return undefined;
    }
    const [from, to] = owner;
    return { from, to, id: new ObjectId(id.kind, id.name, to.name) };
}

function isActive(hint: RenameHint, actual: SchemaSnapshot, desired: SchemaSnapshot): boolean {
    return actual.objects.has(hint.from) && !actual.objects.has(hint.to)
            && desired.objects.has(hint.to) && !desired.objects.has(hint.from);
}

/**
 * What a dialect's compound changes settle besides their target. The dialect
 * sees the names the rename hints leave behind; objects outside the desired
 * state come back under the id the actual snapshot has.
 */
function compoundCoverage(dialect: Dialect, desired: SchemaSnapshot, before: SchemaSnapshot,
        renames: readonly RenameHint[]): (change: PlannedChange) => ObjectId[] {
    const actual = renamedSnapshot(before, renames);
    const oldIds = new ObjectMap<ObjectId>();
    for (const id of before.objects.keys()) {
        oldIds.set(renamedId(id, renames), id);
    }
    return change => [...dialect.coveredByCompoundChange?.(change, desired, actual) ?? []]
            .map(id => desired.objects.has(id) ? id : oldIds.get(id) ?? id);
}

function removeChanges(changes: PlannedChange[], target: ObjectId): void {
    for (let i = changes.length - 1; i >= 0; i--) {
        if (changes[i]!.target.equals(target)) {
            changes.splice(i, 1);
        }
    }
}

function tieCompare(a: PlannedChange, b: PlannedChange): number {
    return (kindOrdinal(a.target.kind) - kindOrdinal(b.target.kind))
            || ObjectIds.ORDER(a.target, b.target)
            || Number(a.nonTransactional) - Number(b.nonTransactional)
            || actionRank(a.action) - actionRank(b.action);
}

function actionRank(action: ChangeAction): number {
    return action === ChangeAction.ALTER ? 0 : action === ChangeAction.CREATE ? 1 : 2;
}


/** Objects that a database names after a table and its columns when the script does not. */
const NAMED_AFTER_COLUMNS: ReadonlySet<ObjectKind> = new Set([
    ObjectKind.PRIMARY_KEY, ObjectKind.UNIQUE, ObjectKind.FOREIGN_KEY, ObjectKind.CHECK,
    ObjectKind.EXCLUSION, ObjectKind.INDEX, ObjectKind.SEQUENCE, ObjectKind.STATISTICS]);

/** An automatic name like `<table>_<column>_<column>_key` with the new names in it. */
function automaticName(name: string, table: string, newTable: string,
                       columns: ReadonlyMap<string, string>): string {
    if (!name.startsWith(table + "_")) {
        return name;
    }
    const longestFirst = [...columns].sort((a, b) => b[0].length - a[0].length);
    let out = newTable + "_";
    for (let at = table.length + 1; at < name.length;) {
        const column = longestFirst.find(([from]) => name.startsWith(from + "_", at));
        const next = name.indexOf("_", at) + 1 || name.length;
        out += column === undefined ? name.substring(at, next) : column[1] + "_";
        at = column === undefined ? next : at + column[0].length + 1;
    }
    return out;
}

/** Objects that hold rows: altered in place, never rebuilt for a dependency. */
const ROW_HOLDERS: ReadonlySet<ObjectKind> = new Set([
    ObjectKind.TABLE, ObjectKind.PARTITION, ObjectKind.FOREIGN_TABLE, ObjectKind.COLUMN]);

const PRUNE_MIRRORED: ReadonlySet<ObjectKind> = new Set([
    ObjectKind.COMMENT, ObjectKind.SECURITY_LABEL, ObjectKind.OWNERSHIP,
    ObjectKind.PRIVILEGES, ObjectKind.PUBLICATION]);

function containedInUnexpectedParent(id: ObjectId, prereqs: ObjectSet,
        unexpected: ObjectSet): boolean {
    if (!PRUNE_CONTAINED.has(id.kind) || id.parent === undefined) {
        return false;
    }
    for (const dep of prereqs) {
        if (unexpected.has(dep) && PRUNE_CONTAINERS.has(dep.kind)
                && dep.name === id.parent) {
            return true;
        }
    }
    return false;
}

function serialOwnedByUnexpectedTable(id: ObjectId, prereqs: ObjectSet,
        unexpected: ObjectSet): boolean {
    if (id.kind !== ObjectKind.SEQUENCE) {
        return false;
    }
    for (const dep of prereqs) {
        if (unexpected.has(dep) && dep.kind === ObjectKind.TABLE) {
            return true;
        }
    }
    return false;
}

function mirroredOnUnexpected(id: ObjectId, prereqs: ObjectSet,
        unexpected: ObjectSet): boolean {
    if (!PRUNE_MIRRORED.has(id.kind)) {
        return false;
    }
    for (const dep of prereqs) {
        if (unexpected.has(dep)) {
            return true;
        }
    }
    return false;
}

/** What each change also settles: the definition expected of an object, or that it is gone. */
export type Coverage = ObjectMap<ObjectMap<Definition | undefined>>;

/**
 * Turns differences into an ordered {@link ReconcilePlan}: covered-child
 * suppression (5.8.4), dependent-rebuild expansion (5.8.2, 5.8.3), drop/create
 * pairing (4.4), name-collision detection (5.8.7) and two-phase ordering
 * (5.8.5). With {@code prune} on, UNEXPECTED objects produce standalone
 * DROPs (5.5); with rename hints, matching from/to pairs collapse to an
 * {@code ALTER ... RENAME} plus a drift fix when the definition moved.
 */
export class PlanBuilder {

    private readonly dialect: Dialect;
    private readonly targetNamespace: string;
    private readonly actual: SchemaSnapshot;
    private readonly desired: SchemaSnapshot;
    private readonly prune: boolean;
    private readonly renameHints: readonly RenameHint[];
    private readonly retireTargets: readonly ObjectId[];
    private readonly pruneFilter: (id: ObjectId) => boolean;
    private readonly options: RenderOptions;
    private activeHints: readonly RenameHint[] = [];
    /** Differences that the renames settle: the dialect rendered nothing for them. */
    private readonly settledByRename: Difference[] = [];
    private renamedParents: ReadonlyMap<string, string> = new Map();
    private approvedDrops: ObjectSet = new ObjectSet();
    /**
     * The actual snapshot under the ids the changes use: a renamed object and
     * what it carries along have their new ids, and children the script does
     * not mention keep their old ones.
     */
    private moved: SchemaSnapshot;
    /** The new ids of moved annotations that the script does not have. */
    private movedAnnotations: ObjectMap<ObjectId> = new ObjectMap();

    constructor(dialect: Dialect, targetNamespace: string,
                actual: SchemaSnapshot, desired: SchemaSnapshot,
                prune = false, renameHints: readonly RenameHint[] = [],
                options: RenderOptions = {},
                retireTargets: readonly ObjectId[] = [],
                pruneFilter: (id: ObjectId) => boolean = () => true) {
        this.dialect = dialect;
        this.targetNamespace = targetNamespace;
        this.actual = actual;
        this.moved = actual;
        this.desired = desired;
        this.prune = prune;
        this.renameHints = renameHints;
        this.options = options;
        this.retireTargets = retireTargets;
        this.pruneFilter = pruneFilter;
    }

    build(differences: Difference[]): Built {
        const renamed = this.activeRenames();
        // a parent rename carries its same-named children along: their
        // UNEXPECTED(old.x)/MISSING(new.x) pairs are the same object with
        // a moved parent, not a drop+create; a def change still gets a
        // DRIFTED fix on the new id. Children dropped under prune with
        // no desired counterpart render through the NEW parent name —
        // the old one is gone once the rename ran (5.5.1)
        const carried = this.carriedChildren(renamed);
        const coveredByParent = this.coverage(differences, carried.newIds);
        const covered = new ObjectSet();
        for (const m of coveredByParent.values()) {
            for (const child of m.keys()) {
                covered.add(child);
            }
        }

        // active rename hints hide the UNEXPECTED(from)/MISSING(to) pair
        // (and the unexpected-column table-shape conflict) behind one
        // RENAME change plus an optional drift fix (5.5.1)
        this.activeHints = renamed;
        for (const hint of renamed) {
            covered.add(hint.from);
            covered.add(hint.to);
        }
        for (const { type, id } of differences) {
            if (type === DifferenceType.DRIFTED && id.kind === ObjectKind.TABLE
                    && this.sameButForNames(this.desired.objects.get(id)!,
                            this.actual.objects.get(id)!, renamed)) {
                covered.add(id);
            }
        }
        // prune: an UNEXPECTED object dropped because another UNEXPECTED
        // object it depends on is dropped needs no DROP of its own —
        // the parent's drop takes it down (indexes and constraints on a
        // dropped table, owned sequences, mirrored annotations)
        const retired = this.activeRetireTargets();
        const retireSet = new ObjectSet();
        for (const id of retired) {
            retireSet.add(id);
        }
        const pruneApproved = this.pruneApproved(differences, retireSet);
        for (const moved of carried.newIds.keys()) {
            pruneApproved.delete(moved);
        }
        for (const [from, to] of carried.annotations) {
            if (pruneApproved.has(from)) {
                pruneApproved.add(to);
            }
        }
        this.approvedDrops = pruneApproved;
        const pruned = this.suppressedUnexpected(differences, pruneApproved);

        this.requireHintsForAutomaticNames(carried.newIds);
        for (const id of carried.suppressed) {
            covered.add(id);
        }
        this.renamedParents = carried.parentNames;
        this.moved = this.relabelled(carried.newIds);
        this.movedAnnotations = carried.annotations;

        const changes: PlannedChange[] = [];
        for (const target of retired) {
            if (!covered.has(target) && !pruned.has(target)) {
                const have = this.actual.objects.get(target)!;
                changes.push(...this.renderRetired(new Difference(target,
                        DifferenceType.UNEXPECTED, undefined, have.definition)));
            }
        }
        for (const d of differences) {
            if (covered.has(d.id) || pruned.has(d.id)) {
                continue;
            }
            if (d.type === DifferenceType.MISSING || d.type === DifferenceType.DRIFTED) {
                changes.push(...this.render(d));
            } else if (d.type === DifferenceType.UNEXPECTED
                    && pruneApproved.has(d.id) && !retireSet.has(d.id)) {
                const drops = this.render(d);
                if (drops.length === 0) {
                    pruned.add(d.id); // nothing to do: another drop removes it
                }
                changes.push(...drops);
            }
        }
        for (let i = changes.length - 1; i >= 0; i--) {
            if (covered.has(changes[i]!.target)) {
                changes.splice(i, 1);
            }
        }
        // these may target a renamed table, which is covered
        changes.push(...this.tableShapeConflicts(differences, covered, pruneApproved));
        // these target carried children, whose own differences are covered
        for (const drift of carried.drift) {
            changes.push(...this.render(drift));
        }
        // rename changes arrive after the covered-children splice: they
        // legitimately target {@code to}, which {@code covered} holds to
        // suppress the MISSING difference — splicing them away with it
        // would silently drop the rename
        const renameChanges: PlannedChange[] = [];
        for (const hint of renamed) {
            const rendered = this.renderRename(hint);
            // the ALTER ... RENAME must precede everything else that
            // touches {@code to} — a drift recreate's DROP targets the
            // new name, which only exists after the rename ran
            renameChanges.push(...rendered.early);
            changes.push(...rendered.late);
        }

        for (const { id } of this.settledByRename) {
            covered.add(id);
        }
        for (const d of differences) {
            if (d.type === DifferenceType.UNEXPECTED && !covered.has(d.id) && this.isRenamedAway(d)) {
                covered.add(d.id);
                pruned.add(d.id);
            }
        }

        const settled = this.applyCompoundCoverage(changes, coveredByParent);
        this.addDependentRebuilds(changes, coveredByParent, pruned, settled);
        this.validatePairs(changes);
        this.checkNameCollisions(changes);
        const codes = new ApprovalCodes(this.dialect, this.moved, this.desired, coveredByParent,
                new Map(renamed.filter(({ from }) => from.parent === undefined)
                        .map(({ from, to }) => [to.name, from.name]))).of(changes);
        const ordered = this.orderChanges(changes, renameChanges, codes);

        if (this.settledByRename.length > 0) {
            const verified = coveredByParent.get(renamed[0]!.to) ?? new ObjectMap();
            for (const { id } of this.settledByRename) {
                verified.set(id, this.desired.objects.get(id)!.definition);
            }
            coveredByParent.set(renamed[0]!.to, verified);
        }
        const visible = differences.filter(d => !covered.has(d.id));
        const plan = new ReconcilePlan(this.targetNamespace, this.dialect.id(),
                this.actual.fingerprint, this.desired.fingerprint, visible, ordered);
        return { plan, coveredByParent, renames: renamed };
    }

    /**
     * Whether two definitions differ in nothing but the names that the renames
     * change. The database keeps those up to date, except in the text of a
     * comment or a routine.
     */
    private sameButForNames(want: SchemaObject, have: SchemaObject,
                            renamed: readonly RenameHint[]): boolean {
        return want.definition.equals(have.definition)
                || !ANNOTATIONS.has(have.id.kind) && have.id.kind !== ObjectKind.ROUTINE
                && this.renamedText(this.withoutOwnName(want), renamed, "to")
                        === this.renamedText(this.withoutOwnName(have), renamed, "from");
    }

    /** A canonical definition; an index's one (A.5) contains the name of the index. */
    private withoutOwnName({ id, definition: { canonical } }: SchemaObject): string {
        if (id.kind === ObjectKind.INDEX) {
            for (const create of ["CREATE INDEX ", "CREATE UNIQUE INDEX "]) {
                for (const name of [this.dialect.quoteIdentifier(id.name), id.name]) {
                    if (canonical.startsWith(create + name + " ON ")) {
                        return create + canonical.slice((create + name).length);
                    }
                }
            }
        }
        return canonical;
    }

    /**
     * A text of a snapshot in which the renamed tables and other relations
     * have their new names; {@code side} is the name the text has now.
     */
    private renamedText(text: string, renamed: readonly RenameHint[], side: "from" | "to"): string {
        for (const hint of renamed) {
            const now = hint[side].name;
            if (hint.from.parent !== undefined) {
                // a table's definition (A.5) names its replica identity index
                text = text.replace(";replindex=" + now + ";",
                        () => ";replindex=" + hint.to.name + ";");
                continue;
            }
            const next = TOKEN + "." + this.dialect.quoteIdentifier(hint.to.name);
            text = text.replaceAll(TOKEN + "." + this.dialect.quoteIdentifier(now), () => next)
                    .replace(new RegExp(escaped(TOKEN + "." + now) + "([^A-Za-z0-9_$]|$)", "g"),
                            (_, after: string) => next + after);
        }
        return text;
    }

    /**
     * The actual snapshot with the moved objects under their new ids, also
     * where others depend on them, and with their annotations moved along.
     */
    private relabelled(newIds: ObjectMap<ObjectId>): SchemaSnapshot {
        if (newIds.size === 0) {
            return this.actual;
        }
        const idOf = (id: ObjectId) => newIds.get(id) ?? id;
        const entries: [ObjectId, SchemaObject][] = [];
        for (const o of this.actual.objects.values()) {
            let id = idOf(o.id);
            let attributes = o.attributes;
            const moved = movedAnnotation(o, newIds);
            if (moved !== undefined) {
                const { from, to } = moved;
                id = moved.id;
                // the text names a column after its table, which can have the same name
                const oldName = new RegExp((from.kind === ObjectKind.COLUMN
                        ? "(?<!" + escaped(TOKEN + ".") + ")" : "")
                        + escaped(this.dialect.quoteIdentifier(from.name)));
                attributes = new Map([...o.attributes].map(([key, text]) => {
                    const own = from.parent === undefined ? text
                            : text.replace(oldName, () => this.dialect.quoteIdentifier(to.name));
                    return [key, this.renamedText(own, this.activeHints, "from")];
                }));
            }
            entries.push([id, new SchemaObject(id, o.definition, [...o.dependsOn].map(idOf), attributes)]);
        }
        return SchemaSnapshot.of(entries);
    }

    /**
     * A rename leaves the names the database derived from the old one: a
     * primary key a_pkey, a sequence a_id_seq. Creating the desired one beside
     * it fails, or starts its ids again at 1, so the script has to say that it
     * is the same object. That goes for every sequence a column takes its
     * default from, owned or not, unless the old one is retired.
     */
    private requireHintsForAutomaticNames(newIds: ObjectMap<ObjectId>): void {
        const { actual, desired } = this;
        const taken = new ObjectSet(newIds.values());
        const retired = new ObjectSet(this.retireTargets);
        const childrenOf = (id: ObjectId, snapshot: SchemaSnapshot): ObjectId[] =>
                ANNOTATIONS.has(id.kind) ? []
                        : id.parent === undefined
                        ? [...snapshot.objects.keys()].filter(child =>
                                child.kind === ObjectKind.PRIMARY_KEY && child.parent === id.name)
                        : id.kind !== ObjectKind.COLUMN ? []
                        : [...this.dialect.coveredChildren?.(new Difference(id, DifferenceType.MISSING,
                                snapshot.objects.get(id)!.definition, undefined), snapshot) ?? [],
                            ...[...snapshot.objects.get(id)!.dependsOn].filter(on => on.kind === ObjectKind.SEQUENCE)]
                                .filter(child => !child.equals(id));
        for (const [from, to] of [...newIds].sort((a, b) => ObjectIds.ORDER(a[0], b[0]))) {
            const kept = childrenOf(from, actual).filter(id => !desired.objects.has(id) && !newIds.has(id)
                    && !(id.kind === ObjectKind.PRIMARY_KEY && this.approvedDrops.has(id))
                    && !retired.has(id))
                    .sort(ObjectIds.ORDER);
            const wanted = childrenOf(to, desired).filter(id => !actual.objects.has(id) && !taken.has(id))
                    .sort(ObjectIds.ORDER);
            for (const old of kept) {
                const next = wanted.find(id => id.kind === old.kind);
                if (next === undefined || !this.canRename(old, next)) {
                    continue;
                }
                const path = (next.parent === undefined ? "" : next.parent + ".") + next.name;
                throw new PlanningException("namespace '" + this.targetNamespace + "': renaming " + from
                        + " leaves " + old + " under its old name, but the desired state has " + path
                        + "; add \"-- @reconciler rename " + old + " -> " + path + "\"");
            }
        }
    }

    private canRename(from: ObjectId, to: ObjectId): boolean {
        try {
            return (this.dialect.renderRename?.(from, to, this.actual, this.desired,
                    this.targetNamespace) ?? []).length > 0;
        } catch (e) {
            if (e instanceof PlanningException) {
                return false;
            }
            throw e;
        }
    }

    /**
     * The hints that are active in this diff: {@code from} exists in the
     * actual snapshot, {@code to} does not, {@code to} is desired and
     * {@code from} is not. Both sides present in actual is a conflict a
     * rename cannot resolve.
     */
    private activeRenames(): RenameHint[] {
        const active: RenameHint[] = [];
        for (const hint of this.renameHints) {
            if (this.actual.objects.has(hint.from) && this.actual.objects.has(hint.to)) {
                throw new PlanningException("namespace '" + this.targetNamespace
                        + "': rename " + hint.from + " -> " + hint.to
                        + " is ambiguous, both objects exist");
            }
            if (isActive(hint, this.actual, this.desired)) {
                active.push(hint);
            }
        }
        active.push(...this.impliedRenames(active));
        // a child is renamed through its parent's new name, so parents go first
        active.sort((a, b) => Number(a.from.parent !== undefined) - Number(b.from.parent !== undefined)
                || ObjectIds.ORDER(a.from, b.from));
        return active;
    }

    /**
     * Renames of what the database named after a renamed table or column, when
     * the desired state has it under the name that follows, and the renames
     * leave no other difference.
     */
    private impliedRenames(active: readonly RenameHint[]): RenameHint[] {
        if (active.length === 0) {
            return [];
        }
        const { actual, desired } = this;
        const mentioned = new ObjectSet([...this.retireTargets,
            ...this.renameHints.flatMap(hint => [hint.from, hint.to])]);
        const implied: RenameHint[] = [];
        for (const { id, dependsOn } of actual.objects.values()) {
            const table = id.parent ?? [...dependsOn].filter(on => PRUNE_CONTAINERS.has(on.kind))
                    .sort(ObjectIds.ORDER)[0]?.name;
            if (!NAMED_AFTER_COLUMNS.has(id.kind) || table === undefined || desired.objects.has(id)
                    || mentioned.has(id)) {
                continue;
            }
            const newTable = active.find(({ from }) =>
                    PRUNE_CONTAINERS.has(from.kind) && from.name === table)?.to.name ?? table;
            const parent = id.parent === undefined ? undefined : newTable;
            // `t_user_id_idx` can be about the columns user and id, or about user_id
            const to = [false, true].map(others => new ObjectId(id.kind, automaticName(id.name, table, newTable,
                    this.columnNames(table, active, others)), parent))
                    .find(({ name }) => name !== id.name && desired.objects.has(new ObjectId(id.kind, name, parent)));
            if (to !== undefined && !actual.objects.has(to)
                    && !actual.objects.has(new ObjectId(id.kind, to.name, id.parent))
                    && !mentioned.has(to) && this.canRename(id, to)) {
                implied.push(new RenameHint(id, to));
            }
        }
        const renames = [...active, ...implied];
        return implied.filter(({ from, to }) => {
            if (implied.some(other => other.to.equals(to) && !other.from.equals(from))) {
                return false;
            }
            const want = desired.objects.get(to)!;
            const have = actual.objects.get(from)!;
            return this.sameButForNames(want, have, renames) || this.rendersNothing(new Difference(to,
                    DifferenceType.DRIFTED, want.definition, have.definition), renames);
        });
    }

    /**
     * The new column names that can be part of a name on `table`, and with
     * `others` also those that stay. The columns of a materialized view follow
     * those of any table.
     */
    private columnNames(table: string, active: readonly RenameHint[], others: boolean): Map<string, string> {
        const names = new Map<string, string>();
        const isView = this.actual.objects.has(new ObjectId(ObjectKind.MATERIALIZED_VIEW, table));
        for (let at: string | undefined = table; at !== undefined;
                at = [...this.actual.objects.keys()].find(id =>
                        id.kind === ObjectKind.PARTITION && id.name === at)?.parent) {
            for (const { kind, name, parent } of others ? this.actual.objects.keys() : []) {
                if (kind === ObjectKind.COLUMN && parent === at && !names.has(name)) {
                    names.set(name, name);
                }
            }
            for (const { from, to } of active) {
                if (from.kind === ObjectKind.COLUMN && (isView || from.parent === at)) {
                    names.set(from.name, to.name);
                }
            }
        }
        return names;
    }

    private rendersNothing(difference: Difference, renames: readonly RenameHint[]): boolean {
        try {
            return renderWith(this.dialect, this.targetNamespace, difference, this.desired,
                    this.desired, this.actual, { ...this.options, renames }).length === 0;
        } catch (e) {
            if (e instanceof PlanningException) {
                return false;
            }
            throw e;
        }
    }

    /**
     * One rename change, then a drift fix on {@code to} when the
     * definition moved. {@code early} runs before all drops (the rename
     * makes {@code to} exist); {@code late} joins the normal phases.
     */
    private renderRename(hint: RenameHint)
            : { early: PlannedChange[]; late: PlannedChange[] } {
        if (this.dialect.renderRename === undefined) {
            throw new PlanningException("namespace '" + this.targetNamespace
                    + "': dialect '" + this.dialect.id() + "' does not support renames");
        }
        let early: PlannedChange[];
        try {
            early = this.dialect.renderRename(hint.from, hint.to,
                    this.actual, this.desired, this.targetNamespace);
        } catch (e) {
            if (e instanceof PlanningException) {
                throw e;
            }
            throw new PlanningException("namespace '" + this.targetNamespace
                    + "': dialect failed to render rename " + hint.from
                    + " -> " + hint.to, e);
        }
        if (early == null || early.length === 0) {
            throw new PlanningException("namespace '" + this.targetNamespace
                    + "': dialect rendered no changes for rename " + hint.from
                    + " -> " + hint.to);
        }
        const late: PlannedChange[] = [];
        const want = this.desired.objects.get(hint.to)!;
        const have = this.actual.objects.get(hint.from)!;
        if (!this.sameButForNames(want, have, this.activeHints)) {
            const drift = new Difference(hint.to, DifferenceType.DRIFTED,
                    want.definition, have.definition);
            late.push(...this.render(drift));
        }
        if (late.length === 0 && !want.definition.equals(have.definition)) {
            // the rename also changes the name inside the definition
            early = early.map(c => new PlannedChange(c.order, c.target, c.action, c.safety,
                    c.statements, want.definition, c.reason, c.nonTransactional, c.hazard));
        }
        return { early, late };
    }

    /**
     * Children of renamed parents: {@code suppressed} holds both sides of
     * each UNEXPECTED(old.x)/MISSING(new.x) pair that the rename carries,
     * {@code drift} the synthetic DRIFTED differences for carried
     * children whose definition also changed, {@code parentNames} the
     * old-to-new parent name map for prune renders, {@code newIds}
     * the new id of everything the renames move, and {@code annotations}
     * that of moved annotations without a desired counterpart.
     */
    private carriedChildren(renamed: readonly RenameHint[])
            : { suppressed: ObjectSet; drift: Difference[]; parentNames: Map<string, string>;
                newIds: ObjectMap<ObjectId>; annotations: ObjectMap<ObjectId> } {
        const suppressed = new ObjectSet();
        const drift: Difference[] = [];
        const parentNames = new Map<string, string>();
        const newIds = new ObjectMap<ObjectId>();
        const annotations = new ObjectMap<ObjectId>();
        const carry = (have: SchemaObject, wantId: ObjectId): boolean => {
            const want = this.desired.objects.get(wantId);
            if (want === undefined) {
                return false;
            }
            suppressed.add(have.id);
            suppressed.add(wantId);
            newIds.set(have.id, wantId);
            if (!this.sameButForNames(want, have, renamed)) {
                drift.push(new Difference(wantId, DifferenceType.DRIFTED,
                        want.definition, have.definition));
            }
            return true;
        };
        for (const hint of renamed) {
            newIds.set(hint.from, hint.to);
            if (hint.from.parent !== undefined) {
                if (hint.from.kind === ObjectKind.COLUMN) {
                    for (const partition of this.partitionsOf(hint.from.parent)) {
                        const have = this.actual.objects.get(
                                new ObjectId(ObjectKind.COLUMN, hint.from.name, partition));
                        if (have !== undefined) {
                            carry(have, new ObjectId(ObjectKind.COLUMN, hint.to.name, partition));
                        }
                    }
                }
                continue;
            }
            parentNames.set(hint.from.name, hint.to.name);
            for (const have of this.actual.objects.values()) {
                if (have.id.parent === hint.from.name) {
                    carry(have, new ObjectId(have.id.kind, have.id.name, hint.to.name));
                }
            }
        }
        for (const have of this.actual.objects.values()) {
            const moved = movedAnnotation(have, newIds);
            if (moved !== undefined && !carry(have, moved.id)) {
                annotations.set(have.id, moved.id);
            }
        }
        drift.sort((a, b) => ObjectIds.ORDER(a.id, b.id));
        return { suppressed, drift, parentNames, newIds, annotations };
    }

    /** The partitions of a table at every level: a column rename reaches them too. */
    private partitionsOf(table: string): string[] {
        return [...this.actual.objects.keys()]
                .filter(id => id.kind === ObjectKind.PARTITION && id.parent === table)
                .flatMap(id => [id.name, ...this.partitionsOf(id.name)]);
    }

    /**
     * Whether an unexpected object is the old side of a missing one that the
     * renames settle: a dialect can derive a name from those of the columns.
     */
    private isRenamedAway(difference: Difference): boolean {
        const { kind, parent } = difference.id;
        if (parent === undefined || !this.settledByRename.some(({ type, id }) =>
                type === DifferenceType.MISSING && id.kind === kind
                        && id.parent === (this.renamedParents.get(parent) ?? parent))) {
            return false;
        }
        try {
            return this.render(difference).length === 0;
        } catch (e) {
            if (e instanceof PlanningException) {
                return false; // it has no drop, so it is not gone either
            }
            throw e;
        }
    }

    /**
     * UNEXPECTED objects implicitly removed by another UNEXPECTED object's
     * DROP — no CASCADE is ever rendered, so ordinary dependents need their
     * own standalone DROP (5.5). Only containment, serial ownership and
     * mirrored annotations are implicit removals.
     */
    private suppressedUnexpected(differences: Difference[], approved: ObjectSet): ObjectSet {
        const unexpected = new ObjectSet();
        for (const d of differences) {
            if (d.type === DifferenceType.UNEXPECTED && d.id.kind !== ObjectKind.OTHER) {
                unexpected.add(d.id);
            }
        }
        const suppressed = new ObjectSet();
        if (unexpected.isEmpty || approved.isEmpty) {
            return suppressed;
        }
        const prereqs = Dependencies.prerequisitesOf(this.dialect, this.actual);
        for (const id of unexpected) {
            const deps = prereqs.get(id) ?? new ObjectSet();
            // an object that ties its table to another dropped one goes first:
            // a foreign key, or a policy calling a routine over the table
            const tie = PRUNE_CONTAINED.has(id.kind) && !ANNOTATIONS.has(id.kind)
                    && [...deps].some(dep => approved.has(dep) && dep.name !== id.parent
                            && dep.parent !== id.parent
                            && (id.kind === ObjectKind.FOREIGN_KEY
                                    || [...Dependencies.reachable(dep, prereqs)].some(p =>
                                            PRUNE_CONTAINERS.has(p.kind) && p.name === id.parent)));
            if (!tie && containedInUnexpectedParent(id, deps, approved)
                    || serialOwnedByUnexpectedTable(id, deps, approved)
                    || mirroredOnUnexpected(id, deps, approved)) {
                suppressed.add(id);
            }
        }
        return suppressed;
    }

    /** Retire targets present in actual, after contradiction validation. */
    private activeRetireTargets(): ObjectId[] {
        const active: ObjectId[] = [];
        const seen = new ObjectSet();
        for (const target of this.retireTargets) {
            if (this.desired.objects.has(target)) {
                throw new PlanningException("namespace '" + this.targetNamespace
                        + "': retire target " + target + " is present in the desired state");
            }
            for (const hint of this.renameHints) {
                if (target.equals(hint.from) || target.equals(hint.to)) {
                    throw new PlanningException("namespace '" + this.targetNamespace
                            + "': " + target + " is both a retire target and a rename endpoint");
                }
            }
            if (this.actual.objects.has(target) && !seen.has(target)) {
                seen.add(target);
                active.push(target);
            }
        }
        active.sort(ObjectIds.ORDER);
        return active;
    }

    /** The UNEXPECTED objects approved for a standalone drop. */
    private pruneApproved(differences: Difference[], retired: ObjectSet): ObjectSet {
        const unexpected = new ObjectSet();
        for (const d of differences) {
            if (d.type === DifferenceType.UNEXPECTED && d.id.kind !== ObjectKind.OTHER) {
                unexpected.add(d.id);
            }
        }
        const approved = new ObjectSet();
        for (const id of retired) {
            approved.add(id);
        }
        if (!this.prune) {
            return approved;
        }
        const protectedObjects = this.protectedUnexpected(unexpected);
        const prereqs = Dependencies.prerequisitesOf(this.dialect, this.actual);
        for (const id of unexpected) {
            // what an unsupported object contains stays with it: it has no drop
            const inUnsupported = [...prereqs.get(id) ?? []].some(dep =>
                    dep.kind === ObjectKind.OTHER && !this.desired.objects.has(dep));
            if (this.pruneFilter(id) && !protectedObjects.has(id) && !inUnsupported) {
                approved.add(id);
            }
        }
        return approved;
    }

    /** Objects protected because an unexpected container failed pruneFilter. */
    private protectedUnexpected(unexpected: ObjectSet): ObjectSet {
        const prereqs = Dependencies.prerequisitesOf(this.dialect, this.actual);
        const protectedObjects = new ObjectSet();
        for (const id of unexpected) {
            if (PRUNE_CONTAINERS.has(id.kind) && !this.pruneFilter(id)) {
                protectedObjects.add(id);
            }
        }
        const containment = new Set(PRUNE_CONTAINED);
        containment.add(ObjectKind.PARTITION);
        let changed = true;
        while (changed) {
            changed = false;
            for (const id of unexpected) {
                if (protectedObjects.has(id)) {
                    continue;
                }
                const deps = prereqs.get(id) ?? new ObjectSet();
                const contained = id.parent !== undefined && containment.has(id.kind)
                        && [...deps].some(dep => protectedObjects.has(dep)
                                && dep.name === id.parent);
                const serial = id.kind === ObjectKind.SEQUENCE
                        && [...deps].some(dep => protectedObjects.has(dep));
                const mirrored = PRUNE_MIRRORED.has(id.kind)
                        && [...deps].some(dep => protectedObjects.has(dep));
                if (contained || serial || mirrored) {
                    protectedObjects.add(id);
                    changed = true;
                }
            }
        }
        return protectedObjects;
    }

    /** Renders a targeted retirement with a clear reason. */
    private renderRetired(difference: Difference): PlannedChange[] {
        return this.render(difference).map(c => new PlannedChange(0, c.target,
                c.action, c.safety, c.statements, c.expected,
                "retired " + difference.id, c.nonTransactional, c.hazard));
    }

    /** `desired` is the actual snapshot when an object the script omits is restored. */
    /** {@code mayBeEmpty}: the object is restored, and there may be nothing left to restore it on. */
    private render(difference: Difference, desired = this.desired, mayBeEmpty = false): PlannedChange[] {
        const withApproved: RenderOptions = { ...this.options,
            ...(this.approvedDrops.isEmpty ? {} : { approvedDrops: [...this.approvedDrops] }),
            ...(this.activeHints.length === 0 ? {} : { renames: this.activeHints }) };
        const staged = withApproved.stagedConstraints === true
                && !this.tableExists(difference.id.parent)
                ? { ...withApproved, stagedConstraints: false } : withApproved;
        const options = difference.type === DifferenceType.UNEXPECTED
                && this.renamedParents.size > 0
                ? { ...staged, renamedParents: this.renamedParents }
                : staged;
        const movedTo = this.movedAnnotations.get(difference.id);
        if (difference.type === DifferenceType.UNEXPECTED && movedTo !== undefined) {
            return renderWith(this.dialect, this.targetNamespace, new Difference(movedTo,
                    difference.type, undefined, difference.actual), this.moved, desired,
                    this.moved, options);
        }
        const changes = renderWith(this.dialect, this.targetNamespace, difference,
                difference.type === DifferenceType.UNEXPECTED ? this.actual : desired,
                desired, this.actual, options, mayBeEmpty);
        if (changes.length === 0 && !mayBeEmpty && difference.type !== DifferenceType.UNEXPECTED) {
            this.settledByRename.push(difference);
        }
        return changes;
    }

    /** Whether a table of that name is there before the run, under it or its old name. */
    private tableExists(name: string | undefined): boolean {
        const names = new Set([name]);
        for (const [from, to] of this.renamedParents) {
            if (to === name) {
                names.add(from);
            }
        }
        return [...this.actual.objects.keys()].some(id => names.has(id.name)
                && (id.kind === ObjectKind.TABLE || id.kind === ObjectKind.PARTITION
                        || id.kind === ObjectKind.FOREIGN_TABLE));
    }

    /** 5.8.4: for each MISSING difference, ask the dialect which children its create covers. */
    private coverage(differences: Difference[], newIds: ObjectMap<ObjectId>): Coverage {
        const { dialect, targetNamespace, desired } = this;
        const covered = new ObjectMap<ObjectMap<Definition | undefined>>();
        const moved = new ObjectSet(newIds.values());
        for (const d of differences) {
            // a renamed object is not created, so nothing comes with it
            if (d.type !== DifferenceType.MISSING || moved.has(d.id)) {
                continue;
            }
            const children = dialect.coveredChildren?.(d, desired) ?? [];
            for (const child of children) {
                if (child.equals(d.id)) {
                    continue;
                }
                const object = desired.objects.get(child);
                if (object === undefined) {
                    throw new PlanningException("namespace '" + targetNamespace
                            + "': dialect claims " + d.id + " covers " + child
                            + ", which is not in the desired snapshot");
                }
                let m = covered.get(d.id);
                if (m === undefined) {
                    m = new ObjectMap();
                    covered.set(d.id, m);
                }
                m.set(child, object.definition);
            }
        }
        return covered;
    }

    /** 5.5: an unexpected COLUMN on an expected table is a table-shape conflict. */
    private tableShapeConflicts(differences: Difference[],
                                covered: ObjectSet,
                                pruneApproved: ObjectSet): PlannedChange[] {
        const out: PlannedChange[] = [];
        for (const d of differences) {
            if (d.type !== DifferenceType.UNEXPECTED
                    || d.id.kind !== ObjectKind.COLUMN
                    || covered.has(d.id)
                    || pruneApproved.has(d.id)
                    || d.id.parent === undefined) {
                continue;
            }
            const table = new ObjectId(ObjectKind.TABLE,
                    this.renamedParents.get(d.id.parent) ?? d.id.parent);
            if (this.desired.objects.has(table)) {
                out.push(new PlannedChange(0, table,
                        ChangeAction.ALTER, ChangeSafety.DESTRUCTIVE, [],
                        undefined, "unexpected column " + d.id.name));
            }
        }
        return out;
    }

    /**
     * A dialect compound change can recreate dependent objects inside one
     * atomic unit (SQLite's replacement-table rebuild is the motivating
     * case). Those objects must not also execute independent DROP/CREATE
     * halves; their definitions verify through the compound parent instead.
     */
    private applyCompoundCoverage(changes: PlannedChange[],
                                  coveredByParent: Coverage): ObjectSet {
        if (this.dialect.coveredByCompoundChange === undefined) {
            return new ObjectSet();
        }
        const coveredTargets = new ObjectSet();
        const representatives = new Set<PlannedChange>();
        const firstByCoverage = new Map<string, PlannedChange>();
        const coverage = new Map<PlannedChange, ObjectId[]>();
        const compound = compoundCoverage(this.dialect, this.desired, this.actual,
                this.activeHints);
        // a drop stands for the compound change only when nothing else does
        const byRole = [...changes.filter(c => c.action !== ChangeAction.DROP),
                ...changes.filter(c => c.action === ChangeAction.DROP)];
        for (const change of byRole) {
            const children = compound(change);
            if (children.length === 0) {
                continue;
            }
            coverage.set(change, children);
            const key = children.map(id => id.toKey()).sort().join("\u0000");
            if (!firstByCoverage.has(key)) {
                firstByCoverage.set(key, change);
                representatives.add(change);
            }
            for (const child of children) {
                coveredTargets.add(child);
            }
        }
        if (coveredTargets.isEmpty) {
            return coveredTargets;
        }
        for (let i = changes.length - 1; i >= 0; i--) {
            const change = changes[i]!;
            if (coveredTargets.has(change.target) && !representatives.has(change)) {
                changes.splice(i, 1);
            }
        }
        for (const change of changes) {
            const children = coverage.get(change);
            if (children === undefined || !representatives.has(change)) {
                continue;
            }
            for (const child of children) {
                const object = this.desired.objects.get(child);
                if (object === undefined && !this.actual.objects.has(child)) {
                    throw new PlanningException("namespace '" + this.targetNamespace
                            + "': dialect claims compound change " + change.target
                            + " covers " + child + ", which is in neither snapshot");
                }
                let m = coveredByParent.get(change.target);
                if (m === undefined) {
                    m = new ObjectMap();
                    coveredByParent.set(change.target, m);
                }
                m.set(child, object?.definition);
            }
        }
        return coveredTargets;
    }

    /**
     * 5.8.2 and 5.8.3: every dependent of a dropped or recreated object is
     * recreated via a synthetic DRIFTED render; dependents outside the desired
     * and actual snapshots, or UNEXPECTED ones, fail planning.
     */
    private addDependentRebuilds(changes: PlannedChange[],
                                 coveredByParent: Coverage,
                                 pruned: ObjectSet, settled: ObjectSet): void {
        const actualDeps = Dependencies.prerequisitesOf(this.dialect, this.moved);
        const dependents = Dependencies.reverse(actualDeps);
        this.rebuildAroundAlterations(changes, dependents);

        const targets = new ObjectSet(changes.map(c => c.target));
        const extra: PlannedChange[] = [];
        for (const change of [...changes]) {
            if (change.action !== ChangeAction.DROP
                    || this.dialect.keepsObject?.(change) === true) {
                continue;
            }
            const dropped = change.target;
            // a DROP that is half of a recreate: the object's CREATE
            // fragment re-materializes its covered children, so those
            // dependents need no rebuild of their own — they verify through
            // the parent's covered-children expectations
            if (this.desired.objects.has(dropped)) {
                coverRecreatedChildren(this.dialect, dropped, this.desired, coveredByParent);
                const covered = coveredByParent.get(dropped);
                if (covered !== undefined) {
                    for (const child of covered.keys()) {
                        targets.add(child);
                    }
                }
            }
            // what replaces a standalone drop's last reference in a table is an
            // alteration in place, which the drop waits for (5.8.5)
            const altered = (id: ObjectId) => !this.desired.objects.has(dropped)
                    && ROW_HOLDERS.has(id.kind) && this.desired.objects.has(id);
            for (const dependent of [...Dependencies.reachable(dropped, dependents, altered)]
                    .sort(ObjectIds.ORDER)) {
                if (dependent.equals(dropped) || ANNOTATIONS.has(dependent.kind)
                        || settled.has(dependent)) {
                    continue;
                }
                const have = this.moved.objects.get(dependent);
                if (have === undefined) {
                    continue;
                }
                const want = this.desired.objects.get(dependent);
                if (targets.has(dependent)) {
                    this.recreateInstead(changes, dropped, dependent, want);
                    continue;
                }
                if (want === undefined) {
                    // an out-of-namespace dependent can never be pruned —
                    // dropping the prerequisite would break it silently
                    if (have.attributes.get(Dialect.EXTERNAL_DEPENDENT_ATTRIBUTE) === "true") {
                        throw new PlanningException("namespace '" + this.targetNamespace + "': "
                                + dependent + " depends on " + dropped
                                + " but is not part of the desired state");
                    }
                    if (targets.has(dependent) || pruned.has(dependent)) {
                        // under prune this in-namespace dependent is itself
                        // being dropped (or implicitly removed); no rebuild
                        continue;
                    }
                    throw new PlanningException("namespace '" + this.targetNamespace + "': "
                            + dependent + " depends on " + dropped
                            + " but is not part of the desired state");
                }
                targets.add(dependent);
                for (const c of this.renderDependent(dependent, want, dropped)) {
                    extra.push(c);
                    targets.add(c.target);
                }
            }
        }
        changes.push(...extra);
        this.restoreAnnotations(changes, actualDeps, pruned);
    }

    /** 5.8.2: objects in the way of an alteration in place are recreated around it. */
    private rebuildAroundAlterations(changes: PlannedChange[],
                                     dependents: ObjectMap<ObjectSet>): void {
        for (const change of [...changes]) {
            if (change.action === ChangeAction.DROP) {
                continue;
            }
            for (const dependent of dependents.get(change.target) ?? []) {
                if (this.dialect.mustRebuildAround?.(change, dependent) !== true
                        || changes.some(c => c.action === ChangeAction.DROP
                                && c.target.equals(dependent))) {
                    continue;
                }
                const want = this.desired.objects.get(dependent);
                if (want === undefined) {
                    throw new PlanningException("namespace '" + this.targetNamespace + "': "
                            + dependent + " depends on " + change.target
                            + " but is not part of the desired state");
                }
                removeChanges(changes, dependent);
                changes.push(...this.renderDependent(dependent, want, change.target));
            }
        }
    }

    /** The changes that rebuild an object for a prerequisite: rendered as drift to itself. */
    private renderDependent(dependent: ObjectId, want: SchemaObject,
                            prerequisite: ObjectId): PlannedChange[] {
        return this.render(new Difference(dependent, DifferenceType.DRIFTED,
                want.definition, want.definition)).map(c => new PlannedChange(0, c.target,
                c.action, c.safety, c.statements, c.expected, "dependency of " + prerequisite,
                c.nonTransactional, c.hazard));
    }

    /**
     * 5.8.2: a dependent altered in place still uses the prerequisite when that
     * is dropped. It is recreated instead where the dialect can; an object that
     * holds rows, or that has no recreate, keeps its alteration.
     */
    private recreateInstead(changes: PlannedChange[], dropped: ObjectId,
                            dependent: ObjectId, want: SchemaObject | undefined): void {
        if (want === undefined || !this.desired.objects.has(dropped)
                || ROW_HOLDERS.has(dependent.kind)
                || !changes.some(c => c.target.equals(dependent))
                || changes.some(c => c.target.equals(dependent)
                        && c.action === ChangeAction.DROP)) {
            return;
        }
        const recreate = this.renderDependent(dependent, want, dropped);
        if (recreate.some(c => c.action === ChangeAction.DROP)) {
            removeChanges(changes, dependent);
            changes.push(...recreate);
        }
    }

    /**
     * 5.8.2: a recreated object comes back without its annotations, so each is
     * issued in full — with its desired content, or as it was when the script
     * does not mention it. Its own difference, if any, assumed that the object
     * stays and is replaced. A column that the recreated object no longer has
     * takes its annotations with it.
     */
    private restoreAnnotations(changes: PlannedChange[], actualDeps: ObjectMap<ObjectSet>,
                               pruned: ObjectSet): void {
        const recreated = new ObjectSet(changes
                .filter(c => c.action === ChangeAction.DROP && this.desired.objects.has(c.target)
                        && this.dialect.keepsObject?.(c) !== true)
                .map(c => c.target));
        if (recreated.isEmpty) {
            return;
        }
        // what the script leaves out, on the objects as the script has them
        const restored = SchemaSnapshot.of([
            ...[...this.moved.objects.values()].filter(o => ANNOTATIONS.has(o.id.kind)),
            ...this.desired.objects.values()].map(o => [o.id, o] as [ObjectId, SchemaObject]));
        for (const have of this.moved.objects.values()) {
            if (!ANNOTATIONS.has(have.id.kind) || pruned.has(have.id)
                    || this.approvedDrops.has(have.id)) {
                continue;
            }
            const owner = [...(actualDeps.get(have.id) ?? [])]
                    .flatMap(dep => [dep, ...(dep.kind === ObjectKind.COLUMN
                            ? actualDeps.get(dep) ?? [] : [])])
                    .find(dep => recreated.has(dep));
            if (owner === undefined) {
                continue;
            }
            removeChanges(changes, have.id);
            const want = this.desired.objects.get(have.id);
            const missing = new Difference(have.id, DifferenceType.MISSING,
                    (want ?? have).definition, undefined);
            const reason = want === undefined
                    ? "preserved on recreated " + owner : "dependency of " + owner;
            for (const c of want === undefined ? this.render(missing, restored, true) : this.render(missing)) {
                changes.push(new PlannedChange(0, c.target, c.action, c.safety,
                        c.statements, c.expected, reason, c.nonTransactional, c.hazard));
            }
        }
    }

    /**
     * 4.4: a DROP is only ever half of a recreate, paired with a CREATE —
     * except a standalone DROP of an object the desired state does not
     * contain (a pruning drop of an UNEXPECTED object, 5.5).
     */
    private validatePairs(changes: PlannedChange[]): void {
        const byTarget = new ObjectMap<PlannedChange[]>();
        for (const c of changes) {
            let list = byTarget.get(c.target);
            if (list === undefined) {
                list = [];
                byTarget.set(c.target, list);
            }
            list.push(c);
        }
        for (const [target, list] of byTarget) {
            const drops = list.filter(c => c.action === ChangeAction.DROP).length;
            if (drops > 0) {
                const creates = list.filter(c => c.action === ChangeAction.CREATE).length;
                if (!this.desired.objects.has(target)) {
                    // standalone DROP of an absent-from-desired object
                    // (prune, 5.5): valid only with no CREATE on the target
                    if (creates !== 0) {
                        throw new PlanningException("namespace '" + this.targetNamespace + "': "
                                + target + " is dropped but also created "
                                + "while absent from the desired state");
                    }
                    continue;
                }
                if (drops !== creates) {
                    throw new PlanningException("namespace '" + this.targetNamespace + "': " + target
                            + " has " + drops + " DROP change(s) but " + creates
                            + " CREATE change(s); a DROP is only ever half of a recreate");
                }
                // the halves must match — other actions on the same target
                // (a rename's ALTER followed by a drift recreate) carry
                // their own reason and safety
                const pair = list.filter(c => c.action !== ChangeAction.ALTER);
                const safeties = new Set(pair.map(c => c.safety));
                const reasons = new Set(pair.map(c => c.reason));
                if (safeties.size !== 1) {
                    throw new PlanningException("namespace '" + this.targetNamespace
                            + "': the DROP and CREATE halves of " + target
                            + " have different safety classes");
                }
                if (reasons.size !== 1) {
                    throw new PlanningException("namespace '" + this.targetNamespace
                            + "': the DROP and CREATE halves of " + target
                            + " have different reasons");
                }
            }
        }
    }

    /** 5.8.7: a CREATE must not collide on a name with anything not being dropped. */
    private checkNameCollisions(changes: PlannedChange[]): void {
        const dropped = new ObjectSet(changes
                .filter(c => c.action === ChangeAction.DROP)
                .map(c => c.target));

        const actualByScope = new Map<string, ObjectId[]>();
        for (const have of this.moved.objects.values()) {
            for (const scope of this.dialect.nameScopes?.(have.id) ?? []) {
                let list = actualByScope.get(scope);
                if (list === undefined) {
                    list = [];
                    actualByScope.set(scope, list);
                }
                list.push(have.id);
            }
        }
        const createScopes = new Map<string, ObjectId>();
        for (const change of changes) {
            if (change.action !== ChangeAction.CREATE) {
                continue;
            }
            const scopes = this.dialect.nameScopes?.(change.target) ?? [];
            for (const scope of scopes) {
                if (!createScopes.has(scope)) {
                    createScopes.set(scope, change.target);
                } else {
                    const earlier = createScopes.get(scope)!;
                    if (!earlier.equals(change.target)) {
                        throw new PlanningException("namespace '" + this.targetNamespace + "': "
                                + change.target + " collides with " + earlier
                                + " in name scope '" + scope + "'");
                    }
                }
            }
            for (const scope of scopes) {
                for (const have of actualByScope.get(scope) ?? []) {
                    if (!have.equals(change.target) && !dropped.has(have)) {
                        throw new PlanningException("namespace '" + this.targetNamespace + "': "
                                + change.target + " collides with " + have
                                + " in name scope '" + scope + "'");
                    }
                }
            }
        }
    }

    /**
     * 5.8.5: all DROP changes in reverse dependency order of the actual
     * snapshot, then all CREATE and ALTER changes in dependency order of the
     * desired snapshot. {@code early} changes (rename ALTERs) run
     * first, in hint order — a drift fix on the new name cannot touch
     * it before the rename made it exist.
     */
    private orderChanges(changes: PlannedChange[], early: PlannedChange[],
                         codes: ObjectMap<string>): PlannedChange[] {
        const actualDeps = Dependencies.prerequisitesOf(this.dialect, this.moved);
        const desiredDeps = Dependencies.withPreserved(changes,
                Dependencies.prerequisitesOf(this.dialect, this.desired), actualDeps);
        const actualDependents = Dependencies.reverse(actualDeps);
        // nothing else may run while a kept object is out of service
        const kept = new ObjectSet(changes
                .filter(c => c.action === ChangeAction.DROP && this.dialect.keepsObject?.(c) === true)
                .map(c => c.target));

        const late = this.lateDrops(changes, actualDeps, actualDependents);
        const drops = changes.filter(c => c.action === ChangeAction.DROP && !late.has(c.target));
        const creates = changes.filter(c => c.action !== ChangeAction.DROP);

        // what a dropped table takes along still uses other objects until then
        const dropTargets = new ObjectSet(changes
                .filter(c => c.action === ChangeAction.DROP).map(c => c.target));
        for (const id of [...actualDeps.keys()].sort(ObjectIds.ORDER)) {
            const prereqs = actualDeps.get(id)!;
            const owner = dropTargets.has(id) || !PRUNE_CONTAINED.has(id.kind) ? undefined
                    : [...prereqs].find(p => PRUNE_CONTAINERS.has(p.kind)
                            && p.name === id.parent && dropTargets.has(p));
            for (const used of owner === undefined ? [] : [...prereqs].sort(ObjectIds.ORDER)) {
                if (!used.equals(owner!) && dropTargets.has(used)
                        && !Dependencies.reachable(owner!, actualDependents).has(used)) {
                    actualDependents.get(used)!.add(owner!);
                }
            }
        }

        const ordered: PlannedChange[] = [...early];
        ordered.push(...this.topologicalOrder(drops, actualDependents, kept, 1));
        ordered.push(...this.topologicalOrder(creates, desiredDeps, kept, -1));
        ordered.push(...this.topologicalOrder(
                changes.filter(c => late.has(c.target)), actualDependents, kept, 1));
        return ordered.map((c, i) => new PlannedChange(i + 1, c.target, c.action, c.safety,
                c.statements, c.expected, c.reason, c.nonTransactional, c.hazard,
                c.safety === ChangeSafety.DESTRUCTIVE ? codes.get(c.target) : undefined));
    }

    /**
     * 5.8.5: standalone drops of objects that a surviving object still refers
     * to until its alteration in place has run, and of what only those need.
     * A drop that frees a name for a create cannot wait.
     */
    private lateDrops(changes: PlannedChange[], prerequisites: ObjectMap<ObjectSet>,
                      dependents: ObjectMap<ObjectSet>): ObjectSet {
        const dropped = new ObjectSet(changes
                .filter(c => c.action === ChangeAction.DROP).map(c => c.target));
        const created = new Set(changes.filter(c => c.action === ChangeAction.CREATE)
                .flatMap(c => [...this.dialect.nameScopes?.(c.target) ?? []]));
        const standalone = (id: ObjectId) => dropped.has(id) && !this.desired.objects.has(id)
                && ![...this.dialect.nameScopes?.(id) ?? []].some(scope => created.has(scope));
        const late = new ObjectSet();
        const queue = [...dropped].filter(id => standalone(id)
                && [...dependents.get(id) ?? []].some(d =>
                        !dropped.has(d) && this.desired.objects.has(d)));
        for (let id = queue.pop(); id !== undefined; id = queue.pop()) {
            if (!late.has(id)) {
                late.add(id);
                queue.push(...[...prerequisites.get(id) ?? []].filter(standalone));
            }
        }
        return late;
    }

    /**
     * Orders changes so that each target comes after the targets in {@code edges}
     * it can reach: for creates, its prerequisites (desired graph); for drops,
     * its dependents (reversed actual graph). Ties per 5.8.5, with the changes
     * of `kept` objects last (`keptRank` 1) or first (-1).
     */
    private topologicalOrder(changes: PlannedChange[], edges: ObjectMap<ObjectSet>,
                             kept: ObjectSet, keptRank: number): PlannedChange[] {
        const targets = new ObjectSet(changes.map(c => c.target));

        const predecessors = new Map<PlannedChange, ObjectSet>();
        const dependentsOfTarget = new ObjectMap<PlannedChange[]>();
        for (const c of changes) {
            const prereqs = Dependencies.reachable(c.target, edges);
            prereqs.retainAll(targets);
            predecessors.set(c, prereqs);
            for (const prereq of prereqs) {
                let list = dependentsOfTarget.get(prereq);
                if (list === undefined) {
                    list = [];
                    dependentsOfTarget.set(prereq, list);
                }
                list.push(c);
            }
        }

        // several alterations of one object keep the order they were rendered in
        const position = new Map(changes.map((c, i) => [c, i]));
        const ready = new MinHeap<PlannedChange>((a, b) =>
                keptRank * (Number(kept.has(a.target)) - Number(kept.has(b.target)))
                || tieCompare(a, b) || position.get(a)! - position.get(b)!);
        for (const [c, prereqs] of predecessors) {
            if (prereqs.isEmpty) {
                ready.add(c);
            }
        }
        const out: PlannedChange[] = [];
        let c: PlannedChange | undefined;
        while ((c = ready.poll()) !== undefined) {
            out.push(c);
            for (const dependent of dependentsOfTarget.get(c.target) ?? []) {
                if (dependent !== c && predecessors.get(dependent)!.delete(c.target)
                        && predecessors.get(dependent)!.isEmpty) {
                    ready.add(dependent);
                }
            }
        }
        if (out.length < changes.length) {
            const cycle = [...predecessors.entries()]
                    .filter(([, reqs]) => !reqs.isEmpty)
                    .map(([change]) => change.target);
            throw new PlanningException(
                    "namespace '" + this.targetNamespace + "': dependency cycle involving "
                            + cycle.join(", "));
        }
        return out;
    }
}

/**
 * Records the children a recreated object's CREATE fragment re-materializes
 * into {@code coveredByParent} — a partition's columns come back with its
 * {@code CREATE}, exactly as a MISSING create's covered children do.
 */
function coverRecreatedChildren(dialect: Dialect, dropped: ObjectId,
        desired: SchemaSnapshot, coveredByParent: Coverage): void {
    const synthetic = new Difference(dropped, DifferenceType.MISSING, undefined, undefined);
    for (const child of dialect.coveredChildren?.(synthetic, desired) ?? []) {
        const object = desired.objects.get(child);
        if (object !== undefined) {
            let m = coveredByParent.get(dropped);
            if (m === undefined) {
                m = new ObjectMap();
                coveredByParent.set(dropped, m);
            }
            m.set(child, object.definition);
        }
    }
}

function renderWith(dialect: Dialect, targetNamespace: string,
                    difference: Difference, snapshot: SchemaSnapshot,
                    desired: SchemaSnapshot, actual: SchemaSnapshot,
                    options: RenderOptions, mayBeEmpty = false): PlannedChange[] {
    let rendered: PlannedChange[];
    try {
        rendered = dialect.renderWithActual !== undefined
                ? dialect.renderWithActual(difference, desired, actual, targetNamespace, options)
                : dialect.render(difference, snapshot, targetNamespace, options);
    } catch (e) {
        if (e instanceof PlanningException) {
            if (messageOf(e).includes("namespace '" + targetNamespace + "'")) {
                throw e;
            }
            throw new PlanningException("namespace '" + targetNamespace + "': " + messageOf(e), e);
        }
        if (e instanceof IllegalArgumentError) {
            throw e;
        }
        throw new PlanningException(
                "namespace '" + targetNamespace + "': dialect failed to render " + difference.id, e);
    }
    if (rendered != null && rendered.length === 0
            && (mayBeEmpty || difference.type === DifferenceType.UNEXPECTED
                    || (options.renames ?? []).length > 0)) {
        // nothing to remove, for example privileges equal to the defaults, or
        // nothing that the renames leave to do
        return [];
    }
    if (rendered == null || rendered.length === 0) {
        throw new PlanningException("namespace '" + targetNamespace
                + "': dialect rendered no changes for " + difference.id);
    }
    return rendered;
}
