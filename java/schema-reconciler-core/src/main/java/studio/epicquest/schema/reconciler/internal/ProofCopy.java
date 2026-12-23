package studio.epicquest.schema.reconciler.internal;

import java.sql.Connection;
import java.sql.SQLException;
import java.time.Duration;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.Predicate;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectIds;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.spi.Dialect;

/**
 * The copy of the target that a proof runs on (spec 5.9): a namespace of the
 * same name in the scratch database, on one connection that stays open, so
 * that a database living in its connection works too.
 */
final class ProofCopy {

    final Connection connection;
    private final Dialect dialect;
    private final String namespace;
    private final Duration statementTimeout;
    private final Predicate<ObjectId> filter;
    private boolean created;
    private boolean committed;

    ProofCopy(Connection connection, Dialect dialect, String namespace,
              Duration statementTimeout, Predicate<ObjectId> filter) {
        this.connection = connection;
        this.dialect = dialect;
        this.namespace = namespace;
        this.statementTimeout = statementTimeout;
        this.filter = filter;
    }

    /** Leaves the transaction open: until the schema is in it, the copy belongs to nobody else. */
    void create(Connection target) throws SQLException {
        begin();
        dialect.createProofNamespace(connection, namespace, target);
        created = true;
    }

    /** Runs a script with {@code ${namespace}} bound to the copy, and commits. */
    void run(String script) throws SQLException {
        begin();
        if (dialect.capabilities().sessionDefaultNamespace()) {
            dialect.bindSessionNamespace(connection, namespace);
        }
        dialect.executeScript(connection,
                ScriptProcessor.substitute(script, dialect.quoteIdentifier(namespace)).text(), namespace);
        commit();
    }

    SchemaSnapshot read() throws SQLException {
        begin();
        final var snapshot = dialect.readSnapshot(connection, namespace);
        commit();
        return ObjectFilter.apply(snapshot, filter);
    }

    Map<String, List<Map<String, String>>> rows(SchemaSnapshot snapshot) throws SQLException {
        final var rows = new LinkedHashMap<String, List<Map<String, String>>>();
        begin();
        for (final var id : snapshot.objects().keySet().stream()
                .filter(id -> id.kind() == ObjectKind.TABLE).sorted(ObjectIds.ORDER).toList()) {
            rows.put(id.name(), dialect.readRows(connection, namespace, id));
        }
        commit();
        return rows;
    }

    /**
     * Removes the copy. What was never committed is gone with the rollback,
     * and the name may then already belong to somebody else.
     */
    void drop() throws SQLException {
        if (!connection.getAutoCommit()) {
            connection.rollback();
        }
        if (created && (committed || !dialect.capabilities().transactionalDdl())) {
            begin();
            dialect.dropProofNamespace(connection, namespace);
            commit();
        }
        if (!connection.getAutoCommit()) {
            connection.setAutoCommit(true);
        }
    }

    private void begin() throws SQLException {
        if (dialect.capabilities().transactionalDdl() && connection.getAutoCommit()) {
            connection.setAutoCommit(false);
        }
        if (statementTimeout != null) {
            dialect.statementTimeout(connection, statementTimeout);
        }
    }

    /** The auto-commit round trip ends the transaction on every adapter. */
    private void commit() throws SQLException {
        if (!connection.getAutoCommit()) {
            connection.commit();
            connection.setAutoCommit(true);
        }
        committed |= created;
    }
}
