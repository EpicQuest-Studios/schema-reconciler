package studio.epicquest.schema.reconciler;

import java.time.Duration;
import java.util.List;
import java.util.Objects;
import java.util.Optional;
import java.util.OptionalInt;
import studio.epicquest.schema.reconciler.model.ObjectId;

/**
 * The result of {@code prove(plan)} (spec 3.5, 5.9). Holds counts, never values.
 *
 * @param result how the plan ran on the copy
 * @param seeded whether rows were checked, or only the schema
 * @param hooksNotRun the registered hooks: none of them ran, so none is proven
 */
public record ProofReport(
        ReconcileReport result,
        boolean seeded,
        List<ProvenTable> tables,
        List<RowLoss> losses,
        List<String> hooksNotRun,
        Duration elapsed) {

    public ProofReport {
        Objects.requireNonNull(result, "result");
        tables = List.copyOf(tables);
        losses = List.copyOf(losses);
        hooksNotRun = List.copyOf(hooksNotRun);
        Objects.requireNonNull(elapsed, "elapsed");
    }

    /** What happened to seeded rows or values. */
    public enum RowEffect { LOST, CHANGED, ADDED }

    /**
     * One table of the copy, under the name it has after the plan.
     *
     * @param rowsAfter empty when the plan dropped the table
     */
    public record ProvenTable(ObjectId table, int rowsBefore, OptionalInt rowsAfter) { }

    /**
     * Seeded rows of a table, or values of a column, that the plan did not keep.
     *
     * @param count the number of rows of a table, or of values of a column
     * @param planned whether a destructive change of the plan explains it
     * @param approved whether the policy approves that change by its code or its object
     * @param approvalCode the approval code of that change
     */
    public record RowLoss(ObjectId object, RowEffect effect, int count, boolean planned,
                          boolean approved, Optional<String> approvalCode) { }
}
