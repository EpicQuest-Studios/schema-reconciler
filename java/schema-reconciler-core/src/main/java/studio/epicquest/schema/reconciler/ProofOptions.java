package studio.epicquest.schema.reconciler;

import java.util.Objects;
import java.util.Optional;
import java.util.Set;

/**
 * What a proof runs on (spec 5.9).
 *
 * @param seed a SQL script that inserts rows into the schema as it is before
 *        the plan, with {@code ${namespace}} or unqualified names. Without it
 *        only the schema is proven.
 * @param hooksInSeed the ids of the hooks whose effect the seeded rows already
 *        show. Hooks do not run in a proof, so one the plan may depend on
 *        fails it unless it is named here.
 */
public record ProofOptions(Optional<String> seed, Set<String> hooksInSeed) {

    public ProofOptions {
        Objects.requireNonNull(seed, "seed");
        hooksInSeed = Set.copyOf(Objects.requireNonNull(hooksInSeed, "hooksInSeed"));
    }

    /** Proves the schema only. */
    public static ProofOptions schemaOnly() {
        return new ProofOptions(Optional.empty(), Set.of());
    }

    public static ProofOptions seed(String script) {
        return new ProofOptions(Optional.of(script), Set.of());
    }

    public ProofOptions withHooksInSeed(String... ids) {
        return new ProofOptions(seed, Set.of(ids));
    }
}
