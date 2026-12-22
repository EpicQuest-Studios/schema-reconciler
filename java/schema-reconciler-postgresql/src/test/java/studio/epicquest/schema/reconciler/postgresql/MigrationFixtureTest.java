package studio.epicquest.schema.reconciler.postgresql;

import static org.junit.jupiter.api.Assertions.assertEquals;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.sql.SQLException;
import java.util.Arrays;
import java.util.List;
import java.util.concurrent.atomic.AtomicLong;
import java.util.stream.Stream;
import javax.sql.DataSource;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.DynamicTest;
import org.junit.jupiter.api.TestFactory;
import studio.epicquest.schema.reconciler.Decision;
import studio.epicquest.schema.reconciler.DesiredState;
import studio.epicquest.schema.reconciler.ReconcileOutcome;
import studio.epicquest.schema.reconciler.ReconcilePolicy;
import studio.epicquest.schema.reconciler.SchemaReconciler;

/** The shared migrations in {@code java/fixtures/migrations/postgresql.sql}. */
class MigrationFixtureTest {

    private static final Path FIXTURE = Path.of("../fixtures/migrations/postgresql.sql");
    private static final AtomicLong SEQUENCE = new AtomicLong();
    private static final String RUN_ID = Long.toHexString(System.nanoTime());

    private final DataSource ds = PgTestDatabase.dataSource();

    @AfterAll
    static void stopDatabase() {
        PgTestDatabase.stop();
    }

    @TestFactory
    Stream<DynamicTest> migrationsConverge() throws IOException {
        return Arrays.stream(Files.readString(FIXTURE).split("\n-- case: ")).skip(1).map(block -> {
            final var parts = block.split("\n-- (?:actual|desired)\n", -1);
            final var head = parts[0].split("\n-- flags: ", 2);
            final var flags = head.length > 1 ? head[1] : "";
            return DynamicTest.dynamicTest(head[0], () -> converges(parts[1], parts[2], flags));
        });
    }

    private void converges(String actual, String desired, String flags) throws SQLException {
        final var ns = "mig_" + RUN_ID + "_" + SEQUENCE.incrementAndGet();
        PgTestDatabase.execute(ds, "CREATE SCHEMA " + ns);
        try {
            // statement by statement: the driver cannot split a BEGIN ATOMIC body
            try (var c = ds.getConnection(); var s = c.createStatement()) {
                s.execute("SET search_path = " + ns);
                new PostgreSqlDialect().executeScript(c, actual, ns);
                s.execute("RESET search_path");
            }
            final var policy = ReconcilePolicy.defaults().withPrune(true)
                    .withDestructive(Decision.APPLY)
                    .withUnsupported(flags.contains("unsupported") ? Decision.REPORT : Decision.FAIL);
            final var reconciler = SchemaReconciler.builder().dataSource(ds).namespace(ns)
                    .dialect(new PostgreSqlDialect()).desiredState(DesiredState.ofScript(desired))
                    .policy(policy).concurrentIndexes(flags.contains("concurrent")).build();
            assertEquals(ReconcileOutcome.RECONCILED, reconciler.reconcile().outcome());
            assertEquals(List.of(), reconciler.reconcile().plan().changes());
        } finally {
            PgTestDatabase.execute(ds, "DROP SCHEMA " + ns + " CASCADE");
        }
    }
}
