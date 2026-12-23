/** What a proof runs on (spec 5.9). */
export interface ProofOptions {
    /**
     * A SQL script that inserts rows into the schema as it is before the plan,
     * with {@code ${namespace}} or unqualified names. Without it only the
     * schema is proven.
     */
    readonly seed?: string;

    /**
     * The ids of the hooks whose effect the seeded rows already show. Hooks do
     * not run in a proof, so one the plan may depend on fails it unless it is
     * named here.
     */
    readonly hooksInSeed?: Iterable<string>;
}
