import type { ProofReport } from "./ProofReport.ts";
import { SchemaReconcilerException } from "./SchemaReconcilerException.ts";

/**
 * A plan was not proven (spec 5.9, 7). The target is unchanged. Carries the
 * report when the plan ran to its end on the copy.
 */
export class ProofException extends SchemaReconcilerException {

    readonly report: ProofReport | undefined;

    constructor(message: string, report?: ProofReport, cause?: unknown) {
        super(message, cause);
        this.report = report;
    }
}
