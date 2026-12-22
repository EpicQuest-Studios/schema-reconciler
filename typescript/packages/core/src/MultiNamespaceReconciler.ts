import { ConfigurationException } from "./ConfigurationException.ts";
import { IllegalArgumentError } from "./IllegalArgumentError.ts";
import type { DesiredState } from "./DesiredState.ts";
import { Duration } from "./Duration.ts";
import { MultiReconcileReport } from "./MultiReconcileReport.ts";
import type { ReconcileListener } from "./ReconcileListener.ts";
import { ReconcileOutcome } from "./ReconcileOutcome.ts";
import { ReconcilePolicy } from "./ReconcilePolicy.ts";
import type { ReconcileReport } from "./ReconcileReport.ts";
import { Builder as SchemaReconcilerBuilder, SchemaReconciler }
        from "./SchemaReconciler.ts";
import type { HookStore } from "./HookStore.ts";
import type { ExternalPartitionMatcher } from "./internal/ExternalPartitions.ts";
import type { ObjectId } from "./model/ObjectId.ts";
import type { ReconcilePlan } from "./model/ReconcilePlan.ts";
import type { Dialect } from "./spi/Dialect.ts";
import type { SqlDataSource } from "./spi/Sql.ts";

interface Registration {
    readonly name: string;
    readonly desiredState: DesiredState | undefined;
    readonly customize: ((b: SchemaReconcilerBuilder) => void) | undefined;
}

/**
 * A convenience facade that reconciles several namespaces in one call
 * (spec 3.7): each registered namespace gets its own {@link
 * SchemaReconciler}, built with the shared configuration, and {@link
 * reconcile} runs them in registration order so a namespace whose
 * desired script references an earlier one — a cross-schema foreign
 * key — sees it already reconciled. Instances are immutable and
 * thread-safe; concurrent runs against the same target namespaces are
 * serialised by each namespace's lock (spec 2.3.6).
 */
export class MultiNamespaceReconciler {

    private readonly reconcilers: ReadonlyMap<string, SchemaReconciler>;

    /** @internal use {@link MultiNamespaceReconciler.builder} */
    constructor(reconcilers: ReadonlyMap<string, SchemaReconciler>) {
        this.reconcilers = reconcilers;
    }

    static builder(): MultiNamespaceBuilder {
        return new MultiNamespaceBuilder();
    }

    /**
     * One {@link SchemaReconciler#plan} per namespace, in configured
     * order, keyed by namespace name. Stops at the first failure.
     */
    async plan(): Promise<ReadonlyMap<string, ReconcilePlan>> {
        const out = new Map<string, ReconcilePlan>();
        for (const [ns, reconciler] of this.reconcilers) {
            out.set(ns, await reconciler.plan());
        }
        return out;
    }

    /**
     * One {@link SchemaReconciler#reconcile} per namespace in configured
     * order — each holds its own namespace lock only for its own run.
     * Fails fast: the first exception aborts the run; namespaces already
     * reconciled stay reconciled.
     */
    async reconcile(): Promise<MultiReconcileReport> {
        const start = performance.now();
        const reports = new Map<string, ReconcileReport>();
        let outcome: ReconcileOutcome = ReconcileOutcome.UP_TO_DATE;
        for (const [ns, reconciler] of this.reconcilers) {
            const report = await reconciler.reconcile();
            reports.set(ns, report);
            if (report.outcome === ReconcileOutcome.RECONCILED) {
                outcome = ReconcileOutcome.RECONCILED;
            } else if (report.outcome === ReconcileOutcome.REPORTED_ONLY
                    && outcome !== ReconcileOutcome.RECONCILED) {
                outcome = ReconcileOutcome.REPORTED_ONLY;
            }
        }
        return new MultiReconcileReport(outcome, reports,
                Duration.ofMillis(performance.now() - start));
    }

    /**
     * One {@link SchemaReconciler#dump} per namespace, in configured
     * order, keyed by namespace name.
     */
    async dump(): Promise<ReadonlyMap<string, string>> {
        const out = new Map<string, string>();
        for (const [ns, reconciler] of this.reconcilers) {
            out.set(ns, await reconciler.dump());
        }
        return out;
    }
}

export class MultiNamespaceBuilder {

    private dataSource_: SqlDataSource | undefined;
    private scratchDataSource_: SqlDataSource | undefined;
    private dialect_: Dialect | undefined;
    private policy_: ReconcilePolicy = ReconcilePolicy.defaults();
    private lockTimeout_: Duration = Duration.ofSeconds(60);
    private statementTimeout_: Duration | undefined;
    private listener_: ReconcileListener = {};
    private objectFilter_: (id: ObjectId) => boolean = () => true;
    private concurrentIndexes_ = false;
    private ddlLockTimeout_: Duration | undefined;
    private ddlLockRetries_: number | undefined;
    private stagedConstraints_ = false;
    private externalPartitionMatchers_: ExternalPartitionMatcher[] = [];
    private pruneFilter_: (id: ObjectId) => boolean = () => true;
    private hookStore_: HookStore | undefined;
    private readonly namespaces_: Registration[] = [];

    dataSource(dataSource: SqlDataSource): this {
        if (dataSource == null) {
            throw new TypeError("dataSource is required");
        }
        this.dataSource_ = dataSource;
        return this;
    }

    scratchDataSource(scratchDataSource: SqlDataSource): this {
        if (scratchDataSource == null) {
            throw new TypeError("scratchDataSource is required");
        }
        this.scratchDataSource_ = scratchDataSource;
        return this;
    }

    dialect(dialect: Dialect): this {
        if (dialect == null) {
            throw new TypeError("dialect is required");
        }
        this.dialect_ = dialect;
        return this;
    }

    policy(policy: ReconcilePolicy): this {
        if (policy == null) {
            throw new TypeError("policy is required");
        }
        this.policy_ = policy;
        return this;
    }

    lockTimeout(timeout: Duration): this {
        if (timeout == null) {
            throw new TypeError("timeout is required");
        }
        this.lockTimeout_ = timeout;
        return this;
    }

    statementTimeout(timeout: Duration): this {
        if (timeout == null) {
            throw new TypeError("timeout is required");
        }
        this.statementTimeout_ = timeout;
        return this;
    }

    listener(listener: ReconcileListener): this {
        if (listener == null) {
            throw new TypeError("listener is required");
        }
        this.listener_ = listener;
        return this;
    }

    filter(include: (id: ObjectId) => boolean): this {
        if (include == null) {
            throw new TypeError("include is required");
        }
        this.objectFilter_ = include;
        return this;
    }

    concurrentIndexes(enabled: boolean): this {
        this.concurrentIndexes_ = enabled;
        return this;
    }

    /**
     * Bounds how long an applied statement may wait for a lock, so a blocked
     * change does not make every later query on its table queue behind it. On a
     * timeout the run rolls back, waits and starts again, up to
     * {@link ddlLockRetries} times (spec 5.1). Unset by default.
     */
    ddlLockTimeout(timeout: Duration): this {
        if (timeout == null) {
            throw new TypeError("timeout is required");
        }
        this.ddlLockTimeout_ = timeout;
        return this;
    }

    /** How often a run restarts after {@link ddlLockTimeout}. Default 3. */
    ddlLockRetries(retries: number): this {
        this.ddlLockRetries_ = retries;
        return this;
    }

    /**
     * Adds constraints to existing tables without checking the stored rows,
     * commits, then validates them under a weaker lock, where the dialect
     * supports it (spec 6.4). Default `false`.
     */
    stagedConstraints(enabled: boolean): this {
        this.stagedConstraints_ = enabled;
        return this;
    }

    /** Coexists with externally managed runtime partitions in every namespace. */
    externalPartitions(parentTable: string,
            match?: string | RegExp | ((partitionName: string) => boolean)): this;
    externalPartitions(matcher: (parentTable: string, partitionName: string) => boolean): this;
    externalPartitions(parentOrMatcher: string | ((parentTable: string, partitionName: string) => boolean),
            match?: string | RegExp | ((partitionName: string) => boolean)): this {
        if (typeof parentOrMatcher === "function") {
            this.externalPartitionMatchers_.push(parentOrMatcher);
            return this;
        }
        if (parentOrMatcher == null || parentOrMatcher === "") {
            throw new IllegalArgumentError("parentTable must not be empty");
        }
        if (match === null) {
            throw new TypeError("match must not be null");
        }
        if (match === undefined) {
            this.externalPartitionMatchers_.push((parent, _partition) => parent === parentOrMatcher);
        } else if (typeof match === "string") {
            this.externalPartitionMatchers_.push((parent, partition) =>
                    parent === parentOrMatcher && partition.startsWith(match));
        } else if (match instanceof RegExp) {
            this.externalPartitionMatchers_.push((parent, partition) =>
                    parent === parentOrMatcher && match.test(partition));
        } else {
            this.externalPartitionMatchers_.push((parent, partition) =>
                    parent === parentOrMatcher && match(partition));
        }
        return this;
    }

    /** Limits which unexpected objects prune may drop in every namespace. */
    pruneFilter(allowPrune: (id: ObjectId) => boolean): this {
        if (allowPrune == null) {
            throw new TypeError("allowPrune is required");
        }
        this.pruneFilter_ = allowPrune;
        return this;
    }

    /** Registers the shared hook store forwarded to every namespace. */
    hookStore(store: HookStore): this {
        if (store == null) {
            throw new TypeError("store is required");
        }
        this.hookStore_ = store;
        return this;
    }

    /**
     * Registers a target namespace, preserving execution order. The
     * {@code desiredState} may be omitted only when the reconciler is
     * built for {@link MultiNamespaceReconciler#dump} alone (spec 3.1);
     * {@code customize} adjusts this namespace's {@link
     * SchemaReconcilerBuilder} after the shared defaults are applied.
     */
    namespace(namespace: string, desiredState?: DesiredState,
              customize?: (b: SchemaReconcilerBuilder) => void): this {
        if (namespace == null) {
            throw new TypeError("namespace is required");
        }
        this.namespaces_.push({ name: namespace, desiredState, customize });
        return this;
    }

    /**
     * Builds every registered namespace's {@link SchemaReconciler} —
     * each {@link SchemaReconcilerBuilder#build} validates that
     * namespace's configuration and opens no connection (spec 3.1, 3.4).
     */
    build(): MultiNamespaceReconciler {
        if (this.dataSource_ === undefined) {
            throw new ConfigurationException("dataSource is required");
        }
        if (this.namespaces_.length === 0) {
            throw new ConfigurationException(
                    "at least one namespace is required");
        }
        const reconcilers = new Map<string, SchemaReconciler>();
        for (const reg of this.namespaces_) {
            if (reg.name === "") {
                throw new ConfigurationException(
                        "namespace must not be empty");
            }
            if (reconcilers.has(reg.name)) {
                throw new ConfigurationException(
                        "duplicate namespace " + reg.name);
            }
            const b = SchemaReconciler.builder()
                    .dataSource(this.dataSource_)
                    .namespace(reg.name)
                    .policy(this.policy_)
                    .lockTimeout(this.lockTimeout_)
                    .listener(this.listener_)
                    .filter(this.objectFilter_)
                    .concurrentIndexes(this.concurrentIndexes_)
                    .stagedConstraints(this.stagedConstraints_)
                    .pruneFilter(this.pruneFilter_);
            for (const matcher of this.externalPartitionMatchers_) {
                b.externalPartitions(matcher);
            }
            if (this.hookStore_ !== undefined) {
                b.hookStore(this.hookStore_);
            }
            if (this.scratchDataSource_ !== undefined) {
                b.scratchDataSource(this.scratchDataSource_);
            }
            if (this.dialect_ !== undefined) {
                b.dialect(this.dialect_);
            }
            if (this.statementTimeout_ !== undefined) {
                b.statementTimeout(this.statementTimeout_);
            }
            if (this.ddlLockTimeout_ !== undefined) {
                b.ddlLockTimeout(this.ddlLockTimeout_);
            }
            if (this.ddlLockRetries_ !== undefined) {
                b.ddlLockRetries(this.ddlLockRetries_);
            }
            if (reg.desiredState !== undefined) {
                b.desiredState(reg.desiredState);
            }
            reg.customize?.(b);
            reconcilers.set(reg.name, b.build());
        }
        return new MultiNamespaceReconciler(reconcilers);
    }
}
