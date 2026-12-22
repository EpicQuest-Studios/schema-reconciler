import type { ObjectId } from "../model/ObjectId.ts";
import type { RenameHint } from "../model/RenameHint.ts";

/**
 * Optional render-time flags passed to {@link Dialect.render} as its
 * fourth parameter (spec 6.1). All fields default to `false`/absent.
 */
export interface RenderOptions {
    /**
     * When true, index creates and drops render their `CONCURRENTLY`
     * forms where the dialect supports them (PostgreSQL:
     * `CREATE INDEX CONCURRENTLY` — non-transactional, so the engine
     * runs those changes after the transactional phase commits).
     */
    readonly concurrentIndexes?: boolean;

    /**
     * When true, a constraint on an existing table is added without checking
     * the stored rows and validated by a second, non-transactional change,
     * where the dialect supports it (PostgreSQL: `NOT VALID`, then
     * `VALIDATE CONSTRAINT`). Never set for a table the run creates.
     */
    readonly stagedConstraints?: boolean;

    /**
     * Parent names rewritten by an active rename hint, old name to new —
     * set on UNEXPECTED renders only. A pruned child of a renamed parent
     * (a `COLUMN`, `TRIGGER` and the like) must drop through the new
     * parent name: the old one no longer exists once the rename ran.
     */
    readonly renamedParents?: ReadonlyMap<string, string>;

    /**
     * Unexpected objects approved for a standalone prune/retire drop in the
     * current plan. Compound dialect renders (for example SQLite table
     * rebuilds) use this to distinguish an intentional drop from an
     * unexpected dependent that must block planning.
     */
    readonly approvedDrops?: Iterable<ObjectId>;

    /**
     * The rename hints that run before every other change. The actual
     * snapshot still carries the old names; a render that copies rows or
     * inspects the renamed object must look it up under the new one.
     */
    readonly renames?: readonly RenameHint[];
}
