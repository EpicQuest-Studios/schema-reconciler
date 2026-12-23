package studio.epicquest.schema.reconciler.spi;

import java.sql.Connection;
import java.sql.DatabaseMetaData;
import java.sql.SQLException;
import java.time.Duration;
import java.util.List;
import java.util.Map;
import java.util.Set;
import studio.epicquest.schema.reconciler.PlanningException;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.DifferenceType;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.SchemaObject;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;

/**
 * Service Provider Interface implemented once per database product (spec 6.1).
 * The core owns diffing, dependency expansion, ordering, policy, verification
 * and transaction control; a dialect owns only vendor-specific SQL.
 */
public interface Dialect {

    /**
     * Attributes key marking a snapshot object that lives outside the
     * snapshot's own namespace: a dependent detected from catalog dependency
     * data (5.8.3). The core never diffs such objects — they exist so that
     * dependency expansion can name them in a {@code PlanningException}.
     */
    String EXTERNAL_DEPENDENT_ATTRIBUTE = "externalDependent";

    /**
     * Attributes key marking an object of an unsupported kind whose canonical
     * definition is a faithful rendering of its content. When the actual
     * snapshot holds an object with the same id and an equal definition, the
     * core reports no {@code UNSUPPORTED} difference for it (5.4); without
     * the marker an unsupported object is always reported.
     */
    String CONTENT_COMPARED_ATTRIBUTE = "contentCompared";

    /**
     * Attributes key marking an object that only spells out the database's
     * defaults, such as grants that were taken back. The core reports no
     * {@code UNEXPECTED} difference for it (5.5): there is nothing to remove.
     */
    String IMPLICIT_ATTRIBUTE = "implicit";

    /** Stable identifier, for example {@code "postgresql"}. */
    String id();

    boolean supports(DatabaseMetaData metaData) throws SQLException;

    /** The major version of the core API this dialect was built against (10.3). */
    default int coreMajorVersion() { return 1; }

    DialectCapabilities capabilities();

    void acquireLock(Connection connection, String namespace, Duration timeout) throws SQLException;

    void releaseLock(Connection connection, String namespace) throws SQLException;

    /**
     * Binds unqualified names on this connection to the given namespace for the
     * rest of the run (for example {@code SET LOCAL search_path}). Called before
     * executing the desired script and before applying changes; a no-op for
     * dialects that fully qualify every rendered statement. The binding MUST NOT
     * outlive the run: transactional dialects SHOULD use a transaction-scoped
     * setting; others MUST restore the previous value on every exit path.
     */
    default void bindSessionNamespace(Connection connection, String namespace) throws SQLException { }

    /**
     * Whether this change must commit before the other changes of the run can
     * use its result (for example a PostgreSQL enum label, which stays unusable
     * until the transaction that added it commits). The core then executes such
     * changes first, in plan order, commits them, and applies the rest in a new
     * transaction; a later failure leaves them applied. {@code applying} holds the
     * transactional changes this run applies, {@code change} included. Only a dialect
     * whose namespace lock survives a commit may return true. The default is
     * false.
     */
    default boolean commitsFirst(PlannedChange change, List<PlannedChange> applying) { return false; }

    /**
     * Binds unqualified names for the non-transactional phase (6.4), which runs
     * in auto-commit mode, where a transaction-scoped setting has no effect.
     * {@link #unbindDeferredNamespace} restores the session's own setting; the
     * core calls it on every exit path. Override both or neither.
     */
    default void bindDeferredNamespace(Connection connection, String namespace)
            throws SQLException { }

    default void unbindDeferredNamespace(Connection connection) throws SQLException { }

    /**
     * Whether this dialect implements {@link #ddlLockTimeout} and
     * {@link #isLockTimeout}. One that does not cannot be used with
     * {@code ddlLockTimeout}. The default is false.
     */
    default boolean supportsDdlLockTimeout() { return false; }

    /**
     * Bounds how long a statement of the current transaction may wait for a
     * lock (for example {@code SET LOCAL lock_timeout}). Called before the
     * first change and again in every later transaction of the run.
     */
    default void ddlLockTimeout(Connection connection, Duration timeout) throws SQLException { }

    /** Whether a driver error means that {@link #ddlLockTimeout} expired. */
    default boolean isLockTimeout(SQLException error) { return false; }

    /**
     * Whether this {@code DROP} change only takes its object out of service: the
     * paired {@code CREATE} puts the same object back with its data, so nothing
     * that depends on it has to be recreated (for example detaching and
     * reattaching a PostgreSQL partition). The core runs such a pair back to
     * back, between all other drops and all other creates. The default is
     * false.
     */
    default boolean keepsObject(PlannedChange change) { return false; }

    /**
     * Whether the database refuses {@code change}, an alteration in place,
     * while the existing {@code dependent} refers to its target (for example a
     * policy on a column whose type changes). The core then drops the
     * dependent before the change and creates it again afterwards (5.8.2).
     * The default is never.
     */
    default boolean mustRebuildAround(PlannedChange change, ObjectId dependent) { return false; }

    /**
     * The object whose approval governs a {@code DESTRUCTIVE} change (3.3),
     * when the change affects more than its target (for example the table a
     * compound column change rebuilds). The default is the change's target.
     */
    default ObjectId approvalTarget(PlannedChange change) { return change.target(); }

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
    default void statementTimeout(Connection connection, Duration timeout) throws SQLException { }

    /**
     * Applies the same bound to what runs after the commit (5.1): the
     * non-transactional phase, its verification and {@code POST_COMMIT} hooks.
     * A transaction-scoped setting has no effect there. Override it together
     * with {@link #unbindDeferredStatementTimeout}. The default is a no-op.
     */
    default void bindDeferredStatementTimeout(Connection connection, Duration timeout) throws SQLException { }

    /**
     * Restores what the session had before {@link #bindDeferredStatementTimeout};
     * called on every exit path, outside a transaction.
     */
    default void unbindDeferredStatementTimeout(Connection connection) throws SQLException { }

    /**
     * Verifies that this connection's user holds the privileges a reconcile run
     * needs (for example {@code USAGE, CREATE} on the target schema plus
     * {@code CREATE} on the database for the scratch namespace, on
     * PostgreSQL). Called once per run, before the lock, on the target
     * connection — with {@code createNamespace} telling it whether this
     * connection must also create the scratch namespace — and again on the
     * scratch connection when a separate {@code scratchDataSource} is
     * configured, then with {@code namespace} {@code null} and
     * {@code createNamespace} {@code true}. A dialect that cannot express the
     * check leaves it a no-op. Throw {@code SQLException} or
     * {@code ConfigurationException} when access is insufficient.
     */
    default void checkAccess(Connection connection, String namespace,
                             boolean createNamespace) throws SQLException { }

    String createScratchNamespace(Connection connection, String targetNamespace) throws SQLException;

    void dropScratchNamespace(Connection connection, String scratchNamespace) throws SQLException;

    /**
     * Whether this dialect implements {@link #createProofNamespace},
     * {@link #dropProofNamespace}, {@link #readRows} and
     * {@link #dumpStatements}, which {@code prove()} needs. The default is false.
     */
    default boolean supportsProof() { return false; }

    /**
     * Creates {@code namespace}, empty, in the scratch database for
     * {@code prove()} (5.9), in the current transaction. MUST throw
     * {@link studio.epicquest.schema.reconciler.ConfigurationException}, having
     * changed nothing, when {@code connection} and {@code target} are connected
     * to the same database and when the namespace already exists or holds
     * anything. Two proofs at the same time must not both succeed. Copies what
     * the target's namespace itself has and a script cannot declare.
     */
    default void createProofNamespace(Connection connection, String namespace, Connection target)
            throws SQLException { throw new UnsupportedOperationException("createProofNamespace"); }

    /** Removes what {@link #createProofNamespace} created, with everything in it. */
    default void dropProofNamespace(Connection connection, String namespace)
            throws SQLException { throw new UnsupportedOperationException("dropProofNamespace"); }

    /**
     * Every row of a table: its stored columns by name, without generated ones,
     * and their values as text, null for SQL NULL. Two values have the same text
     * exactly when a change of type that loses nothing leads from one to the other.
     */
    default List<Map<String, String>> readRows(Connection connection, String namespace, ObjectId table)
            throws SQLException { throw new UnsupportedOperationException("readRows"); }

    /**
     * Executes a complete script in the scratch namespace; the dialect decides
     * whether to batch or split it. {@code scratchNamespace} is the name
     * {@link #createScratchNamespace} returned — the script's qualified
     * references must resolve to it (3.2 rule 1).
     */
    void executeScript(Connection connection, String script, String scratchNamespace)
            throws SQLException;

    /** Reads every object in the namespace, normalised per 5.3. */
    SchemaSnapshot readSnapshot(Connection connection, String namespace) throws SQLException;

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
    List<PlannedChange> render(Difference difference, SchemaSnapshot desired, String targetNamespace);

    /**
     * {@link #render(Difference, SchemaSnapshot, String)} with render-time
     * options — concurrent index forms, renamed parents (spec 5.6, 5.5.1).
     * The default discards the options; a dialect that honours any of them
     * overrides this overload instead.
     */
    default List<PlannedChange> render(Difference difference, SchemaSnapshot snapshot,
                                       String targetNamespace, RenderOptions options) {
        return render(difference, snapshot, targetNamespace);
    }

    /**
     * {@link #render(Difference, SchemaSnapshot, String, RenderOptions)} for a
     * dialect whose DDL needs both snapshots. The core calls this form. The
     * default passes on the desired snapshot, or the actual one for an
     * {@code UNEXPECTED} difference.
     */
    default List<PlannedChange> renderWithActual(Difference difference, SchemaSnapshot desired,
                                                 SchemaSnapshot actual, String targetNamespace,
                                                 RenderOptions options) {
        return render(difference, difference.type() == DifferenceType.UNEXPECTED ? actual : desired,
                targetNamespace, options);
    }

    /**
     * Renders an explicit rename (spec 5.5.1): {@code from} exists in
     * {@code actual}, {@code to} is its desired identity. The default
     * implementation throws {@code PlanningException} — dialects without a
     * rename statement need not implement it.
     */
    default List<PlannedChange> renderRename(ObjectId from, ObjectId to,
                                             SchemaSnapshot actual, SchemaSnapshot desired,
                                             String targetNamespace) {
        throw new PlanningException("namespace '" + targetNamespace
                + "': dialect '" + id() + "' does not support renames");
    }

    /**
     * Create-fragment statements for one snapshot object, written with the
     * {@code ${namespace}} token (3.2) so the emitted script is
     * namespace-neutral — the building block of {@code dump()} (3.1). An
     * object that cannot be represented as a create fragment returns an
     * empty list; the core emits it as a comment line instead of dropping
     * it silently.
     */
    default List<String> dumpStatements(SchemaObject object) { return List.of(); }

    /**
     * Quotes an identifier for safe inclusion in SQL. MUST throw
     * {@link IllegalArgumentException} if the identifier is not legal in the
     * engine (for example empty, longer than the engine's limit, or containing
     * characters the engine cannot represent); the core relies on this to
     * validate the configured namespace (8.3).
     */
    String quoteIdentifier(String identifier);

    /**
     * The objects, other than the difference's own object, that this dialect's
     * render output for a {@code MISSING} difference creates as a side effect
     * (for example the columns of a new table). The core suppresses their own
     * differences and changes (5.8.4). Empty means the create covers nothing
     * else. A dialect MUST NOT return an {@link ObjectId} that its
     * {@link #render} output for the parent does not create.
     */
    default Set<ObjectId> coveredChildren(Difference created, SchemaSnapshot desired) { return Set.of(); }

    /**
     * The scopes in which the engine requires this object's name to be unique,
     * as opaque keys (for example {@code "relation:plans_pk"}). Two objects with
     * different ObjectIds that share a key cannot coexist in one namespace
     * (5.8.7). Empty means the name is unique only within its {@link ObjectId}.
     */
    default Set<String> nameScopes(ObjectId id) { return Set.of(); }
}
