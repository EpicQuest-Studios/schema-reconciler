package studio.epicquest.schema.reconciler.postgresql;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Proxy;
import java.sql.Connection;
import java.sql.SQLException;
import java.time.Duration;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicLong;
import java.util.function.Consumer;
import javax.sql.DataSource;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import studio.epicquest.schema.reconciler.ApplyException;
import studio.epicquest.schema.reconciler.Decision;
import studio.epicquest.schema.reconciler.DesiredState;
import studio.epicquest.schema.reconciler.HookPhase;
import studio.epicquest.schema.reconciler.PolicyViolationException;
import studio.epicquest.schema.reconciler.ReconcileOutcome;
import studio.epicquest.schema.reconciler.ReconcilePolicy;
import studio.epicquest.schema.reconciler.ReconcileReport;
import studio.epicquest.schema.reconciler.SchemaHook;
import studio.epicquest.schema.reconciler.SchemaReconciler;
import studio.epicquest.schema.reconciler.SchemaReconcilerException;
import studio.epicquest.schema.reconciler.model.ChangeAction;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.LockLevel;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.spi.Dialect;

/**
 * The 0.12 block of FeatureE2E.test.ts on a live PostgreSQL: changes that used
 * to be refused or lost data, destructive approvals, the DDL lock timeout and
 * staged constraints.
 */
class ChangesE2ETest {

    private static final AtomicLong SEQUENCE = new AtomicLong();
    private static final String RUN_ID = Long.toHexString(System.nanoTime());
    private static final ReconcilePolicy DEFAULTS = ReconcilePolicy.defaults();
    private static final ReconcilePolicy APPROVE_ALL = DEFAULTS.withDestructive(Decision.APPLY);

    private final DataSource ds = PgTestDatabase.dataSource();
    private final PostgreSqlDialect dialect = new PostgreSqlDialect();
    private final String ns = "chg_" + RUN_ID + "_" + SEQUENCE.incrementAndGet();

    @AfterAll
    static void stopDatabase() {
        PgTestDatabase.stop();
    }

    @BeforeEach
    void createNamespace() throws SQLException {
        execute("CREATE SCHEMA " + ns);
    }

    @AfterEach
    void dropNamespace() throws SQLException {
        execute("DROP SCHEMA " + ns + " CASCADE");
    }

    private void execute(String sql) throws SQLException {
        PgTestDatabase.execute(ds, sql);
    }

    /** Runs {@code sql} with the namespace as search_path. */
    private void setup(String sql) throws SQLException {
        execute("SET search_path = " + ns + "; " + sql + "; RESET search_path");
    }

    /** Reads one text value; {@code $ns} stands for the namespace. */
    private String value(String sql) throws SQLException {
        try (var c = ds.getConnection(); var s = c.createStatement();
                var rs = s.executeQuery(sql.replace("$ns", ns))) {
            assertTrue(rs.next(), sql);
            return rs.getString(1);
        }
    }

    private SchemaReconciler.Builder reconciler(String script, ReconcilePolicy policy) {
        return SchemaReconciler.builder().dataSource(ds).namespace(ns).dialect(dialect)
                .desiredState(DesiredState.ofScript(script)).policy(policy);
    }

    /** Reconciles, then expects a second run to find nothing to do. */
    private ReconcileReport converges(String script, ReconcilePolicy policy) {
        return converges(reconciler(script, policy), script, policy);
    }

    private ReconcileReport converges(SchemaReconciler.Builder first, String script,
                                      ReconcilePolicy policy) {
        final var report = first.build().reconcile();
        assertEquals(ReconcileOutcome.RECONCILED, report.outcome());
        assertEquals(ReconcileOutcome.UP_TO_DATE,
                reconciler(script, policy).build().reconcile().outcome());
        return report;
    }

    private void refused(Class<? extends Exception> with, String script, ReconcilePolicy policy) {
        assertThrows(with, () -> reconciler(script, policy).build().reconcile());
    }

    private static String sql(PlannedChange change) {
        return String.join(";", change.statements());
    }

    // ---- columns ------------------------------------------------------------

    @Test
    void addsATransactionTimeColumnUnderTheDefaultPolicy() throws Exception {
        setup("CREATE TABLE t (id int); INSERT INTO t VALUES (1), (2)");
        converges("CREATE TABLE t (id int, at timestamptz NOT NULL DEFAULT now())", DEFAULTS);
        assertEquals("2", value("SELECT count(at) FROM $ns.t"));
    }

    @Test
    void addsAVolatileDefaultColumnOnceApproved() throws Exception {
        setup("CREATE TABLE t (id int); INSERT INTO t VALUES (1), (2)");
        final var script = "CREATE TABLE t (id int, u uuid NOT NULL DEFAULT gen_random_uuid())";
        refused(PolicyViolationException.class, script, DEFAULTS);
        converges(script, APPROVE_ALL);
        assertEquals("2", value("SELECT count(DISTINCT u) FROM $ns.t"));
    }

    @Test
    void aNewColumnWarnsOfATableRewriteExactlyWhenThereIsOne() throws Exception {
        final var cases = new LinkedHashMap<String, Boolean>();
        cases.put("int", false);
        cases.put("int DEFAULT 1", false);
        cases.put("timestamptz DEFAULT now()", false);
        cases.put("text DEFAULT lower('X')", false);
        cases.put("int NOT NULL DEFAULT 1", false);
        cases.put("plain_d", false);
        cases.put("default_d", false);
        cases.put("uuid DEFAULT gen_random_uuid()", true);
        cases.put("timestamptz DEFAULT clock_timestamp()", true);
        cases.put("bigint DEFAULT nextval('sq')", true);
        cases.put("float8 DEFAULT 1 + random()", true);
        cases.put("int GENERATED ALWAYS AS (id * 2) STORED", true);
        cases.put("checked_d", true);
        cases.put("checked_d NOT NULL DEFAULT 1", true);
        cases.put("nested_d", true);
        cases.put("volatile_d", true);
        if (Integer.parseInt(value("SHOW server_version_num")) >= 180000) {
            cases.put("int GENERATED ALWAYS AS (id * 2) VIRTUAL", false);
        }
        final var types = "CREATE SEQUENCE sq;"
                + "CREATE DOMAIN plain_d AS int;"
                + "CREATE DOMAIN default_d AS int DEFAULT 5;"
                + "CREATE DOMAIN checked_d AS int CHECK (VALUE > 0);"
                + "CREATE DOMAIN nested_d AS checked_d;"
                + "CREATE DOMAIN volatile_d AS float8 DEFAULT random();";
        final var before = new StringBuilder(types);
        final var script = new StringBuilder(types);
        var i = 0;
        for (final var definition : cases.keySet()) {
            before.append("CREATE TABLE t" + i + " (id int); INSERT INTO t" + i + " VALUES (1), (2);");
            script.append("CREATE TABLE t" + i++ + " (id int, c " + definition + ");");
        }
        setup(before.toString());
        final var files = new ArrayList<String>();
        for (var t = 0; t < i; t++) {
            files.add(value("SELECT pg_relation_filenode('$ns.t" + t + "')"));
        }
        final var run = reconciler(script.toString(), DEFAULTS).build();
        final var plan = run.plan();
        run.apply(plan);
        i = 0;
        for (final var expected : cases.entrySet()) {
            final var table = "t" + i;
            final var change = plan.changes().stream()
                    .filter(c -> c.target().parent().orElse("").equals(table)).findFirst().orElseThrow();
            assertEquals(expected.getValue(), !files.get(i++).equals(
                    value("SELECT pg_relation_filenode('$ns." + table + "')")), expected.getKey());
            assertEquals(expected.getValue(), change.hazard().rewritesTable(), expected.getKey());
        }
    }

    @Test
    void addsAColumnWithoutDefaultToAnEmptyTableOnly() throws Exception {
        final var script = "CREATE TABLE t (id int, must int NOT NULL)";
        setup("CREATE TABLE t (id int); INSERT INTO t VALUES (1)");
        refused(ApplyException.class, script, APPROVE_ALL);
        assertEquals("1", value("SELECT count(*) FROM $ns.t"));
        setup("DELETE FROM t");
        converges(script, APPROVE_ALL);
    }

    @Test
    void addsSerialAndIdentityColumnsToATableWithRows() throws Exception {
        setup("CREATE TABLE t (a int); INSERT INTO t VALUES (1), (2)");
        converges("CREATE TABLE t (a int, s bigserial, i bigint GENERATED ALWAYS AS IDENTITY)",
                APPROVE_ALL);
        setup("INSERT INTO t (a) VALUES (3)");
        assertEquals("3", value("SELECT count(DISTINCT (s, i)) FROM $ns.t"));
    }

    @Test
    void addsANullableColumnThatOwnsItsSequence() throws Exception {
        setup("CREATE TABLE t (a int)");
        converges("CREATE TABLE t (a int, id bigint); CREATE SEQUENCE s OWNED BY t.id;"
                + " ALTER TABLE t ALTER id SET DEFAULT nextval('s')", DEFAULTS);
    }

    // ---- partitions ---------------------------------------------------------

    private static final String PARTITIONED = "CREATE TABLE p (k int, note text) PARTITION BY"
            + " RANGE (k); CREATE INDEX p_k ON p (k);";

    private static String partition(String name, int from, int to) {
        return " CREATE TABLE " + name + " PARTITION OF p FOR VALUES FROM (" + from + ") TO (" + to + ");";
    }

    @Test
    void movesPartitionBoundsWithoutLosingRowsOrDependents() throws Exception {
        setup(PARTITIONED + partition("a", 0, 10) + partition("b", 10, 20)
                + " CREATE INDEX a_note ON a (note);"
                + " INSERT INTO p SELECT g, 'x' FROM generate_series(0, 4) g;"
                + " INSERT INTO p VALUES (17, 'x')");
        // the shared border moves, so neither side fits before the other left
        final var script = PARTITIONED + partition("a", 0, 15) + partition("b", 15, 20)
                + " CREATE INDEX a_note ON a (note);";
        refused(PolicyViolationException.class, script, DEFAULTS);
        final var report = converges(script,
                DEFAULTS.withDestructiveCategory("partition:alter", Decision.APPLY));
        assertEquals("6", value("SELECT count(*) FROM $ns.p"));
        assertTrue(report.applied().stream()
                .allMatch(c -> c.target().kind() == ObjectKind.PARTITION));
    }

    @Test
    void splitsAPartitionIntoTheSpaceItLeaves() throws Exception {
        setup(PARTITIONED + partition("b", 0, 20) + " INSERT INTO p VALUES (15, 'x')");
        converges(PARTITIONED + partition("a", 0, 10) + partition("b", 10, 20), APPROVE_ALL);
        assertEquals("1", value("SELECT count(*) FROM $ns.b"));
    }

    @Test
    void keepsEveryRowWhenANarrowerBoundDoesNotFitThem() throws Exception {
        setup(PARTITIONED + partition("a", 0, 10) + " INSERT INTO p VALUES (9, 'x')");
        refused(ApplyException.class, PARTITIONED + partition("a", 0, 5), APPROVE_ALL);
        assertEquals("1", value("SELECT count(*) FROM $ns.p"));
    }

    @Test
    void keepsASubPartitionedPartitionsWholeSubtree() throws Exception {
        final var script = "CREATE TABLE p (k int, j int) PARTITION BY RANGE (k);"
                + " CREATE TABLE c PARTITION OF p FOR VALUES FROM (0) TO (%d) PARTITION BY RANGE (j);"
                + " CREATE TABLE cc PARTITION OF c FOR VALUES FROM (0) TO (10)";
        setup(script.formatted(10) + "; INSERT INTO p VALUES (1, 1)");
        converges(script.formatted(20), APPROVE_ALL);
        assertEquals("1", value("SELECT count(*) FROM $ns.cc"));
    }

    // ---- annotations of recreated objects -----------------------------------

    private static final String VIEW_SETUP =
            "CREATE TABLE t (a int, b int); CREATE VIEW v AS SELECT a FROM t;";
    private static final String VIEW_WANTED =
            "CREATE TABLE t (a int, b int); CREATE VIEW v AS SELECT a, b FROM t;";

    @Test
    void keepsAnnotationsOfAViewTheScriptDoesNotMention() throws Exception {
        final var role = "rcl_keep_" + ns;
        execute("CREATE ROLE " + role);
        try {
            setup("GRANT ALL ON SCHEMA " + ns + " TO " + role + "; " + VIEW_SETUP
                    + " GRANT SELECT ON v TO PUBLIC; GRANT SELECT (a) ON v TO PUBLIC;"
                    + " COMMENT ON VIEW v IS 'by hand'; ALTER VIEW v OWNER TO " + role
                    + "; GRANT SELECT ON t TO " + role);
            final var state = "SELECT concat_ws('|', relowner::regrole, relacl, obj_description(oid),"
                    + " (SELECT attacl FROM pg_attribute WHERE attrelid = pg_class.oid"
                    + " AND attname = 'a')) FROM pg_class WHERE oid = '$ns.v'::regclass";
            final var before = value(state);
            assertEquals(4, before.split("\\|").length, before);
            converges(VIEW_WANTED, DEFAULTS);
            assertEquals(before, value(state));
        } finally {
            execute("DROP OWNED BY " + role + " CASCADE; DROP ROLE " + role);
        }
    }

    @Test
    void recreatesAViewWhoseGrantAndCommentAreInTheScript() throws Exception {
        final var notes = " GRANT SELECT ON v TO PUBLIC; COMMENT ON VIEW v IS 'x'";
        setup(VIEW_SETUP + notes);
        converges(VIEW_WANTED + notes, DEFAULTS);
    }

    @Test
    void changesAViewAndItsGrantInTheSameRun() throws Exception {
        setup(VIEW_SETUP + " GRANT SELECT ON v TO PUBLIC");
        converges(VIEW_WANTED + " GRANT SELECT, INSERT ON v TO PUBLIC", DEFAULTS);
    }

    @Test
    void appliesAPreservingPlanIssuedByAnotherReconciler() throws Exception {
        setup(VIEW_SETUP + " GRANT SELECT ON v TO PUBLIC");
        final var json = reconciler(VIEW_WANTED, DEFAULTS).build().plan().toJson();
        assertEquals(ReconcileOutcome.RECONCILED,
                reconciler(VIEW_WANTED, DEFAULTS).build().applyJson(json).outcome());
        assertEquals("true", value("SELECT (relacl IS NOT NULL)::text FROM pg_class"
                + " WHERE oid = '$ns.v'::regclass"));
    }

    @Test
    void createsAndRecreatesAFunctionPublicMayNotExecute() throws Exception {
        final var revoke = "; REVOKE ALL ON FUNCTION f() FROM PUBLIC";
        converges("CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'select 1'" + revoke, DEFAULTS);
        converges("CREATE FUNCTION f() RETURNS bigint LANGUAGE sql AS 'select 1::bigint'" + revoke,
                DEFAULTS);
        // and when the script no longer mentions it
        converges("CREATE FUNCTION f() RETURNS smallint LANGUAGE sql AS 'select 1::smallint'", DEFAULTS);
        assertEquals("false",
                value("SELECT has_function_privilege('pg_monitor', '$ns.f()', 'EXECUTE')::text"));
    }

    // ---- approvals ----------------------------------------------------------

    @Test
    void anApprovalForOneKindOfChangeDoesNotCoverAnother() throws Exception {
        setup("CREATE TABLE t (id int, old int); INSERT INTO t VALUES (1, 1)");
        final var prune = DEFAULTS.withPrune(true);
        final var alterOnly = prune.withDestructiveCategory("column:alter", Decision.APPLY);
        converges("CREATE TABLE t (id int NOT NULL, old int)", alterOnly);
        refused(PolicyViolationException.class, "CREATE TABLE t (id int NOT NULL)", alterOnly);
        converges("CREATE TABLE t (id int NOT NULL)", prune.withDestructiveObject(
                new ObjectId(ObjectKind.COLUMN, "old", "t"), Decision.APPLY));
    }

    /** The approval code of the change to one object. */
    private String codeOf(String script, String name) {
        return reconciler(script, DEFAULTS.withPrune(true)).build().plan().changes().stream()
                .filter(c -> c.target().name().equals(name)).findFirst().orElseThrow()
                .approvalCode().orElseThrow();
    }

    private static String refilled(String type) {
        return "CREATE TABLE t (id int); CREATE VIEW v AS SELECT id::" + type + " AS id FROM t;"
                + " CREATE MATERIALIZED VIEW m AS SELECT id FROM v";
    }

    @Test
    void anApprovalCodeOfARefilledViewDependsOnTheViewThatChanged() {
        converges(refilled("int"), DEFAULTS);
        final var approved = DEFAULTS.withApprovedChange(codeOf(refilled("bigint"), "m"));
        refused(PolicyViolationException.class, refilled("text"), approved);
        converges(refilled("bigint"), approved);
    }

    @Test
    void anApprovalCodeAllowsItsDropNextToARenameAndNothingMore() throws Exception {
        setup("CREATE TABLE old (id int, gone int, kept int)");
        final var rename = "-- @reconciler rename TABLE old -> t\n"
                + "-- @reconciler rename COLUMN old.id -> t.key\n";
        final var script = rename + "CREATE TABLE t (key int, kept int)";
        final var approved = DEFAULTS.withPrune(true).withApprovedChange(codeOf(script, "gone"));
        refused(PolicyViolationException.class, rename + "CREATE TABLE t (key int)", approved);
        converges(script, approved);
    }

    // ---- DDL lock timeout ---------------------------------------------------

    private static final String WIDER = "CREATE TABLE t (id int, extra int)";

    @Test
    void ddlLockTimeoutRetriesUntilTheLockIsFree() throws Exception {
        setup("CREATE TABLE t (id int)");
        try (var reader = ds.getConnection(); var s = reader.createStatement()) {
            reader.setAutoCommit(false);
            s.execute("LOCK TABLE " + ns + ".t IN ACCESS SHARE MODE");
            final var run = CompletableFuture.supplyAsync(() -> reconciler(WIDER, DEFAULTS)
                    .ddlLockTimeout(Duration.ofMillis(100)).ddlLockRetries(20).build().reconcile());
            Thread.sleep(600);
            reader.rollback();
            assertEquals(ReconcileOutcome.RECONCILED, run.get(60, TimeUnit.SECONDS).outcome());
        }
    }

    @Test
    void ddlLockTimeoutFailsOnceItsRetriesAreUsedUp() throws Exception {
        setup("CREATE TABLE t (id int)");
        try (var reader = ds.getConnection(); var s = reader.createStatement()) {
            reader.setAutoCommit(false);
            s.execute("LOCK TABLE " + ns + ".t IN ACCESS SHARE MODE");
            // the statement timeout only ends a run that ignores the bound
            final var e = assertThrows(ApplyException.class, () -> reconciler(WIDER, DEFAULTS)
                    .statementTimeout(Duration.ofSeconds(20))
                    .ddlLockTimeout(Duration.ofMillis(100)).ddlLockRetries(1).build().reconcile());
            assertEquals("55P03", ((SQLException) e.getCause()).getSQLState());
            reader.rollback();
        }
    }

    // ---- staged constraints -------------------------------------------------

    private static final String UNSTAGED =
            "CREATE TABLE r (id int PRIMARY KEY); CREATE TABLE t (id int, r int);";
    private static final String STAGED = "CREATE TABLE r (id int PRIMARY KEY);"
            + " CREATE TABLE t (id int, r int, CONSTRAINT c CHECK (id > 0),"
            + " CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id));";

    private ReconcileReport staged(String script) {
        return converges(reconciler(script, DEFAULTS).stagedConstraints(true), script, DEFAULTS);
    }

    @Test
    void stagedConstraintsAddNotValidCommitThenValidate() throws Exception {
        setup(UNSTAGED + " INSERT INTO t VALUES (1, NULL)");
        final var report = staged(STAGED);
        assertEquals(2, report.applied().stream().filter(c -> sql(c).endsWith(" NOT VALID")).count());
        final var validations = report.applied().stream()
                .filter(c -> sql(c).contains("VALIDATE CONSTRAINT")).toList();
        assertEquals(2, validations.size());
        assertTrue(validations.stream().allMatch(c -> c.nonTransactional()
                && c.hazard().validatesRows()
                && c.hazard().lockLevel() == LockLevel.SHARE_UPDATE_EXCLUSIVE));
        assertEquals(List.of(ChangeAction.CREATE, ChangeAction.ALTER), report.plan().changes().stream()
                .filter(c -> c.target().name().equals("c")).map(PlannedChange::action).toList());
    }

    @Test
    void aStagedConstraintRowsViolateIsFinishedByALaterRun() throws Exception {
        setup(UNSTAGED + " INSERT INTO t VALUES (-1, NULL)");
        assertThrows(ApplyException.class, () -> reconciler(STAGED, DEFAULTS)
                .stagedConstraints(true).build().reconcile());
        setup("UPDATE t SET id = 1");
        final var report = converges(STAGED, DEFAULTS);
        assertTrue(report.applied().stream().allMatch(c -> c.safety() == ChangeSafety.REBUILD
                && sql(c).contains("VALIDATE CONSTRAINT")), report.applied().toString());
    }

    @Test
    void aTableCreatedInTheRunGetsItsConstraintsInOneStep() {
        assertTrue(staged(STAGED).applied().stream().noneMatch(PlannedChange::nonTransactional));
    }

    @Test
    void stagedConstraintsLeaveWhatPostgreSqlCannotStageInOneStep() throws Exception {
        final var table = "CREATE TABLE r (id int PRIMARY KEY);";
        final var parent = " CREATE TABLE p (id int, r int";
        setup(table + parent + ") PARTITION BY RANGE (id)");
        assertTrue(staged(table + " ALTER TABLE r ADD CONSTRAINT nv CHECK (id > 0) NOT VALID;" + parent
                + ", CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id)) PARTITION BY RANGE (id)")
                .applied().stream().noneMatch(PlannedChange::nonTransactional));
    }

    @Test
    void stagedConstraintsAddASubPartitionedPartitionsForeignKeyInOneStep() throws Exception {
        final var script = "CREATE TABLE r (id int PRIMARY KEY);"
                + " CREATE TABLE p (id int, r int) PARTITION BY RANGE (id); CREATE TABLE c"
                + " PARTITION OF p%s FOR VALUES FROM (0) TO (9) PARTITION BY RANGE (r)";
        setup(script.formatted(""));
        assertTrue(staged(script.formatted(" (CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id))"))
                .applied().stream().noneMatch(PlannedChange::nonTransactional));
    }

    // ---- 6.4: namespace of the non-transactional phase ------------------------

    private static final String INDEXED = "CREATE TABLE t (name text); CREATE FUNCTION up(text)"
            + " RETURNS text IMMUTABLE LANGUAGE sql AS 'SELECT upper($1)';"
            + " CREATE UNIQUE INDEX i ON t (up(name))";

    /** Runs {@code run} on one reused session and checks the settings it leaves behind. */
    private void onPooledSession(Consumer<SchemaReconciler> run) throws SQLException {
        onSession(pool -> run.accept(
                reconciler(INDEXED, DEFAULTS).dataSource(pool).concurrentIndexes(true).build()));
    }

    private void onSession(Consumer<DataSource> run) throws SQLException {
        try (var real = ds.getConnection(); var s = real.createStatement()) {
            s.execute("SET search_path = pg_catalog, \"$user\"; SET statement_timeout = '7min'");
            final var reused = (Connection) Proxy.newProxyInstance(getClass().getClassLoader(),
                    new Class<?>[] {Connection.class}, (proxy, method, args) -> {
                        if (method.getName().equals("close")) {
                            return null;
                        }
                        try {
                            return method.invoke(real, args);
                        } catch (InvocationTargetException e) {
                            throw e.getCause();
                        }
                    });
            final var pool = (DataSource) Proxy.newProxyInstance(getClass().getClassLoader(),
                    new Class<?>[] {DataSource.class}, (proxy, method, args) -> reused);
            run.accept(pool);
            try (var rs = s.executeQuery("SELECT current_setting('search_path') || ' '"
                    + " || current_setting('statement_timeout')")) {
                rs.next();
                assertEquals("pg_catalog, \"$user\" 7min", rs.getString(1));
            }
        }
    }

    @Test
    void aConcurrentIndexMayCallAFunctionOfTheNamespace() throws Exception {
        onPooledSession(r -> assertEquals(ReconcileOutcome.RECONCILED, r.reconcile().outcome()));
        assertEquals(ReconcileOutcome.UP_TO_DATE,
                reconciler(INDEXED, DEFAULTS).build().reconcile().outcome());
    }

    @Test
    void aFailedConcurrentIndexRestoresTheSearchPath() throws Exception {
        setup("CREATE TABLE t (name text); INSERT INTO t VALUES ('a'), ('A')");
        onPooledSession(r -> {
            final var e = assertThrows(ApplyException.class, r::reconcile);
            assertTrue(e.getMessage().contains("could not create unique index"), e.getMessage());
        });
    }

    // ---- 5.1: statementTimeout after the commit --------------------------------

    // The limit also covers catalog reads, and a concurrent build waits for other
    // transactions of the database, so both waits are far from the limit.
    private static final String SLOW = "CREATE FUNCTION slow(int) RETURNS boolean IMMUTABLE LANGUAGE plpgsql"
            + " AS 'BEGIN PERFORM pg_sleep($1); RETURN true; END'; CREATE TABLE t (v int";

    private void timesOutThenCompletes(String script) throws SQLException {
        reconciler(SLOW + ")", DEFAULTS).build().reconcile();
        execute("INSERT INTO " + ns + ".t VALUES (60)");
        final var run = reconciler(script, DEFAULTS).stagedConstraints(true).concurrentIndexes(true);
        onSession(pool -> {
            final var e = assertThrows(ApplyException.class, run.dataSource(pool)
                    .statementTimeout(Duration.ofSeconds(5)).build()::reconcile);
            assertTrue(e.getMessage().contains("statement timeout"), e.getMessage());
        });
        execute("UPDATE " + ns + ".t SET v = 0");
        onSession(pool -> assertEquals(ReconcileOutcome.RECONCILED, run.dataSource(pool)
                .statementTimeout(Duration.ofSeconds(120)).build().reconcile().outcome()));
        assertEquals(ReconcileOutcome.UP_TO_DATE, reconciler(script, DEFAULTS).build().reconcile().outcome());
    }

    @Test
    void statementTimeoutBoundsAConstraintValidationAndALaterRunCompletesIt() throws Exception {
        timesOutThenCompletes(SLOW + ", CONSTRAINT c CHECK (slow(v)))");
    }

    @Test
    void statementTimeoutBoundsAConcurrentIndexBuildAndALaterRunCompletesIt() throws Exception {
        timesOutThenCompletes(SLOW + "); CREATE INDEX i ON t (slow(v))");
    }

    @Test
    void statementTimeoutBoundsTheCheckAfterTheCommitAndPostCommitHooks() throws Exception {
        reconciler("CREATE TABLE t (v int)", DEFAULTS).build().reconcile();
        final var seen = new ArrayList<String>();
        final var look = SchemaHook.of("look", HookPhase.POST_COMMIT, context -> {
            try (var s = context.connection().createStatement();
                    var rs = s.executeQuery("SHOW statement_timeout")) {
                rs.next();
                seen.add(rs.getString(1));
            }
        });
        final var script = "CREATE TABLE t (v int, CONSTRAINT c CHECK (v > 0)";
        onSession(pool -> reconciler(script + ")", DEFAULTS).dataSource(pool).stagedConstraints(true)
                .statementTimeout(Duration.ofSeconds(5)).hook(look).build().reconcile());
        assertEquals(List.of("5s"), seen);
        final var slow = (Dialect) Proxy.newProxyInstance(getClass().getClassLoader(),
                new Class<?>[] {Dialect.class}, (proxy, method, args) -> {
                    if (method.getName().equals("readSnapshot")) {
                        try (var s = ((Connection) args[0]).createStatement()) {
                            s.execute("SELECT pg_sleep(60) FROM pg_constraint WHERE conrelid = to_regclass('"
                                    + ns + ".t') AND conname = 'd' AND convalidated");
                        }
                    }
                    try {
                        return method.invoke(dialect, args);
                    } catch (InvocationTargetException e) {
                        throw e.getCause();
                    }
                });
        onSession(pool -> {
            final var e = assertThrows(SchemaReconcilerException.class,
                    reconciler(script + ", CONSTRAINT d CHECK (v > 1))", DEFAULTS).dialect(slow).dataSource(pool)
                    .stagedConstraints(true).statementTimeout(Duration.ofSeconds(5)).build()::reconcile);
            assertTrue(String.valueOf(e.getCause()).contains("statement timeout"), String.valueOf(e.getCause()));
        });
    }

    // ---- A.5: definitions are the same whatever the session's settings --------

    private String fingerprintUnder(Connection c, String settings) throws SQLException {
        c.setAutoCommit(false);
        try (var s = c.createStatement()) {
            s.execute(settings);
            final var fingerprint = dialect.readSnapshot(c, ns).fingerprint();
            try (var rs = s.executeQuery("SELECT current_setting('TimeZone') || ' '"
                    + " || current_setting('DateStyle')")) {
                rs.next();
                return fingerprint + " " + rs.getString(1);
            }
        } finally {
            c.rollback();
        }
    }

    @Test
    void aSnapshotDoesNotDependOnTheSessionsSettings() throws Exception {
        setup("CREATE TABLE t (id int, at timestamptz DEFAULT '2020-01-01 00:00:00+00', d date DEFAULT '2020-02-01', i interval DEFAULT '1 day 02:03', f float8 DEFAULT 0.1)");
        try (var c = ds.getConnection()) {
            final var plain = fingerprintUnder(c,
                    "SET LOCAL TimeZone = 'UTC'; SET LOCAL DateStyle = 'ISO, MDY'");
            assertEquals(plain.replace("UTC ISO, MDY", "Asia/Tokyo ISO, DMY"),
                    fingerprintUnder(c, "SET LOCAL TimeZone = 'Asia/Tokyo';"
                    + " SET LOCAL DateStyle = 'ISO, DMY'; SET LOCAL IntervalStyle = 'iso_8601';"
                    + " SET LOCAL extra_float_digits = -15; SET LOCAL quote_all_identifiers = on"));
        }
    }

    @Test
    void aDumpKeepsColumnStorageAndPartitioning() throws Exception {
        final var script = "CREATE TABLE t (id int, body text COMPRESSION pglz);"
                + " ALTER TABLE t ALTER COLUMN body SET STORAGE EXTERNAL;"
                + " CREATE TABLE p (id int, d int) PARTITION BY RANGE (id);"
                + " CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10)";
        converges(script, DEFAULTS);
        final var dump = reconciler(script, DEFAULTS).build().dump();
        dropNamespace();
        createNamespace();
        converges(dump, DEFAULTS);
        assertEquals("e", value("SELECT attstorage FROM pg_attribute"
                + " WHERE attrelid = '$ns.t'::regclass AND attname = 'body'"));
        assertEquals("p", value("SELECT relkind FROM pg_class WHERE oid = '$ns.p'::regclass"));
    }
}
