import type { Duration } from "./Duration.ts";
import type { ReconcileReport } from "./ReconcileReport.ts";
import type { ObjectId } from "./model/ObjectId.ts";

/** What happened to seeded rows or values (spec 5.9). */
export const RowEffect = {
    LOST: "LOST",
    CHANGED: "CHANGED",
    ADDED: "ADDED",
} as const;
export type RowEffect = typeof RowEffect[keyof typeof RowEffect];

/** One table of the copy, under the name it has after the plan. */
export interface ProvenTable {
    readonly table: ObjectId;
    readonly rowsBefore: number;
    /** Absent when the plan dropped the table. */
    readonly rowsAfter: number | undefined;
}

/** Seeded rows of a table, or values of a column, that the plan did not keep. */
export interface RowLoss {
    readonly object: ObjectId;
    readonly effect: RowEffect;
    /** The number of rows of a table, or of values of a column. */
    readonly count: number;
    /** Whether a destructive change of the plan explains it. */
    readonly planned: boolean;
    /** Whether the policy approves that change by its code or its object. */
    readonly approved: boolean;
    /** The approval code of that change. */
    readonly approvalCode: string | undefined;
}

/** The result of {@code prove(plan)} (spec 3.5, 5.9). Holds counts, never values. */
export class ProofReport {
    /** How the plan ran on the copy. */
    readonly result: ReconcileReport;
    /** Whether rows were checked, or only the schema. */
    readonly seeded: boolean;
    readonly tables: readonly ProvenTable[];
    readonly losses: readonly RowLoss[];
    /** The registered hooks: none of them ran, so none is proven. */
    readonly hooksNotRun: readonly string[];
    readonly elapsed: Duration;

    constructor(result: ReconcileReport, seeded: boolean, tables: readonly ProvenTable[],
                losses: readonly RowLoss[], hooksNotRun: readonly string[], elapsed: Duration) {
        this.result = result;
        this.seeded = seeded;
        this.tables = Object.freeze([...tables]);
        this.losses = Object.freeze([...losses]);
        this.hooksNotRun = Object.freeze([...hooksNotRun]);
        this.elapsed = elapsed;
        Object.freeze(this);
    }
}
