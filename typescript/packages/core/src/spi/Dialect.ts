import type { Duration } from "../Duration.ts";
import type { Difference } from "../model/Difference.ts";
import type { ObjectId } from "../model/ObjectId.ts";
import type { PlannedChange } from "../model/PlannedChange.ts";
import type { SchemaObject } from "../model/SchemaObject.ts";
import type { SchemaSnapshot } from "../model/SchemaSnapshot.ts";
import type { DialectCapabilities } from "./DialectCapabilities.ts";
import type { RenderOptions } from "./RenderOptions.ts";
import type { DatabaseMetadata, SqlConnection } from "./Sql.ts";

/**
 * Service Provider Interface implemented once per database product (spec 6.1).
 * The core owns diffing, dependency expansion, ordering, policy, verification
 * and transaction control; a dialect owns only vendor-specific SQL.
 *
 * TypeScript binding: every {@link SqlConnection}-taking operation is async
 * — the JDBC signature {@code X(Connection)} becomes
 * {@code (connection: SqlConnection) => Promise<X>}.
 */
export interface Dialect {

    /** Stable identifier, for example {@code "postgresql"}. */
    id(): string;

    supports(metadata: DatabaseMetadata): boolean;

    /** The major version of the core API this dialect was built against (10.3). */
    coreMajorVersion?(): number;

    capabilities(): DialectCapabilities;

    acquireLock(connection: SqlConnection, namespace: string, timeout: Duration): Promise<void>;

    releaseLock(connection: SqlConnection, namespace: string): Promise<void>;

    /**
     * Binds unqualified names on this connection to the given namespace for the
     * rest of the run (for example {@code SET LOCAL search_path}). Called before
     * executing the desired script and before applying changes; a no-op for
     * dialects that fully qualify every rendered statement. The binding MUST NOT
     * outlive the run: transactional dialects SHOULD use a transaction-scoped
     * setting; others MUST restore the previous value on every exit path.
     */
    bindSessionNamespace?(connection: SqlConnection, namespace: string): Promise<void>;

    /**
     * Binds unqualified names for the non-transactional phase (6.4), which runs
     * in auto-commit mode, where a transaction-scoped setting has no effect.
     * {@link unbindDeferredNamespace} restores the session's own setting; the
     * core calls it on every exit path. Implement both or neither.
     */
    bindDeferredNamespace?(connection: SqlConnection, namespace: string): Promise<void>;

    unbindDeferredNamespace?(connection: SqlConnection): Promise<void>;

    /**
     * Bounds how long any single statement may run during this run (for
     * example {@code SET LOCAL statement_timeout} on PostgreSQL). Called on
     * the target connection after the namespace lock is acquired, so it never
     * bounds the lock wait itself, again in every later transaction before
     * the final commit, and on the scratch connection
     * when a separate {@code scratchDataSource} is configured, so the desired
     * script and scratch snapshot read stay bounded there too. Adopters use
     * it to cap the time applied DDL — and the catalog reads around it — can
     * hold locks. A dialect that cannot express the bound leaves it a no-op.
     */
    statementTimeout?(connection: SqlConnection, timeout: Duration): Promise<void>;

    /**
     * Applies the same bound to what runs after the commit (5.1): the
     * non-transactional phase, its verification and {@code POST_COMMIT} hooks.
     * A transaction-scoped setting has no effect there.
     * {@link unbindDeferredStatementTimeout} restores the session's own
     * setting; the core calls it on every exit path, outside a transaction.
     * Implement both or neither.
     */
    bindDeferredStatementTimeout?(connection: SqlConnection, timeout: Duration): Promise<void>;

    unbindDeferredStatementTimeout?(connection: SqlConnection): Promise<void>;

    /**
     * Bounds how long a statement of the current transaction may wait for a
     * lock (for example {@code SET LOCAL lock_timeout}). Called before the
     * first change and again in every later transaction of the run.
     * Implemented together with {@link isLockTimeout}; a dialect with neither
     * cannot be used with {@code ddlLockTimeout}.
     */
    ddlLockTimeout?(connection: SqlConnection, timeout: Duration): Promise<void>;

    /** Whether a driver error means that {@link ddlLockTimeout} expired. */
    isLockTimeout?(error: unknown): boolean;

    /**
     * Verifies that this connection's user holds the privileges a reconcile run
     * needs (for example {@code USAGE, CREATE} on the target schema plus
     * {@code CREATE} on the database for the scratch namespace, on
     * PostgreSQL). Called once per run, before the lock, on the target
     * connection — with {@code createNamespace} telling it whether this
     * connection must also create the scratch namespace — and again on the
     * scratch connection when a separate {@code scratchDataSource} is
     * configured, then with {@code namespace} {@code undefined} and
     * {@code createNamespace} {@code true}. A dialect that cannot express the
     * check leaves it a no-op. Throw when access is insufficient.
     */
    checkAccess?(connection: SqlConnection, namespace: string | undefined,
                 createNamespace: boolean): Promise<void>;

    createScratchNamespace(connection: SqlConnection, targetNamespace: string): Promise<string>;

    dropScratchNamespace(connection: SqlConnection, scratchNamespace: string): Promise<void>;

    /**
     * Creates {@code namespace}, empty, in the scratch database for
     * {@code prove()} (5.9), in the current transaction. MUST throw
     * {@link ConfigurationException}, having changed nothing, when
     * {@code connection} and {@code target} are connected to the same database
     * and when the namespace already exists or holds anything. Two proofs at
     * the same time must not both succeed. Copies what the target's namespace
     * itself has and a script cannot declare. Implemented together with
     * {@link dropProofNamespace} and {@link readRows}, or not at all.
     */
    createProofNamespace?(connection: SqlConnection, namespace: string,
                          target: SqlConnection): Promise<void>;

    /** Removes what {@link createProofNamespace} created, with everything in it. */
    dropProofNamespace?(connection: SqlConnection, namespace: string): Promise<void>;

    /**
     * Every row of a table: its stored columns by name, without generated ones,
     * and their values as text. Two values have the same text exactly when a
     * change of type that loses nothing leads from one to the other.
     */
    readRows?(connection: SqlConnection, namespace: string,
              table: ObjectId): Promise<ReadonlyMap<string, string | null>[]>;

    /**
     * Executes a complete script in the scratch namespace; the dialect decides
     * whether to batch or split it. {@code scratchNamespace} is the name
     * {@link createScratchNamespace} returned — the script's qualified
     * references must resolve to it (3.2 rule 1).
     */
    executeScript(connection: SqlConnection, script: string, scratchNamespace: string): Promise<void>;

    /** Reads every object in the namespace, normalised per 5.3. */
    readSnapshot(connection: SqlConnection, namespace: string): Promise<SchemaSnapshot>;

    /**
     * Renders the statements and safety class for one difference, bound to the
     * target namespace. Changes are returned with {@code order} set to {@code 0};
     * the core assigns the final order.
     *
     * For an {@code UNEXPECTED} difference under a pruning policy, the core
     * passes the <em>actual</em> snapshot as {@code snapshot} so the dialect
     * can read the unexpected object's drop fragments; for {@code MISSING}
     * and {@code DRIFTED} it is the desired snapshot.
     */
    render(difference: Difference, snapshot: SchemaSnapshot, targetNamespace: string,
           options?: RenderOptions): PlannedChange[];

    /**
     * Optional richer form of {@link render} for dialects whose DDL needs
     * both snapshots (for example a table rebuild that copies the columns
     * common to actual and desired). The core prefers it when present;
     * the snapshot argument of {@link render} remains authoritative for
     * dialects that do not implement it.
     */
    renderWithActual?(difference: Difference, desired: SchemaSnapshot,
                      actual: SchemaSnapshot, targetNamespace: string,
                      options?: RenderOptions): PlannedChange[];

    /**
     * Objects whose desired definitions are recreated as an atomic side
     * effect of a compound change (for example the dependent indexes,
     * triggers, columns and constraints inside one SQLite table
     * rebuild), and the objects outside the desired state that it removes. The core suppresses their separate changes and verifies
     * them through the compound change. The default is no side-effect
     * coverage.
     */
    coveredByCompoundChange?(change: PlannedChange, desired: SchemaSnapshot,
                             actual: SchemaSnapshot): Iterable<ObjectId>;

    /**
     * Validates the run once its last transactional change has executed,
     * before `POST_APPLY` hooks and verification: for rules that several
     * changes satisfy only together (SQLite's `PRAGMA foreign_key_check`).
     * Throwing aborts the apply transaction.
     */
    validateApplied?(connection: SqlConnection, applied: readonly PlannedChange[],
                     targetNamespace: string): Promise<void>;

    /**
     * Validates one change after all its statements have executed and before
     * the transaction commits. Dialects use this for result-producing
     * validation statements;
     * throwing fails the change and aborts the apply transaction.
     */
    validateChange?(connection: SqlConnection, change: PlannedChange,
                    targetNamespace: string): Promise<void>;

    /**
     * Whether this change must commit before the other changes of the run can
     * use its result (for example a PostgreSQL enum label, which stays unusable
     * until the transaction that added it commits). The core then executes such
     * changes first, in plan order, commits them, and applies the rest in a new
     * transaction; a later failure leaves them applied. `applying` holds the
     * transactional changes this run applies, `change` included. Only a dialect
     * whose namespace lock survives a commit may return true. The default is
     * false.
     */
    commitsFirst?(change: PlannedChange, applying: readonly PlannedChange[]): boolean;

    /**
     * Whether this {@code DROP} change only takes its object out of service: the
     * paired {@code CREATE} puts the same object back with its data, so nothing
     * that depends on it has to be recreated (for example detaching and
     * reattaching a PostgreSQL partition). The core runs such a pair back to
     * back, between all other drops and all other creates. The default is
     * false.
     */
    keepsObject?(change: PlannedChange): boolean;

    /**
     * The object whose approval governs a {@code DESTRUCTIVE} change (3.3), when
     * the change affects more than its target (for example the table a SQLite
     * column change rebuilds). The default is the change's target.
     */
    approvalTarget?(change: PlannedChange): ObjectId;

    /**
     * Renders an explicit rename (spec 5.5.1): {@code from} exists in
     * {@code actual}, {@code to} is its desired identity. The default
     * implementation throws {@link PlanningException} — dialects without a
     * rename statement need not implement it.
     */
    renderRename?(from: ObjectId, to: ObjectId, actual: SchemaSnapshot,
                  desired: SchemaSnapshot, targetNamespace: string): PlannedChange[];

    /**
     * Create-fragment statements for one snapshot object, written with the
     * {@code ${namespace}} token (3.2) so the emitted script is
     * namespace-neutral — the building block of {@code dump()} (3.1). An
     * object that cannot be represented as a create fragment returns an
     * empty list; the core emits it as a comment line instead of dropping
     * it silently.
     */
    dumpStatements?(object: SchemaObject): string[];

    /**
     * Quotes an identifier for safe inclusion in SQL. MUST throw
     * {@link TypeError} or {@link Error} if the identifier is not legal in
     * the engine (for example empty, longer than the engine's limit, or
     * containing characters the engine cannot represent); the core relies on
     * this to validate the configured namespace (8.3).
     */
    quoteIdentifier(identifier: string): string;

    /**
     * Whether the engine refuses `change`, an alteration in place, while the
     * existing `dependent` refers to its target (for example a policy on a
     * column whose type changes). The core then drops the dependent before the
     * change and creates it again afterwards (5.8.2). Default: never.
     */
    mustRebuildAround?(change: PlannedChange, dependent: ObjectId): boolean;

    /**
     * The objects, other than the difference's own object, that this dialect's
     * render output for a {@code MISSING} difference creates as a side effect
     * (for example the columns of a new table). The core suppresses their own
     * differences and changes (5.8.4). Empty means the create covers nothing
     * else. A dialect MUST NOT return an {@link ObjectId} that its
     * {@link render} output for the parent does not create.
     */
    coveredChildren?(created: Difference, desired: SchemaSnapshot): Iterable<ObjectId>;

    /**
     * The scopes in which the engine requires this object's name to be unique,
     * as opaque keys (for example {@code "relation:plans_pk"}). Two objects with
     * different ObjectIds that share a key cannot coexist in one namespace
     * (5.8.7). Empty means the name is unique only within its {@link ObjectId}.
     */
    nameScopes?(id: ObjectId): Iterable<string>;
}

/** Attribute keys a dialect marks snapshot objects with (spec 5.4, 5.5, 5.8.3). */
export const Dialect = {
    /**
     * Attributes key marking a snapshot object that lives outside the
     * snapshot's own namespace: a dependent detected from catalog dependency
     * data (5.8.3). The core never diffs such objects — they exist so that
     * dependency expansion can name them in a {@code PlanningException}.
     */
    EXTERNAL_DEPENDENT_ATTRIBUTE: "externalDependent",

    /**
     * Attributes key marking an object of an unsupported kind whose canonical
     * definition is a faithful rendering of its content. When the actual
     * snapshot holds an object with the same id and an equal definition, the
     * core reports no {@code UNSUPPORTED} difference for it (5.4); without
     * the marker an unsupported object is always reported.
     */
    CONTENT_COMPARED_ATTRIBUTE: "contentCompared",

    /**
     * Attributes key marking an object that only spells out the database's
     * defaults, such as grants that were taken back. The core reports no
     * {@code UNEXPECTED} difference for it (5.5): there is nothing to remove.
     */
    IMPLICIT_ATTRIBUTE: "implicit",
} as const;
