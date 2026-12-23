package studio.epicquest.schema.reconciler.internal;

import java.sql.Connection;
import java.sql.SQLException;
import java.sql.Statement;
import java.time.Duration;
import java.lang.ref.ReferenceQueue;
import java.lang.ref.WeakReference;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.TreeSet;
import java.util.function.BiPredicate;
import java.util.function.Function;
import java.util.function.Predicate;
import java.util.stream.Collectors;
import javax.sql.DataSource;
import studio.epicquest.schema.reconciler.ApplyException;
import studio.epicquest.schema.reconciler.ConfigurationException;
import studio.epicquest.schema.reconciler.Decision;
import studio.epicquest.schema.reconciler.DesiredState;
import studio.epicquest.schema.reconciler.DesiredStateException;
import studio.epicquest.schema.reconciler.HookPhase;
import studio.epicquest.schema.reconciler.HookContext;
import studio.epicquest.schema.reconciler.HookStore;
import studio.epicquest.schema.reconciler.SchemaHook;
import studio.epicquest.schema.reconciler.LockTimeoutException;
import studio.epicquest.schema.reconciler.PlanningException;
import studio.epicquest.schema.reconciler.ProofException;
import studio.epicquest.schema.reconciler.ProofOptions;
import studio.epicquest.schema.reconciler.ProofReport;
import studio.epicquest.schema.reconciler.ReconcileListener;
import studio.epicquest.schema.reconciler.ReconcileOutcome;
import studio.epicquest.schema.reconciler.ReconcilePolicy;
import studio.epicquest.schema.reconciler.ReconcileReport;
import studio.epicquest.schema.reconciler.RunTimings;
import studio.epicquest.schema.reconciler.SchemaReconcilerException;
import studio.epicquest.schema.reconciler.StalePlanException;
import studio.epicquest.schema.reconciler.TimedPlan;
import studio.epicquest.schema.reconciler.VerificationException;
import studio.epicquest.schema.reconciler.model.Definition;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.DifferenceType;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectIds;
import studio.epicquest.schema.reconciler.model.ChangeAction;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.ReconcilePlan;
import studio.epicquest.schema.reconciler.model.RenameHint;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.spi.Dialect;
import studio.epicquest.schema.reconciler.spi.RenderOptions;

/**
 * The shared step machine of spec 5.1 behind {@code plan()}, {@code reconcile()}
 * and {@code apply(plan)}.
 */
public final class Engine {

    private static final System.Logger LOG =
            System.getLogger("studio.epicquest.schema.reconciler");

    /**
     * Weak, identity-compared key: a plan is hashed and compared by reference
     * (never by its record contents) and its metadata is dropped once the
     * plan is garbage collected.
     */
    private static final class IdentityKey extends WeakReference<ReconcilePlan> {
        private final int hash;

        IdentityKey(ReconcilePlan plan, ReferenceQueue<ReconcilePlan> queue) {
            super(plan, queue);
            this.hash = System.identityHashCode(plan);
        }

        @Override
        public int hashCode() {
            return hash;
        }

        @Override
        public boolean equals(Object other) {
            return this == other || (other instanceof IdentityKey key
                    && get() != null && get() == key.get());
        }
    }

    private void putMeta(ReconcilePlan plan, PlanMeta meta) {
        synchronized (planMeta) {
            purgeCollected();
            planMeta.put(new IdentityKey(plan, collectedPlans), meta);
        }
    }

    private PlanMeta metaOf(ReconcilePlan plan) {
        synchronized (planMeta) {
            purgeCollected();
            return planMeta.get(new IdentityKey(plan, null));
        }
    }

    private void purgeCollected() {
        for (var ref = collectedPlans.poll(); ref != null; ref = collectedPlans.poll()) {
            planMeta.remove(ref);
        }
    }

    /** Metadata retained per issued plan for {@code apply()}. */
    private record PlanMeta(SchemaSnapshot desired,
                            Map<ObjectId, Map<ObjectId, Definition>> coveredByParent) { }

    private final DataSource dataSource;
    private final DataSource scratchDataSource;
    private final String namespace;
    private final DesiredState desiredState;
    private final ReconcilePolicy policy;
    private final Duration lockTimeout;
    private final Duration statementTimeout;
    private final ReconcileListener listener;
    private final Predicate<ObjectId> objectFilter;
    private final boolean concurrentIndexes;
    private final List<RenameHint> renameHints;
    private final List<ObjectId> configuredRetireTargets;
    private final List<BiPredicate<String, String>> externalPartitionMatchers;
    private final Predicate<ObjectId> pruneFilter;
    private final List<SchemaHook> hooks;
    private final HookStore hookStore;
    private final Duration ddlLockTimeout;
    private final int ddlLockRetries;
    private final boolean stagedConstraints;
    private final DialectResolver resolver;
    /** The open connection of a proof's copy, which this engine works on and does not close. */
    private final Connection copy;
    private final Map<IdentityKey, PlanMeta> planMeta = new HashMap<>();
    private final ReferenceQueue<ReconcilePlan> collectedPlans = new ReferenceQueue<>();
    private List<RenameHint> scriptHints = List.of();
    private List<ObjectId> scriptRetireTargets = List.of();

    public Engine(DataSource dataSource, DataSource scratchDataSource, String namespace,
                  DesiredState desiredState, Dialect dialect, ReconcilePolicy policy,
                  Duration lockTimeout, Duration statementTimeout,
                  ReconcileListener listener, Predicate<ObjectId> objectFilter) {
        this(dataSource, scratchDataSource, namespace, desiredState, dialect,
                policy, lockTimeout, statementTimeout, listener, objectFilter,
                false, List.of(), List.of(), List.of(), id -> true, List.of(), null,
                null, 0, false);
    }

    public Engine(DataSource dataSource, DataSource scratchDataSource, String namespace,
                  DesiredState desiredState, Dialect dialect, ReconcilePolicy policy,
                  Duration lockTimeout, Duration statementTimeout,
                  ReconcileListener listener, Predicate<ObjectId> objectFilter,
                  boolean concurrentIndexes, List<RenameHint> renameHints) {
        this(dataSource, scratchDataSource, namespace, desiredState, dialect,
                policy, lockTimeout, statementTimeout, listener, objectFilter,
                concurrentIndexes, renameHints, List.of(), List.of(), id -> true,
                List.of(), null, null, 0, false);
    }

    public Engine(DataSource dataSource, DataSource scratchDataSource, String namespace,
                  DesiredState desiredState, Dialect dialect, ReconcilePolicy policy,
                  Duration lockTimeout, Duration statementTimeout,
                  ReconcileListener listener, Predicate<ObjectId> objectFilter,
                  boolean concurrentIndexes, List<RenameHint> renameHints,
                  List<ObjectId> retireTargets,
                  List<BiPredicate<String, String>> externalPartitionMatchers,
                  Predicate<ObjectId> pruneFilter, List<SchemaHook> hooks,
                  HookStore hookStore, Duration ddlLockTimeout, int ddlLockRetries,
                  boolean stagedConstraints) {
        this(dataSource, scratchDataSource, namespace, desiredState, dialect, policy, lockTimeout,
                statementTimeout, listener, objectFilter, concurrentIndexes, renameHints, retireTargets,
                externalPartitionMatchers, pruneFilter, hooks, hookStore, ddlLockTimeout, ddlLockRetries,
                stagedConstraints, null);
    }

    private Engine(DataSource dataSource, DataSource scratchDataSource, String namespace,
                   DesiredState desiredState, Dialect dialect, ReconcilePolicy policy,
                   Duration lockTimeout, Duration statementTimeout,
                   ReconcileListener listener, Predicate<ObjectId> objectFilter,
                   boolean concurrentIndexes, List<RenameHint> renameHints,
                   List<ObjectId> retireTargets,
                   List<BiPredicate<String, String>> externalPartitionMatchers,
                   Predicate<ObjectId> pruneFilter, List<SchemaHook> hooks,
                   HookStore hookStore, Duration ddlLockTimeout, int ddlLockRetries,
                   boolean stagedConstraints, Connection copy) {
        this.copy = copy;
        this.dataSource = dataSource;
        this.scratchDataSource = scratchDataSource;
        this.namespace = namespace;
        this.desiredState = desiredState;
        this.policy = policy;
        this.lockTimeout = lockTimeout;
        this.statementTimeout = statementTimeout;
        this.listener = listener;
        this.concurrentIndexes = concurrentIndexes;
        this.renameHints = List.copyOf(renameHints);
        this.configuredRetireTargets = List.copyOf(retireTargets);
        this.externalPartitionMatchers = List.copyOf(externalPartitionMatchers);
        this.pruneFilter = pruneFilter;
        this.hookStore = hookStore;
        this.ddlLockTimeout = ddlLockTimeout;
        this.ddlLockRetries = ddlLockRetries;
        this.stagedConstraints = stagedConstraints;
        final var managed = hookStore == null ? java.util.Optional.<ObjectId>empty()
                : hookStore.managedTable(namespace);
        this.objectFilter = managed.<Predicate<ObjectId>>map(table ->
                id -> !id.equals(table) && objectFilter.test(id)).orElse(objectFilter);
        this.hooks = hooks.stream()
                .sorted(java.util.Comparator.comparing(SchemaHook::phase)
                        .thenComparingInt(SchemaHook::order)
                        .thenComparing(SchemaHook::id))
                .toList();
        this.resolver = new DialectResolver(dialect);
    }

    /** Spec 5.1 plan(): steps 1–5, returning the plan without evaluating policy or applying. */
    public ReconcilePlan plan() {
        requireDesiredState("plan");
        return planTimed().plan();
    }

    /** {@link #plan()} with the phase timings of the planning run. */
    public TimedPlan planTimed() {
        requireDesiredState("planTimed");
        final var clock = new PhaseClock();
        try (Session session = open()) {
            var t = clock.now();
            try {
                session.lock();
            } finally {
                clock.lockWait = clock.since(t);
            }
            t = clock.now();
            final SchemaSnapshot actual;
            try {
                actual = session.readActual();
            } finally {
                clock.readActual = clock.since(t);
            }
            t = clock.now();
            final SchemaSnapshot desired;
            try {
                desired = loadDesired(session);
            } finally {
                clock.loadDesired = clock.since(t);
            }
            t = clock.now();
            final PlanBuilder.Built built;
            try {
                built = buildPlan(session.dialect, effectiveActual(actual, desired), desired);
            } finally {
                clock.plan = clock.since(t);
            }
            // nothing is applied by plan(), so a listener failure is a planning failure
            try {
                listener.planned(built.plan());
            } catch (RuntimeException e) {
                throw new PlanningException(
                        "namespace '" + namespace + "': listener aborted planning", e);
            }
            putMeta(built.plan(), new PlanMeta(desired, built.coveredByParent()));
            return new TimedPlan(built.plan(), clock.snapshot());
        } catch (SchemaReconcilerException e) {
            throw e.withTimings(clock.snapshot());
        }
    }

    /** Spec 5.1 reconcile(): the full sequence. */
    public ReconcileReport reconcile() {
        requireDesiredState("reconcile");
        return retryingLockTimeouts(this::reconcileOnce);
    }

    /** How one attempt of a run ended, for the caller that may start another. */
    private static final class Attempt {
        private boolean lockTimedOut;
    }

    /**
     * Runs again, from the connection on, when a change could not get its lock
     * in time and nothing was committed: the rollback in between lets the
     * queries that queued behind the change proceed (5.1).
     */
    private ReconcileReport retryingLockTimeouts(Function<Attempt, ReconcileReport> run) {
        for (var retry = 0; ; retry++) {
            final var attempt = new Attempt();
            try {
                return run.apply(attempt);
            } catch (SchemaReconcilerException e) {
                if (!attempt.lockTimedOut || retry >= ddlLockRetries) {
                    throw e;
                }
                final var delay = Math.min(200L << Math.min(retry, 5), 5000L);
                LOG.log(System.Logger.Level.WARNING, "namespace ''{0}'': a change could not get its"
                                + " lock within {1}, retrying in {2}ms ({3} of {4})",
                        namespace, ddlLockTimeout, delay, retry + 1, ddlLockRetries);
                try {
                    Thread.sleep(delay);
                } catch (InterruptedException interrupted) {
                    Thread.currentThread().interrupt();
                    throw e;
                }
            }
        }
    }

    private ReconcileReport reconcileOnce(Attempt attempt) {
        final var start = System.nanoTime();
        final var clock = new PhaseClock();
        try (Session session = open()) {
            var t = clock.now();
            try {
                session.lock();
            } finally {
                clock.lockWait = clock.since(t);
            }
            t = clock.now();
            final SchemaSnapshot actual;
            try {
                actual = session.readActual();
            } finally {
                clock.readActual = clock.since(t);
            }
            t = clock.now();
            final SchemaSnapshot desired;
            try {
                desired = loadDesired(session);
            } finally {
                clock.loadDesired = clock.since(t);
            }
            final var effectiveActual = effectiveActual(actual, desired);
            t = clock.now();
            final PlanBuilder.Built built;
            try {
                built = buildPlan(session.dialect, effectiveActual, desired);
            } finally {
                clock.plan = clock.since(t);
            }
            notifyPlanned(built.plan(), List.of());
            PolicyEvaluator.Evaluation evaluation =
                    new PolicyEvaluator(session.dialect, policy)
                            .evaluate(built.plan(), effectiveActual, desired);
            final var outcome = applyAndVerify(session, built.plan(), evaluation,
                    built.coveredByParent(), clock, desired, attempt);
            session.commit();
            final var unexpected = unexpected(built.plan().differences());
            final var unsupported = unsupported(built.plan());
            logUnexpectedAndUnsupported(outcome.left(), unsupported);
            return new ReconcileReport(outcome.outcome(), built.plan(), outcome.applied(),
                    outcome.reported(), unexpected, unsupported,
                    Duration.ofNanos(System.nanoTime() - start), clock.snapshot());
        } catch (SchemaReconcilerException e) {
            throw e.withTimings(clock.snapshot());
        }
    }

    /** Spec 5.1 apply(): the same sequence, driven by a previously issued plan. */
    public ReconcileReport apply(ReconcilePlan plan) {
        requireDesiredState("apply");
        return retryingLockTimeouts(attempt -> applyOnce(plan, attempt));
    }

    private ReconcileReport applyOnce(ReconcilePlan plan, Attempt attempt) {
        final var start = System.nanoTime();
        final var clock = new PhaseClock();
        refuseForeignPlan(plan);
        try (Session session = open()) {
            var t = clock.now();
            try {
                session.lock();
            } finally {
                clock.lockWait = clock.since(t);
            }
            t = clock.now();
            final SchemaSnapshot actual;
            try {
                actual = session.readActual();
            } finally {
                clock.readActual = clock.since(t);
            }
            if (externalPartitionMatchers.isEmpty()) {
                verifyPlan(plan, session.dialect, actual);
            }
            t = clock.now();
            final SchemaSnapshot desired;
            try {
                desired = desiredFor(plan, session);
            } finally {
                clock.loadDesired = clock.since(t);
            }
            final var effectiveActual = effectiveActual(actual, desired);
            if (!externalPartitionMatchers.isEmpty()) {
                verifyPlan(plan, session.dialect, effectiveActual);
            }
            final var meta = metaOf(plan);
            final Map<ObjectId, Map<ObjectId, Definition>> covered;
            if (meta != null) {
                covered = meta.coveredByParent();
            } else {
                t = clock.now();
                try {
                    covered = recompute(plan, session, effectiveActual, desired).coveredByParent();
                } finally {
                    clock.plan = clock.since(t);
                }
            }
            notifyPlanned(plan, List.of());
            PolicyEvaluator.Evaluation evaluation =
                    new PolicyEvaluator(session.dialect, policy)
                            .evaluate(plan, effectiveActual, desired);
            final var outcome = applyAndVerify(session, plan, evaluation, covered, clock,
                    desired, attempt);
            session.commit();
            final var unexpected = unexpected(plan.differences());
            final var unsupported = unsupported(plan);
            logUnexpectedAndUnsupported(outcome.left(), unsupported);
            return new ReconcileReport(outcome.outcome(), plan, outcome.applied(),
                    outcome.reported(), unexpected, unsupported,
                    Duration.ofNanos(System.nanoTime() - start), clock.snapshot());
        } catch (SchemaReconcilerException e) {
            throw e.withTimings(clock.snapshot());
        }
    }

    /**
     * Spec 3.1 {@code dump()}: steps 1 to 3 of 5.1 — connect, lock, read the
     * actual snapshot — rendered as a namespace-neutral desired-state script.
     * Requires no {@code desiredState}; the target is never mutated.
     */
    public String dump() {
        try (Session session = open(false)) {
            session.lock();
            return DumpRenderer.render(session.dialect, namespace,
                    ExternalPartitions.suppress(session.readActual(), null,
                            externalPartitionMatchers, false));
        }
    }

    /** What a proof learned from the target; {@code schema} is it as a script. */
    private record ProofSubject(ProofCopy copy, Dialect dialect, SchemaSnapshot actual,
                                SchemaSnapshot desired, String schema, PlanBuilder.Built built) { }

    /** Spec 5.9: runs a plan on a copy of the target, which is only read. */
    public ProofReport prove(ReconcilePlan plan, ProofOptions options) {
        requireDesiredState("prove");
        final var start = System.nanoTime();
        for (final var id : options.hooksInSeed()) {
            if (hooks.stream().noneMatch(hook -> hook.id().equals(id))) {
                throw new ConfigurationException(named("hooksInSeed names '" + id
                        + "', but no hook with this id is registered"));
            }
        }
        refuseForeignPlan(plan);
        final var subject = copyTarget(plan, options.hooksInSeed());
        Throwable failure = null;
        try {
            return proveOn(plan, subject, options.seed(), start);
        } catch (RuntimeException | Error e) {
            failure = e;
            throw e;
        } finally {
            try {
                subject.copy().drop();
            } catch (SQLException | RuntimeException e) {
                final var unremoved = new SchemaReconcilerException(named("could not remove the copy"
                        + " from the scratch database: " + e.getMessage()), e);
                if (failure == null) {
                    throw unremoved;
                }
                failure.addSuppressed(unremoved);
                LOG.log(System.Logger.Level.WARNING, unremoved.getMessage());
            } finally {
                closeScratch(subject.copy().connection);
            }
        }
    }

    /**
     * The part of a proof that needs the target: checks that the plan would be
     * applied there now, reads the schema, and creates the empty copy. The
     * namespace lock is released before anything runs on the copy.
     */
    private ProofSubject copyTarget(ReconcilePlan plan, Set<String> answered) {
        if (scratchDataSource == null) {
            throw new ConfigurationException(named("prove() needs a scratchDataSource"
                    + " that points to another database than the target"));
        }
        try (Session session = open(false)) {
            final var dialect = session.dialect;
            if (!dialect.supportsProof()) {
                throw new ConfigurationException(named("dialect '" + dialect.id()
                        + "' does not support prove()"));
            }
            session.lock();
            final var actual = session.readActual();
            if (externalPartitionMatchers.isEmpty()) {
                verifyPlan(plan, dialect, actual);
            }
            final var desired = desiredFor(plan, session);
            final var effectiveActual = effectiveActual(actual, desired);
            verifyPlan(plan, dialect, effectiveActual);
            final var built = recompute(plan, session, effectiveActual, desired);
            refuseUnprovenHooks(ProofRows.changesHooksMayServe(
                    applying(dialect, plan, effectiveActual, desired), actual, desired, built.renames()),
                    answered);
            final var schema = DumpRenderer.render(dialect, namespace, actual);
            final var connection = connectScratch(session);
            final var copy = new ProofCopy(connection, dialect, namespace, statementTimeout, objectFilter);
            try {
                copy.create(session.conn);
            } catch (SQLException | RuntimeException e) {
                try {
                    copy.drop();
                } catch (SQLException | RuntimeException ignored) {
                    // nothing was created
                }
                closeScratch(connection);
                if (e instanceof SchemaReconcilerException sre && names(sre)) {
                    throw sre;
                }
                if (e instanceof ConfigurationException) {
                    throw new ConfigurationException(named(e.getMessage()), e);
                }
                throw new SchemaReconcilerException(named(
                        "could not create the copy in the scratch database: " + e.getMessage()), e);
            }
            return new ProofSubject(copy, dialect, actual, desired, schema, built);
        }
    }

    private ProofReport proveOn(ReconcilePlan plan, ProofSubject subject, Optional<String> seed, long start) {
        final var copy = subject.copy();
        final var dialect = subject.dialect();
        final var actual = subject.actual();
        final var desired = subject.desired();
        Map<String, List<Map<String, String>>> before = Map.of();
        try {
            copy.run(subject.schema());
        } catch (SQLException | RuntimeException e) {
            throw unproven("the target's schema could not be loaded into the copy: " + e.getMessage(), e);
        }
        final ReconcileReport result;
        final SchemaSnapshot after;
        final List<PlannedChange> unfinished;
        final ProofRows.Compared compared;
        try {
            final var loaded = describeDifferences(actual, copy.read());
            if (!loaded.isEmpty()) {
                throw unproven("the copy is not identical to the target: " + loaded, null);
            }
            if (seed.isPresent()) {
                try {
                    copy.run(seed.get());
                } catch (SQLException | RuntimeException e) {
                    throw unproven("the seed script failed: " + e.getMessage(), e);
                }
                final var seeded = describeDifferences(actual, copy.read());
                if (!seeded.isEmpty()) {
                    throw unproven("the seed script changed the schema: " + seeded, null);
                }
                before = copy.rows(actual);
                if (before.values().stream().allMatch(List::isEmpty)) {
                    throw unproven("the seed script inserted no rows", null);
                }
            }
            final var twin = on(copy.connection, dialect);
            twin.putMeta(plan, new PlanMeta(desired, subject.built().coveredByParent()));
            try {
                result = twin.apply(plan);
                after = copy.read();
                final var left = twin.effectiveActual(after, desired);
                unfinished = applying(dialect, twin.buildPlan(dialect, left, desired).plan(), left, desired);
            } catch (SQLException | RuntimeException e) {
                final var failed = e instanceof ApplyException ae ? ae.failed() : Optional.<PlannedChange>empty();
                throw unproven("the plan failed on the copy" + failed.map(change ->
                        " at " + change.action() + " " + change.target()).orElse("")
                        + ": " + e.getMessage(), e);
            }
            compared = new ProofRows(dialect, policy, subject.built(), result.applied(), actual, desired)
                    .compare(before, seed.isPresent() ? copy.rows(after) : before);
        } catch (SQLException e) {
            throw unproven("the copy could not be read: " + e.getMessage(), e);
        }
        final var report = new ProofReport(result, seed.isPresent(), compared.tables(), compared.losses(),
                hooks.stream().map(SchemaHook::id).toList(), Duration.ofNanos(System.nanoTime() - start));
        final var refused = new ArrayList<String>();
        unfinished.forEach(change -> refused.add(change.target() + " still needs a change after the plan ran"));
        report.losses().stream().filter(loss -> !loss.approved()).map(ProofRows::describe).forEach(refused::add);
        if (!refused.isEmpty()) {
            throw new ProofException(named("the plan is not proven: " + String.join("; ", refused)), null, report);
        }
        if (!hooks.isEmpty()) {
            LOG.log(System.Logger.Level.WARNING, named("the proof did not run the hooks "
                    + quoted(report.hooksNotRun()) + ", so what they do is not proven"));
        }
        return report;
    }

    private ProofException unproven(String message, Exception cause) {
        return new ProofException(named(message), cause, null);
    }

    /** What the policy applies of a plan; what it only reports may be left. */
    private List<PlannedChange> applying(Dialect dialect, ReconcilePlan plan, SchemaSnapshot actual,
                                         SchemaSnapshot desired) {
        final var decisions = new PolicyEvaluator(dialect, policy).evaluate(plan, actual, desired).decisions();
        return plan.changes().stream().filter(change -> decisions.get(change) == Decision.APPLY).toList();
    }

    /** This engine on the copy: same settings, but no hooks and no listener. */
    private Engine on(Connection connection, Dialect dialect) {
        final var twin = new Engine(dataSource, null, namespace, desiredState, dialect, policy, lockTimeout,
                statementTimeout, ReconcileListener.NONE, objectFilter, concurrentIndexes, renameHints,
                configuredRetireTargets, externalPartitionMatchers, pruneFilter, List.of(), null,
                ddlLockTimeout, ddlLockRetries, stagedConstraints, connection);
        twin.scriptHints = scriptHints;
        twin.scriptRetireTargets = scriptRetireTargets;
        return twin;
    }

    /** A plan may depend on what a hook does to the rows, and hooks do not run in a proof. */
    private void refuseUnprovenHooks(List<PlannedChange> changes, Set<String> answered) {
        final var unproven = hooks.stream()
                .filter(hook -> hook.phase() != HookPhase.POST_COMMIT && !answered.contains(hook.id()))
                .map(SchemaHook::id).toList();
        if (!unproven.isEmpty() && !changes.isEmpty()) {
            throw unproven("hooks do not run in a proof, and the plan may depend on " + quoted(unproven)
                    + " because it changes " + changes.stream().map(change -> change.target().toString())
                            .collect(Collectors.joining(", "))
                    + ": seed the rows as they are after the hook and name it in hooksInSeed", null);
        }
    }

    private static String quoted(List<String> ids) {
        return ids.stream().map(id -> "'" + id + "'").collect(Collectors.joining(", "));
    }

    /** The objects in which a snapshot is not the expected one; empty when it is. */
    private static String describeDifferences(SchemaSnapshot expected, SchemaSnapshot found) {
        if (expected.fingerprint().equals(found.fingerprint())) {
            return "";
        }
        final var ids = new TreeSet<>(ObjectIds.ORDER);
        ids.addAll(expected.objects().keySet());
        ids.addAll(found.objects().keySet());
        final var out = new ArrayList<String>();
        for (final var id : ids) {
            final var want = expected.object(id);
            final var have = found.object(id);
            if (want.isEmpty()) {
                out.add("unexpected " + id);
            } else if (have.isEmpty()) {
                out.add("missing " + id);
            } else if (!want.get().definition().equals(have.get().definition())) {
                out.add("different " + id);
            }
        }
        return String.join(", ", out);
    }

    /** A checked connection to the scratch database, for the copy of a proof. */
    private Connection connectScratch(Session session) {
        final Connection scratch;
        try {
            scratch = scratchDataSource.getConnection();
        } catch (SQLException e) {
            throw new SchemaReconcilerException(named("could not obtain scratch connection"), e);
        }
        try {
            checkSameEngine(session.conn, scratch, session.dialect);
            session.dialect.checkAccess(scratch, null, true);
            return scratch;
        } catch (SQLException | RuntimeException e) {
            closeScratch(scratch);
            if (e instanceof ConfigurationException ce) {
                throw names(ce) ? ce : new ConfigurationException(named(ce.getMessage()), ce);
            }
            throw e instanceof RuntimeException re ? re : new SchemaReconcilerException(
                    named("could not prepare the scratch connection"), e);
        }
    }

    private static void closeScratch(Connection connection) {
        try {
            connection.close();
        } catch (SQLException e) {
            LOG.log(System.Logger.Level.WARNING, "could not close the scratch connection", e);
        }
    }

    /**
     * Rejects a foreign plan before touching the database: a namespace or
     * dialect mismatch needs no connection to diagnose (5.7).
     */
    private void refuseForeignPlan(ReconcilePlan plan) {
        final var fixed = resolver.peek();
        if (!namespace.equals(plan.targetNamespace())
                || (fixed != null && !fixed.id().equals(plan.dialectId()))) {
            throw new IllegalArgumentException("plan targets namespace '"
                    + plan.targetNamespace() + "' on dialect '" + plan.dialectId()
                    + "', this reconciler is bound to '" + namespace
                    + (fixed != null ? "' on '" + fixed.id() + "'" : "'"));
        }
    }

    private void requireDesiredState(String method) {
        if (desiredState == null) {
            throw new ConfigurationException(
                    "desiredState is required for " + method + "()");
        }
    }

    /** Accumulates per-phase durations for {@link RunTimings}; monotonic (nanoTime). */
    private static final class PhaseClock {
        Duration lockWait = Duration.ZERO;
        Duration readActual = Duration.ZERO;
        Duration loadDesired = Duration.ZERO;
        Duration plan = Duration.ZERO;
        Duration apply = Duration.ZERO;
        Duration verify = Duration.ZERO;

        long now() {
            return System.nanoTime();
        }

        Duration since(long startNanos) {
            return Duration.ofNanos(System.nanoTime() - startNanos);
        }

        RunTimings snapshot() {
            return new RunTimings(lockWait, readActual, loadDesired, plan, apply, verify);
        }
    }

    /** {@code left} holds the unexpected objects that are still there after the run. */
    private record RunOutcome(ReconcileOutcome outcome, List<PlannedChange> applied,
                              List<PlannedChange> reported, List<Difference> left) { }

    /** Spec 3.1 {@code applyJson()}: applies a plan serialised by {@code toJson()}. */
    public ReconcileReport applyJson(String serializedPlan) {
        return apply(ReconcilePlan.fromJson(serializedPlan));
    }

    private RunOutcome applyAndVerify(Session session, ReconcilePlan plan,
                                      PolicyEvaluator.Evaluation evaluation,
                                      Map<ObjectId, Map<ObjectId, Definition>> coveredByParent,
                                      PhaseClock clock, SchemaSnapshot desired,
                                      Attempt attempt) {
        try {
            return applyPhases(session, plan, evaluation, coveredByParent, clock, desired);
        } catch (SchemaReconcilerException e) {
            attempt.lockTimedOut = ddlLockTimeout != null && !session.committed
                    && isLockTimeout(session.dialect, e);
            throw e;
        }
    }

    /** Whether a lock timeout is anywhere in the error's cause chain. */
    private static boolean isLockTimeout(Dialect dialect, Throwable error) {
        for (var e = error; e != null; e = e.getCause()) {
            if (e instanceof SQLException sql && dialect.isLockTimeout(sql)) {
                return true;
            }
        }
        return false;
    }

    private RunOutcome applyPhases(Session session, ReconcilePlan plan,
                                   PolicyEvaluator.Evaluation evaluation,
                                   Map<ObjectId, Map<ObjectId, Definition>> coveredByParent,
                                   PhaseClock clock, SchemaSnapshot desired) {
        final var applied = new ArrayList<PlannedChange>();
        final var reported = new ArrayList<PlannedChange>();
        // non-transactional APPLY changes (CREATE INDEX CONCURRENTLY and
        // friends) run in a second phase, after the transactional work
        // verifies and commits
        final var deferred = new ArrayList<PlannedChange>();
        var left = unexpected(plan.differences());
        session.bindNamespace();
        session.boundLockWaits();
        final var anyApply = plan.changes().stream()
                .anyMatch(change -> evaluation.decisions().get(change) == Decision.APPLY);
        // an up-to-date plan still runs hooks so run-once convergence work can
        // be introduced without DDL; a purely reported plan must stay inert
        final var hooksEligible = plan.changes().isEmpty() || anyApply;
        final var applyStart = clock.now();
        try {
            final var committed = applyCommitsFirst(session, plan, evaluation, applied);
            if (hooksEligible) {
                runHooks(session, HookPhase.PRE_APPLY, plan, applied);
            }
            for (var change : plan.changes()) {
                if (committed.contains(change)) {
                    continue;
                }
                if (evaluation.decisions().get(change) == Decision.APPLY) {
                    if (change.nonTransactional()) {
                        deferred.add(change);
                        continue;
                    }
                    executeChange(session, change, applied);
                } else {
                    final var blocker = evaluation.demotedBy().get(change);
                    if (blocker != null) {
                        change = new PlannedChange(change.order(), change.target(), change.action(),
                                change.safety(), change.statements(), change.expected(),
                                change.reason() + " (blocked by " + blocker + ")",
                                change.nonTransactional(), change.hazard(), change.approvalCode());
                    }
                    reported.add(change);
                    LOG.log(System.Logger.Level.WARNING,
                            "namespace ''{0}'': change {1} ({2} {3}) not applied: {4}",
                            namespace, change.order(), change.action(), change.target(),
                            change.reason());
                    notifyReported(change, applied);
                }
            }
            if (hooksEligible) {
                runHooks(session, HookPhase.POST_APPLY, plan, applied);
            }
        } finally {
            clock.apply = clock.since(applyStart);
        }
        final var verifyStart = clock.now();
        try {
            left = verify(session, applied, coveredByParent, desired, left);
        } finally {
            clock.verify = clock.since(verifyStart);
        }
        // commit the transactional work before either non-transactional DDL or
        // post-commit hooks; ordinary transactional work commits once in the caller
        final var postCommit = hooksEligible && hooks.stream()
                .anyMatch(hook -> hook.phase() == HookPhase.POST_COMMIT);
        if (!deferred.isEmpty() || postCommit) {
            session.commit();
            session.autoCommit(true);
            final var phase1Count = applied.size();
            try {
                session.boundDeferredStatements();
                if (!deferred.isEmpty()) {
                    session.inDeferredNamespace(() ->
                            deferred.forEach(change -> executeChange(session, change, applied)));
                    final var deferredVerifyStart = clock.now();
                    // a dialect may read its snapshot under transaction-scoped settings
                    session.autoCommit(false);
                    try {
                        left = verify(session, applied.subList(phase1Count, applied.size()),
                                coveredByParent, desired, left);
                        session.commit();
                        session.autoCommit(true);
                    } finally {
                        clock.verify = clock.verify.plus(clock.since(deferredVerifyStart));
                    }
                }
                if (postCommit) {
                    runHooks(session, HookPhase.POST_COMMIT, plan, applied);
                }
            } finally {
                // restore the transactional session mode before the
                // outer commit/close handling
                session.autoCommit(false);
            }
        }
        final var outcome = applied.isEmpty()
                ? (plan.changes().isEmpty() ? ReconcileOutcome.UP_TO_DATE
                        : ReconcileOutcome.REPORTED_ONLY)
                : ReconcileOutcome.RECONCILED;
        return new RunOutcome(outcome, List.copyOf(applied), List.copyOf(reported), left);
    }

    /** Runs the deterministic hook slice of one phase, including run-once bookkeeping. */
    private void runHooks(Session session, HookPhase phase, ReconcilePlan plan,
                          List<PlannedChange> applied) {
        for (final var hook : hooks) {
            if (hook.phase() != phase) {
                continue;
            }
            try {
                final var checksum = hook.checksum() == null ? "" : hook.checksum();
                var execute = true;
                if (hook.runOnce()) {
                    final var recorded = hookStore.recordedChecksum(
                            session.conn, namespace, hook.id());
                    if (recorded.isPresent() && recorded.orElseThrow().equals(checksum)) {
                        execute = false;
                    } else if (recorded.isPresent()) {
                        throw new ApplyException("namespace '" + namespace + "': hook '"
                                + hook.id() + "' is recorded with a different checksum",
                                List.copyOf(applied), null);
                    }
                }
                if (execute) {
                    hook.run(new HookContext(namespace, session.dialect.id(), phase, plan,
                            List.copyOf(applied), session.conn));
                    if (hook.runOnce()) {
                        hookStore.record(session.conn, namespace, hook.id(), phase, checksum);
                    }
                }
            } catch (ApplyException e) {
                throw e;
            } catch (Exception e) {
                throw new ApplyException("namespace '" + namespace + "': hook '" + hook.id()
                        + "' failed in " + phase + ": " + e.getMessage(), e,
                        List.copyOf(applied), null);
            }
        }
    }

    /**
     * Applies and commits the changes whose result the rest of the run could
     * not use before a commit, then continues in a new transaction (5.1).
     */
    private List<PlannedChange> applyCommitsFirst(Session session, ReconcilePlan plan,
                                                  PolicyEvaluator.Evaluation evaluation,
                                                  List<PlannedChange> applied) {
        if (!session.dialect.capabilities().transactionalDdl()) {
            return List.of();
        }
        final var applying = plan.changes().stream()
                .filter(change -> !change.nonTransactional()
                        && evaluation.decisions().get(change) == Decision.APPLY)
                .toList();
        final var first = applying.stream()
                .filter(change -> session.dialect.commitsFirst(change, applying))
                .toList();
        for (final var change : first) {
            executeChange(session, change, applied);
        }
        if (!first.isEmpty()) {
            session.commitAndContinue();
        }
        return first;
    }

    private void executeChange(Session session, PlannedChange change,
                               List<PlannedChange> applied) {
        notifyApplying(change, applied);
        final var t0 = System.nanoTime();
        for (final var sql : change.statements()) {
            try {
                session.execute(sql);
            } catch (SQLException e) {
                throw new ApplyException("namespace '" + namespace + "': change "
                        + change.order() + " failed: " + e.getMessage(), e,
                        List.copyOf(applied), change);
            }
        }
        applied.add(change);
        notifyApplied(change, Duration.ofNanos(System.nanoTime() - t0), applied);
    }

    /**
     * Checks that the applied changes had their effect. Returns which of the
     * unexpected objects are still there, under their current names.
     */
    private List<Difference> verify(Session session, List<PlannedChange> applied,
                                    Map<ObjectId, Map<ObjectId, Definition>> coveredByParent,
                                    SchemaSnapshot desired, List<Difference> unexpected) {
        final var expectations = new LinkedHashMap<ObjectId, Definition>();
        final var droppedTargets = new ArrayList<ObjectId>();
        for (final var change : applied) {
            change.expected().ifPresent(d -> expectations.put(change.target(), d));
            if (change.action() == ChangeAction.DROP
                    && !desired.objects().containsKey(change.target())) {
                // a standalone (pruning) DROP — the target must be gone
                droppedTargets.add(change.target());
            }
            final var covered = coveredByParent.get(change.target());
            if (covered != null) {
                expectations.putAll(covered);
            }
        }
        if (expectations.isEmpty() && droppedTargets.isEmpty()
                && (applied.isEmpty() || unexpected.isEmpty())) {
            return unexpected;
        }
        final var after = session.readActual();
        final var remaining = new ArrayList<Difference>();
        expectations.forEach((id, expected) -> {
            final var object = after.objects().get(id);
            if (object == null) {
                remaining.add(new Difference(id, DifferenceType.MISSING,
                        Optional.of(expected), Optional.empty()));
            } else if (!object.definition().equals(expected)) {
                remaining.add(new Difference(id, DifferenceType.DRIFTED,
                        Optional.of(expected), Optional.of(object.definition())));
            }
        });
        for (final var id : droppedTargets) {
            final var object = after.objects().get(id);
            if (object != null) {
                remaining.add(new Difference(id, DifferenceType.UNEXPECTED,
                        Optional.empty(), Optional.of(object.definition())));
            }
        }
        if (!remaining.isEmpty()) {
            throw new VerificationException("namespace '" + namespace + "': " + remaining.size()
                    + " object(s) did not converge after apply: " + remaining.stream()
                            .map(d -> d.id().toString()).toList(), List.copyOf(remaining));
        }
        return unexpected.isEmpty() ? unexpected
                : unexpected(Differ.diff(effectiveActual(after, desired), desired, session.dialect));
    }

    private void verifyPlan(ReconcilePlan plan, Dialect dialect, SchemaSnapshot actual) {
        if (!namespace.equals(plan.targetNamespace()) || !dialect.id().equals(plan.dialectId())) {
            throw new IllegalArgumentException("plan targets namespace '"
                    + plan.targetNamespace() + "' on dialect '" + plan.dialectId()
                    + "', this reconciler is bound to '" + namespace + "' on '" + dialect.id() + "'");
        }
        if (!actual.fingerprint().equals(plan.actualFingerprint())) {
            throw new StalePlanException("namespace '" + namespace
                    + "': the target changed since this plan was issued", plan);
        }
    }

    private SchemaSnapshot desiredFor(ReconcilePlan plan, Session session) {
        final var meta = metaOf(plan);
        if (meta != null) {
            return meta.desired();
        }
        final var desired = loadDesired(session);
        if (!desired.fingerprint().equals(plan.desiredFingerprint())) {
            throw new StalePlanException("namespace '" + namespace
                    + "': the desired state differs from the one this plan was issued for", plan);
        }
        return desired;
    }

    /**
     * Refuses a plan this reconciler did not issue unless it is the one it
     * computes for the same state (5.7): the fingerprints bind the two states,
     * not the statements and safety classes the plan carries.
     */
    private PlanBuilder.Built recompute(ReconcilePlan plan,
            Session session, SchemaSnapshot actual, SchemaSnapshot desired) {
        final var computed = buildPlan(session.dialect, actual, desired);
        if (!plan.equals(computed.plan())) {
            throw new StalePlanException("namespace '" + namespace + "': the plan is not the one"
                    + " this reconciler computes for the same state, starting at "
                    + firstMismatch(plan.changes(), computed.plan().changes())
                    + ": it was edited, or issued with other planning settings"
                    + " or another library version", plan);
        }
        return computed;
    }

    private static String firstMismatch(List<PlannedChange> given, List<PlannedChange> computed) {
        for (var i = 0; i < Math.max(given.size(), computed.size()); i++) {
            final var change = i < given.size() ? given.get(i) : computed.get(i);
            if (i >= computed.size() || !change.equals(computed.get(i)) || i >= given.size()) {
                return "change " + (i + 1) + " (" + change.target() + ")";
            }
        }
        return "its differences";
    }

    private static List<Difference> unexpected(List<Difference> differences) {
        return differences.stream()
                .filter(d -> d.type() == DifferenceType.UNEXPECTED).toList();
    }

    private List<Difference> unsupported(ReconcilePlan plan) {
        return plan.differences().stream()
                .filter(d -> d.type() == DifferenceType.UNSUPPORTED
                        && policy.unsupportedDecision(d) == Decision.REPORT)
                .toList();
    }

    /**
     * The WARNING logs of spec 3.3 and 5.5: the unexpected objects that are
     * still there and, under a REPORT unsupported policy, each UNSUPPORTED
     * difference.
     */
    private void logUnexpectedAndUnsupported(List<Difference> left,
                                             List<Difference> unsupported) {
        for (final var d : left) {
            LOG.log(System.Logger.Level.WARNING,
                    "namespace ''{0}'': unexpected object {1} is not in the desired state"
                            + " and was left unchanged",
                    namespace, d.id());
        }
        for (final var d : unsupported) {
            LOG.log(System.Logger.Level.WARNING,
                    "namespace ''{0}'': unsupported object {1} requires manual handling",
                    namespace, d.id());
        }
    }

    /** The actual snapshot external runtime partitions are hidden from. */
    private SchemaSnapshot effectiveActual(SchemaSnapshot actual, SchemaSnapshot desired) {
        return ExternalPartitions.suppress(actual, desired, externalPartitionMatchers, true);
    }

    private PlanBuilder.Built buildPlan(Dialect dialect, SchemaSnapshot actual, SchemaSnapshot desired) {
        final var differences = Differ.diff(actual, desired, dialect);
        final var hints = new ArrayList<RenameHint>(renameHints.size() + scriptHints.size());
        hints.addAll(renameHints);
        hints.addAll(scriptHints);
        final var retired = new ArrayList<ObjectId>(configuredRetireTargets.size()
                + scriptRetireTargets.size());
        retired.addAll(configuredRetireTargets);
        retired.addAll(scriptRetireTargets);
        return new PlanBuilder(dialect, namespace, actual, desired,
                policy.prune(), hints, retired, pruneFilter,
                new RenderOptions(concurrentIndexes, Map.of(), stagedConstraints))
                .build(differences);
    }

    private SchemaSnapshot loadDesired(Session session) {
        final var separate = scratchDataSource != null;
        Connection scratch;
        try {
            scratch = separate ? scratchDataSource.getConnection() : session.conn;
        } catch (SQLException e) {
            throw new SchemaReconcilerException(
                    "namespace '" + namespace + "': could not obtain scratch connection", e);
        }
        var restoreAutoCommit = false;
        try {
            if (separate) {
                checkSameEngine(session.conn, scratch, session.dialect);
                try {
                    session.dialect.checkAccess(scratch, null, true);
                } catch (ConfigurationException e) {
                    throw names(e) ? e : new ConfigurationException(named(e.getMessage()), e);
                }
                if (session.dialect.capabilities().transactionalDdl()) {
                    scratch.setAutoCommit(false);
                    restoreAutoCommit = true;
                }
                if (statementTimeout != null) {
                    // the separate connection never sees the target session's
                    // SET LOCAL — the bound must be applied here too or the
                    // desired script and scratch snapshot read run unbounded
                    session.dialect.statementTimeout(scratch, statementTimeout);
                }
            }
            String scratchNamespace;
            try {
                scratchNamespace = session.dialect.createScratchNamespace(scratch, namespace);
            } catch (SQLException e) {
                throw new DesiredStateException("namespace '" + namespace
                        + "': could not create the scratch namespace", e);
            }
            try {
                ScriptProcessor processor =
                        new ScriptProcessor(desiredState.script(), namespace, scratchNamespace, session.dialect);
                this.scriptHints = processor.renameHints();
                this.scriptRetireTargets = processor.retireTargets();
                if (!processor.hasPlaceholder()
                        && !session.dialect.capabilities().sessionDefaultNamespace()) {
                    throw new DesiredStateException("namespace '" + namespace
                            + "': the script contains no ${namespace} placeholder and dialect '"
                            + session.dialect.id() + "' has no session default namespace");
                }
                if (session.dialect.capabilities().sessionDefaultNamespace()) {
                    session.dialect.bindSessionNamespace(scratch, scratchNamespace);
                }
                try {
                    session.dialect.executeScript(scratch, processor.substituted(), scratchNamespace);
                } catch (DesiredStateException e) {
                    throw names(e) ? e : new DesiredStateException(named(e.getMessage()), e);
                } catch (SQLException e) {
                    throw new DesiredStateException("namespace '" + namespace
                            + "': the desired-state script failed: " + e.getMessage(), e);
                }
                return ObjectFilter.apply(
                        session.dialect.readSnapshot(scratch, scratchNamespace), objectFilter);
            } finally {
                try {
                    session.dialect.dropScratchNamespace(scratch, scratchNamespace);
                } catch (SQLException e) {
                    throw new SchemaReconcilerException("namespace '" + namespace
                            + "': could not drop scratch namespace '" + scratchNamespace + "'", e);
                }
            }
        } catch (SQLException e) {
            throw new SchemaReconcilerException(
                    "namespace '" + namespace + "': scratch processing failed", e);
        } finally {
            if (separate) {
                try {
                    scratch.rollback();
                } catch (SQLException ignored) {
                    // already closed or committed inside dropScratchNamespace
                }
                try {
                    if (restoreAutoCommit) {
                        scratch.setAutoCommit(true);
                    }
                } catch (SQLException e) {
                    LOG.log(System.Logger.Level.WARNING,
                            "could not restore auto-commit on the scratch connection", e);
                } finally {
                    try {
                        scratch.close();
                    } catch (SQLException e) {
                        throw new SchemaReconcilerException(
                                "namespace '" + namespace + "': could not close the scratch connection", e);
                    }
                }
            }
        }
    }

    private void checkSameEngine(Connection target, Connection scratch, Dialect dialect)
            throws SQLException {
        final var tm = target.getMetaData();
        final var sm = scratch.getMetaData();
        final var sameEngine = tm.getDatabaseProductName().equals(sm.getDatabaseProductName())
                && tm.getDatabaseMajorVersion() == sm.getDatabaseMajorVersion();
        if (!sameEngine || !dialect.supports(sm)) {
            throw new ConfigurationException("namespace '" + namespace
                    + "': the scratchDataSource is not the same engine"
                    + " and major version as the target dataSource");
        }
    }

    private boolean names(Exception e) {
        return e.getMessage() != null && e.getMessage().contains("namespace '" + namespace + "'");
    }

    /** Prefixes a message raised below the engine (resolver, dialect) with the target namespace (spec 7). */
    private String named(String message) {
        return "namespace '" + namespace + "': " + message;
    }

    private Session open() {
        return open(true);
    }

    private Session open(boolean needsScratch) {
        return new Session(needsScratch);
    }

    /**
     * Spec 3.6: a listener failure during {@code reconcile()} or {@code apply()},
     * from {@code planned} too, aborts the run as {@link ApplyException}.
     */
    private void notifyPlanned(ReconcilePlan plan, List<PlannedChange> applied) {
        try {
            listener.planned(plan);
        } catch (RuntimeException e) {
            throw new ApplyException("namespace '" + namespace + "': listener aborted the run", e,
                    List.copyOf(applied), null);
        }
    }

    private void notifyApplying(PlannedChange change, List<PlannedChange> applied) {
        try {
            listener.applying(change);
        } catch (RuntimeException e) {
            throw new ApplyException("namespace '" + namespace + "': listener aborted the run", e,
                    List.copyOf(applied), change);
        }
    }

    private void notifyApplied(PlannedChange change, Duration elapsed, List<PlannedChange> applied) {
        try {
            listener.applied(change, elapsed);
        } catch (RuntimeException e) {
            throw new ApplyException("namespace '" + namespace + "': listener aborted the run", e,
                    List.copyOf(applied), change);
        }
    }

    private void notifyReported(PlannedChange change, List<PlannedChange> applied) {
        try {
            listener.reported(change);
        } catch (RuntimeException e) {
            throw new ApplyException("namespace '" + namespace + "': listener aborted the run", e,
                    List.copyOf(applied), null);
        }
    }

    /** One reconcile run's connection, dialect, lock and transaction lifecycle. */
    private final class Session implements AutoCloseable {

        private final Dialect dialect;
        private final Connection conn;
        private boolean restoreAutoCommit;
        private boolean deferredBound;
        private boolean closed;
        /** Whether this run has committed anything; it can then no longer start over. */
        private boolean committed;

        Session(boolean needsScratch) {
            try {
                conn = copy != null ? copy : dataSource.getConnection();
            } catch (SQLException e) {
                throw new SchemaReconcilerException(
                        "namespace '" + namespace + "': could not obtain a connection", e);
            }
            try {
                this.dialect = resolver.resolve(conn);
                DialectResolver.quoteOf(dialect, namespace);
                if (ddlLockTimeout != null && !dialect.supportsDdlLockTimeout()) {
                    throw new ConfigurationException("dialect '" + dialect.id()
                            + "' does not support ddlLockTimeout");
                }
                dialect.checkAccess(conn, namespace,
                        needsScratch && scratchDataSource == null);
                if (dialect.capabilities().transactionalDdl() && conn.getAutoCommit()) {
                    conn.setAutoCommit(false);
                    restoreAutoCommit = true;
                }
            } catch (RuntimeException | SQLException e) {
                closeQuietly();
                if (e instanceof ConfigurationException ce && !names(ce)) {
                    throw new ConfigurationException(named(ce.getMessage()), ce);
                }
                if (e instanceof SchemaReconcilerException sre) {
                    throw sre;
                }
                throw new SchemaReconcilerException(
                        "namespace '" + namespace + "': could not prepare the connection", e);
            }
        }

        void lock() {
            try {
                dialect.acquireLock(conn, namespace, lockTimeout);
                boundStatements();
            } catch (LockTimeoutException e) {
                throw e;
            } catch (SQLException e) {
                throw new SchemaReconcilerException(
                        "namespace '" + namespace + "': could not acquire the reconcile lock", e);
            }
        }

        private void boundStatements() throws SQLException {
            if (statementTimeout != null) {
                dialect.statementTimeout(conn, statementTimeout);
            }
        }

        /** Keeps the bound after the commit; {@link #close} restores the session's own setting. */
        void boundDeferredStatements() {
            if (statementTimeout == null) {
                return;
            }
            deferredBound = true;
            try {
                dialect.bindDeferredStatementTimeout(conn, statementTimeout);
            } catch (SQLException e) {
                throw new SchemaReconcilerException("namespace '" + namespace
                        + "': could not bound the statement time", e);
            }
        }

        SchemaSnapshot readActual() {
            try {
                return ObjectFilter.apply(dialect.readSnapshot(conn, namespace),
                        objectFilter);
            } catch (SQLException e) {
                throw new SchemaReconcilerException(
                        "namespace '" + namespace + "': could not read the catalog snapshot", e);
            }
        }

        void bindNamespace() {
            if (dialect.capabilities().sessionDefaultNamespace()) {
                try {
                    dialect.bindSessionNamespace(conn, namespace);
                } catch (SQLException e) {
                    throw new SchemaReconcilerException(
                            "namespace '" + namespace + "': could not bind the session namespace", e);
                }
            }
        }

        /** Runs non-transactional work with unqualified names bound to the namespace. */
        void inDeferredNamespace(Runnable work) {
            if (!dialect.capabilities().sessionDefaultNamespace()) {
                work.run();
                return;
            }
            try {
                dialect.bindDeferredNamespace(conn, namespace);
            } catch (SQLException e) {
                throw deferredNamespaceFailure(e);
            }
            try {
                work.run();
            } catch (RuntimeException | Error e) {
                try {
                    dialect.unbindDeferredNamespace(conn);
                } catch (SQLException restore) {
                    e.addSuppressed(restore);
                }
                throw e;
            }
            try {
                dialect.unbindDeferredNamespace(conn);
            } catch (SQLException e) {
                throw deferredNamespaceFailure(e);
            }
        }

        private SchemaReconcilerException deferredNamespaceFailure(SQLException e) {
            return new SchemaReconcilerException("namespace '" + namespace
                    + "': could not bind or restore the session namespace"
                    + " of the non-transactional phase", e);
        }

        void execute(String sql) throws SQLException {
            try (Statement statement = conn.createStatement()) {
                statement.execute(sql);
            }
        }

        void commit() {
            committed = true;
            try {
                conn.commit();
            } catch (SQLException e) {
                throw new SchemaReconcilerException(
                        "namespace '" + namespace + "': commit failed", e);
            }
        }

        /**
         * Commits and opens a new transaction with the same transaction-scoped
         * settings. The auto-commit round trip begins it on every adapter.
         */
        void commitAndContinue() {
            commit();
            autoCommit(true);
            autoCommit(false);
            try {
                boundStatements();
            } catch (SQLException e) {
                throw new SchemaReconcilerException(
                        "namespace '" + namespace + "': could not bound the statement time", e);
            }
            bindNamespace();
            boundLockWaits();
        }

        void boundLockWaits() {
            if (ddlLockTimeout == null) {
                return;
            }
            try {
                dialect.ddlLockTimeout(conn, ddlLockTimeout);
            } catch (SQLException e) {
                throw new SchemaReconcilerException(
                        "namespace '" + namespace + "': could not bound the lock waits", e);
            }
        }

        /** Switches the connection's auto-commit mode for the non-transactional phase. */
        void autoCommit(boolean on) {
            try {
                if (conn.getAutoCommit() != on) {
                    conn.setAutoCommit(on);
                }
            } catch (SQLException e) {
                throw new SchemaReconcilerException(
                        "namespace '" + namespace + "': could not switch auto-commit for the"
                                + " non-transactional phase", e);
            }
        }

        @Override
        public void close() {
            if (closed) {
                return;
            }
            closed = true;
            try {
                // roll back first: it clears an aborted transaction and
                // releases transaction-scoped locks, so explicit lock
                // release afterwards runs on a clean session
                try {
                    conn.rollback();
                } catch (SQLException e) {
                    LOG.log(System.Logger.Level.WARNING, "rollback failed", e);
                }
                if (deferredBound) {
                    try {
                        // in a transaction, a later rollback would undo the restore
                        conn.setAutoCommit(true);
                        dialect.unbindDeferredStatementTimeout(conn);
                        conn.setAutoCommit(false);
                    } catch (SQLException | RuntimeException e) {
                        LOG.log(System.Logger.Level.WARNING,
                                "restoring the session's statement timeout failed", e);
                    }
                }
                try {
                    dialect.releaseLock(conn, namespace);
                } catch (SQLException | RuntimeException e) {
                    LOG.log(System.Logger.Level.WARNING, "lock release failed", e);
                }
                try {
                    if (restoreAutoCommit) {
                        conn.setAutoCommit(true);
                    }
                } catch (SQLException e) {
                    // close() runs while an exception may be propagating: a throw
                    // here would replace it, so the failure is only logged
                    LOG.log(System.Logger.Level.WARNING,
                            "namespace ''" + namespace + "'': could not restore auto-commit", e);
                }
            } finally {
                try {
                    if (copy == null) {
                        conn.close();
                    }
                } catch (SQLException e) {
                    LOG.log(System.Logger.Level.WARNING,
                            "namespace ''" + namespace + "'': could not close the connection", e);
                }
            }
        }

        private void closeQuietly() {
            try {
                if (copy == null) {
                    conn.close();
                }
            } catch (SQLException ignored) {
                // best effort
            }
        }
    }
}
