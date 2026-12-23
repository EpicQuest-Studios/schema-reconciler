package studio.epicquest.schema.reconciler.postgresql;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.sql.Connection;
import java.sql.SQLException;
import java.util.ArrayList;
import java.util.List;
import java.util.OptionalInt;
import java.util.function.UnaryOperator;
import java.util.regex.Pattern;
import javax.sql.DataSource;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.Test;
import studio.epicquest.schema.reconciler.ConfigurationException;
import studio.epicquest.schema.reconciler.Decision;
import studio.epicquest.schema.reconciler.DesiredState;
import studio.epicquest.schema.reconciler.ProofException;
import studio.epicquest.schema.reconciler.ProofOptions;
import studio.epicquest.schema.reconciler.ProofReport;
import studio.epicquest.schema.reconciler.ReconcilePolicy;
import studio.epicquest.schema.reconciler.SchemaReconciler;

/** What prove() has to get right on PostgreSQL beyond the shared scenarios (5.9, A.8). */
class ProofTest {

    private static final String RUN = Long.toString(System.nanoTime(), 36);
    private static final String REAL = "rcl_real_" + RUN;
    private static final String COPY = "rcl_copy_" + RUN;
    private static final ProofOptions NOTHING = ProofOptions.schemaOnly();

    private static DataSource real;
    private static DataSource copy;
    private static int sequence;

    @BeforeAll
    static void createDatabases() throws SQLException {
        PgTestDatabase.execute(PgTestDatabase.dataSource(), "CREATE DATABASE " + REAL);
        PgTestDatabase.execute(PgTestDatabase.dataSource(), "CREATE DATABASE " + COPY);
        real = PgTestDatabase.database(REAL);
        copy = PgTestDatabase.database(COPY);
    }

    @AfterAll
    static void dropDatabases() throws SQLException {
        PgTestDatabase.execute(PgTestDatabase.dataSource(), "DROP DATABASE IF EXISTS " + REAL);
        PgTestDatabase.execute(PgTestDatabase.dataSource(), "DROP DATABASE IF EXISTS " + COPY);
        PgTestDatabase.stop();
    }

    private static List<String> values(DataSource source, String sql) throws SQLException {
        try (Connection c = source.getConnection(); var s = c.createStatement(); var rs = s.executeQuery(sql)) {
            final var out = new ArrayList<String>();
            while (rs.next()) {
                out.add(rs.getString(1));
            }
            return out;
        }
    }

    private static List<String> schemas() throws SQLException {
        return values(copy, "SELECT nspname FROM pg_namespace"
                + " WHERE nspname !~ '^pg_' AND nspname <> 'information_schema' ORDER BY 1");
    }

    private static ProofReport prove(String old, String script, ProofOptions options,
                                     UnaryOperator<SchemaReconciler.Builder> configure) throws SQLException {
        return prove(old, script, options, configure, "p" + ++sequence);
    }

    /** Loads the old schema into a new namespace and proves the plan for the new one. */
    private static ProofReport prove(String old, String script, ProofOptions options,
                                     UnaryOperator<SchemaReconciler.Builder> configure, String namespace)
            throws SQLException {
        if (!namespace.equals("public")) {
            PgTestDatabase.execute(real, "CREATE SCHEMA " + namespace);
        }
        on(old, configure, namespace).reconcile();
        final var reconciler = on(script, configure, namespace);
        return reconciler.proveJson(reconciler.plan().toJson(), options);
    }

    private static SchemaReconciler on(String script, UnaryOperator<SchemaReconciler.Builder> configure,
                                       String namespace) {
        return configure.apply(SchemaReconciler.builder().dataSource(real).scratchDataSource(copy)
                .namespace(namespace).dialect(new PostgreSqlDialect())
                .desiredState(DesiredState.ofScript(script))).build();
    }

    private static void matches(Throwable e, String pattern) {
        assertTrue(Pattern.compile(pattern, Pattern.DOTALL).matcher(e.getMessage()).find(),
                pattern + " in: " + e.getMessage());
    }

    private static String widths(String n, String c, String v, String i) {
        return "CREATE DOMAIN money2 AS numeric(10,2); CREATE TABLE t (n " + n + ", c " + c + ", v " + v
                + ", i " + i + ", d money2, g int GENERATED ALWAYS AS (1) STORED)";
    }

    @Test
    void widenedColumnsKeepTheirValues() throws Exception {
        final var report = prove(widths("numeric(6,2)", "char(3)", "varchar(5)", "int"),
                widths("numeric(12,5)", "char(9)", "text", "bigint"),
                ProofOptions.seed("INSERT INTO t VALUES (1.50, 'a', 'b ', 7, 1.10), (NULL, '', '', -1, 100)"),
                UnaryOperator.identity());
        assertEquals(List.of(), report.losses());
        assertEquals(4, report.result().applied().size());
        assertEquals(List.of("public"), schemas(), "the copy must be gone");
    }

    @Test
    void runsTheStepsThatCommitOnTheCopyToo() throws Exception {
        final var old = "CREATE TYPE e AS ENUM ('a'); CREATE TABLE t (id int, e e);"
                + " CREATE TABLE p (id int PRIMARY KEY)";
        final var report = prove(old, "CREATE TYPE e AS ENUM ('a', 'b'); CREATE TABLE t (id int, e e DEFAULT 'b',"
                + " CONSTRAINT pos CHECK (id > 0)); CREATE INDEX i ON t (id); CREATE TABLE p (id int PRIMARY KEY)",
                ProofOptions.seed("INSERT INTO ${namespace}.t VALUES (1, 'a')"),
                b -> b.concurrentIndexes(true).stagedConstraints(true));
        assertEquals(OptionalInt.of(1), report.tables().stream()
                .filter(t -> t.table().name().equals("t")).findFirst().orElseThrow().rowsAfter());
        assertEquals(List.of("public"), schemas());
        matches(assertThrows(ProofException.class, () -> prove(old, old + "; CREATE UNIQUE INDEX i ON t (id)",
                ProofOptions.seed("INSERT INTO t VALUES (1, 'a'), (1, 'a')"), b -> b.concurrentIndexes(true))),
                "failed on the copy at CREATE INDEX t\\.i: .*(duplicat|unique)");
        assertEquals(List.of("public"), schemas(), "gone after a failure behind a commit");
    }

    @Test
    void aDroppedPartitionExplainsTheRowsItsTableLost() throws Exception {
        final var kept = "CREATE TABLE m (id int) PARTITION BY RANGE (id);"
                + " CREATE TABLE m1 PARTITION OF m FOR VALUES FROM (0) TO (10)";
        final var old = kept + "; CREATE TABLE m2 PARTITION OF m FOR VALUES FROM (10) TO (20)";
        final var seed = ProofOptions.seed("INSERT INTO m VALUES (1), (11), (12)");
        final var policy = ReconcilePolicy.defaults().withPrune(true).withDestructive(Decision.APPLY);
        final var e = assertThrows(ProofException.class, () -> prove(old, kept, seed, b -> b.policy(policy)));
        matches(e, "TABLE m: 2 rows lost as planned, but not approved by name");
        final var code = Pattern.compile("approval code ([0-9a-f]{32})").matcher(e.getMessage());
        assertTrue(code.find(), e.getMessage());
        final var losses = prove(old, kept, seed,
                b -> b.policy(policy.withApprovedChange(code.group(1)))).losses();
        assertEquals(1, losses.size());
        assertEquals(2, losses.getFirst().count());
        assertTrue(losses.getFirst().approved());
    }

    @Test
    void aDefaultEqualToTheNamespaceNameIsOrdinaryText() throws Exception {
        PgTestDatabase.execute(real, "CREATE SCHEMA shop; SET search_path = shop;"
                + " CREATE TABLE t (id int, kind text DEFAULT 'shop'); COMMENT ON TABLE t IS 'see shop.t'");
        final var reconciler = on("CREATE TABLE t (id int, kind text DEFAULT 'shop', n int)",
                UnaryOperator.identity(), "shop");
        assertEquals(List.of(), reconciler.prove(reconciler.plan(),
                ProofOptions.seed("INSERT INTO t VALUES (1, 'shop'), (2, 'mail@shop.example')")).losses());
    }

    @Test
    void namesWhatIsInTheWayInTheScratchDatabaseAndLeavesItAlone() throws Exception {
        final var table = "CREATE TABLE t (id int)";
        matches(assertThrows(ConfigurationException.class,
                () -> prove("", table, NOTHING, UnaryOperator.identity(), "public")),
                "scratch database '" + COPY + "' already has an empty schema \"public\","
                + " which PostgreSQL creates in every new database\\. .*DROP SCHEMA \"public\";");
        assertEquals(List.of("public"), schemas());
        PgTestDatabase.execute(copy, "CREATE EXTENSION citext SCHEMA public;"
                + " CREATE TABLE public.mine (id int PRIMARY KEY)");
        matches(assertThrows(ConfigurationException.class,
                () -> prove("", table, NOTHING, UnaryOperator.identity(), "public")),
                "already has a schema \"public\" with 2 objects"
                + " \\(extension citext, table (public\\.)?mine\\); prove\\(\\) only");
        assertEquals(1, values(copy, "SELECT 1 FROM pg_extension WHERE extname = 'citext'").size());
        PgTestDatabase.execute(copy, "DROP SCHEMA public CASCADE");
        try {
            prove("", table, NOTHING, UnaryOperator.identity(), "public");
            assertEquals(List.of(), schemas());
        } finally {
            PgTestDatabase.execute(copy, "CREATE SCHEMA public");
        }
        final var same = assertThrows(ConfigurationException.class, () -> prove("", table, NOTHING,
                b -> b.scratchDataSource(PgTestDatabase.database(REAL))));
        matches(same, "points to the same database");
        assertFalse(same.getMessage().contains("DROP"), same.getMessage());
    }

    @Test
    void anExtensionThatIsElsewhereInTheScratchDatabaseIsNotMoved() throws Exception {
        final var extension = "CREATE EXTENSION IF NOT EXISTS citext SCHEMA ${namespace}";
        PgTestDatabase.execute(copy, "CREATE SCHEMA other; CREATE EXTENSION citext SCHEMA other");
        try {
            matches(assertThrows(ProofException.class, () -> prove(extension,
                    extension + "; CREATE TABLE t (id int)", NOTHING, UnaryOperator.identity())),
                    "not identical to the target: .*EXTENSION extension:citext");
            assertEquals(List.of("other"), values(copy,
                    "SELECT extnamespace::regnamespace::text FROM pg_extension WHERE extname = 'citext'"));
        } finally {
            PgTestDatabase.execute(copy, "DROP SCHEMA other CASCADE");
        }
    }
}
