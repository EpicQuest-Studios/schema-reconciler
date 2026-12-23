import { ApplyException } from "../ApplyException.ts";
import { ConfigurationException } from "../ConfigurationException.ts";
import { Decision } from "../Decision.ts";
import type { DesiredState } from "../DesiredState.ts";
import { DesiredStateException } from "../DesiredStateException.ts";
import { hookPhaseOrdinal } from "../HookPhase.ts";
import type { HookStore } from "../HookStore.ts";
import type { SchemaHook } from "../SchemaHook.ts";
import { Duration } from "../Duration.ts";
import { IllegalArgumentError } from "../IllegalArgumentError.ts";
import { LockTimeoutException } from "../LockTimeoutException.ts";
import { PlanningException } from "../PlanningException.ts";
import { ProofException } from "../ProofException.ts";
import type { ProofOptions } from "../ProofOptions.ts";
import { ProofReport } from "../ProofReport.ts";
import type { ReconcileListener } from "../ReconcileListener.ts";
import { ReconcileOutcome } from "../ReconcileOutcome.ts";
import type { ReconcilePolicy } from "../ReconcilePolicy.ts";
import { ReconcileReport } from "../ReconcileReport.ts";
import { RunTimings } from "../RunTimings.ts";
import { SchemaReconcilerException, messageOf } from "../SchemaReconcilerException.ts";
import { StalePlanException } from "../StalePlanException.ts";
import { TimedPlan } from "../TimedPlan.ts";
import { VerificationException } from "../VerificationException.ts";
import type { Definition } from "../model/Definition.ts";
import { ChangeAction } from "../model/ChangeAction.ts";
import { Difference } from "../model/Difference.ts";
import { DifferenceType } from "../model/DifferenceType.ts";
import type { ObjectId } from "../model/ObjectId.ts";
import { ObjectIds } from "../model/ObjectIds.ts";
import { ObjectMap } from "../model/ObjectMap.ts";
import { ObjectSet } from "../model/ObjectSet.ts";
import { PlannedChange } from "../model/PlannedChange.ts";
import { ReconcilePlan } from "../model/ReconcilePlan.ts";
import type { RenameHint } from "../model/RenameHint.ts";
import type { SchemaSnapshot } from "../model/SchemaSnapshot.ts";
import type { Dialect } from "../spi/Dialect.ts";
import type { SqlConnection, SqlDataSource } from "../spi/Sql.ts";
import { DialectResolver } from "./DialectResolver.ts";
import { Differ } from "./Differ.ts";
import { DumpRenderer } from "./DumpRenderer.ts";
import { ObjectFilter } from "./ObjectFilter.ts";
import { suppressExternalPartitions, type ExternalPartitionMatcher } from "./ExternalPartitions.ts";
import { PlanBuilder, type Built } from "./PlanBuilder.ts";
import type { Coverage } from "./PlanBuilder.ts";
import { PolicyEvaluator, type Evaluation } from "./PolicyEvaluator.ts";
import { ProofCopy } from "./ProofCopy.ts";
import { ProofRows, changesHooksMayServe, describeLoss, type TableRows } from "./ProofRows.ts";
import { ScriptProcessor } from "./ScriptProcessor.ts";

/** Metadata retained per issued plan for {@code apply()}. */
interface PlanMeta {
    readonly desired: SchemaSnapshot;
    readonly coveredByParent: Coverage;
}

/** How one attempt of a run ended, for the caller that may start another. */
interface Attempt {
    lockTimedOut: boolean;
}

interface RunOutcome {
    readonly outcome: ReconcileOutcome;
    readonly applied: readonly PlannedChange[];
    readonly reported: readonly PlannedChange[];
    /** The unexpected objects that are still there after the run. */
    readonly left: readonly Difference[];
}

/** Whether a lock timeout is anywhere in the error's cause chain. */
function isLockTimeout(dialect: Dialect, error: unknown): boolean {
    for (let e = error; e != null; e = (e as { cause?: unknown }).cause) {
        if (dialect.isLockTimeout?.(e) === true) {
            return true;
        }
    }
    return false;
}

function unexpected(differences: readonly Difference[]): Difference[] {
    return differences.filter(d => d.type === DifferenceType.UNEXPECTED);
}

function warn(message: string): void {
    console.warn(message);
}

/**
 * The shared step machine of spec 5.1 behind {@code plan()}, {@code reconcile()}
 * and {@code apply(plan)}.
 */
export class Engine {

    private readonly resolver: DialectResolver;
    /**
     * Identity-keyed, GC-managed plan metadata — Java needs a
     * {@code WeakReference} + {@code ReferenceQueue} pair for this;
     * {@link WeakMap} does exactly that in one structure.
     */
    private readonly planMeta = new WeakMap<ReconcilePlan, PlanMeta>();

    private readonly dataSource: SqlDataSource;
    private readonly scratchDataSource: SqlDataSource | undefined;
    private readonly namespace: string;
    private readonly desiredState: DesiredState | undefined;
    private readonly policy: ReconcilePolicy;
    private readonly lockTimeout: Duration;
    private readonly statementTimeout: Duration | undefined;
    private readonly listener: ReconcileListener;
    private readonly objectFilter: (id: ObjectId) => boolean;
    private readonly concurrentIndexes: boolean;
    private readonly renameHints: readonly RenameHint[];
    private readonly retireTargets: readonly ObjectId[];
    private readonly externalPartitionMatchers: readonly ExternalPartitionMatcher[];
    private readonly pruneFilter: (id: ObjectId) => boolean;
    private readonly hooks: readonly SchemaHook[];
    private readonly hookStore: HookStore | undefined;
    private readonly ddlLockTimeout: Duration | undefined;
    private readonly ddlLockRetries: number;
    private readonly stagedConstraints: boolean;
    private readonly keepOpen: boolean;
    private scriptHints: readonly RenameHint[] = [];
    private scriptRetireTargets: readonly ObjectId[] = [];

    constructor(dataSource: SqlDataSource,
                scratchDataSource: SqlDataSource | undefined,
                namespace: string,
                desiredState: DesiredState | undefined,
                dialect: Dialect | undefined,
                policy: ReconcilePolicy,
                lockTimeout: Duration,
                statementTimeout: Duration | undefined,
                listener: ReconcileListener,
                objectFilter: (id: ObjectId) => boolean,
                concurrentIndexes = false,
                renameHints: readonly RenameHint[] = [],
                retireTargets: readonly ObjectId[] = [],
                externalPartitionMatchers: readonly ExternalPartitionMatcher[] = [],
                pruneFilter: (id: ObjectId) => boolean = () => true,
                hooks: readonly SchemaHook[] = [],
                hookStore: HookStore | undefined = undefined,
                ddlLockTimeout: Duration | undefined = undefined,
                ddlLockRetries = 0,
                stagedConstraints = false,
                keepOpen = false) {
        this.keepOpen = keepOpen;
        this.dataSource = dataSource;
        this.scratchDataSource = scratchDataSource;
        this.namespace = namespace;
        this.desiredState = desiredState;
        this.policy = policy;
        this.lockTimeout = lockTimeout;
        this.statementTimeout = statementTimeout;
        this.listener = listener;
        const managedTable = hookStore?.managedTable?.(namespace);
        this.objectFilter = managedTable === undefined ? objectFilter
                : id => !id.equals(managedTable) && objectFilter(id);
        this.concurrentIndexes = concurrentIndexes;
        this.renameHints = renameHints;
        this.retireTargets = retireTargets;
        this.externalPartitionMatchers = externalPartitionMatchers;
        this.pruneFilter = pruneFilter;
        this.hookStore = hookStore;
        this.ddlLockTimeout = ddlLockTimeout;
        this.ddlLockRetries = ddlLockRetries;
        this.stagedConstraints = stagedConstraints;
        this.hooks = hooks.slice().sort((a, b) =>
                (hookPhaseOrdinal(a.phase) - hookPhaseOrdinal(b.phase))
                || ((a.order ?? 0) - (b.order ?? 0)) || a.id.localeCompare(b.id));
        this.resolver = new DialectResolver(dialect);
    }

    /** Spec 5.1 plan(): steps 1–5, returning the plan without evaluating policy or applying. */
    async plan(): Promise<ReconcilePlan> {
        this.requireDesiredState("plan");
        return (await this.planTimed()).plan;
    }

    /** {@link plan} with the phase timings of the planning run. */
    async planTimed(): Promise<TimedPlan> {
        this.requireDesiredState("planTimed");
        const clock = new PhaseClock();
        const session = await this.open();
        try {
            let t = clock.now();
            try {
                await session.lock();
            } finally {
                clock.lockWait = clock.since(t);
            }
            t = clock.now();
            let actual: SchemaSnapshot;
            try {
                actual = await session.readActual();
            } finally {
                clock.readActual = clock.since(t);
            }
            t = clock.now();
            let desired: SchemaSnapshot;
            try {
                desired = await this.loadDesired(session);
            } finally {
                clock.loadDesired = clock.since(t);
            }
            t = clock.now();
            let built: Built;
            try {
                built = this.buildPlan(session, this.effectiveActual(actual, desired), desired);
            } finally {
                clock.plan = clock.since(t);
            }
            // nothing is applied by plan(), so a listener failure is a planning failure
            try {
                await this.listener.planned?.(built.plan);
            } catch (e) {
                throw new PlanningException(
                        "namespace '" + this.namespace + "': listener aborted planning", e);
            }
            this.planMeta.set(built.plan, { desired, coveredByParent: built.coveredByParent });
            return new TimedPlan(built.plan, clock.snapshot());
        } catch (e) {
            if (e instanceof SchemaReconcilerException) {
                throw e.withTimings(clock.snapshot());
            }
            throw e;
        } finally {
            await session.close();
        }
    }

    /** Spec 5.1 reconcile(): the full sequence. */
    async reconcile(): Promise<ReconcileReport> {
        this.requireDesiredState("reconcile");
        return this.retryingLockTimeouts(attempt => this.reconcileOnce(attempt));
    }

    private async reconcileOnce(attempt: Attempt): Promise<ReconcileReport> {
        const start = performance.now();
        const clock = new PhaseClock();
        const session = await this.open();
        try {
            let t = clock.now();
            try {
                await session.lock();
            } finally {
                clock.lockWait = clock.since(t);
            }
            t = clock.now();
            let actual: SchemaSnapshot;
            try {
                actual = await session.readActual();
            } finally {
                clock.readActual = clock.since(t);
            }
            t = clock.now();
            let desired: SchemaSnapshot;
            try {
                desired = await this.loadDesired(session);
            } finally {
                clock.loadDesired = clock.since(t);
            }
            t = clock.now();
            const effectiveActual = this.effectiveActual(actual, desired);
            let built: Built;
            try {
                built = this.buildPlan(session, effectiveActual, desired);
            } finally {
                clock.plan = clock.since(t);
            }
            await this.notifyPlanned(built.plan, []);
            const evaluation =
                    new PolicyEvaluator(session.dialect, this.policy)
                            .evaluate(built.plan, effectiveActual, desired, built.coveredByParent);
            const outcome = await this.applyAndVerify(session, built.plan, evaluation,
                    built.coveredByParent, clock, desired, attempt);
            await session.commit();
            const listed = unexpected(built.plan.differences);
            const unsupported = this.unsupported(built.plan);
            this.logUnexpectedAndUnsupported(outcome.left, unsupported);
            return new ReconcileReport(outcome.outcome, built.plan, outcome.applied,
                    outcome.reported, listed, unsupported,
                    Duration.ofMillis(performance.now() - start), clock.snapshot());
        } catch (e) {
            if (e instanceof SchemaReconcilerException) {
                throw e.withTimings(clock.snapshot());
            }
            throw e;
        } finally {
            await session.close();
        }
    }

    /** Spec 5.1 apply(): the same sequence, driven by a previously issued plan. */
    async apply(plan: ReconcilePlan): Promise<ReconcileReport> {
        this.requireDesiredState("apply");
        return this.retryingLockTimeouts(attempt => this.applyOnce(plan, attempt));
    }

    /**
     * Runs again, from the connection on, when a change could not get its lock
     * in time and nothing was committed: the rollback in between lets the
     * queries that queued behind the change proceed (5.1).
     */
    private async retryingLockTimeouts(
            run: (attempt: Attempt) => Promise<ReconcileReport>): Promise<ReconcileReport> {
        for (let retry = 0; ; retry++) {
            const attempt: Attempt = { lockTimedOut: false };
            try {
                return await run(attempt);
            } catch (e) {
                if (!attempt.lockTimedOut || retry >= this.ddlLockRetries) {
                    throw e;
                }
                const delay = Math.min(200 * 2 ** retry, 5000);
                warn("namespace '" + this.namespace + "': a change could not get its lock within "
                        + this.ddlLockTimeout + ", retrying in " + delay + "ms ("
                        + (retry + 1) + " of " + this.ddlLockRetries + ")");
                await new Promise(resolve => setTimeout(resolve, delay));
            }
        }
    }

    private async applyOnce(plan: ReconcilePlan, attempt: Attempt): Promise<ReconcileReport> {
        const start = performance.now();
        const clock = new PhaseClock();
        this.refuseForeignPlan(plan);
        const session = await this.open();
        try {
            let t = clock.now();
            try {
                await session.lock();
            } finally {
                clock.lockWait = clock.since(t);
            }
            t = clock.now();
            let actual: SchemaSnapshot;
            try {
                actual = await session.readActual();
            } finally {
                clock.readActual = clock.since(t);
            }
            if (this.externalPartitionMatchers.length === 0) {
                this.verifyPlan(plan, session.dialect, actual);
            }
            t = clock.now();
            let desired: SchemaSnapshot;
            try {
                desired = await this.desiredFor(plan, session);
            } finally {
                clock.loadDesired = clock.since(t);
            }
            const effectiveActual = this.effectiveActual(actual, desired);
            if (this.externalPartitionMatchers.length !== 0) {
                this.verifyPlan(plan, session.dialect, effectiveActual);
            }
            let covered = this.planMeta.get(plan)?.coveredByParent;
            if (covered === undefined) {
                t = clock.now();
                try {
                    covered = this.recompute(plan, session, effectiveActual, desired).coveredByParent;
                } finally {
                    clock.plan = clock.since(t);
                }
            }
            await this.notifyPlanned(plan, []);
            const evaluation =
                    new PolicyEvaluator(session.dialect, this.policy)
                            .evaluate(plan, effectiveActual, desired, covered);
            const outcome = await this.applyAndVerify(session, plan, evaluation,
                    covered, clock, desired, attempt);
            await session.commit();
            const listed = unexpected(plan.differences);
            const unsupported = this.unsupported(plan);
            this.logUnexpectedAndUnsupported(outcome.left, unsupported);
            return new ReconcileReport(outcome.outcome, plan, outcome.applied,
                    outcome.reported, listed, unsupported,
                    Duration.ofMillis(performance.now() - start), clock.snapshot());
        } catch (e) {
            if (e instanceof SchemaReconcilerException) {
                throw e.withTimings(clock.snapshot());
            }
            throw e;
        } finally {
            await session.close();
        }
    }

    /**
     * Spec 3.1 {@code dump()}: steps 1 to 3 of 5.1 — connect, lock, read the
     * actual snapshot — rendered as a namespace-neutral desired-state script.
     * Requires no {@code desiredState}; the target is never mutated.
     */
    async dump(): Promise<string> {
        const session = await this.open(false);
        try {
            await session.lock();
            return DumpRenderer.render(session.dialect, this.namespace,
                    suppressExternalPartitions(await session.readActual(), undefined,
                            this.externalPartitionMatchers, false));
        } finally {
            await session.close();
        }
    }

    /** Spec 3.1 {@code proveJson()}. */
    async proveJson(serializedPlan: string, options: ProofOptions): Promise<ProofReport> {
        return this.prove(ReconcilePlan.fromJson(serializedPlan), options);
    }

    /** Spec 5.9: runs a plan on a copy of the target, which is only read. */
    async prove(plan: ReconcilePlan, options: ProofOptions): Promise<ProofReport> {
        this.requireDesiredState("prove");
        const start = performance.now();
        const answered = new Set(options.hooksInSeed ?? []);
        for (const id of answered) {
            if (!this.hooks.some(hook => hook.id === id)) {
                throw new ConfigurationException(this.named("hooksInSeed names '" + id
                        + "', but no hook with this id is registered"));
            }
        }
        this.refuseForeignPlan(plan);
        const subject = await this.copyTarget(plan, answered);
        const { copy } = subject;
        let failure: unknown;
        try {
            return await this.proveOn(copy, plan, subject, options.seed, start);
        } catch (e) {
            failure = e;
            throw e;
        } finally {
            try {
                await copy.drop();
            } catch (e) {
                const message = this.named("could not remove the copy from the scratch database: "
                        + messageOf(e));
                if (failure === undefined) {
                    throw new SchemaReconcilerException(message, e);
                }
                warn(message);
            } finally {
                await closeQuietly(copy.connection);
            }
        }
    }

    /**
     * The part of a proof that needs the target: checks that the plan would be
     * applied there now, reads the schema, and creates the empty copy. The
     * namespace lock is released before anything runs on the copy.
     */
    private async copyTarget(plan: ReconcilePlan, answered: ReadonlySet<string>): Promise<ProofSubject> {
        if (this.scratchDataSource === undefined) {
            throw new ConfigurationException(this.named("prove() needs a scratchDataSource"
                    + " that points to another database than the target"));
        }
        const session = await this.open(false);
        try {
            const { dialect } = session;
            if (dialect.createProofNamespace === undefined || dialect.dropProofNamespace === undefined
                    || dialect.readRows === undefined || dialect.dumpStatements === undefined) {
                throw new ConfigurationException(this.named("dialect '" + dialect.id()
                        + "' does not support prove()"));
            }
            await session.lock();
            const actual = await session.readActual();
            if (this.externalPartitionMatchers.length === 0) {
                this.verifyPlan(plan, dialect, actual);
            }
            const desired = await this.desiredFor(plan, session);
            const effectiveActual = this.effectiveActual(actual, desired);
            this.verifyPlan(plan, dialect, effectiveActual);
            const built = this.recompute(plan, session, effectiveActual, desired);
            const { decisions } = new PolicyEvaluator(dialect, this.policy)
                    .evaluate(plan, effectiveActual, desired, built.coveredByParent);
            const applying = plan.changes.filter(change => decisions.get(change) === Decision.APPLY);
            this.refuseUnprovenHooks(changesHooksMayServe(applying, actual, desired, built.renames),
                    answered);
            const schema = DumpRenderer.render(dialect, this.namespace, actual);
            const connection = await this.connectScratch(session);
            const copy = new ProofCopy(connection, dialect, this.namespace,
                    this.statementTimeout, this.objectFilter);
            try {
                await copy.create(session.conn);
            } catch (e) {
                try {
                    await copy.drop();
                } catch {
                    // nothing was created
                }
                await closeQuietly(connection);
                if (e instanceof SchemaReconcilerException && this.names(e)) {
                    throw e;
                }
                if (e instanceof ConfigurationException) {
                    throw new ConfigurationException(this.named(messageOf(e)), e);
                }
                throw new SchemaReconcilerException(this.named(
                        "could not create the copy in the scratch database: " + messageOf(e)), e);
            }
            return { copy, dialect, actual, desired, schema, built };
        } finally {
            await session.close();
        }
    }

    private async proveOn(copy: ProofCopy, plan: ReconcilePlan, subject: ProofSubject,
                          seed: string | undefined, start: number): Promise<ProofReport> {
        const { dialect, actual, desired, schema, built } = subject;
        const unproven = (message: string, cause?: unknown, report?: ProofReport) =>
                new ProofException(this.named(message), report, cause);
        try {
            await copy.run(schema);
        } catch (e) {
            throw unproven("the target's schema could not be loaded into the copy: " + messageOf(e), e);
        }
        const loaded = describeDifferences(actual, await copy.read());
        if (loaded !== "") {
            throw unproven("the copy is not identical to the target: " + loaded);
        }
        let before: TableRows = new Map();
        if (seed !== undefined) {
            try {
                await copy.run(seed);
            } catch (e) {
                throw unproven("the seed script failed: " + messageOf(e), e);
            }
            const seeded = describeDifferences(actual, await copy.read());
            if (seeded !== "") {
                throw unproven("the seed script changed the schema: " + seeded);
            }
            before = await copy.rows(actual);
            if (![...before.values()].some(rows => rows.length > 0)) {
                throw unproven("the seed script inserted no rows");
            }
        }
        const twin = this.on(copy.connection, dialect);
        twin.planMeta.set(plan, { desired, coveredByParent: built.coveredByParent });
        let result: ReconcileReport;
        let after: SchemaSnapshot;
        let unfinished: readonly PlannedChange[];
        try {
            result = await twin.apply(plan);
            after = await copy.read();
            unfinished = twin.stillToApply(dialect, after, desired);
        } catch (e) {
            const failed = e instanceof ApplyException ? e.failed : undefined;
            throw unproven("the plan failed on the copy" + (failed === undefined ? ""
                    : " at " + failed.action + " " + failed.target) + ": " + messageOf(e), e);
        }
        const { tables, losses } = new ProofRows(dialect, this.policy, built.renames,
                built.coveredByParent, result.applied, actual, desired)
                .compare(before, seed === undefined ? before : await copy.rows(after));
        const report = new ProofReport(result, seed !== undefined, tables, losses,
                this.hooks.map(hook => hook.id), Duration.ofMillis(performance.now() - start));
        const refused = [
            ...unfinished.map(change => change.target + " still needs a change after the plan ran"),
            ...losses.filter(loss => !loss.approved).map(describeLoss),
        ];
        if (refused.length > 0) {
            throw unproven("the plan is not proven: " + refused.join("; "), undefined, report);
        }
        if (this.hooks.length > 0) {
            warn(this.named("the proof did not run the hooks " + quoted(report.hooksNotRun)
                    + ", so what they do is not proven"));
        }
        return report;
    }

    /** What the policy would still apply once the plan ran; what it only reports may be left. */
    private stillToApply(dialect: Dialect, after: SchemaSnapshot,
                         desired: SchemaSnapshot): readonly PlannedChange[] {
        const actual = this.effectiveActual(after, desired);
        const { plan, coveredByParent } = this.buildPlan({ dialect }, actual, desired);
        const { decisions } = new PolicyEvaluator(dialect, this.policy)
                .evaluate(plan, actual, desired, coveredByParent);
        return plan.changes.filter(change => decisions.get(change) === Decision.APPLY);
    }

    /** This engine on the copy: same settings, but no hooks and no listener. */
    private on(connection: SqlConnection, dialect: Dialect): Engine {
        const twin = new Engine({ connect: () => Promise.resolve(connection) }, undefined,
                this.namespace, this.desiredState, dialect, this.policy, this.lockTimeout,
                this.statementTimeout, {}, this.objectFilter, this.concurrentIndexes,
                this.renameHints, this.retireTargets, this.externalPartitionMatchers,
                this.pruneFilter, [], undefined, this.ddlLockTimeout, this.ddlLockRetries,
                this.stagedConstraints, true);
        twin.scriptHints = this.scriptHints;
        twin.scriptRetireTargets = this.scriptRetireTargets;
        return twin;
    }

    /** A plan may depend on what a hook does to the rows, and hooks do not run in a proof. */
    private refuseUnprovenHooks(changes: readonly PlannedChange[], answered: ReadonlySet<string>): void {
        const hooks = this.hooks.filter(hook => hook.phase !== "POST_COMMIT" && !answered.has(hook.id))
                .map(hook => hook.id);
        if (hooks.length > 0 && changes.length > 0) {
            throw new ProofException(this.named("hooks do not run in a proof, and the plan may depend on "
                    + quoted(hooks) + " because it changes "
                    + changes.map(change => String(change.target)).join(", ")
                    + ": seed the rows as they are after the hook and name it in hooksInSeed"));
        }
    }

    /**
     * Rejects a foreign plan before touching the database: a namespace or
     * dialect mismatch needs no connection to diagnose (5.7).
     */
    private refuseForeignPlan(plan: ReconcilePlan): void {
        const fixed = this.resolver.peek();
        if (this.namespace !== plan.targetNamespace
                || (fixed !== undefined && fixed.id() !== plan.dialectId)) {
            throw new IllegalArgumentError("plan targets namespace '"
                    + plan.targetNamespace + "' on dialect '" + plan.dialectId
                    + "', this reconciler is bound to '" + this.namespace
                    + (fixed !== undefined ? "' on '" + fixed.id() + "'" : "'"));
        }
    }

    private requireDesiredState(method: string): void {
        if (this.desiredState === undefined) {
            throw new ConfigurationException(
                    "desiredState is required for " + method + "()");
        }
    }

    private async applyAndVerify(session: Session, plan: ReconcilePlan,
                                 evaluation: Evaluation,
                                 coveredByParent: Coverage,
                                 clock: PhaseClock, desired: SchemaSnapshot,
                                 attempt: Attempt): Promise<RunOutcome> {
        try {
            return await this.applyPhases(session, plan, evaluation, coveredByParent, clock, desired);
        } catch (e) {
            attempt.lockTimedOut = this.ddlLockTimeout !== undefined && !session.committed
                    && isLockTimeout(session.dialect, e);
            throw e;
        }
    }

    private async applyPhases(session: Session, plan: ReconcilePlan,
                              evaluation: Evaluation,
                              coveredByParent: Coverage,
                              clock: PhaseClock, desired: SchemaSnapshot): Promise<RunOutcome> {
        const applied: PlannedChange[] = [];
        const reported: PlannedChange[] = [];
        const deferred: PlannedChange[] = [];
        let left: readonly Difference[] = unexpected(plan.differences);
        await session.bindNamespace();
        await session.boundLockWaits();
        const anyApply = plan.changes.some(change =>
                evaluation.decisions.get(change) === Decision.APPLY);
        const hooksEligible = plan.changes.length === 0 || anyApply;
        const applyStart = clock.now();
        try {
            const committed = await this.applyCommitsFirst(session, plan, evaluation, applied);
            if (hooksEligible) {
                await this.runHooks(session, "PRE_APPLY", plan, applied);
            }
            for (let change of plan.changes) {
                if (committed.has(change)) {
                    continue;
                }
                if (evaluation.decisions.get(change) === Decision.APPLY) {
                    if (change.nonTransactional) {
                        deferred.push(change);
                        continue;
                    }
                    await this.executeChange(session, change, applied);
                } else {
                    const blocker = evaluation.demotedBy.get(change);
                    if (blocker !== undefined) {
                        change = new PlannedChange(change.order, change.target, change.action,
                                change.safety, change.statements, change.expected,
                                change.reason + " (blocked by " + blocker + ")",
                                change.nonTransactional, change.hazard, change.approvalCode);
                    }
                    reported.push(change);
                    warn("namespace '" + this.namespace + "': change " + change.order
                            + " (" + change.action + " " + change.target + ") not applied: "
                            + change.reason);
                    await this.notifyReported(change, applied);
                }
            }
            await this.validateApplied(session, applied);
            if (hooksEligible) {
                await this.runHooks(session, "POST_APPLY", plan, applied);
            }
        } finally {
            clock.apply = clock.since(applyStart);
        }
        const verifyStart = clock.now();
        try {
            left = await this.verify(session, applied, coveredByParent, desired, left);
        } finally {
            clock.verify = clock.since(verifyStart);
        }
        const postCommit = hooksEligible && this.hooks.some(hook => hook.phase === "POST_COMMIT");
        if (deferred.length > 0 || postCommit) {
            await session.commit();
            await session.autoCommit(true);
            const phase1Count = applied.length;
            try {
                await session.boundDeferredStatements();
                if (deferred.length > 0) {
                    await session.inDeferredNamespace(async () => {
                        for (const change of deferred) {
                            await this.executeChange(session, change, applied);
                        }
                    });
                    const deferredVerifyStart = clock.now();
                    // a dialect may read its snapshot under transaction-scoped settings
                    await session.autoCommit(false);
                    try {
                        left = await this.verify(session, applied.slice(phase1Count),
                                coveredByParent, desired, left);
                        await session.commit();
                        await session.autoCommit(true);
                    } finally {
                        clock.verify = Duration.ofMillis(
                                clock.verify.toMillis() + clock.since(deferredVerifyStart).toMillis());
                    }
                }
                if (postCommit) {
                    await this.runHooks(session, "POST_COMMIT", plan, applied);
                }
            } finally {
                await session.autoCommit(false);
            }
        }
        const outcome = applied.length === 0
                ? (plan.changes.length === 0 ? ReconcileOutcome.UP_TO_DATE
                        : ReconcileOutcome.REPORTED_ONLY)
                : ReconcileOutcome.RECONCILED;
        return { outcome, applied, reported, left };
    }

    /**
     * Applies and commits the changes whose result the rest of the run could
     * not use before a commit, then continues in a new transaction (5.1).
     */
    private async applyCommitsFirst(session: Session, plan: ReconcilePlan,
                                    evaluation: Evaluation,
                                    applied: PlannedChange[]): Promise<Set<PlannedChange>> {
        const dialect = session.dialect;
        if (dialect.commitsFirst === undefined || !dialect.capabilities().transactionalDdl) {
            return new Set();
        }
        const applying = plan.changes.filter(change => !change.nonTransactional
                && evaluation.decisions.get(change) === Decision.APPLY);
        const first = new Set(applying.filter(change => dialect.commitsFirst!(change, applying)));
        for (const change of first) {
            await this.executeChange(session, change, applied);
        }
        if (first.size > 0) {
            await session.commitAndContinue();
        }
        return first;
    }

    /** Runs the deterministic hook slice of one phase, including run-once bookkeeping. */
    private async runHooks(session: Session, phase: "PRE_APPLY" | "POST_APPLY" | "POST_COMMIT",
                           plan: ReconcilePlan, applied: PlannedChange[]): Promise<void> {
        for (const hook of this.hooks) {
            if (hook.phase !== phase) {
                continue;
            }
            try {
                const checksum = hook.checksum ?? "";
                let execute = true;
                if (hook.runOnce === true) {
                    const recorded = await this.hookStore!.recordedChecksum(
                            session.conn, this.namespace, hook.id);
                    if (recorded === checksum) {
                        execute = false;
                    } else if (recorded !== undefined) {
                        throw new ApplyException("namespace '" + this.namespace + "': hook '"
                                + hook.id + "' is recorded with a different checksum",
                                [...applied], undefined);
                    }
                }
                if (execute) {
                    await hook.run({ namespace: this.namespace, dialectId: session.dialect.id(),
                            phase, plan, applied: [...applied], connection: session.conn });
                    if (hook.runOnce === true) {
                        await this.hookStore!.record(session.conn, this.namespace,
                                hook.id, phase, checksum);
                    }
                }
            } catch (e) {
                if (e instanceof ApplyException) {
                    throw e;
                }
                throw new ApplyException("namespace '" + this.namespace + "': hook '" + hook.id
                        + "' failed in " + phase + ": " + messageOf(e), [...applied], undefined, e);
            }
        }
    }

    private async executeChange(session: Session, change: PlannedChange,
                                applied: PlannedChange[]): Promise<void> {
        await this.notifyApplying(change, applied);
        const t0 = performance.now();
        try {
            for (const sql of change.statements) {
                await session.execute(sql);
            }
            await session.dialect.validateChange?.(session.conn, change, this.namespace);
        } catch (e) {
            throw new ApplyException("namespace '" + this.namespace
                    + "': change " + change.order + " failed: " + messageOf(e),
                    [...applied], change, e);
        }
        applied.push(change);
        await this.notifyApplied(change,
                Duration.ofMillis(performance.now() - t0), applied);
    }

    private async validateApplied(session: Session,
                                  applied: readonly PlannedChange[]): Promise<void> {
        if (applied.length === 0) {
            return;
        }
        try {
            await session.dialect.validateApplied?.(session.conn, applied, this.namespace);
        } catch (e) {
            throw new ApplyException("namespace '" + this.namespace
                    + "': the applied changes are not valid together: " + messageOf(e),
                    [...applied], undefined, e);
        }
    }

    /**
     * Checks that the applied changes had their effect. Returns which of the
     * unexpected objects are still there, under their current names.
     */
    private async verify(session: Session, applied: readonly PlannedChange[],
                         coveredByParent: Coverage, desired: SchemaSnapshot,
                         unexpectedBefore: readonly Difference[]): Promise<readonly Difference[]> {
        const expectations = new ObjectMap<Definition>();
        const droppedTargets: ObjectId[] = [];
        for (const change of applied) {
            if (change.expected !== undefined) {
                expectations.set(change.target, change.expected);
            }
            if (change.action === ChangeAction.DROP && !desired.objects.has(change.target)) {
                // a standalone (pruning) DROP — the target must be gone
                droppedTargets.push(change.target);
            }
            const covered = coveredByParent.get(change.target);
            if (covered !== undefined) {
                for (const [id, def] of covered) {
                    if (def === undefined) {
                        droppedTargets.push(id);
                    } else {
                        expectations.set(id, def);
                    }
                }
            }
        }
        if (expectations.size === 0 && droppedTargets.length === 0
                && (applied.length === 0 || unexpectedBefore.length === 0)) {
            return unexpectedBefore;
        }
        const after = await session.readActual();
        const remaining: Difference[] = [];
        for (const [id, expected] of expectations) {
            const object = after.objects.get(id);
            if (object === undefined) {
                remaining.push(new Difference(id, DifferenceType.MISSING,
                        expected, undefined));
            } else if (!object.definition.equals(expected)) {
                remaining.push(new Difference(id, DifferenceType.DRIFTED,
                        expected, object.definition));
            }
        }
        for (const id of droppedTargets) {
            if (after.objects.has(id)) {
                remaining.push(new Difference(id, DifferenceType.UNEXPECTED,
                        undefined, after.objects.get(id)!.definition));
            }
        }
        if (remaining.length > 0) {
            throw new VerificationException("namespace '" + this.namespace + "': "
                    + remaining.length + " object(s) did not converge after apply: "
                    + remaining.map(d => d.id.toString()).join(", "),
                    [...remaining]);
        }
        return unexpectedBefore.length === 0 ? unexpectedBefore
                : unexpected(Differ.diff(this.effectiveActual(after, desired), desired, session.dialect));
    }

    private verifyPlan(plan: ReconcilePlan, dialect: Dialect, actual: SchemaSnapshot): void {
        if (this.namespace !== plan.targetNamespace || dialect.id() !== plan.dialectId) {
            throw new IllegalArgumentError("plan targets namespace '"
                    + plan.targetNamespace + "' on dialect '" + plan.dialectId
                    + "', this reconciler is bound to '" + this.namespace
                    + "' on '" + dialect.id() + "'");
        }
        if (actual.fingerprint !== plan.actualFingerprint) {
            throw new StalePlanException("namespace '" + this.namespace
                    + "': the target changed since this plan was issued", plan);
        }
    }

    private async desiredFor(plan: ReconcilePlan, session: Session): Promise<SchemaSnapshot> {
        const meta = this.planMeta.get(plan);
        if (meta !== undefined) {
            return meta.desired;
        }
        const desired = await this.loadDesired(session);
        if (desired.fingerprint !== plan.desiredFingerprint) {
            throw new StalePlanException("namespace '" + this.namespace
                    + "': the desired state differs from the one this plan was issued for", plan);
        }
        return desired;
    }

    /**
     * Refuses a plan this reconciler did not issue unless it is the one it
     * computes for the same state (5.7): the fingerprints bind the two states,
     * not the statements and safety classes the plan carries.
     */
    private recompute(plan: ReconcilePlan, session: Session,
                      actual: SchemaSnapshot, desired: SchemaSnapshot): Built {
        const computed = this.buildPlan(session, actual, desired);
        if (plan.toJson() !== computed.plan.toJson()) {
            throw new StalePlanException("namespace '" + this.namespace + "': the plan is not the one"
                    + " this reconciler computes for the same state, starting at "
                    + firstMismatch(plan, computed.plan)
                    + ": it was edited, or issued with other planning settings"
                    + " or another library version", plan);
        }
        return computed;
    }

    private unsupported(plan: ReconcilePlan): Difference[] {
        return plan.differences.filter(d => d.type === DifferenceType.UNSUPPORTED
                && this.policy.unsupportedDecision(d) === Decision.REPORT);
    }

    /**
     * The WARNING logs of spec 3.3 and 5.5: the unexpected objects that are
     * still there and, under a REPORT unsupported policy, each UNSUPPORTED
     * difference.
     */
    private logUnexpectedAndUnsupported(left: readonly Difference[],
                                        unsupported: readonly Difference[]): void {
        for (const d of left) {
            warn("namespace '" + this.namespace + "': unexpected object " + d.id
                    + " is not in the desired state and was left unchanged");
        }
        for (const d of unsupported) {
            warn("namespace '" + this.namespace + "': unsupported object " + d.id
                    + " requires manual handling");
        }
    }

    /** Spec 3.1 {@code applyJson()}: applies a plan serialised by {@code toJson()}. */
    async applyJson(serializedPlan: string): Promise<ReconcileReport> {
        return this.apply(ReconcilePlan.fromJson(serializedPlan));
    }

    private effectiveActual(actual: SchemaSnapshot, desired: SchemaSnapshot): SchemaSnapshot {
        return suppressExternalPartitions(actual, desired,
                this.externalPartitionMatchers, true);
    }

    private buildPlan(session: { readonly dialect: Dialect }, actual: SchemaSnapshot, desired: SchemaSnapshot): Built {
        const differences = Differ.diff(actual, desired, session.dialect);
        return new PlanBuilder(session.dialect, this.namespace, actual, desired,
                this.policy.prune, [...this.renameHints, ...this.scriptHints],
                { concurrentIndexes: this.concurrentIndexes,
                        stagedConstraints: this.stagedConstraints },
                [...this.retireTargets, ...this.scriptRetireTargets],
                this.pruneFilter).build(differences);
    }

    private async loadDesired(session: Session): Promise<SchemaSnapshot> {
        const separate = this.scratchDataSource !== undefined;
        let scratch: SqlConnection;
        try {
            scratch = separate ? await this.scratchDataSource.connect() : session.conn;
        } catch (e) {
            throw new SchemaReconcilerException(
                    "namespace '" + this.namespace + "': could not obtain scratch connection", e);
        }
        let restoreAutoCommit = false;
        try {
            if (separate) {
                await this.checkSameEngine(session.conn, scratch, session.dialect);
                try {
                    await session.dialect.checkAccess?.(scratch, undefined, true);
                } catch (e) {
                    if (e instanceof ConfigurationException && !this.names(e)) {
                        throw new ConfigurationException(this.named(messageOf(e)), e);
                    }
                    throw e;
                }
                if (session.dialect.capabilities().transactionalDdl) {
                    await scratch.setAutoCommit(false);
                    restoreAutoCommit = true;
                }
                if (this.statementTimeout !== undefined) {
                    // the separate connection never sees the target session's
                    // SET LOCAL — the bound must be applied here too or the
                    // desired script and scratch snapshot read run unbounded
                    await session.dialect.statementTimeout?.(scratch, this.statementTimeout);
                }
            }
            let scratchNamespace: string;
            try {
                scratchNamespace = await session.dialect.createScratchNamespace(scratch, this.namespace);
            } catch (e) {
                throw new DesiredStateException("namespace '" + this.namespace
                        + "': could not create the scratch namespace", e);
            }
            try {
                const processor =
                        new ScriptProcessor(this.desiredState!.script, this.namespace,
                                scratchNamespace, session.dialect);
                this.scriptHints = processor.renameHints;
                this.scriptRetireTargets = processor.retireTargets;
                const capabilities = session.dialect.capabilities();
                if (!processor.hasPlaceholder
                        && !capabilities.sessionDefaultNamespace
                        && !capabilities.lexicalNamespaceAnchoring) {
                    throw new DesiredStateException("namespace '" + this.namespace
                            + "': the script contains no ${namespace} placeholder and dialect '"
                            + session.dialect.id() + "' has neither a session default namespace"
                            + " nor lexical namespace anchoring");
                }
                if (session.dialect.capabilities().sessionDefaultNamespace) {
                    await session.dialect.bindSessionNamespace?.(scratch, scratchNamespace);
                }
                try {
                    await session.dialect.executeScript(scratch, processor.substituted,
                            scratchNamespace);
                } catch (e) {
                    if (e instanceof DesiredStateException && this.names(e)) {
                        throw e;
                    }
                    if (e instanceof DesiredStateException) {
                        throw new DesiredStateException(this.named(messageOf(e)), e);
                    }
                    throw new DesiredStateException("namespace '" + this.namespace
                            + "': the desired-state script failed: " + messageOf(e), e);
                }
                return ObjectFilter.apply(
                        await session.dialect.readSnapshot(scratch, scratchNamespace),
                        this.objectFilter);
            } finally {
                try {
                    await session.dialect.dropScratchNamespace(scratch, scratchNamespace);
                } catch (e) {
                    throw new SchemaReconcilerException("namespace '" + this.namespace
                            + "': could not drop scratch namespace '" + scratchNamespace + "'", e);
                }
            }
        } catch (e) {
            if (e instanceof SchemaReconcilerException) {
                throw e;
            }
            throw new SchemaReconcilerException(
                    "namespace '" + this.namespace + "': scratch processing failed", e);
        } finally {
            if (separate) {
                try {
                    await scratch.rollback();
                } catch {
                    // already closed or committed inside dropScratchNamespace
                }
                try {
                    if (restoreAutoCommit) {
                        await scratch.setAutoCommit(true);
                    }
                } catch (e) {
                    warn("could not restore auto-commit on the scratch connection: "
                            + messageOf(e));
                } finally {
                    try {
                        await scratch.close();
                    } catch (e) {
                        throw new SchemaReconcilerException(
                                "namespace '" + this.namespace
                                        + "': could not close the scratch connection", e);
                    }
                }
            }
        }
    }

    /** A checked connection to the scratch database, for the copy of a proof. */
    private async connectScratch(session: Session): Promise<SqlConnection> {
        let scratch: SqlConnection;
        try {
            scratch = await this.scratchDataSource!.connect();
        } catch (e) {
            throw new SchemaReconcilerException(this.named("could not obtain scratch connection"), e);
        }
        try {
            await this.checkSameEngine(session.conn, scratch, session.dialect);
            await session.dialect.checkAccess?.(scratch, undefined, true);
            return scratch;
        } catch (e) {
            await closeQuietly(scratch);
            if (e instanceof ConfigurationException && !this.names(e)) {
                throw new ConfigurationException(this.named(messageOf(e)), e);
            }
            throw e;
        }
    }

    private async checkSameEngine(target: SqlConnection, scratch: SqlConnection,
                                  dialect: Dialect): Promise<void> {
        const tm = await target.metadata();
        const sm = await scratch.metadata();
        const sameEngine = tm.databaseProductName === sm.databaseProductName
                && tm.databaseMajorVersion === sm.databaseMajorVersion;
        if (!sameEngine || !(await dialect.supports(sm))) {
            throw new ConfigurationException("namespace '" + this.namespace
                    + "': the scratchDataSource is not the same engine"
                    + " and major version as the target dataSource");
        }
    }

    private names(e: Error): boolean {
        return messageOf(e).includes("namespace '" + this.namespace + "'");
    }

    /** Prefixes a message raised below the engine (resolver, dialect) with the target namespace (spec 7). */
    private named(message: string): string {
        return "namespace '" + this.namespace + "': " + message;
    }

    private open(needsScratch = true): Promise<Session> {
        return Session.open(this, needsScratch);
    }

    /**
     * Spec 3.6: a listener failure during {@code reconcile()} or {@code apply()},
     * from {@code planned} too, aborts the run as {@link ApplyException}.
     */
    private async notifyPlanned(plan: ReconcilePlan, applied: readonly PlannedChange[]) {
        try {
            await this.listener.planned?.(plan);
        } catch (e) {
            throw new ApplyException("namespace '" + this.namespace
                    + "': listener aborted the run", [...applied], undefined, e);
        }
    }

    private async notifyApplying(change: PlannedChange, applied: readonly PlannedChange[]) {
        try {
            await this.listener.applying?.(change);
        } catch (e) {
            throw new ApplyException("namespace '" + this.namespace
                    + "': listener aborted the run", [...applied], change, e);
        }
    }

    private async notifyApplied(change: PlannedChange, elapsed: Duration,
                                applied: readonly PlannedChange[]) {
        try {
            await this.listener.applied?.(change, elapsed);
        } catch (e) {
            throw new ApplyException("namespace '" + this.namespace
                    + "': listener aborted the run", [...applied], change, e);
        }
    }

    private async notifyReported(change: PlannedChange, applied: readonly PlannedChange[]) {
        try {
            await this.listener.reported?.(change);
        } catch (e) {
            throw new ApplyException("namespace '" + this.namespace
                    + "': listener aborted the run", [...applied], undefined, e);
        }
    }

    /** Engine configuration a {@link Session} reads. */
    get config(): SessionConfig {
        return {
            dataSource: this.dataSource,
            scratchDataSource: this.scratchDataSource,
            namespace: this.namespace,
            lockTimeout: this.lockTimeout,
            statementTimeout: this.statementTimeout,
            ddlLockTimeout: this.ddlLockTimeout,
            objectFilter: this.objectFilter,
            resolver: this.resolver,
            keepOpen: this.keepOpen,
        };
    }
}

interface SessionConfig {
    readonly dataSource: SqlDataSource;
    readonly scratchDataSource: SqlDataSource | undefined;
    readonly namespace: string;
    readonly lockTimeout: Duration;
    readonly statementTimeout: Duration | undefined;
    readonly ddlLockTimeout: Duration | undefined;
    readonly objectFilter: (id: ObjectId) => boolean;
    readonly resolver: DialectResolver;
    /** The connection belongs to the caller, as the copy of a proof does. */
    readonly keepOpen: boolean;
}

/** What a proof learned from the target. */
interface ProofSubject {
    readonly copy: ProofCopy;
    readonly dialect: Dialect;
    readonly actual: SchemaSnapshot;
    readonly desired: SchemaSnapshot;
    /** The target's schema as a script. */
    readonly schema: string;
    readonly built: Built;
}

/** Accumulates per-phase durations for {@link RunTimings}; monotonic clock. */
class PhaseClock {
    lockWait = Duration.ZERO;
    readActual = Duration.ZERO;
    loadDesired = Duration.ZERO;
    plan = Duration.ZERO;
    apply = Duration.ZERO;
    verify = Duration.ZERO;

    now(): number {
        return performance.now();
    }

    since(startMillis: number): Duration {
        return Duration.ofMillis(performance.now() - startMillis);
    }

    snapshot(): RunTimings {
        return new RunTimings(this.lockWait, this.readActual, this.loadDesired,
                this.plan, this.apply, this.verify);
    }
}

/** One reconcile run's connection, dialect, lock and transaction lifecycle. */
class Session {

    readonly dialect: Dialect;
    readonly conn: SqlConnection;
    private readonly config: SessionConfig;
    /** Whether this run has committed anything; it can then no longer start over. */
    committed = false;
    private restoreAutoCommit = false;
    private deferredBound = false;
    private closed = false;

    private constructor(dialect: Dialect, conn: SqlConnection, config: SessionConfig) {
        this.dialect = dialect;
        this.conn = conn;
        this.config = config;
    }

    static async open(engine: Engine, needsScratch: boolean): Promise<Session> {
        const config = engine.config;
        const namespace = config.namespace;
        let conn: SqlConnection;
        try {
            conn = await config.dataSource.connect();
        } catch (e) {
            throw new SchemaReconcilerException(
                    "namespace '" + namespace + "': could not obtain a connection", e);
        }
        try {
            const dialect = await config.resolver.resolve(conn);
            const session = new Session(dialect, conn, config);
            DialectResolver.quoteOf(dialect, namespace);
            if (config.ddlLockTimeout !== undefined && (dialect.ddlLockTimeout === undefined
                    || dialect.isLockTimeout === undefined)) {
                throw new ConfigurationException("dialect '" + dialect.id()
                        + "' does not support ddlLockTimeout");
            }
            await dialect.checkAccess?.(conn, namespace,
                    needsScratch && config.scratchDataSource === undefined);
            if (dialect.capabilities().transactionalDdl && conn.getAutoCommit()) {
                await conn.setAutoCommit(false);
                session.restoreAutoCommit = true;
            }
            return session;
        } catch (e) {
            try {
                await conn.close();
            } catch {
                // best effort
            }
            if (e instanceof ConfigurationException
                    && !messageOf(e).includes("namespace '" + namespace + "'")) {
                throw new ConfigurationException(
                        "namespace '" + namespace + "': " + messageOf(e), e);
            }
            if (e instanceof SchemaReconcilerException) {
                throw e;
            }
            throw new SchemaReconcilerException(
                    "namespace '" + namespace + "': could not prepare the connection", e);
        }
    }

    async lock(): Promise<void> {
        const namespace = this.config.namespace;
        try {
            await this.dialect.acquireLock(this.conn, namespace, this.config.lockTimeout);
            await this.boundStatements();
        } catch (e) {
            if (e instanceof LockTimeoutException) {
                throw e;
            }
            throw new SchemaReconcilerException(
                    "namespace '" + namespace + "': could not acquire the reconcile lock", e);
        }
    }

    private async boundStatements(): Promise<void> {
        if (this.config.statementTimeout !== undefined) {
            await this.dialect.statementTimeout?.(this.conn, this.config.statementTimeout);
        }
    }

    /** Keeps the bound after the commit; {@link close} restores the session's own setting. */
    async boundDeferredStatements(): Promise<void> {
        if (this.config.statementTimeout === undefined
                || this.dialect.bindDeferredStatementTimeout === undefined) {
            return;
        }
        this.deferredBound = true;
        try {
            await this.dialect.bindDeferredStatementTimeout(this.conn, this.config.statementTimeout);
        } catch (e) {
            throw new SchemaReconcilerException("namespace '" + this.config.namespace
                    + "': could not bound the statement time", e);
        }
    }

    async readActual(): Promise<SchemaSnapshot> {
        try {
            return ObjectFilter.apply(
                    await this.dialect.readSnapshot(this.conn, this.config.namespace),
                    this.config.objectFilter);
        } catch (e) {
            if (e instanceof SchemaReconcilerException) {
                throw e;
            }
            throw new SchemaReconcilerException(
                    "namespace '" + this.config.namespace
                            + "': could not read the catalog snapshot", e);
        }
    }

    async bindNamespace(): Promise<void> {
        if (this.dialect.capabilities().sessionDefaultNamespace) {
            try {
                await this.dialect.bindSessionNamespace?.(this.conn, this.config.namespace);
            } catch (e) {
                throw new SchemaReconcilerException(
                        "namespace '" + this.config.namespace
                                + "': could not bind the session namespace", e);
            }
        }
    }

    /** Runs non-transactional work with unqualified names bound to the namespace. */
    async inDeferredNamespace(work: () => Promise<void>): Promise<void> {
        const dialect = this.dialect;
        if (!dialect.capabilities().sessionDefaultNamespace
                || dialect.bindDeferredNamespace === undefined) {
            return work();
        }
        const failure = (e: unknown) => new SchemaReconcilerException("namespace '"
                + this.config.namespace + "': could not bind or restore the session namespace"
                + " of the non-transactional phase", e);
        try {
            await dialect.bindDeferredNamespace(this.conn, this.config.namespace);
        } catch (e) {
            throw failure(e);
        }
        let done = false;
        try {
            await work();
            done = true;
        } finally {
            try {
                await dialect.unbindDeferredNamespace!(this.conn);
            } catch (e) {
                if (done) {
                    throw failure(e);
                }
                warn("restoring the session namespace failed: " + messageOf(e));
            }
        }
    }

    async execute(sql: string): Promise<void> {
        await this.conn.execute(sql);
    }

    async commit(): Promise<void> {
        this.committed = true;
        try {
            await this.conn.commit();
        } catch (e) {
            throw new SchemaReconcilerException(
                    "namespace '" + this.config.namespace + "': commit failed", e);
        }
    }

    /**
     * Commits and opens a new transaction with the same transaction-scoped
     * settings. The auto-commit round trip begins it on every adapter.
     */
    async commitAndContinue(): Promise<void> {
        await this.commit();
        await this.autoCommit(true);
        await this.autoCommit(false);
        try {
            await this.boundStatements();
        } catch (e) {
            throw new SchemaReconcilerException("namespace '" + this.config.namespace
                    + "': could not bound the statement time", e);
        }
        await this.bindNamespace();
        await this.boundLockWaits();
    }

    async boundLockWaits(): Promise<void> {
        if (this.config.ddlLockTimeout === undefined) {
            return;
        }
        try {
            await this.dialect.ddlLockTimeout!(this.conn, this.config.ddlLockTimeout);
        } catch (e) {
            throw new SchemaReconcilerException("namespace '" + this.config.namespace
                    + "': could not bound the lock waits", e);
        }
    }

    /** Switches the connection's auto-commit mode for the non-transactional phase. */
    async autoCommit(on: boolean): Promise<void> {
        try {
            if (this.conn.getAutoCommit() !== on) {
                await this.conn.setAutoCommit(on);
            }
        } catch (e) {
            throw new SchemaReconcilerException(
                    "namespace '" + this.config.namespace
                            + "': could not switch auto-commit for the"
                            + " non-transactional phase", e);
        }
    }

    async close(): Promise<void> {
        if (this.closed) {
            return;
        }
        this.closed = true;
        const namespace = this.config.namespace;
        try {
            // roll back first: it clears an aborted transaction and
            // releases transaction-scoped locks, so explicit lock
            // release afterwards runs on a clean session
            try {
                await this.conn.rollback();
            } catch (e) {
                warn("rollback failed: " + messageOf(e));
            }
            if (this.deferredBound) {
                try {
                    // in a transaction, a later rollback would undo the restore
                    await this.conn.setAutoCommit(true);
                    await this.dialect.unbindDeferredStatementTimeout!(this.conn);
                    await this.conn.setAutoCommit(false);
                } catch (e) {
                    warn("restoring the session's statement timeout failed: " + messageOf(e));
                }
            }
            try {
                await this.dialect.releaseLock(this.conn, namespace);
            } catch (e) {
                warn("lock release failed: " + messageOf(e));
            }
            try {
                if (this.restoreAutoCommit) {
                    await this.conn.setAutoCommit(true);
                }
            } catch (e) {
                // close() runs while an exception may be propagating: a throw
                // here would replace it, so the failure is only logged
                warn("namespace '" + namespace + "': could not restore auto-commit: "
                        + messageOf(e));
            }
        } finally {
            try {
                if (!this.config.keepOpen) {
                    await this.conn.close();
                }
            } catch (e) {
                warn("namespace '" + namespace + "': could not close the connection: "
                        + messageOf(e));
            }
        }
    }
}

async function closeQuietly(connection: SqlConnection): Promise<void> {
    try {
        await connection.close();
    } catch (e) {
        warn("could not close the scratch connection: " + messageOf(e));
    }
}

function quoted(ids: readonly string[]): string {
    return ids.map(id => "'" + id + "'").join(", ");
}

/** The objects in which a snapshot is not the expected one; empty when it is. */
function describeDifferences(expected: SchemaSnapshot, found: SchemaSnapshot): string {
    if (expected.fingerprint === found.fingerprint) {
        return "";
    }
    const ids = [...new ObjectSet([...expected.objects.keys(), ...found.objects.keys()])]
            .sort(ObjectIds.ORDER);
    return ids.flatMap(id => {
        const want = expected.object(id);
        const have = found.object(id);
        return want === undefined ? ["unexpected " + id] : have === undefined ? ["missing " + id]
                : want.definition.equals(have.definition) ? [] : ["different " + id];
    }).join(", ");
}

/** Names the first change in which two plans differ. */
function firstMismatch(given: ReconcilePlan, computed: ReconcilePlan): string {
    for (let i = 0; i < Math.max(given.changes.length, computed.changes.length); i++) {
        const [one, two] = [given.changes[i], computed.changes[i]];
        if (JSON.stringify(one) !== JSON.stringify(two)) {
            return "change " + (i + 1) + " (" + (one ?? two)!.target + ")";
        }
    }
    return "its differences";
}
