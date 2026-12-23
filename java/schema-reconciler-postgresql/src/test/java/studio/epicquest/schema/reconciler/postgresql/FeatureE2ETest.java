package studio.epicquest.schema.reconciler.postgresql;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.junit.jupiter.api.Assumptions.assumeTrue;

import java.nio.file.Files;
import java.nio.file.Path;
import java.sql.Connection;
import java.sql.SQLException;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicLong;
import java.util.logging.Handler;
import java.util.logging.LogRecord;
import java.util.logging.Logger;
import java.util.logging.SimpleFormatter;
import java.util.regex.Pattern;
import javax.sql.DataSource;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.Test;
import studio.epicquest.schema.reconciler.ApplyException;
import studio.epicquest.schema.reconciler.Decision;
import studio.epicquest.schema.reconciler.DesiredState;
import studio.epicquest.schema.reconciler.DesiredStateException;
import studio.epicquest.schema.reconciler.MultiNamespaceReconciler;
import studio.epicquest.schema.reconciler.HookPhase;
import studio.epicquest.schema.reconciler.PlanningException;
import studio.epicquest.schema.reconciler.PolicyViolationException;
import studio.epicquest.schema.reconciler.ReconcileOutcome;
import studio.epicquest.schema.reconciler.ReconcilePolicy;
import studio.epicquest.schema.reconciler.SchemaHook;
import studio.epicquest.schema.reconciler.SchemaReconciler;
import studio.epicquest.schema.reconciler.StalePlanException;
import studio.epicquest.schema.reconciler.model.ChangeAction;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.Definition;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.DifferenceType;
import studio.epicquest.schema.reconciler.model.LockLevel;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.ReconcilePlan;
import studio.epicquest.schema.reconciler.model.SchemaObject;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.spi.RenderOptions;

/**
 * End-to-end coverage of the spec 5.5/5.6 features on a live PostgreSQL:
 * the prune policy, JSON plans and applyJson, hazard metadata, concurrent
 * index builds and rename hints — plus 3.7 multi-namespace reconcile and
 * the namespace's own nspacl/nspowner objects (A.5).
 */
class FeatureE2ETest {

    private static final AtomicLong SEQUENCE = new AtomicLong();
    private static final String RUN_ID = Long.toHexString(System.nanoTime());

    private final DataSource ds = PgTestDatabase.dataSource();
    private final PostgreSqlDialect dialect = new PostgreSqlDialect();

    @AfterAll
    static void stopDatabase() {
        PgTestDatabase.stop();
    }

    private String namespace() throws SQLException {
        final var name = "feat_" + RUN_ID + "_" + SEQUENCE.incrementAndGet();
        PgTestDatabase.execute(ds, "CREATE SCHEMA " + dialect.quoteIdentifier(name));
        return name;
    }

    private void drop(String ns) {
        try {
            PgTestDatabase.execute(ds, "DROP SCHEMA " + dialect.quoteIdentifier(ns)
                    + " CASCADE");
        } catch (SQLException ignored) {
            // cleanup best effort
        }
    }

    private void execute(String sql) throws SQLException {
        PgTestDatabase.execute(ds, sql);
    }

    private String q(String ns, String name) {
        return dialect.quoteIdentifier(ns) + "." + dialect.quoteIdentifier(name);
    }

    private SchemaReconciler.Builder reconciler(String ns, String script) {
        return reconciler(ns, script, ReconcilePolicy.defaults());
    }

    private SchemaReconciler.Builder reconciler(String ns, String script,
                                                ReconcilePolicy policy) {
        return SchemaReconciler.builder().dataSource(ds).namespace(ns)
                .desiredState(DesiredState.ofScript(script)).dialect(dialect)
                .policy(policy);
    }

    private boolean tableExists(String ns, String name) throws SQLException {
        try (Connection c = ds.getConnection();
                var s = c.createStatement();
                var rs = s.executeQuery("SELECT to_regclass('"
                        + dialect.quoteIdentifier(ns) + "."
                        + dialect.quoteIdentifier(name) + "') IS NOT NULL")) {
            rs.next();
            return rs.getBoolean(1);
        }
    }

    private boolean columnExists(String ns, String table, String column)
            throws SQLException {
        try (Connection c = ds.getConnection();
                var s = c.createStatement();
                var rs = s.executeQuery("SELECT EXISTS (SELECT 1 FROM pg_attribute a"
                        + " JOIN pg_class r ON r.oid = a.attrelid"
                        + " JOIN pg_namespace n ON n.oid = r.relnamespace"
                        + " WHERE n.nspname = '" + ns + "' AND r.relname = '" + table + "'"
                        + " AND a.attname = '" + column + "' AND NOT a.attisdropped)")) {
            rs.next();
            return rs.getBoolean(1);
        }
    }


    private boolean indexValid(String ns, String name) throws SQLException {
        try (Connection c = ds.getConnection();
                var ps = c.prepareStatement("SELECT i.indisvalid FROM pg_index i"
                        + " JOIN pg_class x ON x.oid = i.indexrelid"
                        + " JOIN pg_namespace n ON n.oid = x.relnamespace"
                        + " WHERE n.nspname = ? AND x.relname = ?")) {
            ps.setString(1, ns);
            ps.setString(2, name);
            try (var rs = ps.executeQuery()) {
                return rs.next() && rs.getBoolean(1);
            }
        }
    }

    /** True when this run's session advisory lock is free; a successful try is
     *  released before returning so the probe itself leaves no lock behind. */
    private boolean namespaceLockAvailable(String ns) throws SQLException {
        final var keySql = "hashtextextended('studio.epicquest.schema.reconciler:'"
                + " || current_database() || ':' || ?, 0)";
        try (Connection c = ds.getConnection()) {
            final boolean available;
            try (var ps = c.prepareStatement(
                    "SELECT pg_try_advisory_lock(" + keySql + ")")) {
                ps.setString(1, ns);
                try (var rs = ps.executeQuery()) {
                    rs.next();
                    available = rs.getBoolean(1);
                }
            }
            if (available) {
                try (var ps = c.prepareStatement(
                        "SELECT pg_advisory_unlock(" + keySql + ")")) {
                    ps.setString(1, ns);
                    ps.execute();
                }
            }
            return available;
        }
    }

    // ---- 5.5 prune --------------------------------------------------------

    @Test
    void pruneDropsAnUnexpectedTable() throws Exception {
        final var ns = namespace();
        try {
            PgTestDatabase.execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".keep (id int); CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".stray (id int)");
            final var script = "CREATE TABLE ${namespace}.keep (id int)";
            final var policy = ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY);
            final var report = reconciler(ns, script, policy).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertFalse(tableExists(ns, "stray"));
            assertTrue(report.applied().stream().anyMatch(c ->
                    c.action() == ChangeAction.DROP
                            && c.target().kind() == ObjectKind.TABLE
                            && c.target().name().equals("stray")
                            && c.safety() == ChangeSafety.DESTRUCTIVE));
        } finally {
            drop(ns);
        }
    }

    @Test
    void pruneRendersDropColumnForAnUnexpectedColumnOnAnExpectedTable()
            throws Exception {
        final var ns = namespace();
        try {
            PgTestDatabase.execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".t (a int, b text)");
            final var script = "CREATE TABLE ${namespace}.t (a int)";
            final var policy = ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY);
            final var report = reconciler(ns, script, policy).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertFalse(columnExists(ns, "t", "b"));
            final var drop = report.applied().stream()
                    .filter(c -> c.action() == ChangeAction.DROP
                            && c.target().kind() == ObjectKind.COLUMN)
                    .findFirst().orElseThrow();
            assertTrue(drop.statements().get(0).contains("DROP COLUMN"),
                    drop.statements().get(0));
        } finally {
            drop(ns);
        }
    }

    @Test
    void withoutPruneAnUnexpectedTableIsOnlyReported() throws Exception {
        final var ns = namespace();
        try {
            PgTestDatabase.execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".stray (id int)");
            final var script = "CREATE TABLE ${namespace}.keep (id int)";
            final var report = reconciler(ns, script).build().reconcile();
            assertTrue(tableExists(ns, "stray"));
            assertTrue(report.unexpected().stream()
                    .anyMatch(d -> d.id().name().equals("stray")));
        } finally {
            drop(ns);
        }
    }

    // ---- machine-readable plans ---------------------------------------------

    @Test
    void toJsonRoundTripsAndApplyJsonApplies() throws Exception {
        final var ns = namespace();
        try {
            final var script = "CREATE TABLE ${namespace}.t (id int)";
            final var plan = reconciler(ns, script).build().plan();
            final var json = plan.toJson();
            final var restored = ReconcilePlan.fromJson(json);
            assertEquals(json, restored.toJson());
            final var report = reconciler(ns, script).build().applyJson(json);
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertTrue(tableExists(ns, "t"));
        } finally {
            drop(ns);
        }
    }

    @Test
    void applyJsonRejectsAStalePlan() throws Exception {
        final var ns = namespace();
        try {
            final var script = "CREATE TABLE ${namespace}.t (id int)";
            final var plan = reconciler(ns, script).build().plan();
            PgTestDatabase.execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".later (id int)");
            assertThrows(StalePlanException.class,
                    () -> reconciler(ns, script).build().applyJson(plan.toJson()));
        } finally {
            drop(ns);
        }
    }

    @Test
    void fromJsonRejectsMalformedInput() {
        assertThrows(IllegalArgumentException.class,
                () -> ReconcilePlan.fromJson("not json"));
        assertThrows(IllegalArgumentException.class,
                () -> ReconcilePlan.fromJson("{}"));
    }

    // ---- 5.6 concurrent indexes ----------------------------------------------

    @Test
    void concurrentIndexesEmitsCreateIndexConcurrentlyNonTransactionally()
            throws Exception {
        final var ns = namespace();
        try {
            final var script = "CREATE TABLE ${namespace}.t (id int);"
                    + " CREATE INDEX i ON ${namespace}.t (id)";
            final var report = reconciler(ns, script)
                    .concurrentIndexes(true).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            final var index = report.applied().stream()
                    .filter(c -> c.target().kind() == ObjectKind.INDEX)
                    .findFirst().orElseThrow();
            assertTrue(index.nonTransactional());
            assertEquals(LockLevel.SHARE_UPDATE_EXCLUSIVE,
                    index.hazard().lockLevel());
            assertTrue(index.statements().get(0).contains("INDEX CONCURRENTLY"),
                    index.statements().get(0));
            assertEquals(ReconcileOutcome.UP_TO_DATE, reconciler(ns, script)
                    .concurrentIndexes(true).build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void anIndexOnAPartitionedParentStaysTransactional() throws Exception {
        final var ns = namespace();
        try {
            final var script = "CREATE TABLE p (id int) PARTITION BY RANGE (id);"
                    + " CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (1) TO (10);"
                    + " CREATE INDEX i ON p (id)";
            final var report = reconciler(ns, script).concurrentIndexes(true)
                    .build().reconcile();
            final var index = report.applied().stream()
                    .filter(c -> c.target().kind() == ObjectKind.INDEX)
                    .findFirst().orElseThrow();
            assertFalse(index.nonTransactional());
            assertFalse(index.statements().get(0).contains("CONCURRENTLY"));
            assertEquals(ReconcileOutcome.UP_TO_DATE, reconciler(ns, script)
                    .concurrentIndexes(true).build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void concurrentIndexesOffKeepsPlainCreateIndex() throws Exception {
        final var ns = namespace();
        try {
            final var script = "CREATE TABLE ${namespace}.t (id int);"
                    + " CREATE INDEX i ON ${namespace}.t (id)";
            final var report = reconciler(ns, script).build().reconcile();
            final var index = report.applied().stream()
                    .filter(c -> c.target().kind() == ObjectKind.INDEX)
                    .findFirst().orElseThrow();
            assertFalse(index.nonTransactional());
            assertFalse(index.statements().get(0).contains("CONCURRENTLY"));
        } finally {
            drop(ns);
        }
    }


    @Test
    void anInvalidIndexIsDetectedAsDriftedAndRebuiltConcurrently() throws Exception {
        final var ns = namespace();
        try {
            final var qNs = dialect.quoteIdentifier(ns);
            PgTestDatabase.execute(ds, "CREATE TABLE " + qNs + ".t (x int);"
                    + " INSERT INTO " + qNs + ".t VALUES (1), (1)");
            assertThrows(SQLException.class, () -> PgTestDatabase.execute(ds,
                    "CREATE UNIQUE INDEX CONCURRENTLY idx ON " + qNs + ".t (x)"));
            assertFalse(indexValid(ns, "idx"),
                    "the failed concurrent build must leave an invalid index");
            // make the unique build possible again; the invalid index itself
            // does not enforce anything
            PgTestDatabase.execute(ds, "DELETE FROM " + qNs + ".t WHERE ctid IN"
                    + " (SELECT ctid FROM " + qNs + ".t LIMIT 1)");

            final var script = "CREATE TABLE ${namespace}.t (x int);"
                    + " CREATE UNIQUE INDEX idx ON ${namespace}.t (x)";
            final var plan = reconciler(ns, script).concurrentIndexes(true)
                    .build().plan();
            final var difference = plan.differences().stream()
                    .filter(d -> d.id().kind() == ObjectKind.INDEX
                            && d.id().name().equals("idx"))
                    .findFirst().orElseThrow();
            assertEquals(DifferenceType.DRIFTED, difference.type());

            final var report = reconciler(ns, script).concurrentIndexes(true)
                    .build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertTrue(report.applied().stream().anyMatch(c ->
                    c.target().kind() == ObjectKind.INDEX
                            && c.action() == ChangeAction.DROP
                            && c.nonTransactional()));
            assertTrue(report.applied().stream().anyMatch(c ->
                    c.target().kind() == ObjectKind.INDEX
                            && c.action() == ChangeAction.CREATE
                            && c.nonTransactional()));
            assertTrue(indexValid(ns, "idx"));
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, script).concurrentIndexes(true)
                            .build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void theSessionAdvisoryLockSurvivesTheConcurrentIndexCommit() throws Exception {
        final var ns = namespace();
        try {
            final var availableDuringConcurrentPhase = new AtomicBoolean(true);
            final var observed = new AtomicBoolean();
            final var script = "CREATE TABLE ${namespace}.t (id int);"
                    + " CREATE INDEX i ON ${namespace}.t (id)";
            final var report = reconciler(ns, script)
                    .concurrentIndexes(true)
                    .listener(new studio.epicquest.schema.reconciler.ReconcileListener() {
                        @Override
                        public void applying(PlannedChange change) {
                            if (change.target().kind() == ObjectKind.INDEX
                                    && change.action() == ChangeAction.CREATE
                                    && change.nonTransactional()) {
                                try {
                                    availableDuringConcurrentPhase.set(
                                            namespaceLockAvailable(ns));
                                    observed.set(true);
                                } catch (SQLException e) {
                                    throw new RuntimeException(e);
                                }
                            }
                        }
                    })
                    .build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertTrue(observed.get(), "the deferred index create was not observed");
            assertFalse(availableDuringConcurrentPhase.get(),
                    "the namespace lock must still be held after the intermediate commit");
            assertTrue(namespaceLockAvailable(ns),
                    "the namespace lock must be released when the run ends");
        } finally {
            drop(ns);
        }
    }

    // ---- 5.5.1 rename hints ---------------------------------------------------

    @Test
    void builderRenameTurnsADropCreateIntoAlterRename() throws Exception {
        final var ns = namespace();
        try {
            PgTestDatabase.execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".old (id int)");
            final var script = "CREATE TABLE ${namespace}.new (id int)";
            final var report = reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.TABLE, "old"),
                            new ObjectId(ObjectKind.TABLE, "new"))
                    .build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertTrue(tableExists(ns, "new"));
            assertFalse(tableExists(ns, "old"));
            assertTrue(report.applied().stream().anyMatch(c ->
                    c.action() == ChangeAction.ALTER
                            && c.statements().get(0).contains("RENAME TO")));
            assertEquals(ReconcileOutcome.UP_TO_DATE, reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.TABLE, "old"),
                            new ObjectId(ObjectKind.TABLE, "new"))
                    .build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void aColumnRenameBringsItsAutomaticNamesAlongAndIdsGoOn() throws Exception {
        renameAndInsert("CREATE TABLE a (id serial, v int)",
                "-- @reconciler rename COLUMN a.id -> ident\nCREATE TABLE a (ident serial, v int)", "a", "ident");
    }

    @Test
    void aTableRenameBringsItsAutomaticNamesAlongAndIdsGoOn() throws Exception {
        renameAndInsert("CREATE TABLE a (id serial PRIMARY KEY, v int)",
                "-- @reconciler rename TABLE a -> b\nCREATE TABLE b (id serial PRIMARY KEY, v int)", "b", "id");
    }

    @Test
    void aTableRenameNamesTheHintForAnAutomaticNameWithAnotherDefinition() throws Exception {
        final var ns = namespace();
        try {
            reconciler(ns, "CREATE TABLE a (id int PRIMARY KEY, v int NOT NULL)").build().reconcile();
            final var renamed = reconciler(ns, "-- @reconciler rename TABLE a -> b\n"
                    + "CREATE TABLE b (id int, v int, PRIMARY KEY (id, v))").build();
            final var e = assertThrows(PlanningException.class, renamed::plan);
            assertTrue(e.getMessage().endsWith(
                    "add \"-- @reconciler rename PRIMARY_KEY a.a_pkey -> b.b_pkey\""), e.getMessage());
        } finally {
            drop(ns);
        }
    }

    private static String sequenced(String table, boolean owned) {
        return (owned ? "CREATE TABLE $t (id serial, v int)" : "CREATE SEQUENCE $t_id_seq AS integer;"
                + " CREATE TABLE $t (id int NOT NULL DEFAULT nextval('$t_id_seq'), v int)").replace("$t", table);
    }

    @Test
    void aTableRenameNamesTheHintForASequenceThatItsColumnDoesNotOwn() throws Exception {
        final var policy = ReconcilePolicy.defaults().withDestructive(Decision.APPLY);
        for (final var owned : List.of(List.of(true, false), List.of(false, true), List.of(false, false))) {
            for (final var answer : Map.of("rename SEQUENCE a_id_seq -> b_id_seq", 3,
                    "retire SEQUENCE a_id_seq", 1).entrySet()) {
                final var ns = namespace();
                try {
                    reconciler(ns, sequenced("a", owned.get(0))).build().reconcile();
                    execute("INSERT INTO " + q(ns, "a") + " (v) VALUES (1), (2)");
                    final var after = sequenced("b", owned.get(1));
                    final var script = "-- @reconciler rename TABLE a -> b\n" + after;
                    final var e = assertThrows(PlanningException.class, reconciler(ns, script).build()::plan);
                    assertTrue(e.getMessage().endsWith(
                            "add \"-- @reconciler rename SEQUENCE a_id_seq -> b_id_seq\""), e.getMessage());
                    reconciler(ns, "-- @reconciler " + answer.getKey() + "\n" + script, policy).build().reconcile();
                    assertEquals(ReconcileOutcome.UP_TO_DATE,
                            reconciler(ns, after).build().reconcile().outcome());
                    try (var c = ds.getConnection(); var s = c.createStatement(); var rs = s.executeQuery(
                            "INSERT INTO " + q(ns, "b") + " (v) VALUES (3) RETURNING id")) {
                        rs.next();
                        assertEquals(answer.getValue(), rs.getInt(1), answer.getKey());
                    }
                } finally {
                    drop(ns);
                }
            }
        }
    }

    private void renameAndInsert(String before, String script, String table, String column) throws Exception {
        final var ns = namespace();
        try {
            reconciler(ns, before).build().reconcile();
            execute("INSERT INTO " + q(ns, "a") + " (v) VALUES (1), (2)");
            assertEquals(ReconcileOutcome.RECONCILED, reconciler(ns, script).build().reconcile().outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE, reconciler(ns, script).build().reconcile().outcome());
            try (var c = ds.getConnection(); var s = c.createStatement();
                    var rs = s.executeQuery("INSERT INTO " + q(ns, table) + " (v) VALUES (3) RETURNING "
                            + column)) {
                assertTrue(rs.next());
                assertEquals(3, rs.getInt(1));
            }
        } finally {
            drop(ns);
        }
    }

    @Test
    void aRenamedIndexThatAlsoChangesKeepsACommentTheScriptDoesNotHave() throws Exception {
        for (final var c : Map.of(
                "-- @reconciler rename INDEX t.i -> j\nCREATE TABLE t (a int, b int); CREATE INDEX j ON t (a, b)", "j",
                "-- @reconciler rename TABLE t -> u\nCREATE TABLE u (a int, b int); CREATE INDEX i ON u (a, b)", "i")
                .entrySet()) {
            final var ns = namespace();
            try {
                reconciler(ns, "CREATE TABLE t (a int, b int); CREATE INDEX i ON t (a);"
                        + " COMMENT ON INDEX i IS 'kept'").build().reconcile();
                assertEquals(ReconcileOutcome.RECONCILED, reconciler(ns, c.getKey()).build().reconcile().outcome());
                try (var connection = ds.getConnection(); var s = connection.createStatement();
                        var rs = s.executeQuery("SELECT obj_description('" + q(ns, c.getValue()) + "'::regclass)")) {
                    assertTrue(rs.next());
                    assertEquals("kept", rs.getString(1));
                }
            } finally {
                drop(ns);
            }
        }
    }

    @Test
    void textsThatNameARenamedTableAreChangedWithIt() throws Exception {
        final var ns = namespace();
        final var after = "-- @reconciler rename TABLE a -> b\n-- @reconciler rename ROUTINE f() -> g()\n"
                + "CREATE TABLE b (id int); COMMENT ON TABLE b IS 'see ${namespace}.b';"
                + " CREATE FUNCTION g() RETURNS bigint LANGUAGE sql AS 'SELECT count(*) FROM ${namespace}.b'";
        try {
            reconciler(ns, "CREATE TABLE a (id int); COMMENT ON TABLE a IS 'see ${namespace}.a';"
                    + " CREATE FUNCTION f() RETURNS bigint LANGUAGE sql AS 'SELECT count(*) FROM ${namespace}.a'").build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, reconciler(ns, after).build().reconcile().outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE, reconciler(ns, after).build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    private record ColumnRename(String before, String after, int changes) { }

    @Test
    void whatUsesARenamedColumnIsNotBuiltAgain() throws Exception {
        for (final var c : List.of(
                new ColumnRename("CREATE TABLE t (v text, \"My c\" int); CREATE INDEX i ON t (v); CREATE UNIQUE INDEX j ON t (lower(v), \"My c\") WHERE v <> 'v'",
                        "-- @reconciler rename COLUMN t.v -> \"$w\"\n-- @reconciler rename COLUMN t.\"My c\" -> c\nCREATE TABLE t (\"$w\" text, c int); CREATE INDEX i ON t (\"$w\"); CREATE UNIQUE INDEX j ON t (lower(\"$w\"), c) WHERE \"$w\" <> 'v'", 2),
                new ColumnRename("CREATE TABLE t (v int, k int, r int4range, CONSTRAINT p PRIMARY KEY (v), CONSTRAINT u UNIQUE (k, v), CONSTRAINT c CHECK (v > 0), CONSTRAINT x EXCLUDE USING gist (r WITH &&)); CREATE TABLE s (v int, CONSTRAINT f FOREIGN KEY (v) REFERENCES t (v))",
                        "-- @reconciler rename COLUMN t.v -> w\n-- @reconciler rename COLUMN t.r -> q\nCREATE TABLE t (w int, k int, q int4range, CONSTRAINT p PRIMARY KEY (w), CONSTRAINT u UNIQUE (k, w), CONSTRAINT c CHECK (w > 0), CONSTRAINT x EXCLUDE USING gist (q WITH &&)); CREATE TABLE s (v int, CONSTRAINT f FOREIGN KEY (v) REFERENCES t (w))", 2),
                new ColumnRename("CREATE TABLE t (btree int); CREATE INDEX i ON t (btree)",
                        "-- @reconciler rename COLUMN t.btree -> b\nCREATE TABLE t (b int); CREATE INDEX i ON t (b)", 1),
                new ColumnRename("CREATE TABLE t (v int, g int GENERATED ALWAYS AS (v * 2) STORED)",
                        "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int, g int GENERATED ALWAYS AS (w * 2) STORED)", 1),
                new ColumnRename("CREATE TABLE t (v int, k int) PARTITION BY RANGE (v); CREATE TABLE p PARTITION OF t FOR VALUES FROM (0) TO (9) PARTITION BY LIST (k); CREATE TABLE q PARTITION OF p FOR VALUES IN (1); CREATE INDEX i ON p (k, v)",
                        "-- @reconciler rename COLUMN t.v -> w\n-- @reconciler rename COLUMN t.k -> l\nCREATE TABLE t (w int, l int) PARTITION BY RANGE (w); CREATE TABLE p PARTITION OF t FOR VALUES FROM (0) TO (9) PARTITION BY LIST (l); CREATE TABLE q PARTITION OF p FOR VALUES IN (1); CREATE INDEX i ON p (l, w)", 2),
                new ColumnRename("CREATE TABLE t (v int UNIQUE, CHECK (v > 0)); CREATE TABLE s (r int REFERENCES t (v))",
                        "-- @reconciler rename TABLE t -> u\n-- @reconciler rename COLUMN t.v -> u.w\n-- @reconciler rename UNIQUE t.t_v_key -> u.u_w_key\n-- @reconciler rename CHECK t.t_v_check -> u.u_w_check\nCREATE TABLE u (w int UNIQUE, CHECK (w > 0)); CREATE TABLE s (r int REFERENCES u (w))", 4),
                new ColumnRename("CREATE TABLE t (v int, k int); CREATE TABLE b (v int, q int); CREATE MATERIALIZED VIEW m AS SELECT v, k FROM t WHERE v > 0; CREATE UNIQUE INDEX i ON m (v); CREATE VIEW o AS SELECT m.v, b.q FROM m JOIN b ON m.v = b.v; CREATE VIEW n AS SELECT k FROM t WHERE v > 1",
                        "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int, k int); CREATE TABLE b (v int, q int); CREATE MATERIALIZED VIEW m AS SELECT w, k FROM t WHERE w > 0; CREATE UNIQUE INDEX i ON m (w); CREATE VIEW o AS SELECT m.w, b.q FROM m JOIN b ON m.w = b.v; CREATE VIEW n AS SELECT k FROM t WHERE w > 1", 3),
                new ColumnRename("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v) ON o TO PUBLIC",
                        "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int, k int); CREATE VIEW o AS SELECT w, k FROM t; GRANT SELECT (w) ON o TO PUBLIC", 3),
                new ColumnRename("CREATE TABLE t (v int); CREATE VIEW o AS SELECT s.v FROM (SELECT v FROM t) s",
                        "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int); CREATE VIEW o AS SELECT s.w FROM (SELECT w FROM t) s", 3),
                new ColumnRename("CREATE TABLE t (v int, k int); CREATE TABLE b (v int); CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN new; END'; CREATE TRIGGER g BEFORE UPDATE OF v, k ON t FOR EACH ROW WHEN (old.v <> new.v) EXECUTE FUNCTION f('v'); CREATE POLICY p ON t USING (v > 0 AND EXISTS (SELECT 1 FROM b WHERE b.v = t.v)); CREATE STATISTICS s ON k, v FROM t; CREATE STATISTICS x ON k, (k + v) FROM t",
                        "-- @reconciler rename COLUMN t.v -> a\nCREATE TABLE t (a int, k int); CREATE TABLE b (v int); CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN new; END'; CREATE TRIGGER g BEFORE UPDATE OF a, k ON t FOR EACH ROW WHEN (old.a <> new.a) EXECUTE FUNCTION f('v'); CREATE POLICY p ON t USING (a > 0 AND EXISTS (SELECT 1 FROM b WHERE b.v = t.a)); CREATE STATISTICS s ON k, a FROM t; CREATE STATISTICS x ON k, (k + a) FROM t", 1),
                new ColumnRename("CREATE TABLE t (id serial PRIMARY KEY, v int UNIQUE CHECK (v > 0) REFERENCES t (id), k int, UNIQUE (v, k)); CREATE INDEX ON t (k, v)",
                        "-- @reconciler rename TABLE t -> u\n-- @reconciler rename COLUMN t.v -> u.w\nCREATE TABLE u (id serial PRIMARY KEY, w int UNIQUE CHECK (w > 0) REFERENCES u (id), k int, UNIQUE (w, k)); CREATE INDEX ON u (k, w)", 9),
                new ColumnRename("CREATE TABLE t (v int UNIQUE)",
                        "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int UNIQUE)", 2),
                new ColumnRename("CREATE TABLE t (v int, k int); CREATE INDEX i ON t (v); CREATE INDEX j ON t (k, v)",
                        "-- @reconciler rename COLUMN t.v -> w\nCREATE TABLE t (w int, k int); CREATE UNIQUE INDEX i ON t (w); CREATE INDEX j ON t (k, w)", 3),
                new ColumnRename("CREATE TABLE t (a int, b int); CREATE STATISTICS s ON a, b FROM t",
                        "-- @reconciler rename COLUMN t.a -> z\n-- @reconciler rename STATISTICS s -> \"R\"\nCREATE TABLE t (z int, b int); CREATE STATISTICS \"R\" ON z, b FROM t", 2),
                new ColumnRename("CREATE TABLE t (a int, b int); CREATE STATISTICS t_a_b_stat (mcv) ON a, b FROM t",
                        "-- @reconciler rename COLUMN t.a -> z\nCREATE TABLE t (z int, b int); CREATE STATISTICS t_z_b_stat (mcv) ON z, b FROM t", 2),
                new ColumnRename("CREATE TABLE t (a int, b int); CREATE STATISTICS t_a_expr_stat ON a, (b + 1) FROM t",
                        "-- @reconciler rename TABLE t -> u\n-- @reconciler rename COLUMN t.a -> u.c\nCREATE TABLE u (c int, b int); CREATE STATISTICS u_c_expr_stat ON c, (b + 1) FROM u", 3))) {
            final var ns = namespace();
            try {
                reconciler(ns, c.before()).build().reconcile();
                final var applied = reconciler(ns, c.after()).build().reconcile().applied();
                assertEquals(c.changes(), applied.size(), applied::toString);
                assertEquals(ReconcileOutcome.UP_TO_DATE,
                        reconciler(ns, c.after()).build().reconcile().outcome());
            } finally {
                drop(ns);
            }
        }
    }

    private record ColumnGrants(String before, String after, boolean prune, List<String> grants) { }

    @Test
    void columnGrantsFollowARecreatedViewAndARenamedColumn() throws Exception {
        for (final var c : List.of(
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v, k) ON o TO PUBLIC",
                        "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k FROM t", false, List.of("PRIVILEGES o.k")),
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v, k) ON o TO PUBLIC",
                        "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k FROM t", true, List.of()),
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v) ON o TO PUBLIC",
                        "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k AS \"x, \"\"v\"\", v int\" FROM t", false, List.of()),
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v AS \"a \"\", b\", k FROM t; GRANT SELECT (\"a \"\", b\") ON o TO PUBLIC",
                        "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k, v AS \"a \"\", b\" FROM t", false, List.of("PRIVILEGES o.a \", b")),
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; CREATE VIEW p AS SELECT v, k FROM o; GRANT SELECT (v) ON p TO PUBLIC",
                        "CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT k FROM t; CREATE VIEW p AS SELECT k FROM o", false, List.of()),
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE MATERIALIZED VIEW o AS SELECT v, k FROM t; GRANT SELECT (v) ON o TO PUBLIC",
                        "CREATE TABLE t (v int, k int); CREATE MATERIALIZED VIEW o AS SELECT k FROM t; GRANT SELECT (k) ON o TO PUBLIC", true, List.of()),
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v, k FROM t; GRANT SELECT (v) ON o TO PUBLIC",
                        "-- @reconciler rename VIEW o -> n\nCREATE TABLE t (v int, k int); CREATE VIEW n AS SELECT v, k FROM t", true, List.of()),
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v AS o, k FROM t; GRANT SELECT (o, k) ON o TO PUBLIC",
                        "-- @reconciler rename VIEW o -> n\nCREATE TABLE t (v int, k int); CREATE VIEW n AS SELECT v AS o FROM t", false, List.of("PRIVILEGES n.o")),
                new ColumnGrants("CREATE TABLE t (v int, k int); CREATE VIEW o AS SELECT v AS o, k FROM t; GRANT SELECT (o, k) ON o TO PUBLIC",
                        "-- @reconciler rename VIEW o -> n\nCREATE TABLE t (v int, k int); CREATE VIEW n AS SELECT v AS o FROM t", true, List.of()),
                new ColumnGrants("CREATE TABLE o (o int, k int); GRANT SELECT (o) ON o TO PUBLIC; COMMENT ON COLUMN o.o IS 'c'",
                        "-- @reconciler rename COLUMN o.o -> p\nCREATE TABLE o (p int, k int)", true, List.of()))) {
            final var ns = namespace();
            final var policy = ReconcilePolicy.defaults().withDestructive(Decision.APPLY).withPrune(c.prune());
            try {
                reconciler(ns, c.before()).build().reconcile();
                reconciler(ns, c.after()).policy(policy).build().reconcile();
                final var again = reconciler(ns, c.after()).policy(policy).build().plan();
                assertEquals(List.of(), again.changes());
                assertEquals(c.grants(), again.differences().stream().map(d -> d.id().toString()).toList(), c.after());
            } finally {
                drop(ns);
            }
        }
    }

    private record Left(String before, String after, List<String> left) { }

    @Test
    void theWarningNamesOnlyUnexpectedObjectsThatAreStillThere() throws Exception {
        for (final var c : List.of(
                new Left("GRANT USAGE ON SCHEMA ${namespace} TO pg_monitor; CREATE TABLE t (v int); "
                                + "CREATE VIEW w AS SELECT 1 AS a; CREATE SEQUENCE q; "
                                + "CREATE TYPE e AS ENUM ('a'); "
                                + "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'; "
                                + "GRANT SELECT ON t, w, q TO PUBLIC; GRANT USAGE ON TYPE e TO pg_monitor; "
                                + "GRANT EXECUTE ON FUNCTION f() TO pg_monitor; CREATE TABLE gone (c int); "
                                + "CREATE VIEW s AS SELECT 1 AS a",
                        "CREATE TABLE t (v int); CREATE VIEW w AS SELECT 1 AS a; CREATE SEQUENCE q; "
                                + "CREATE TYPE e AS ENUM ('a'); "
                                + "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'", List.of("VIEW s")),
                new Left("CREATE TABLE t (v int, k int); CREATE INDEX i ON t (k); GRANT SELECT ON t TO PUBLIC",
                        "-- @reconciler rename TABLE t -> u\nCREATE TABLE u (v int, k int)", List.of("INDEX u.i")))) {
            final var ns = namespace();
            try {
                reconciler(ns, c.before()).build().reconcile();
                final var pruning = reconciler(ns, c.after()).policy(ReconcilePolicy.defaults()
                                .withPrune(true).withDestructive(Decision.APPLY))
                        .pruneFilter(id -> !Set.of("s", "i").contains(id.name())).build();
                for (final var outcome : List.of(ReconcileOutcome.RECONCILED, ReconcileOutcome.UP_TO_DATE)) {
                    assertEquals(c.left(), warnedAbout(() ->
                            assertEquals(outcome, pruning.reconcile().outcome())));
                }
            } finally {
                drop(ns);
            }
        }
    }

    /** The unexpected objects that a run warns about. */
    private static List<String> warnedAbout(Runnable run) {
        final var logger = Logger.getLogger("studio.epicquest.schema.reconciler");
        final var left = new ArrayList<String>();
        final var handler = new Handler() {
            @Override
            public void publish(LogRecord record) {
                final var message = Pattern.compile("unexpected object (.*) is not")
                        .matcher(new SimpleFormatter().formatMessage(record));
                if (message.find()) {
                    left.add(message.group(1));
                }
            }

            @Override
            public void flush() { }

            @Override
            public void close() { }
        };
        logger.addHandler(handler);
        try {
            run.run();
        } finally {
            logger.removeHandler(handler);
        }
        return left;
    }

    /** {@code changes} is 0 where the number does not matter. */
    private record IndexRename(String before, String after, String from, String to, int changes) { }

    @Test
    void aRenamedIndexIsNotBuiltAgain() throws Exception {
        for (final var c : List.of(
                new IndexRename("CREATE TABLE t (a int); CREATE INDEX i ON t (a)",
                        "-- @reconciler rename INDEX t.i -> j\nCREATE TABLE t (a int); CREATE INDEX j ON"
                                + " t (a)",
                        "i", "j", 1),
                new IndexRename("CREATE TABLE t (a int); CREATE INDEX i ON t (a)",
                        "-- @reconciler rename TABLE t -> u\n-- @reconciler rename INDEX t.i ->"
                                + " u.j\nCREATE TABLE u (a int); CREATE INDEX j ON u (a)",
                        "i", "j", 2),
                new IndexRename("CREATE TABLE t (a text); CREATE UNIQUE INDEX \"My i\" ON t (lower(a)) WHERE a"
                                + " <> 'My i'",
                        "-- @reconciler rename INDEX t.\"My i\" -> \"$j\"\nCREATE TABLE t (a text);"
                                + " CREATE UNIQUE INDEX \"$j\" ON t (lower(a)) WHERE a <> 'My i'",
                        "\"My i\"", "\"$j\"", 1),
                new IndexRename("CREATE TABLE t (a int NOT NULL); CREATE UNIQUE INDEX i ON t (a); ALTER TABLE t"
                                + " REPLICA IDENTITY USING INDEX i",
                        "-- @reconciler rename INDEX t.i -> j\nCREATE TABLE t (a int NOT NULL); CREATE"
                                + " UNIQUE INDEX j ON t (a); ALTER TABLE t REPLICA IDENTITY USING INDEX j",
                        "i", "j", 0))) {
            final var ns = namespace();
            try {
                reconciler(ns, c.before()).build().reconcile();
                final var index = oid(ns, c.from());
                final var applied = reconciler(ns, c.after()).build().reconcile().applied();
                assertEquals(index, oid(ns, c.to()), applied::toString);
                assertTrue(c.changes() == 0 || c.changes() == applied.size(), applied::toString);
                assertEquals(ReconcileOutcome.UP_TO_DATE,
                        reconciler(ns, c.after()).build().reconcile().outcome());
            } finally {
                drop(ns);
            }
        }
    }

    private long oid(String ns, String index) throws Exception {
        try (var connection = ds.getConnection(); var s = connection.createStatement();
                var rs = s.executeQuery("SELECT '\"" + ns + "\"." + index + "'::regclass::oid")) {
            assertTrue(rs.next());
            return rs.getLong(1);
        }
    }

    @Test
    void commentsAndGrantsMoveWithWhatIsRenamedAndPruneDropsThemThere() throws Exception {
        final var renamed = "-- @reconciler rename TABLE a -> b\n"
                + "-- @reconciler rename COLUMN a.v -> b.w\nCREATE TABLE b (id int, w int); CREATE INDEX i ON b (id);";
        final var pruning = ReconcilePolicy.defaults().withPrune(true);
        for (final var c : Map.of(" COMMENT ON TABLE b IS 't2'; COMMENT ON COLUMN b.w I"
                + "S 'v'; COMMENT ON INDEX i IS 'i'; GRANT SELECT ON b TO PUBLIC", 3,
                "", 6).entrySet()) {
            final var ns = namespace();
            try {
                reconciler(ns, "CREATE TABLE a (id int, v int); CREATE INDEX i ON a (id); COMMENT ON TABLE a IS 't';"
                        + " COMMENT ON COLUMN a.v IS 'v'; COMMENT ON INDEX i IS 'i'; GRANT SELECT ON a TO PUBLIC").build().reconcile();
                final var report = reconciler(ns, renamed + c.getKey(), pruning).build().reconcile();
                assertEquals(c.getValue(), report.applied().size(), () -> report.applied().toString());
                assertEquals(ReconcileOutcome.UP_TO_DATE,
                        reconciler(ns, renamed + c.getKey(), pruning).build().reconcile().outcome());
            } finally {
                drop(ns);
            }
        }
    }

    @Test
    void aRenamedColumnCanBecomeSerial() throws Exception {
        for (final var script : List.of(
                "-- @reconciler rename COLUMN a.id -> ident\nCREATE TABLE a (ident serial)",
                "-- @reconciler rename TABLE a -> b\nCREATE TABLE b (id serial)")) {
            final var ns = namespace();
            try {
                reconciler(ns, "CREATE TABLE a (id int NOT NULL)").build().reconcile();
                assertEquals(ReconcileOutcome.RECONCILED, reconciler(ns, script).build().reconcile().outcome());
                assertEquals(ReconcileOutcome.UP_TO_DATE, reconciler(ns, script).build().reconcile().outcome());
            } finally {
                drop(ns);
            }
        }
    }

    @Test
    void aTableRenameCarriesItsIndexAlong() throws Exception {
        final var ns = namespace();
        try {
            PgTestDatabase.execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".old (id int); CREATE INDEX i ON "
                    + dialect.quoteIdentifier(ns) + ".old (id)");
            final var script = "CREATE TABLE ${namespace}.new (id int);"
                    + " CREATE INDEX i ON ${namespace}.new (id)";
            final var report = reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.TABLE, "old"),
                            new ObjectId(ObjectKind.TABLE, "new"))
                    .build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            // the carried index needed no create of its own — a
            // CREATE INDEX i would collide with the renamed-away index
            assertTrue(report.applied().stream().noneMatch(c ->
                    c.action() == ChangeAction.CREATE
                            && c.target().kind() == ObjectKind.INDEX));
        } finally {
            drop(ns);
        }
    }

    @Test
    void theScriptRenameDirectiveIsPickedUp() throws Exception {
        final var ns = namespace();
        try {
            PgTestDatabase.execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".old (id int)");
            final var script = "-- @reconciler rename TABLE old -> new\n"
                    + "CREATE TABLE ${namespace}.new (id int)";
            final var report = reconciler(ns, script).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertTrue(tableExists(ns, "new"));
        } finally {
            drop(ns);
        }
    }

    @Test
    void aRenameWithDriftConvergesThroughTheFollowUpChange() throws Exception {
        final var ns = namespace();
        try {
            PgTestDatabase.execute(ds, "CREATE VIEW " + dialect.quoteIdentifier(ns)
                    + ".old AS SELECT 1 AS one");
            final var script = "CREATE VIEW ${namespace}.new AS SELECT 2 AS two";
            final var report = reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.VIEW, "old"),
                            new ObjectId(ObjectKind.VIEW, "new"))
                    .build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE, reconciler(ns, script)
                    .rename(new ObjectId(ObjectKind.VIEW, "old"),
                            new ObjectId(ObjectKind.VIEW, "new"))
                    .build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void bothSidesPresentIsAPlanningException() throws Exception {
        final var ns = namespace();
        try {
            PgTestDatabase.execute(ds, "CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".old (id int); CREATE TABLE " + dialect.quoteIdentifier(ns)
                    + ".new (id int, x int)");
            final var script = "CREATE TABLE ${namespace}.new (id int, x int)";
            assertThrows(PlanningException.class,
                    () -> reconciler(ns, script)
                            .rename(new ObjectId(ObjectKind.TABLE, "old"),
                                    new ObjectId(ObjectKind.TABLE, "new"))
                            .build().reconcile());
        } finally {
            drop(ns);
        }
    }

    // ---- 3.7 multi-namespace --------------------------------------------------

    @Test
    void multiNamespaceReconcilesTwoSchemasInOrderWithACrossSchemaFk()
            throws Exception {
        final var nsB = namespace();
        final var nsA = namespace();
        try {
            final var scriptB = "CREATE TABLE ${namespace}.customers"
                    + " (id int PRIMARY KEY)";
            // nsA.orders references nsB.customers — a foreign-schema
            // REFERENCES is a legitimate external dependency (5.8.3)
            final var scriptA = "CREATE TABLE ${namespace}.orders"
                    + " (id int PRIMARY KEY, cid int REFERENCES "
                    + dialect.quoteIdentifier(nsB) + ".customers(id))";
            final var multi = MultiNamespaceReconciler.builder()
                    .dataSource(ds).dialect(dialect)
                    .namespace(nsB, DesiredState.ofScript(scriptB))
                    .namespace(nsA, DesiredState.ofScript(scriptA))
                    .build();
            final var report = multi.reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertEquals(List.of(nsB, nsA),
                    List.copyOf(report.reports().keySet()));
            assertEquals(ReconcileOutcome.RECONCILED,
                    report.reports().get(nsB).outcome());
            assertEquals(ReconcileOutcome.RECONCILED,
                    report.reports().get(nsA).outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    multi.reconcile().outcome());

            final var plans = multi.plan();
            assertEquals(List.of(nsB, nsA), List.copyOf(plans.keySet()));
            assertTrue(plans.get(nsB).changes().isEmpty());
            assertTrue(plans.get(nsA).changes().isEmpty());

            final var dumps = multi.dump();
            assertEquals(List.of(nsB, nsA), List.copyOf(dumps.keySet()));
            assertTrue(dumps.get(nsB).contains(
                    "CREATE TABLE ${namespace}.\"customers\""),
                    dumps.get(nsB));
            assertTrue(dumps.get(nsA).contains(
                    "CREATE TABLE ${namespace}.\"orders\""),
                    dumps.get(nsA));
            // the foreign-schema reference stays literal — only the
            // reconcile unit's own namespace is neutralised
            assertTrue(dumps.get(nsA).contains(nsB + "."), dumps.get(nsA));
        } finally {
            drop(nsA);
            drop(nsB);
        }
    }

    // ---- A.5: the namespace's own acl and owner --------------------------------

    @Test
    void schemaGrantsRoundTripThroughNspacl() throws Exception {
        final var ns = namespace();
        try {
            // the default acl already grants PUBLIC USAGE, so the script
            // also declares CREATE to land a real acl row
            final var script = "GRANT USAGE, CREATE ON SCHEMA ${namespace}"
                    + " TO PUBLIC";
            final var report = reconciler(ns, script).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, script).build().reconcile().outcome());

            final var dump = SchemaReconciler.builder().dataSource(ds)
                    .namespace(ns).dialect(dialect).build().dump();
            assertTrue(dump.contains(
                    "GRANT CREATE ON SCHEMA ${namespace} TO PUBLIC;"),
                    dump);
            assertTrue(dump.contains(
                    "GRANT USAGE ON SCHEMA ${namespace} TO PUBLIC;"),
                    dump);
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, dump).build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void aSchemaGrantToANamedRoleLoadsAsTheNamespacePrivilegesObject()
            throws Exception {
        final var role = "feat_grant_" + RUN_ID;
        try (Connection c = ds.getConnection(); final var s = c.createStatement()) {
            final var rs = s.executeQuery(
                    "SELECT rolsuper OR rolcreaterole FROM pg_roles"
                            + " WHERE rolname = current_user");
            assumeTrue(rs.next() && rs.getBoolean(1),
                    "connecting role cannot create a grantee role");
            s.execute("DROP ROLE IF EXISTS " + dialect.quoteIdentifier(role));
            s.execute("CREATE ROLE " + dialect.quoteIdentifier(role));
        }
        final var ns = namespace();
        try {
            final var script = "GRANT USAGE ON SCHEMA ${namespace} TO "
                    + dialect.quoteIdentifier(role);
            final var report = reconciler(ns, script).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertTrue(report.applied().stream().anyMatch(ch ->
                    ch.target().kind() == ObjectKind.PRIVILEGES
                            && ch.target().name().equals("<namespace>")));
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, script).build().reconcile().outcome());
        } finally {
            drop(ns);
            PgTestDatabase.execute(ds,
                    "DROP ROLE " + dialect.quoteIdentifier(role));
        }
    }

    @Test
    void alterSchemaOwnerToRoundTripsThroughNspowner() throws Exception {
        final var role = "feat_owner_" + RUN_ID;
        try (Connection c = ds.getConnection(); final var s = c.createStatement()) {
            final var rs = s.executeQuery(
                    "SELECT rolsuper OR rolcreaterole FROM pg_roles"
                            + " WHERE rolname = current_user");
            assumeTrue(rs.next() && rs.getBoolean(1),
                    "connecting role cannot create a target owner role");
            String user;
            try (var u = s.executeQuery("SELECT current_user")) {
                u.next();
                user = u.getString(1);
            }
            s.execute("DROP ROLE IF EXISTS " + dialect.quoteIdentifier(role));
            s.execute("CREATE ROLE " + dialect.quoteIdentifier(role));
            // ALTER ... OWNER TO needs membership in the target role
            s.execute("GRANT " + dialect.quoteIdentifier(role) + " TO "
                    + dialect.quoteIdentifier(user));
        }
        final var ns = namespace();
        try {
            final var script = "ALTER SCHEMA ${namespace} OWNER TO "
                    + dialect.quoteIdentifier(role);
            final var report = reconciler(ns, script).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertTrue(report.applied().stream().anyMatch(ch ->
                    ch.target().kind() == ObjectKind.OWNERSHIP
                            && ch.target().name().equals("<namespace>")
                            && ch.statements().get(0).contains("OWNER TO")));
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, script).build().reconcile().outcome());
        } finally {
            drop(ns);
            PgTestDatabase.execute(ds,
                    "DROP OWNED BY " + dialect.quoteIdentifier(role)
                            + "; DROP ROLE " + dialect.quoteIdentifier(role));
        }
    }

    @Test
    void aTableGrantToAQuotedCommaContainingRoleRoundTrips() throws Exception {
        final var role = "rcl,comma_feat_" + RUN_ID;
        var created = false;
        try (Connection c = ds.getConnection(); final var s = c.createStatement()) {
            final var rs = s.executeQuery(
                    "SELECT rolsuper OR rolcreaterole FROM pg_roles"
                            + " WHERE rolname = current_user");
            assumeTrue(rs.next() && rs.getBoolean(1),
                    "connecting role cannot create the grantee role");
            s.execute("DROP ROLE IF EXISTS " + dialect.quoteIdentifier(role));
            s.execute("CREATE ROLE " + dialect.quoteIdentifier(role));
            created = true;
        }
        final var ns = namespace();
        try {
            final var script = "CREATE TABLE ${namespace}.acl_t (id int);"
                    + " GRANT SELECT ON ${namespace}.acl_t TO "
                    + dialect.quoteIdentifier(role);
            assertEquals(ReconcileOutcome.RECONCILED,
                    reconciler(ns, script).build().reconcile().outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, script).build().reconcile().outcome());

            final var dump = SchemaReconciler.builder().dataSource(ds)
                    .namespace(ns).dialect(dialect).build().dump();
            assertTrue(dump.contains("GRANT SELECT"), dump);
            assertTrue(dump.contains(dialect.quoteIdentifier(role)), dump);
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, dump).build().reconcile().outcome());
        } finally {
            drop(ns);
            if (created) {
                PgTestDatabase.execute(ds,
                        "DROP ROLE " + dialect.quoteIdentifier(role));
            }
        }
    }

    @Test
    void managedPartitionedIndexesReconcileStayTransactionalDumpAndRename() throws Exception {
        final var ns = namespace();
        try {
            final var script = "CREATE FUNCTION usage_day(timestamptz) RETURNS date"
                    + " LANGUAGE sql IMMUTABLE AS $$ SELECT $1::date $$;"
                    + " CREATE TABLE usage_records (tenant_account_id bigint,"
                    + " created_at timestamptz NOT NULL,"
                    + " CONSTRAINT usage_records_pkey PRIMARY KEY (created_at, tenant_account_id),"
                    + " CONSTRAINT usage_records_tenant_key UNIQUE (tenant_account_id, created_at))"
                    + " PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE usage_records_p2026_11 PARTITION OF usage_records"
                    + " FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');"
                    + " CREATE INDEX usage_records_tenant_idx ON usage_records (tenant_account_id)"
                    + " WHERE tenant_account_id IS NOT NULL;"
                    + " CREATE UNIQUE INDEX usage_records_tenant_created_uq"
                    + " ON usage_records (tenant_account_id, created_at);"
                    + " CREATE INDEX usage_records_day_idx ON usage_records (usage_day(created_at));"
                    + " COMMENT ON INDEX usage_records_tenant_idx IS 'tenant index'";
            final var first = reconciler(ns, script).concurrentIndexes(true)
                    .build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, first.outcome());
            final var indexCreates = first.applied().stream()
                    .filter(c -> c.target().kind() == ObjectKind.INDEX).toList();
            assertTrue(indexCreates.size() >= 2, first.applied().toString());
            assertTrue(indexCreates.stream().allMatch(c -> !c.nonTransactional()
                    && c.statements().stream().noneMatch(sql -> sql.contains("CONCURRENTLY"))));
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, script).build().reconcile().outcome());
            final var dump = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .dialect(dialect).build().dump();
            assertTrue(dump.contains("CREATE INDEX usage_records_tenant_idx ON ${namespace}.usage_records"), dump);
            assertFalse(dump.contains("ON ONLY"), dump);

            final var renamed = script.replace("usage_records_tenant_idx",
                    "usage_records_tenant_new_idx")
                    + "\n-- @reconciler rename INDEX usage_records.usage_records_tenant_idx -> usage_records_tenant_new_idx";
            final var rename = reconciler(ns, renamed).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, rename.outcome());
            assertTrue(rename.applied().stream().anyMatch(c ->
                    c.action() == ChangeAction.ALTER
                            && c.target().kind() == ObjectKind.INDEX
                            && c.target().name().equals("usage_records_tenant_new_idx")),
                    rename.applied().toString());
            assertTrue(tableExists(ns, "usage_records_tenant_new_idx"));
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, renamed).build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void anInvalidOnOnlyPartitionedIndexRecoversToValid() throws Exception {
        final var ns = namespace();
        try {
            final var base = "CREATE TABLE usage_records (tenant_account_id bigint,"
                    + " created_at timestamptz NOT NULL) PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE usage_records_p2026_11 PARTITION OF usage_records"
                    + " FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');";
            final var invalid = base + " CREATE INDEX usage_records_tenant_idx"
                    + " ON ONLY usage_records (tenant_account_id)";
            assertEquals(ReconcileOutcome.RECONCILED,
                    reconciler(ns, invalid).build().reconcile().outcome());
            assertFalse(indexValid(ns, "usage_records_tenant_idx"));
            final var valid = base + " CREATE INDEX usage_records_tenant_idx"
                    + " ON usage_records (tenant_account_id)";
            assertEquals(ReconcileOutcome.RECONCILED,
                    reconciler(ns, valid).build().reconcile().outcome());
            assertTrue(indexValid(ns, "usage_records_tenant_idx"));
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, valid).build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void externalPartitionsCoexistThroughReconcilePlanApplyDumpAndPrune() throws Exception {
        final var ns = namespace();
        try {
            final var base = "CREATE TABLE usage_records (tenant_account_id bigint,"
                    + " created_at timestamptz NOT NULL) PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE usage_records_default PARTITION OF usage_records DEFAULT";
            final var policy = ReconcilePolicy.defaults()
                    .withDestructive(Decision.APPLY).withPrune(true);
            final var builder = reconciler(ns, base, policy)
                    .externalPartitions("usage_records", "usage_records_p");
            assertEquals(ReconcileOutcome.RECONCILED, builder.build().reconcile().outcome());
            final var qNs = dialect.quoteIdentifier(ns);
            PgTestDatabase.execute(ds, "CREATE TABLE " + qNs
                    + ".usage_records_p2026_11 PARTITION OF " + qNs
                    + ".usage_records FOR VALUES FROM ('2026-11-01') TO ('2026-12-01')");
            final var upToDate = reconciler(ns, base, policy)
                    .externalPartitions("usage_records", "usage_records_p").build().reconcile();
            assertEquals(ReconcileOutcome.UP_TO_DATE, upToDate.outcome());
            assertTrue(upToDate.unexpected().isEmpty(), upToDate.unexpected().toString());

            final var withIndex = base + "; CREATE INDEX usage_records_tenant_idx"
                    + " ON usage_records (tenant_account_id)";
            final var plan = reconciler(ns, withIndex, policy)
                    .externalPartitions("usage_records", "usage_records_p").build().plan();
            PgTestDatabase.execute(ds, "CREATE TABLE " + qNs
                    + ".usage_records_p2026_12 PARTITION OF " + qNs
                    + ".usage_records FOR VALUES FROM ('2026-12-01') TO ('2027-01-01')");
            assertEquals(ReconcileOutcome.RECONCILED, reconciler(ns, withIndex, policy)
                    .externalPartitions("usage_records", "usage_records_p")
                    .build().apply(plan).outcome());
            final var dump = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .dialect(dialect).externalPartitions("usage_records", "usage_records_p")
                    .build().dump();
            assertFalse(dump.contains("usage_records_p2026_"), dump);
            assertTrue(dump.contains("usage_records_default"), dump);
        } finally {
            drop(ns);
        }
    }

    @Test
    void retireDropsTargetedConstraintAndPruneFilterProtectsMigrationTableTree() throws Exception {
        final var ns = namespace();
        try {
            final var qNs = dialect.quoteIdentifier(ns);
            PgTestDatabase.execute(ds, "CREATE TABLE " + qNs + ".router_models"
                    + " (id bigint PRIMARY KEY, slug text NOT NULL, tenant_id bigint NOT NULL);"
                    + " ALTER TABLE " + qNs + ".router_models"
                    + " ADD CONSTRAINT router_models_slug_key UNIQUE (slug);"
                    + " CREATE TABLE " + qNs + ".goose_db_version"
                    + " (id bigserial PRIMARY KEY, version bigint NOT NULL)");
            final var script = "CREATE TABLE router_models (id bigint PRIMARY KEY,"
                    + " slug text NOT NULL, tenant_id bigint NOT NULL,"
                    + " CONSTRAINT router_models_global_slug_uq UNIQUE (slug),"
                    + " CONSTRAINT router_models_tenant_slug_uq UNIQUE (tenant_id, slug));"
                    + "\n-- @reconciler retire UNIQUE router_models.router_models_slug_key";
            final var report = reconciler(ns, script).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            assertTrue(report.applied().stream().anyMatch(c ->
                    c.action() == ChangeAction.DROP
                            && c.target().kind() == ObjectKind.UNIQUE
                            && c.target().name().equals("router_models_slug_key")
                            && c.reason().contains("retired")), report.applied().toString());
            assertTrue(tableExists(ns, "goose_db_version"));
            assertEquals(ReconcileOutcome.UP_TO_DATE,
                    reconciler(ns, script).build().reconcile().outcome());

            PgTestDatabase.execute(ds, "ALTER TABLE " + qNs + ".router_models"
                    + " ADD CONSTRAINT router_models_obsolete_uq UNIQUE (id, slug)");
            final var prunePolicy = ReconcilePolicy.defaults()
                    .withDestructive(Decision.APPLY).withPrune(true);
            final var prune = reconciler(ns, script, prunePolicy)
                    .pruneFilter(id -> !id.name().equals("goose_db_version"))
                    .build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, prune.outcome());
            assertTrue(tableExists(ns, "goose_db_version"));
            assertTrue(tableExists(ns, "goose_db_version_id_seq"));
            assertTrue(prune.unexpected().stream().anyMatch(d ->
                    d.id().name().equals("goose_db_version")),
                    "protected objects remain visible as unexpected");
        } finally {
            drop(ns);
        }
    }

    @Test
    void schemaHooksOrderBackfillAtomicallyRollBackAndRunOnce() throws Exception {
        final var ns = namespace();
        try {
            final var qNs = dialect.quoteIdentifier(ns);
            PgTestDatabase.execute(ds, "CREATE TABLE " + qNs + ".accounts"
                    + " (id bigint PRIMARY KEY, slug text);"
                    + " INSERT INTO " + qNs + ".accounts (id, slug) VALUES (1, NULL)");
            final var events = new java.util.ArrayList<String>();
            final var store = PgHookStore.inSchema(ns);
            final var script = "CREATE TABLE accounts (id bigint PRIMARY KEY, slug text NOT NULL);"
                    + " CREATE TABLE hook_audit (id int)";
            final var hooked = reconciler(ns, script,
                    ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                    .hookStore(store)
                    .hook(SchemaHook.of("z-post", HookPhase.POST_COMMIT, 2,
                            ctx -> events.add("z:" + ctx.applied().size())))
                    .hook(SchemaHook.of("a-pre", HookPhase.PRE_APPLY, 1, ctx -> {
                        events.add("a");
                        ctx.connection().createStatement().execute(
                                "UPDATE accounts SET slug = 'x' WHERE slug IS NULL");
                    }))
                    .hook(SchemaHook.runOnce("m-once", HookPhase.POST_APPLY, 0, "v1", ctx -> {
                        events.add("m");
                        ctx.connection().createStatement().execute(
                                "INSERT INTO hook_audit (id) VALUES (1)");
                    }))
                    .build();
            assertEquals(ReconcileOutcome.RECONCILED, hooked.reconcile().outcome());
            assertEquals(List.of("a", "m", "z"), events.stream().map(e -> e.substring(0, 1)).toList());
            final var eventCount = events.size();
            assertEquals(ReconcileOutcome.UP_TO_DATE, hooked.reconcile().outcome());
            assertEquals(eventCount + 2, events.size(),
                    "run-once hook skips but always-run hooks still run on an up-to-date apply");
            assertEquals(1, events.stream().filter(e -> e.startsWith("m")).count());
            assertTrue(tableExists(ns, "schema_reconciler_hooks"));

            final var changed = reconciler(ns, script).hookStore(store)
                    .hook(SchemaHook.runOnce("m-once", HookPhase.POST_APPLY, "v2",
                            ctx -> { }))
                    .build();
            assertThrows(ApplyException.class, changed::reconcile);

            final var failing = reconciler(ns, "CREATE TABLE rollback_probe (id int)")
                    .hook(SchemaHook.of("fail", HookPhase.POST_APPLY, ctx -> {
                        ctx.connection().createStatement().execute(
                                "INSERT INTO rollback_probe (id) VALUES (1)");
                        throw new SQLException("boom");
                    }))
                    .build();
            assertThrows(ApplyException.class, failing::reconcile);
            assertFalse(tableExists(ns, "rollback_probe"),
                    "POST_APPLY failure rolls back the DDL transaction");
        } finally {
            drop(ns);
        }
    }

    @Test
    void externalPartitionsRemainVisibleWhenTheirParentIsPruned() throws Exception {
        final var ns = namespace();
        try {
            execute("CREATE TABLE " + q(ns, "usage_records")
                    + " (id bigint, created_at timestamptz) PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE " + q(ns, "usage_records_p2026_11") + " PARTITION OF "
                    + q(ns, "usage_records") + " FOR VALUES FROM ('2026-11-01') TO ('2026-12-01')");
            final var report = reconciler(ns, "", ReconcilePolicy.defaults()
                    .withPrune(true).withDestructive(Decision.APPLY))
                    .externalPartitions("usage_records", "usage_records_p").build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
            final var drops = report.applied().stream()
                    .filter(c -> c.action() == ChangeAction.DROP).toList();
            assertTrue(drops.stream().anyMatch(c -> c.target().kind() == ObjectKind.PARTITION
                    && c.target().name().equals("usage_records_p2026_11")), drops.toString());
            assertTrue(drops.stream().anyMatch(c -> c.target().kind() == ObjectKind.TABLE
                    && c.target().name().equals("usage_records")));
        } finally {
            drop(ns);
        }
    }

    @Test
    void retireEdgeCasesCoverColumnsDestructivePolicyAndDependents() throws Exception {
        final var ns = namespace();
        try {
            execute("CREATE TABLE " + q(ns, "t") + " (id int, old text)");
            final var column = reconciler(ns, "CREATE TABLE t (id int)",
                    ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                    .retire(new ObjectId(ObjectKind.COLUMN, "old", "t")).build().reconcile();
            assertEquals(ReconcileOutcome.RECONCILED, column.outcome());
            assertTrue(column.applied().stream().anyMatch(c ->
                    c.target().kind() == ObjectKind.COLUMN && c.safety() == ChangeSafety.DESTRUCTIVE
                            && c.statements().stream().anyMatch(sql -> sql.contains("DROP COLUMN"))));
            assertFalse(columnExists(ns, "t", "old"));

            execute("CREATE TABLE " + q(ns, "victim") + " (id int)");
            assertThrows(PolicyViolationException.class, () -> reconciler(ns, "CREATE TABLE t (id int)")
                    .retire(new ObjectId(ObjectKind.TABLE, "victim")).build().reconcile());
            execute("CREATE VIEW " + q(ns, "dependent") + " AS SELECT id FROM " + q(ns, "victim"));
            assertThrows(PlanningException.class, () -> reconciler(ns, "CREATE TABLE t (id int)",
                    ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                    .retire(new ObjectId(ObjectKind.TABLE, "victim")).build().reconcile());
        } finally {
            drop(ns);
        }
    }

    @Test
    void hooksSkipReportedOnlyAndPostCommitFailuresCarryAppliedChanges() throws Exception {
        final var ns = namespace();
        try {
            final var events = new java.util.ArrayList<String>();
            final var reported = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .desiredState(DesiredState.ofScript("CREATE TABLE later (id int)"))
                    .dialect(dialect).policy(ReconcilePolicy.reportOnly())
                    .hook(SchemaHook.of("pre", HookPhase.PRE_APPLY, ctx -> events.add("pre")))
                    .hook(SchemaHook.of("post", HookPhase.POST_APPLY, ctx -> events.add("post")))
                    .hook(SchemaHook.of("commit", HookPhase.POST_COMMIT, ctx -> events.add("commit")))
                    .build();
            assertEquals(ReconcileOutcome.REPORTED_ONLY, reported.reconcile().outcome());
            assertEquals(List.of(), events);

            final var failing = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .desiredState(DesiredState.ofScript("CREATE TABLE later (id int)"))
                    .dialect(dialect)
                    .hook(SchemaHook.of("boom", HookPhase.POST_COMMIT,
                            ctx -> { throw new SQLException("boom"); }))
                    .build();
            final var error = assertThrows(ApplyException.class, failing::reconcile);
            assertTrue(error.applied().stream().anyMatch(c -> c.target().name().equals("later")),
                    "post-commit failure carries prior applied changes");
        } finally {
            drop(ns);
        }
    }

    @Test
    void pgHookStoreDedicatedSchemaAndSubPartitionIndexTransactional() throws Exception {
        final var ns = namespace();
        final var internal = "_reconciler_internal_" + RUN_ID + "_" + SEQUENCE.incrementAndGet();
        execute("CREATE SCHEMA " + dialect.quoteIdentifier(internal));
        try {
            final var runs = new AtomicLong();
            final var r = reconciler(ns, "CREATE TABLE hooked (id int)")
                    .hookStore(PgHookStore.inSchema(internal))
                    .hook(SchemaHook.runOnce("once", HookPhase.POST_COMMIT, "v1",
                            ctx -> runs.incrementAndGet()))
                    .build();
            assertEquals(ReconcileOutcome.RECONCILED, r.reconcile().outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE, r.reconcile().outcome());
            assertEquals(1, runs.get());

            final var sub = "CREATE TABLE measurement (city_id int, logdate date) PARTITION BY RANGE (logdate);"
                    + " CREATE TABLE measurement_2026 PARTITION OF measurement"
                    + " FOR VALUES FROM ('2026-01-01') TO ('2027-01-01') PARTITION BY LIST (city_id);"
                    + " CREATE TABLE measurement_2026_x PARTITION OF measurement_2026 FOR VALUES IN (1);"
                    + " CREATE INDEX measurement_city_idx ON measurement_2026 (city_id)";
            final var applied = reconciler(ns, sub).concurrentIndexes(true).build().reconcile();
            final var indexes = applied.applied().stream().filter(c ->
                    c.target().kind() == ObjectKind.INDEX
                            && c.target().name().equals("measurement_city_idx")).toList();
            assertFalse(indexes.isEmpty());
            assertTrue(indexes.stream().noneMatch(PlannedChange::nonTransactional));
        } finally {
            drop(ns);
            drop(internal);
        }
    }

    @Test
    void multiNamespaceForwards011Options() throws Exception {
        final var ns = namespace();
        try {
            execute("CREATE TABLE " + q(ns, "usage_records")
                    + " (id bigint, created_at timestamptz) PARTITION BY RANGE (created_at);"
                    + " CREATE TABLE " + q(ns, "usage_records_p2026_11") + " PARTITION OF "
                    + q(ns, "usage_records") + " FOR VALUES FROM ('2026-11-01') TO ('2026-12-01');"
                    + " CREATE TABLE " + q(ns, "goose_db_version") + " (id int)");
            final var runs = new AtomicLong();
            final var multi = MultiNamespaceReconciler.builder().dataSource(ds).dialect(dialect)
                    .policy(ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY))
                    .externalPartitions("usage_records", "usage_records_p")
                    .pruneFilter(id -> !id.name().equals("goose_db_version"))
                    .hookStore(PgHookStore.inSchema(ns))
                    .namespace(ns, DesiredState.ofScript(
                            "CREATE TABLE usage_records (id bigint, created_at timestamptz)"
                                    + " PARTITION BY RANGE (created_at)"),
                            b -> b.hook(SchemaHook.runOnce("once", HookPhase.POST_COMMIT, "v1",
                                    ctx -> runs.incrementAndGet())))
                    .build();
            final var report = multi.reconcile();
            assertEquals(ReconcileOutcome.UP_TO_DATE, report.reports().get(ns).outcome());
            assertTrue(tableExists(ns, "goose_db_version"));
            assertEquals(1, runs.get());
            assertTrue(tableExists(ns, "schema_reconciler_hooks"));
        } finally {
            drop(ns);
        }
    }

    // ---- A.6 apply-time ordering -----------------------------------------------

    private static String moods(String labels, String column) {
        return "CREATE TYPE mood AS ENUM (" + labels + ");"
                + " CREATE TABLE t (id int, v int, m mood DEFAULT " + column + ")";
    }

    @Test
    void appendedEnumLabelIsUsableByAnotherChangeOfTheSameRun() throws Exception {
        final var ns = namespace();
        try {
            reconciler(ns, moods("'a'", "'a'")).build().reconcile();
            final var next = reconciler(ns, moods("'a', 'it''s'", "'it''s'"))
                    .statementTimeout(Duration.ofSeconds(30)).build();
            assertEquals(ReconcileOutcome.RECONCILED, next.reconcile().outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE, next.reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void appendedEnumLabelNothingUsesRollsBackWithTheRun() throws Exception {
        final var ns = namespace();
        try {
            reconciler(ns, moods("'a'", "'a'")).build().reconcile();
            execute("INSERT INTO " + q(ns, "t") + " VALUES (1, -1)");
            final var grown = moods("'a', 'b'", "'a'");
            assertThrows(ApplyException.class, () -> reconciler(ns, grown
                    + "; ALTER TABLE t ADD CONSTRAINT positive CHECK (v > 0)").build().reconcile());
            assertEquals(List.of(new ObjectId(ObjectKind.TYPE, "mood")),
                    reconciler(ns, grown).build().plan().changes().stream()
                            .map(PlannedChange::target).toList());
        } finally {
            drop(ns);
        }
    }

    @Test
    void sqlFunctionsMayCallFunctionsCreatedLaterInThePlan() throws Exception {
        final var ns = namespace();
        try {
            final var r = reconciler(ns, "CREATE FUNCTION zz() RETURNS int LANGUAGE sql AS 'SELECT 1';"
                    + " CREATE FUNCTION aa() RETURNS int LANGUAGE sql AS 'SELECT zz()'").build();
            assertEquals(ReconcileOutcome.RECONCILED, r.reconcile().outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE, r.reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void invalidSqlFunctionBodyIsStillRejectedByTheScratchLoad() throws Exception {
        final var ns = namespace();
        try {
            assertThrows(DesiredStateException.class, () -> reconciler(ns,
                    "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT missing()'")
                    .build().reconcile());
        } finally {
            drop(ns);
        }
    }

    @Test
    void applyJsonRejectsAPlanMadeFromAnotherDesiredState() throws Exception {
        final var ns = namespace();
        try {
            final var json = reconciler(ns, "CREATE TABLE ${namespace}.a (id int)")
                    .build().plan().toJson();
            final var e = assertThrows(StalePlanException.class, () -> reconciler(ns,
                    "CREATE TABLE ${namespace}.b (id int)").build().applyJson(json));
            assertTrue(e.getMessage().contains("desired state"), e.getMessage());
            assertFalse(tableExists(ns, "a"));
        } finally {
            drop(ns);
        }
    }

    @Test
    void fingerprintMatchesTheCrossLanguageFixture() throws Exception {
        final var ns = namespace();
        try {
            final var dir = Path.of("../fixtures/fingerprint");
            final var plan = reconciler(ns, Files.readString(dir.resolve("schema.sql")))
                    .build().plan();
            assertEquals(Files.readString(dir.resolve("expected.txt")).strip(),
                    plan.desiredFingerprint());
        } finally {
            drop(ns);
        }
    }

    @Test
    void aSavedPlanWithARenameARetirementAKeptGrantAndLatePhasesApplies() throws Exception {
        final var ns = namespace();
        try {
            final var before = "CREATE TABLE r (id int CONSTRAINT r_pk PRIMARY KEY);"
                    + "CREATE TABLE old_name (id int CONSTRAINT u_pk PRIMARY KEY, email text, r_id int);"
                    + "CREATE VIEW v AS SELECT id FROM old_name; GRANT SELECT ON v TO PUBLIC;"
                    + "CREATE TABLE gone (id int)";
            final var after = "-- @reconciler rename TABLE old_name -> users\n"
                    + "-- @reconciler retire TABLE gone\n"
                    + "CREATE TABLE r (id int CONSTRAINT r_pk PRIMARY KEY);"
                    + "CREATE TABLE users (id int CONSTRAINT u_pk PRIMARY KEY, email text, r_id int,"
                    + " CONSTRAINT users_r_fk FOREIGN KEY (r_id) REFERENCES r (id));"
                    + "CREATE INDEX users_email_idx ON users (email);"
                    + "CREATE VIEW v AS SELECT id, email FROM users WHERE id > 0";
            reconciler(ns, before).build().reconcile();
            final var builder = reconciler(ns, after,
                    ReconcilePolicy.defaults().withDestructive(Decision.APPLY))
                    .concurrentIndexes(true).stagedConstraints(true);
            final var json = builder.build().plan().toJson();
            assertEquals(ReconcileOutcome.RECONCILED, builder.build().applyJson(json).outcome());
            assertEquals(ReconcileOutcome.UP_TO_DATE, builder.build().reconcile().outcome());
        } finally {
            drop(ns);
        }
    }

    @Test
    void aDumpKeepsRevokedAndDefaultPrivileges() throws Exception {
        final var ns = namespace();
        try {
            execute("SET search_path = " + ns + "; CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1';"
                    + " REVOKE EXECUTE ON FUNCTION f() FROM PUBLIC; CREATE TYPE e AS ENUM ('a');"
                    + " REVOKE USAGE ON TYPE e FROM PUBLIC; CREATE TABLE t (a int);"
                    + " GRANT SELECT ON t TO PUBLIC; REVOKE SELECT ON t FROM PUBLIC;"
                    + " ALTER DEFAULT PRIVILEGES IN SCHEMA " + ns + " GRANT SELECT ON TABLES TO PUBLIC");
            final var dump = reconciler(ns, "").build().dump();
            assertFalse(dump.contains("-- unsupported"), dump);
            for (final var pattern : java.util.List.of(
                    "REVOKE EXECUTE ON FUNCTION .*f\"?\\(\\) FROM PUBLIC",
                    "REVOKE USAGE ON TYPE .* FROM PUBLIC",
                    "REVOKE ALL PRIVILEGES ON .*\"t\" FROM PUBLIC",
                    "ALTER DEFAULT PRIVILEGES .* GRANT SELECT ON TABLES TO PUBLIC")) {
                assertTrue(java.util.regex.Pattern.compile(pattern).matcher(dump).find(), pattern + "\n" + dump);
            }
            assertTrue(reconciler(ns, dump).build().plan().differences().isEmpty());
        } finally {
            drop(ns);
        }
    }

    @Test
    void anExtensionIsCreatedBeforeWhatUsesIt() throws Exception {
        final var name = "feat_ext_" + RUN_ID;
        execute("CREATE DATABASE " + name);
        try {
            final var own = PgTestDatabase.database(name);
            PgTestDatabase.execute(own, "CREATE SCHEMA n");
            assertEquals(ReconcileOutcome.RECONCILED, reconciler("n",
                    "CREATE EXTENSION IF NOT EXISTS citext SCHEMA ${namespace};"
                    + " CREATE DOMAIN d AS citext; CREATE TABLE t (a d, b citext[]);"
                    + " CREATE VIEW v AS SELECT 'x'::citext AS c").dataSource(own).build().reconcile().outcome());
        } finally {
            execute("DROP DATABASE " + name);
        }
    }
}
