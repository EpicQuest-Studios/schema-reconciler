package studio.epicquest.schema.reconciler;

import java.util.Optional;

/**
 * A plan was not proven (spec 5.9, 7). The target is unchanged. Carries the
 * report when the plan ran to its end on the copy.
 */
public class ProofException extends SchemaReconcilerException {

    private final transient ProofReport report;

    public ProofException(String message, Throwable cause, ProofReport report) {
        super(message, cause);
        this.report = report;
    }

    public Optional<ProofReport> report() {
        return Optional.ofNullable(report);
    }
}
