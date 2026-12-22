package studio.epicquest.schema.reconciler.spi;

import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.RenameHint;

/**
 * Optional render-time flags passed to {@link Dialect#render} as its
 * fourth parameter (spec 6.1). All fields default to {@code false}/absent.
 *
 * @param concurrentIndexes when true, index creates and drops render
 *        their {@code CONCURRENTLY} forms where the dialect supports them
 *        (PostgreSQL: {@code CREATE INDEX CONCURRENTLY} — non-transactional,
 *        so the engine runs those changes after the transactional phase
 *        commits)
 * @param renamedParents parent names rewritten by an active rename hint,
 *        old name to new — set on UNEXPECTED renders only. A pruned child
 *        of a renamed parent (a {@code COLUMN}, {@code TRIGGER} and the
 *        like) must drop through the new parent name: the old one no
 *        longer exists once the rename ran
 * @param stagedConstraints when true, a constraint on an existing table is
 *        added without checking the stored rows and validated by a second,
 *        non-transactional change, where the dialect supports it (PostgreSQL:
 *        {@code NOT VALID}, then {@code VALIDATE CONSTRAINT}). Never set for a
 *        table the run creates
 * @param approvedDrops unexpected objects approved for a standalone
 *        prune/retire drop in the current plan
 * @param renames the rename hints that run before every other change. The
 *        actual snapshot still carries the old names; a render that inspects
 *        the renamed object must look it up under the new one
 */
public record RenderOptions(boolean concurrentIndexes,
                            Map<String, String> renamedParents,
                            boolean stagedConstraints,
                            Set<ObjectId> approvedDrops,
                            List<RenameHint> renames) {

    public static final RenderOptions DEFAULT = new RenderOptions(false, Map.of());

    public RenderOptions {
        renamedParents = Map.copyOf(
                Objects.requireNonNull(renamedParents, "renamedParents"));
        approvedDrops = Set.copyOf(Objects.requireNonNull(approvedDrops, "approvedDrops"));
        renames = List.copyOf(Objects.requireNonNull(renames, "renames"));
    }

    public RenderOptions(boolean concurrentIndexes, Map<String, String> renamedParents,
                         boolean stagedConstraints) {
        this(concurrentIndexes, renamedParents, stagedConstraints, Set.of(), List.of());
    }

    public RenderOptions(boolean concurrentIndexes, Map<String, String> renamedParents) {
        this(concurrentIndexes, renamedParents, false);
    }

    public RenderOptions(boolean concurrentIndexes) {
        this(concurrentIndexes, Map.of());
    }
}
