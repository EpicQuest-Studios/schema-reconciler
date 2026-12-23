import { Decision } from "../Decision.ts";
import type { ProvenTable, RowLoss } from "../ProofReport.ts";
import { RowEffect } from "../ProofReport.ts";
import type { ReconcilePolicy } from "../ReconcilePolicy.ts";
import { ChangeAction } from "../model/ChangeAction.ts";
import { ChangeSafety } from "../model/ChangeSafety.ts";
import { ObjectId } from "../model/ObjectId.ts";
import { ObjectKind } from "../model/ObjectKind.ts";
import type { PlannedChange } from "../model/PlannedChange.ts";
import type { RenameHint } from "../model/RenameHint.ts";
import type { SchemaSnapshot } from "../model/SchemaSnapshot.ts";
import type { Dialect } from "../spi/Dialect.ts";
import type { Coverage } from "./PlanBuilder.ts";

/** The stored values of one row by column name, as text; {@code null} is SQL NULL. */
export type Row = ReadonlyMap<string, string | null>;

/** The rows of the copy's tables by table name. */
export type TableRows = ReadonlyMap<string, readonly Row[]>;

const CHECKED_ON_ROWS: ReadonlySet<ObjectKind> = new Set([
    ObjectKind.PRIMARY_KEY, ObjectKind.UNIQUE, ObjectKind.FOREIGN_KEY, ObjectKind.CHECK,
    ObjectKind.EXCLUSION, ObjectKind.INDEX]);

interface Found {
    readonly object: ObjectId;
    readonly effect: RowEffect;
    readonly count: number;
}

/**
 * Compares the seeded rows before and after a plan, and says which change
 * explains each loss (spec 5.9). Rows have no identity here: a table is a bag
 * of rows, so a loss is a count and never an accusation of one row.
 */
export class ProofRows {
    private readonly dialect: Dialect;
    private readonly policy: ReconcilePolicy;
    private readonly renames: readonly RenameHint[];
    private readonly covered: Coverage;
    private readonly applied: readonly PlannedChange[];
    private readonly actual: SchemaSnapshot;
    private readonly desired: SchemaSnapshot;

    constructor(dialect: Dialect, policy: ReconcilePolicy, renames: readonly RenameHint[],
                covered: Coverage, applied: readonly PlannedChange[],
                actual: SchemaSnapshot, desired: SchemaSnapshot) {
        this.dialect = dialect;
        this.policy = policy;
        this.renames = renames;
        this.covered = covered;
        this.applied = applied.filter(change => change.safety === ChangeSafety.DESTRUCTIVE);
        this.actual = actual;
        this.desired = desired;
    }

    compare(before: TableRows, after: TableRows): { tables: ProvenTable[], losses: RowLoss[] } {
        const tables: ProvenTable[] = [];
        const losses: RowLoss[] = [];
        for (const [old, rows] of before) {
            const name = this.renamed(new ObjectId(ObjectKind.TABLE, old)).name;
            const left = after.get(name);
            tables.push({ table: new ObjectId(ObjectKind.TABLE, name),
                rowsBefore: rows.length, rowsAfter: left?.length });
            for (const found of this.compareTable(old, name, rows, left ?? [])) {
                losses.push(this.explained(old, found));
            }
        }
        return { tables, losses };
    }

    private compareTable(old: string, name: string, before: readonly Row[],
                         after: readonly Row[]): Found[] {
        const table = new ObjectId(ObjectKind.TABLE, name);
        const found: Found[] = [];
        const difference = before.length - after.length;
        if (difference !== 0) {
            found.push({ object: table, effect: difference > 0 ? RowEffect.LOST : RowEffect.ADDED,
                count: Math.abs(difference) });
        }
        if (before.length === 0 || after.length === 0) {
            return found;
        }
        const kept: [string, string][] = [];
        for (const column of before[0]!.keys()) {
            const now = this.renamed(new ObjectId(ObjectKind.COLUMN, column, old)).name;
            const object = new ObjectId(ObjectKind.COLUMN, now, name);
            if (!after[0]!.has(now)) {
                const values = before.filter(row => row.get(column) != null).length;
                if (values > 0) {
                    found.push({ object, effect: RowEffect.LOST, count: values });
                }
                continue;
            }
            const count = changed(before.map(row => text([row.get(column)])),
                    after.map(row => text([row.get(now)])));
            if (count > 0) {
                found.push({ object, effect: RowEffect.CHANGED, count });
            } else {
                kept.push([column, now]);
            }
        }
        // values that all survived may still have moved to another row
        const count = changed(before.map(row => text(kept.map(([was]) => row.get(was)))),
                after.map(row => text(kept.map(([, now]) => row.get(now)))));
        if (count > 0) {
            found.push({ object: table, effect: RowEffect.CHANGED, count });
        }
        return found;
    }

    /** The id an object of the actual snapshot has once the renames ran. */
    private renamed(id: ObjectId): ObjectId {
        const table = id.parent === undefined ? undefined
                : this.renamed(new ObjectId(ObjectKind.TABLE, id.parent)).name;
        for (const { from, to } of this.renames) {
            if (from.kind === id.kind && from.name === id.name
                    && (from.parent === id.parent || from.parent === table)) {
                return to;
            }
        }
        return new ObjectId(id.kind, id.name, table);
    }

    private explained(oldTable: string, found: Found): RowLoss {
        const change = this.cause(oldTable, found);
        return { ...found, planned: change !== undefined,
            approved: change !== undefined && this.approvedByName(change, found.object),
            approvalCode: change?.approvalCode };
    }

    /** The destructive change that accounts for a loss, if there is one. */
    private cause(oldTable: string, { object, effect }: Found): PlannedChange | undefined {
        if (effect === RowEffect.ADDED) {
            return undefined;
        }
        const tableName = object.parent ?? object.name;
        const drop = this.applied.find(({ action, target }) => action === ChangeAction.DROP
                && target.kind === ObjectKind.TABLE && target.name === tableName);
        if (drop !== undefined || object.kind === ObjectKind.TABLE) {
            return drop ?? (effect === RowEffect.LOST ? this.partitionDrop(oldTable) : undefined);
        }
        // a rebuild copies every column, so it explains only those it converts or drops
        const was = [...this.actual.objects.values()].find(({ id }) => id.kind === ObjectKind.COLUMN
                && id.parent === oldTable && this.renamed(id).equals(object));
        const wanted = this.desired.object(object);
        if (was === undefined || wanted?.definition.equals(was.definition)) {
            return undefined;
        }
        return this.applied.find(({ target }) => target.equals(object)
                || this.covered.get(target)?.has(object) === true);
    }

    /** A dropped partition takes its rows out of the partitioned table. */
    private partitionDrop(table: string): PlannedChange | undefined {
        const parents = new Map([...this.actual.objects.keys()]
                .filter(id => id.kind === ObjectKind.PARTITION).map(id => [id.name, id.parent]));
        return this.applied.find(({ action, target }) => {
            let name: string | undefined = action === ChangeAction.DROP
                    && target.kind === ObjectKind.PARTITION ? target.name : undefined;
            while (name !== undefined && parents.has(name)) {
                name = parents.get(name);
            }
            return name === table;
        });
    }

    /** Approval of the kind, or of everything, does not count. */
    private approvedByName(change: PlannedChange, object: ObjectId): boolean {
        if (change.approvalCode !== undefined
                && this.policy.approvedChanges.has(change.approvalCode)) {
            return true;
        }
        const target = this.dialect.approvalTarget?.(change) ?? change.target;
        return [...this.policy.destructiveObjects].some(([id, decision]) =>
                (id.equals(target) || id.equals(object)) && decision === Decision.APPLY);
    }
}

/**
 * The changes a hook may have to prepare: those that can lose data, and new
 * constraints and indexes on an existing table, which can fail on its rows.
 */
export function changesHooksMayServe(applying: readonly PlannedChange[], actual: SchemaSnapshot,
                                     desired: SchemaSnapshot,
                                     renames: readonly RenameHint[]): PlannedChange[] {
    const existing = new Set([...actual.objects.keys()]
            .filter(id => id.kind === ObjectKind.TABLE || id.kind === ObjectKind.PARTITION)
            .map(id => renames.find(({ from }) => from.equals(id))?.to.name ?? id.name));
    return applying.filter(({ safety, action, target }) => safety === ChangeSafety.DESTRUCTIVE
            || action === ChangeAction.CREATE && CHECKED_ON_ROWS.has(target.kind)
            && (target.parent !== undefined ? existing.has(target.parent)
                    : [...desired.object(target)?.dependsOn ?? []].some(on => existing.has(on.name))));
}

/** One line for the error message: what happened, how often, and what would allow it. */
export function describeLoss({ object, effect, count, planned, approvalCode }: RowLoss): string {
    const unit = object.kind === ObjectKind.COLUMN ? "value" : "row";
    const what = object + ": " + count + " " + unit + (count === 1 ? "" : "s") + " "
            + effect.toLowerCase();
    if (!planned) {
        return what + ", and no approved change explains it";
    }
    return what + " as planned, but not approved by name"
            + (approvalCode === undefined ? "" : " (approval code " + approvalCode + ")")
            + (effect === RowEffect.LOST ? "; if it was renamed, add a rename hint" : "");
}

/** How many entries of one bag have no counterpart in the other, not counting a difference in size. */
function changed(before: readonly string[], after: readonly string[]): number {
    const counts = new Map<string, number>();
    for (const entry of before) {
        counts.set(entry, (counts.get(entry) ?? 0) + 1);
    }
    let common = 0;
    for (const entry of after) {
        const left = counts.get(entry) ?? 0;
        if (left > 0) {
            counts.set(entry, left - 1);
            common++;
        }
    }
    return Math.min(before.length, after.length) - common;
}

/** Values as one unambiguous text: each with its length, NULL without one. */
function text(values: readonly (string | null | undefined)[]): string {
    return values.map(value => value == null ? "-" : value.length + ":" + value).join("");
}
