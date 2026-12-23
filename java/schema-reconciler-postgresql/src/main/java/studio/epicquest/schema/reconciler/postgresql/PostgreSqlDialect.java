package studio.epicquest.schema.reconciler.postgresql;

import java.sql.Connection;
import java.sql.DatabaseMetaData;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Statement;
import java.time.Duration;
import java.util.Collections;
import java.util.EnumSet;
import java.util.IdentityHashMap;
import java.util.Map;
import java.util.List;
import java.util.Locale;
import java.util.Set;
import java.util.concurrent.ThreadLocalRandom;
import java.util.regex.Pattern;
import studio.epicquest.schema.reconciler.ConfigurationException;
import studio.epicquest.schema.reconciler.DesiredStateException;
import studio.epicquest.schema.reconciler.LockTimeoutException;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.SchemaObject;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.postgresql.internal.PgCatalog;
import studio.epicquest.schema.reconciler.postgresql.internal.PgIdentifiers;
import studio.epicquest.schema.reconciler.postgresql.internal.PgProof;
import studio.epicquest.schema.reconciler.postgresql.internal.PgRender;
import studio.epicquest.schema.reconciler.postgresql.internal.PgScriptCheck;
import studio.epicquest.schema.reconciler.postgresql.internal.PgSql;
import studio.epicquest.schema.reconciler.spi.Dialect;
import studio.epicquest.schema.reconciler.spi.DialectCapabilities;
import studio.epicquest.schema.reconciler.spi.RenderOptions;

/**
 * The PostgreSQL dialect of spec Appendix A — the reference implementation.
 * Supports PostgreSQL 14 and later.
 */
public final class PostgreSqlDialect implements Dialect {

    private static final String SAVEPOINT = "rcl_scratch";
    private static final String LOCK_KEY_PREFIX = "studio.epicquest.schema.reconciler:";
    /** The session-scoped namespace lock key per pinned connection, so scratch
     *  cleanup can release script locks without releasing the run's lock. */
    private static final Map<Connection, Long> NAMESPACE_LOCKS =
            Collections.synchronizedMap(new IdentityHashMap<>());

    /** The search_path a session had before {@link #bindDeferredNamespace}. */
    private static final Map<Connection, String> SESSION_PATHS =
            Collections.synchronizedMap(new IdentityHashMap<>());

    /** The statement_timeout a session had before {@link #bindDeferredStatementTimeout}. */
    private static final Map<Connection, String> SESSION_TIMEOUTS =
            Collections.synchronizedMap(new IdentityHashMap<>());

    /** Creates the dialect — stateless, safe to share. */
    public PostgreSqlDialect() {
    }

    @Override
    public String id() {
        return "postgresql";
    }

    @Override
    public boolean supports(DatabaseMetaData metaData) throws SQLException {
        return "PostgreSQL".equals(metaData.getDatabaseProductName())
                && metaData.getDatabaseMajorVersion() >= 14;
    }

    @Override
    public DialectCapabilities capabilities() {
        final var kinds = EnumSet.allOf(ObjectKind.class);
        kinds.remove(ObjectKind.OTHER);
        return new DialectCapabilities(true, true, kinds);
    }

    // ---- A.2 locking -------------------------------------------------------

    @Override
    public void acquireLock(Connection connection, String namespace, Duration timeout)
            throws SQLException {
        try (Statement s = connection.createStatement();
             PreparedStatement lock = connection.prepareStatement(
                     "SELECT pg_advisory_lock(hashtextextended("
                             + "'" + LOCK_KEY_PREFIX + "'"
                             + " || current_database() || ':' || ?, 0))")) {
            s.execute("SET LOCAL lock_timeout = '" + millisBounded(timeout) + "ms'");
            try {
                lock.setString(1, namespace);
                lock.execute();
                try (PreparedStatement key = connection.prepareStatement(
                        "SELECT hashtextextended('" + LOCK_KEY_PREFIX + "'"
                                + " || current_database() || ':' || ?, 0)")) {
                    key.setString(1, namespace);
                    try (ResultSet rs = key.executeQuery()) {
                        rs.next();
                        NAMESPACE_LOCKS.put(connection, rs.getLong(1));
                    }
                }
            } catch (SQLException e) {
                if ("55P03".equals(e.getSQLState())) {
                    throw new LockTimeoutException("namespace '" + namespace
                            + "': lock not acquired within " + timeout, e);
                }
                throw e;
            }
            s.execute("SET LOCAL lock_timeout = DEFAULT");
        }
    }

    @Override
    public void releaseLock(Connection connection, String namespace) throws SQLException {
        try (PreparedStatement ps = connection.prepareStatement(
                "SELECT pg_advisory_unlock(hashtextextended('" + LOCK_KEY_PREFIX + "'"
                        + " || current_database() || ':' || ?, 0))")) {
            ps.setString(1, namespace);
            ps.execute();
        } finally {
            NAMESPACE_LOCKS.remove(connection);
        }
    }

    @Override
    public void bindSessionNamespace(Connection connection, String namespace) throws SQLException {
        try (Statement s = connection.createStatement()) {
            s.execute("SET LOCAL search_path = " + PgIdentifiers.quote(namespace));
            if (!PgIdentifiers.isScratchName(namespace)) {
                // a string-body SQL function may call one the plan creates
                // later, and records no dependency to order by; the scratch
                // load has already validated every body
                s.execute("SET LOCAL check_function_bodies = off");
            }
        }
    }

    @Override
    public void bindDeferredNamespace(Connection connection, String namespace)
            throws SQLException {
        try (Statement s = connection.createStatement();
                ResultSet rs = s.executeQuery("SELECT current_setting('search_path')")) {
            rs.next();
            SESSION_PATHS.put(connection, rs.getString(1));
        }
        setSessionSetting(connection, "search_path", PgIdentifiers.quote(namespace));
    }

    @Override
    public void unbindDeferredNamespace(Connection connection) throws SQLException {
        final var path = SESSION_PATHS.remove(connection);
        if (path != null) {
            setSessionSetting(connection, "search_path", path);
        }
    }

    private static void setSessionSetting(Connection connection, String name, String value)
            throws SQLException {
        try (PreparedStatement ps = connection.prepareStatement("SELECT set_config(?, ?, false)")) {
            ps.setString(1, name);
            ps.setString(2, value);
            ps.execute();
        }
    }

    /** An enum label another change uses must be committed first (A.6). */
    @Override
    public boolean commitsFirst(PlannedChange change, List<PlannedChange> applying) {
        return PgRender.addsUsedLabel(change, applying);
    }

    /** A column's type cannot change under what uses it (A.6). */
    @Override
    public boolean mustRebuildAround(PlannedChange change, ObjectId dependent) {
        return PgRender.mustRebuildAround(change, dependent);
    }

    /** Detaching a partition keeps its rows, indexes and grants (A.6). */
    @Override
    public boolean keepsObject(PlannedChange change) {
        return PgRender.detaches(change);
    }

    @Override
    public boolean supportsDdlLockTimeout() {
        return true;
    }

    @Override
    public void ddlLockTimeout(Connection connection, Duration timeout) throws SQLException {
        try (Statement s = connection.createStatement()) {
            s.execute("SET LOCAL lock_timeout = '" + millisBounded(timeout) + "ms'");
        }
    }

    @Override
    public boolean isLockTimeout(SQLException error) {
        return "55P03".equals(error.getSQLState());
    }

    @Override
    public void statementTimeout(Connection connection, Duration timeout) throws SQLException {
        try (Statement s = connection.createStatement()) {
            s.execute("SET LOCAL statement_timeout = '" + millisBounded(timeout) + "ms'");
        }
    }

    @Override
    public void bindDeferredStatementTimeout(Connection connection, Duration timeout) throws SQLException {
        try (Statement s = connection.createStatement();
                ResultSet rs = s.executeQuery("SELECT current_setting('statement_timeout')")) {
            rs.next();
            SESSION_TIMEOUTS.put(connection, rs.getString(1));
        }
        setSessionSetting(connection, "statement_timeout", millisBounded(timeout) + "ms");
    }

    @Override
    public void unbindDeferredStatementTimeout(Connection connection) throws SQLException {
        final var timeout = SESSION_TIMEOUTS.remove(connection);
        if (timeout != null) {
            setSessionSetting(connection, "statement_timeout", timeout);
        }
    }

    // ---- A.3 scratch namespace ----------------------------------------------

    @Override
    public String createScratchNamespace(Connection connection, String targetNamespace)
            throws SQLException {
        final var scratch = PgIdentifiers.scratchName(
                targetNamespace, ThreadLocalRandom.current().nextLong() & 0xFFFFFFFFFFFFL);
        try (Statement s = connection.createStatement()) {
            // a separate scratch connection arrives here with no open
            // transaction; BEGIN is required before SAVEPOINT and is a
            // harmless warning when the transaction is already open
            s.execute("BEGIN");
            s.execute("SAVEPOINT " + SAVEPOINT);
            s.execute("CREATE SCHEMA " + PgIdentifiers.quote(scratch));
        }
        return scratch;
    }

    @Override
    public void dropScratchNamespace(Connection connection, String scratchNamespace)
            throws SQLException {
        try (Statement s = connection.createStatement()) {
            try {
                s.execute("ROLLBACK TO SAVEPOINT " + SAVEPOINT);
                // the rollback undoes settings but not session advisory locks, which a
                // function the script invoked may have taken (the static check cannot
                // see through a call): release them before the connection is reused
                releaseScriptLocks(connection);
            } catch (SQLException e) {
                // the savepoint is gone: the script committed (or aborted) the
                // transaction — remove the committed schema explicitly (A.3)
                rollbackQuietly(connection);
                releaseScriptLocks(connection);
                s.execute("DROP SCHEMA IF EXISTS " + PgIdentifiers.quote(scratchNamespace)
                        + " CASCADE");
                connection.commit();
                throw new DesiredStateException("the desired script left the transaction: "
                        + "the run's savepoint is gone (" + e.getMessage() + ")", e);
            }
        }
    }


    /** Releases advisory locks a desired script took, preserving this run's
     *  namespace lock when scratch sharing the target connection. */
    private static void releaseScriptLocks(Connection connection) throws SQLException {
        final var protectedKey = NAMESPACE_LOCKS.get(connection);
        if (protectedKey == null) {
            try (Statement s = connection.createStatement()) {
                s.execute("SELECT pg_advisory_unlock_all()");
            }
            return;
        }
        record Held(long key, int subid, int key1, int key2) { }
        final var held = new java.util.ArrayList<Held>();
        try (Statement s = connection.createStatement();
                ResultSet rs = s.executeQuery(
                        "SELECT ((classid::integer::bigint << 32) | (objid::integer::bigint & 4294967295)) AS key,"
                                + " objsubid, classid::integer AS key1, objid::integer AS key2"
                                + " FROM pg_locks WHERE locktype = 'advisory'"
                                + " AND pid = pg_backend_pid()")) {
            while (rs.next()) {
                held.add(new Held(rs.getLong("key"), rs.getInt("objsubid"),
                        rs.getInt("key1"), rs.getInt("key2")));
            }
        }
        for (final var lock : held) {
            if (lock.subid() == 1) {
                if (lock.key() == protectedKey) {
                    continue;
                }
                try (PreparedStatement ps = connection.prepareStatement(
                        "SELECT pg_advisory_unlock(?)")) {
                    ps.setLong(1, lock.key());
                    ps.execute();
                }
            } else if (lock.subid() == 2) {
                try (PreparedStatement ps = connection.prepareStatement(
                        "SELECT pg_advisory_unlock(?, ?)")) {
                    ps.setInt(1, lock.key1());
                    ps.setInt(2, lock.key2());
                    ps.execute();
                }
            }
        }
    }

    // ---- A.4 script execution -----------------------------------------------

    @Override
    public void checkAccess(Connection connection, String namespace,
                            boolean createNamespace) throws SQLException {
        if (namespace != null) {
            try (PreparedStatement ps = connection.prepareStatement(
                    // a comma list means "any of", so each privilege is checked alone
                    "SELECT to_regnamespace(?),"
                            + " has_schema_privilege(current_user, to_regnamespace(?), 'USAGE')"
                            + " AND has_schema_privilege(current_user, to_regnamespace(?), 'CREATE')")) {
                // to_regnamespace parses its argument as an identifier, so
                // quote it to keep mixed-case namespaces exact
                final var quoted = PgIdentifiers.quote(namespace);
                ps.setString(1, quoted);
                ps.setString(2, quoted);
                ps.setString(3, quoted);
                try (ResultSet rs = ps.executeQuery()) {
                    rs.next();
                    if (rs.getObject(1) == null) {
                        throw new ConfigurationException("namespace '" + namespace
                                + "' does not exist on the target database");
                    }
                    if (!rs.getBoolean(2)) {
                        throw new ConfigurationException("namespace '" + namespace
                                + "': the connecting user lacks USAGE or CREATE"
                                + " on the target namespace");
                    }
                }
            }
        }
        if (createNamespace) {
            try (PreparedStatement ps = connection.prepareStatement(
                    "SELECT has_database_privilege(current_user, current_database(),"
                            + " 'CREATE')")) {
                try (ResultSet rs = ps.executeQuery()) {
                    rs.next();
                    if (!rs.getBoolean(1)) {
                        throw new ConfigurationException("the connecting user lacks"
                                + " CREATE on the database, needed for the scratch"
                                + " namespace; configure scratchDataSource to"
                                + " offload scratch creation");
                    }
                }
            }
        }
    }

    // ---- A.4 script execution -----------------------------------------------

    @Override
    public void executeScript(Connection connection, String script, String scratchNamespace)
            throws SQLException {
        final var proof = !PgIdentifiers.isScratchName(scratchNamespace);
        PgScriptCheck.check(script, scratchNamespace, proof);
        // one at a time: pgjdbc mis-splits a script that goes on after a
        // BEGIN ATOMIC body
        try (Statement s = connection.createStatement()) {
            for (final var statement : PgSql.statements(script)) {
                s.execute(statement.text());
            }
        }
        if (!proof) {
            // a proof commits, so it must not move an extension that was there before
            anchorScriptExtensions(connection, script, scratchNamespace);
        }
    }

    @Override
    public boolean supportsProof() {
        return true;
    }

    @Override
    public void createProofNamespace(Connection connection, String namespace, Connection target)
            throws SQLException {
        PgProof.create(connection, namespace, target);
    }

    @Override
    public void dropProofNamespace(Connection connection, String namespace) throws SQLException {
        PgProof.drop(connection, namespace);
    }

    @Override
    public List<Map<String, String>> readRows(Connection connection, String namespace, ObjectId table)
            throws SQLException {
        return PgProof.readRows(connection, namespace, table);
    }

    /**
     * An extension is a database-wide object anchored to a namespace; a
     * {@code CREATE EXTENSION IF NOT EXISTS} in the desired script no-ops
     * when the extension is already installed anywhere, so the scratch
     * snapshot would never see it. Relocating a relocatable pre-installed
     * extension into the scratch namespace lets the snapshot report the
     * anchored {@code EXTENSION} object — the savepoint rollback undoes the
     * relocation with everything else.
     */
    private static final Pattern CREATE_EXTENSION = Pattern
            .compile("(?i)^\\s*CREATE\\s+EXTENSION\\s+(?:IF\\s+NOT\\s+EXISTS\\s+)?"
                    + "(\"(?:[^\"]|\"\")*\"|[\\w-]+)");

    private static void anchorScriptExtensions(Connection connection, String script,
                                               String scratchNamespace) throws SQLException {
        for (final var statement : PgSql.statements(script)) {
            final var m = CREATE_EXTENSION.matcher(statement.text());
            if (!m.find()) {
                continue;
            }
            final var raw = m.group(1);
            final var name = raw.startsWith("\"")
                    ? raw.substring(1, raw.length() - 1).replace("\"\"", "\"")
                    : raw.toLowerCase(Locale.ROOT);
            try (PreparedStatement ps = connection.prepareStatement(
                    "SELECT e.extrelocatable FROM pg_extension e"
                            + " JOIN pg_namespace n ON n.oid = e.extnamespace"
                            + " WHERE e.extname = ? AND n.nspname <> ?")) {
                ps.setString(1, name);
                ps.setString(2, scratchNamespace);
                try (ResultSet rs = ps.executeQuery()) {
                    if (rs.next() && rs.getBoolean(1)) {
                        try (Statement s = connection.createStatement()) {
                            s.execute("ALTER EXTENSION " + PgIdentifiers.quote(name)
                                    + " SET SCHEMA " + PgIdentifiers.quote(scratchNamespace));
                        }
                    }
                }
            }
        }
    }

    // ---- A.5 snapshot ---------------------------------------------------------

    @Override
    public SchemaSnapshot readSnapshot(Connection connection, String namespace) throws SQLException {
        return PgCatalog.read(connection, namespace);
    }

    // ---- A.6 rendering ---------------------------------------------------------

    @Override
    public List<PlannedChange> render(Difference difference, SchemaSnapshot desired,
                                      String targetNamespace) {
        return PgRender.render(difference, desired, targetNamespace);
    }

    @Override
    public List<PlannedChange> render(Difference difference, SchemaSnapshot snapshot,
                                      String targetNamespace, RenderOptions options) {
        return PgRender.render(difference, snapshot, targetNamespace, options);
    }

    @Override
    public List<PlannedChange> renderWithActual(Difference difference, SchemaSnapshot desired,
                                                SchemaSnapshot actual, String targetNamespace,
                                                RenderOptions options) {
        return PgRender.renderWithActual(difference, desired, actual, targetNamespace, options);
    }

    @Override
    public List<PlannedChange> renderRename(ObjectId from, ObjectId to,
                                            SchemaSnapshot actual, SchemaSnapshot desired,
                                            String targetNamespace) {
        return PgRender.renderRename(from, to, actual, desired, targetNamespace);
    }

    @Override
    public String quoteIdentifier(String identifier) {
        return PgIdentifiers.quote(identifier);
    }

    /**
     * 6.1: the object's complete create-fragment list in {@code ${namespace}}
     * token form. {@link PgCatalog#DUMP_SQL} joins the statements with a
     * U+0000 separator — impossible in PostgreSQL text — so the split is
     * lossless; absent means folded or unrenderable. A trailing semicolon
     * (pg_get_viewdef leaves one) is dropped: the dump terminator adds it.
     */
    @Override
    public List<String> dumpStatements(SchemaObject object) {
        final var dump = object.attributes().get(PgCatalog.DUMP_SQL);
        if (dump == null) {
            return List.of();
        }
        return java.util.Arrays.stream(dump.split("\0"))
                .map(PgSql::dropTerminator)
                .toList();
    }

    @Override
    public Set<ObjectId> coveredChildren(Difference created, SchemaSnapshot desired) {
        return PgRender.coveredChildren(created, desired);
    }

    @Override
    public Set<String> nameScopes(ObjectId id) {
        return PgRender.nameScopes(id);
    }

    /** A positive duration below one millisecond must still bound the wait. */
    private static long millisBounded(Duration timeout) {
        return Math.max(1L, timeout.toMillis());
    }

    private static void rollbackQuietly(Connection connection) {
        try {
            connection.rollback();
        } catch (SQLException ignored) {
            // best effort — the connection is already on its way out
        }
    }
}
