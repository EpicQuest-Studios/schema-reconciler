package reconciler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// planMeta is the metadata retained per issued plan for Apply.
type planMeta struct {
	desired         desiredAndHints
	coveredByParent coverage
}

// planMetaMap is the WeakMap<ReconcilePlan, PlanMeta> analog: it remembers
// the desired snapshot and covered-children expectations of an issued plan
// so Apply does not re-derive them. Entries are keyed by plan content (the
// plan JSON is canonical, so equal plans share a key and interchangeable
// metadata) and released by a runtime cleanup when the caller's plan
// pointer becomes unreachable.
type planMetaMap struct {
	mu      sync.Mutex
	entries map[string]planMeta
}

func newPlanMetaMap() *planMetaMap {
	return &planMetaMap{entries: map[string]planMeta{}}
}

func planKey(plan *model.ReconcilePlan) string {
	sum := sha256.Sum256(plan.ToJSON())
	return hex.EncodeToString(sum[:])
}

type planMetaCleanup struct {
	m   *planMetaMap
	key string
}

func (m *planMetaMap) set(plan *model.ReconcilePlan, meta planMeta) {
	key := planKey(plan)
	m.mu.Lock()
	m.entries[key] = meta
	m.mu.Unlock()
	runtime.AddCleanup(plan, func(arg planMetaCleanup) {
		arg.m.mu.Lock()
		delete(arg.m.entries, arg.key)
		arg.m.mu.Unlock()
	}, planMetaCleanup{m: m, key: key})
}

func (m *planMetaMap) get(plan *model.ReconcilePlan) (planMeta, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	meta, ok := m.entries[planKey(plan)]
	return meta, ok
}

// engine is the shared step machine of spec 5.1 behind Plan, Reconcile and
// Apply.
type engine struct {
	resolver           *dialectResolver
	planMeta           *planMetaMap
	dataSource         spi.DB
	scratchDataSource  spi.DB
	namespace          string
	desiredState       *DesiredState
	policy             ReconcilePolicy
	lockTimeout        time.Duration
	statementTimeout   *time.Duration
	listener           ReconcileListener
	objectFilter       ObjectFilter
	concurrentIndexes  bool
	renameHints        []model.RenameHint
	retireTargets      []model.ObjectId
	externalPartitions []externalPartitionMatcher
	pruneFilter        ObjectFilter
	hooks              []SchemaHook
	hookStore          HookStore
	ddlLockTimeout     *time.Duration
	ddlLockRetries     int
	stagedConstraints  bool
	// keepOpen: the connection belongs to the caller, as the copy of a proof does
	keepOpen bool
}

func sortedHooks(hooks []SchemaHook) []SchemaHook {
	out := append([]SchemaHook(nil), hooks...)
	slices.SortFunc(out, func(a, b SchemaHook) int {
		if a.Phase != b.Phase {
			return int(a.Phase) - int(b.Phase)
		}
		if a.Order != b.Order {
			return a.Order - b.Order
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func newEngine(cfg reconcilerConfig) *engine {
	listener := cfg.listener
	if listener == nil {
		listener = ListenerFuncs{}
	}
	filter := cfg.filter
	if filter == nil {
		filter = func(model.ObjectId) bool { return true }
	}
	if cfg.hookStore != nil {
		if managed := cfg.hookStore.ManagedTable(cfg.namespace); managed != nil {
			base := filter
			filter = func(id model.ObjectId) bool {
				return id != *managed && base(id)
			}
		}
	}
	ddlLockRetries := 3
	if cfg.ddlLockRetries != nil {
		ddlLockRetries = *cfg.ddlLockRetries
	}
	return &engine{
		resolver:           newDialectResolver(cfg.dialect, nil),
		planMeta:           newPlanMetaMap(),
		dataSource:         cfg.dataSource,
		scratchDataSource:  cfg.scratchDataSource,
		namespace:          cfg.namespace,
		desiredState:       cfg.desiredState,
		policy:             cfg.policy,
		lockTimeout:        cfg.lockTimeout,
		statementTimeout:   cfg.statementTimeout,
		listener:           listener,
		objectFilter:       filter,
		concurrentIndexes:  cfg.concurrentIndexes,
		renameHints:        cfg.renameHints,
		retireTargets:      cfg.retireTargets,
		externalPartitions: cfg.externalPartitions,
		pruneFilter:        cfg.pruneFilter,
		hooks:              sortedHooks(cfg.hooks),
		hookStore:          cfg.hookStore,
		ddlLockTimeout:     cfg.ddlLockTimeout,
		ddlLockRetries:     ddlLockRetries,
		stagedConstraints:  cfg.stagedConstraints,
	}
}

func (e *engine) sessionConfig() sessionConfig {
	return sessionConfig{
		dataSource:        e.dataSource,
		scratchDataSource: e.scratchDataSource,
		namespace:         e.namespace,
		lockTimeout:       e.lockTimeout,
		statementTimeout:  e.statementTimeout,
		ddlLockTimeout:    e.ddlLockTimeout,
		objectFilter:      e.objectFilter,
		resolver:          e.resolver,
		keepOpen:          e.keepOpen,
	}
}

// timed runs fn while accumulating its duration into slot — the Go shape
// of the TypeScript try/finally clock.since(t) pairs.
func timed[T any](clock *phaseClock, slot *time.Duration, fn func() (T, error)) (out T, err error) {
	start := clock.now()
	defer func() { *slot = clock.since(start) }()
	return fn()
}

// timedErr is timed for error-only phases.
func timedErr(clock *phaseClock, slot *time.Duration, fn func() error) error {
	_, err := timed(clock, slot, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

// Plan is spec 5.1 plan(): steps 1–5, returning the plan without evaluating
// policy or applying.
func (e *engine) Plan(ctx context.Context) (*model.ReconcilePlan, error) {
	if err := e.requireDesiredState("plan"); err != nil {
		return nil, err
	}
	timedPlan, err := e.PlanTimed(ctx)
	if err != nil {
		return nil, err
	}
	return timedPlan.Plan, nil
}

// PlanTimed is Plan with the phase timings of the planning run.
func (e *engine) PlanTimed(ctx context.Context) (TimedPlan, error) {
	if err := e.requireDesiredState("planTimed"); err != nil {
		return TimedPlan{}, err
	}
	clock := &phaseClock{}
	session, err := openSession(ctx, e.sessionConfig(), true)
	if err != nil {
		return TimedPlan{}, err
	}
	defer func() { session.close(ctx) }()
	built, err := func() (*builtPlan, error) {
		if err := timedErr(clock, &clock.lockWait, func() error {
			return session.lock(ctx)
		}); err != nil {
			return nil, err
		}
		actual, err := timed(clock, &clock.readActual, func() (model.SchemaSnapshot, error) {
			return session.readActual(ctx)
		})
		if err != nil {
			return nil, err
		}
		desired, err := timed(clock, &clock.loadDesired, func() (desiredAndHints, error) {
			return e.loadDesired(ctx, session)
		})
		if err != nil {
			return nil, err
		}
		built, err := timed(clock, &clock.plan, func() (*builtPlan, error) {
			return e.buildPlan(session.dialect, e.effectiveActual(actual, desired.snapshot), desired)
		})
		if err != nil {
			return nil, err
		}
		// nothing is applied by plan(), so a listener failure is a
		// planning failure
		if err := e.listener.Planned(built.plan); err != nil {
			return nil, NewPlanningErrorf("namespace '%s': listener aborted planning",
				e.namespace).WithCause(err)
		}
		e.planMeta.set(built.plan, planMeta{
			desired:         desired,
			coveredByParent: built.coveredByParent,
		})
		return built, nil
	}()
	if err != nil {
		return TimedPlan{}, attachTimings(err, clock.snapshot())
	}
	return TimedPlan{Plan: built.plan, Timings: clock.snapshot()}, nil
}

// Reconcile is spec 5.1 reconcile(): the full sequence.
func (e *engine) Reconcile(ctx context.Context) (ReconcileReport, error) {
	if err := e.requireDesiredState("reconcile"); err != nil {
		return ReconcileReport{}, err
	}
	return e.retryingLockTimeouts(ctx, func(lockTimedOut *bool) (ReconcileReport, error) {
		return e.reconcileOnce(ctx, lockTimedOut)
	})
}

// retryingLockTimeouts runs again, from the connection on, when a change could
// not get its lock in time and nothing was committed: the rollback in between
// lets the queries that queued behind the change proceed (5.1).
func (e *engine) retryingLockTimeouts(ctx context.Context,
	run func(lockTimedOut *bool) (ReconcileReport, error)) (ReconcileReport, error) {
	for retry := 0; ; retry++ {
		lockTimedOut := false
		report, err := run(&lockTimedOut)
		if err == nil || !lockTimedOut || retry >= e.ddlLockRetries {
			return report, err
		}
		delay := 5 * time.Second
		if retry < 5 {
			delay = min(delay, 200*time.Millisecond<<retry)
		}
		warnf("namespace '%s': a change could not get its lock within %s, retrying in %s (%d of %d)",
			e.namespace, *e.ddlLockTimeout, delay, retry+1, e.ddlLockRetries)
		select {
		case <-ctx.Done():
			return report, err
		case <-time.After(delay):
		}
	}
}

func (e *engine) reconcileOnce(ctx context.Context, lockTimedOut *bool) (ReconcileReport, error) {
	start := time.Now()
	clock := &phaseClock{}
	session, err := openSession(ctx, e.sessionConfig(), true)
	if err != nil {
		return ReconcileReport{}, err
	}
	defer func() { session.close(ctx) }()
	report, err := func() (ReconcileReport, error) {
		if err := timedErr(clock, &clock.lockWait, func() error {
			return session.lock(ctx)
		}); err != nil {
			return ReconcileReport{}, err
		}
		actual, err := timed(clock, &clock.readActual, func() (model.SchemaSnapshot, error) {
			return session.readActual(ctx)
		})
		if err != nil {
			return ReconcileReport{}, err
		}
		desired, err := timed(clock, &clock.loadDesired, func() (desiredAndHints, error) {
			return e.loadDesired(ctx, session)
		})
		if err != nil {
			return ReconcileReport{}, err
		}
		effectiveActual := e.effectiveActual(actual, desired.snapshot)
		built, err := timed(clock, &clock.plan, func() (*builtPlan, error) {
			return e.buildPlan(session.dialect, effectiveActual, desired)
		})
		if err != nil {
			return ReconcileReport{}, err
		}
		if err := e.notifyPlanned(built.plan, nil); err != nil {
			return ReconcileReport{}, err
		}
		eval, err := evaluatePolicy(session.dialect, e.policy, built.plan, effectiveActual, desired.snapshot, built.coveredByParent)
		if err != nil {
			return ReconcileReport{}, err
		}
		outcome, err := e.applyAndVerify(ctx, session, built.plan, eval,
			built.coveredByParent, clock, desired.snapshot)
		if err != nil {
			*lockTimedOut = session.lockTimedOut(err)
			return ReconcileReport{}, err
		}
		if err := session.commit(ctx); err != nil {
			return ReconcileReport{}, err
		}
		unexpected := unexpectedDifferences(built.plan.Differences)
		unsupported := e.unsupportedDifferences(built.plan)
		e.logUnexpectedAndUnsupported(outcome.left, unsupported)
		return ReconcileReport{
			Outcome:     outcome.outcome,
			Plan:        built.plan,
			Applied:     outcome.applied,
			Reported:    outcome.reported,
			Unexpected:  unexpected,
			Unsupported: unsupported,
			Elapsed:     time.Since(start),
			Timings:     clock.snapshot(),
		}, nil
	}()
	if err != nil {
		return ReconcileReport{}, attachTimings(err, clock.snapshot())
	}
	return report, nil
}

// Apply is spec 5.1 apply(): the same sequence, driven by a previously
// issued plan.
func (e *engine) Apply(ctx context.Context, plan *model.ReconcilePlan) (ReconcileReport, error) {
	if err := e.requireDesiredState("apply"); err != nil {
		return ReconcileReport{}, err
	}
	return e.retryingLockTimeouts(ctx, func(lockTimedOut *bool) (ReconcileReport, error) {
		return e.applyOnce(ctx, plan, lockTimedOut)
	})
}

func (e *engine) applyOnce(ctx context.Context, plan *model.ReconcilePlan,
	lockTimedOut *bool) (ReconcileReport, error) {
	start := time.Now()
	clock := &phaseClock{}
	if err := e.refuseForeignPlan(plan); err != nil {
		return ReconcileReport{}, err
	}
	session, err := openSession(ctx, e.sessionConfig(), true)
	if err != nil {
		return ReconcileReport{}, err
	}
	defer func() { session.close(ctx) }()
	report, err := func() (ReconcileReport, error) {
		if err := timedErr(clock, &clock.lockWait, func() error {
			return session.lock(ctx)
		}); err != nil {
			return ReconcileReport{}, err
		}
		actual, err := timed(clock, &clock.readActual, func() (model.SchemaSnapshot, error) {
			return session.readActual(ctx)
		})
		if err != nil {
			return ReconcileReport{}, err
		}
		if len(e.externalPartitions) == 0 {
			if err := e.verifyPlan(plan, session.dialect, actual); err != nil {
				return ReconcileReport{}, err
			}
		}
		desired, err := timed(clock, &clock.loadDesired, func() (desiredAndHints, error) {
			return e.desiredFor(ctx, plan, session)
		})
		if err != nil {
			return ReconcileReport{}, err
		}
		effectiveActual := e.effectiveActual(actual, desired.snapshot)
		if len(e.externalPartitions) != 0 {
			if err := e.verifyPlan(plan, session.dialect, effectiveActual); err != nil {
				return ReconcileReport{}, err
			}
		}
		var covered coverage
		if meta, ok := e.planMeta.get(plan); ok {
			covered = meta.coveredByParent
		} else {
			built, err := timed(clock, &clock.plan, func() (*builtPlan, error) {
				return e.recompute(plan, session.dialect, effectiveActual, desired)
			})
			if err != nil {
				return ReconcileReport{}, err
			}
			covered = built.coveredByParent
		}
		if err := e.notifyPlanned(plan, nil); err != nil {
			return ReconcileReport{}, err
		}
		eval, err := evaluatePolicy(session.dialect, e.policy, plan, effectiveActual, desired.snapshot, covered)
		if err != nil {
			return ReconcileReport{}, err
		}
		outcome, err := e.applyAndVerify(ctx, session, plan, eval, covered,
			clock, desired.snapshot)
		if err != nil {
			*lockTimedOut = session.lockTimedOut(err)
			return ReconcileReport{}, err
		}
		if err := session.commit(ctx); err != nil {
			return ReconcileReport{}, err
		}
		unexpected := unexpectedDifferences(plan.Differences)
		unsupported := e.unsupportedDifferences(plan)
		e.logUnexpectedAndUnsupported(outcome.left, unsupported)
		return ReconcileReport{
			Outcome:     outcome.outcome,
			Plan:        plan,
			Applied:     outcome.applied,
			Reported:    outcome.reported,
			Unexpected:  unexpected,
			Unsupported: unsupported,
			Elapsed:     time.Since(start),
			Timings:     clock.snapshot(),
		}, nil
	}()
	if err != nil {
		return ReconcileReport{}, attachTimings(err, clock.snapshot())
	}
	return report, nil
}

// Dump is spec 3.1 dump(): steps 1 to 3 of 5.1 — connect, lock, read the
// actual snapshot — rendered as a namespace-neutral desired-state script.
// Requires no DesiredState; the target is never mutated.
func (e *engine) Dump(ctx context.Context) (string, error) {
	session, err := openSession(ctx, e.sessionConfig(), false)
	if err != nil {
		return "", err
	}
	defer session.close(ctx)
	if err := session.lock(ctx); err != nil {
		return "", err
	}
	actual, err := session.readActual(ctx)
	if err != nil {
		return "", err
	}
	return renderDump(session.dialect, e.namespace,
		suppressExternalPartitions(actual, nil, e.externalPartitions, false))
}

// ApplyJSON is spec 3.1 applyJson(): applies a plan serialised by ToJSON.
func (e *engine) ApplyJSON(ctx context.Context, serializedPlan string) (ReconcileReport, error) {
	plan, err := model.ParseReconcilePlanJSON(serializedPlan)
	if err != nil {
		return ReconcileReport{}, err
	}
	return e.Apply(ctx, &plan)
}

// refuseForeignPlan rejects a foreign plan before touching the database: a
// namespace or dialect mismatch needs no connection to diagnose (5.7).
func (e *engine) refuseForeignPlan(plan *model.ReconcilePlan) error {
	fixed := e.resolver.peek()
	if e.namespace == plan.TargetNamespace && (fixed == nil || fixed.ID() == plan.DialectID) {
		return nil
	}
	dialectSuffix := "'"
	if fixed != nil {
		dialectSuffix = "' on '" + fixed.ID() + "'"
	}
	return model.InvalidArgumentErrorf(
		"plan targets namespace '%s' on dialect '%s', this reconciler is bound to '%s%s",
		plan.TargetNamespace, plan.DialectID, e.namespace, dialectSuffix)
}

func (e *engine) requireDesiredState(method string) error {
	if e.desiredState == nil {
		return NewConfigurationErrorf("desiredState is required for %s()", method)
	}
	return nil
}

// runOutcome is the internal result of applyAndVerify.
type runOutcome struct {
	outcome  ReconcileOutcome
	applied  []model.PlannedChange
	reported []model.PlannedChange
	// left holds the unexpected objects that are still there after the run
	left []model.Difference
}

func (e *engine) applyAndVerify(ctx context.Context, session *engineSession,
	plan *model.ReconcilePlan, eval *evaluation,
	coveredByParent coverage,
	clock *phaseClock, desired model.SchemaSnapshot) (runOutcome, error) {
	var applied, reported []model.PlannedChange
	// non-transactional APPLY changes (CREATE INDEX CONCURRENTLY and
	// friends) run in a second phase, after the transactional work
	// verifies and commits
	var deferred []model.PlannedChange
	if err := session.bindNamespace(ctx); err != nil {
		return runOutcome{}, err
	}
	if err := session.boundLockWaits(ctx); err != nil {
		return runOutcome{}, err
	}
	anyApply := false
	for i := range plan.Changes {
		if eval.decisions[i] == DecisionApply {
			anyApply = true
			break
		}
	}
	hooksEligible := len(plan.Changes) == 0 || anyApply
	applyStart := clock.now()
	applyErr := func() error {
		committed, err := e.applyCommitsFirst(ctx, session, plan, eval, &applied)
		if err != nil {
			return err
		}
		if hooksEligible {
			if err := e.runHooks(ctx, session, HookPreApply, plan, &applied); err != nil {
				return err
			}
		}
		for i, change := range plan.Changes {
			if committed[i] {
				continue
			}
			if eval.decisions[i] == DecisionApply {
				if change.NonTransactional {
					deferred = append(deferred, change)
					continue
				}
				if err := e.executeChange(ctx, session, change, &applied); err != nil {
					return err
				}
			} else {
				if blocker, ok := eval.demotedBy[i]; ok {
					change.Reason += " (blocked by " + blocker.String() + ")"
				}
				reported = append(reported, change)
				warnf("namespace '%s': change %d (%s %s) not applied: %s",
					e.namespace, change.Order, change.Action, change.Target, change.Reason)
				if err := e.notifyReported(change, applied); err != nil {
					return err
				}
			}
		}
		if err := e.validateApplied(ctx, session, applied); err != nil {
			return err
		}
		if hooksEligible {
			if err := e.runHooks(ctx, session, HookPostApply, plan, &applied); err != nil {
				return err
			}
		}
		return nil
	}()
	clock.apply = clock.since(applyStart)
	if applyErr != nil {
		return runOutcome{}, applyErr
	}
	verifyStart := clock.now()
	left, verifyErr := e.verify(ctx, session, applied, coveredByParent, desired,
		unexpectedDifferences(plan.Differences))
	clock.verify = clock.since(verifyStart)
	if verifyErr != nil {
		return runOutcome{}, verifyErr
	}
	postCommit := hooksEligible && slices.ContainsFunc(e.hooks, func(h SchemaHook) bool { return h.Phase == HookPostCommit })
	if len(deferred) > 0 || postCommit {
		if err := session.commit(ctx); err != nil {
			return runOutcome{}, err
		}
		// non-transactional statements and post-commit hooks run in auto-commit mode
		if err := session.autoCommit(ctx, true); err != nil {
			return runOutcome{}, err
		}
		phase1Count := len(applied)
		deferredErr := func() (err error) {
			defer func() {
				// restore the transactional session mode before the outer
				// commit/close handling; a failure replaces the in-flight
				// error exactly as a finally throw would
				if restoreErr := session.autoCommit(ctx, false); restoreErr != nil {
					err = restoreErr
				}
			}()
			if err := session.boundDeferredStatements(ctx); err != nil {
				return err
			}
			if len(deferred) > 0 {
				if err := session.inDeferredNamespace(ctx, func() error {
					for _, change := range deferred {
						if err := e.executeChange(ctx, session, change, &applied); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					return err
				}
				deferredVerifyStart := clock.now()
				var verifyErr error
				left, verifyErr = e.verifyDeferred(ctx, session, applied[phase1Count:], coveredByParent, desired, left)
				clock.verify += clock.since(deferredVerifyStart)
				if verifyErr != nil {
					return verifyErr
				}
			}
			if postCommit {
				if err := e.runHooks(ctx, session, HookPostCommit, plan, &applied); err != nil {
					return err
				}
			}
			return nil
		}()
		if deferredErr != nil {
			return runOutcome{}, deferredErr
		}
	}
	outcome := OutcomeReconciled
	if len(applied) == 0 {
		if len(plan.Changes) == 0 {
			outcome = OutcomeUpToDate
		} else {
			outcome = OutcomeReportedOnly
		}
	}
	return runOutcome{outcome: outcome, applied: applied, reported: reported, left: left}, nil
}

// applyCommitsFirst applies and commits the changes whose result the rest of
// the run could not use before a commit, then continues in a new transaction
// (5.1). It returns their plan indexes.
func (e *engine) applyCommitsFirst(ctx context.Context, session *engineSession,
	plan *model.ReconcilePlan, eval *evaluation,
	applied *[]model.PlannedChange) (map[int]bool, error) {
	committer, ok := session.dialect.(spi.FirstCommitter)
	if !ok || !session.dialect.Capabilities().TransactionalDDL {
		return nil, nil
	}
	var applying []model.PlannedChange
	var planIndex []int
	for i, change := range plan.Changes {
		if !change.NonTransactional && eval.decisions[i] == DecisionApply {
			applying = append(applying, change)
			planIndex = append(planIndex, i)
		}
	}
	committed := map[int]bool{}
	for i, change := range applying {
		if !committer.CommitsFirst(i, applying) {
			continue
		}
		if err := e.executeChange(ctx, session, change, applied); err != nil {
			return nil, err
		}
		committed[planIndex[i]] = true
	}
	if len(committed) == 0 {
		return nil, nil
	}
	return committed, session.commitAndContinue(ctx)
}

func (e *engine) runHooks(ctx context.Context, session *engineSession,
	phase HookPhase, plan *model.ReconcilePlan, applied *[]model.PlannedChange) error {
	for _, hook := range e.hooks {
		if hook.Phase != phase {
			continue
		}
		execute := true
		if hook.RunOnce {
			recorded, found, err := e.hookStore.RecordedChecksum(ctx, session.conn,
				e.namespace, hook.ID)
			if err != nil {
				return NewApplyError("namespace '"+e.namespace+"': hook '"+hook.ID+
					"' checksum lookup failed in "+phase.String(), append([]model.PlannedChange(nil), (*applied)...), nil).WithCause(err)
			}
			if found && recorded == hook.Checksum {
				execute = false
			} else if found {
				return NewApplyError("namespace '"+e.namespace+"': hook '"+hook.ID+
					"' is recorded with a different checksum", append([]model.PlannedChange(nil), (*applied)...), nil)
			}
		}
		if execute {
			ctxCopy := append([]model.PlannedChange(nil), (*applied)...)
			if err := hook.Run(ctx, HookContext{Namespace: e.namespace,
				DialectID: session.dialect.ID(), Phase: phase, Plan: plan,
				Applied: ctxCopy, Conn: session.conn}); err != nil {
				return NewApplyError("namespace '"+e.namespace+"': hook '"+hook.ID+
					"' failed in "+phase.String(), append([]model.PlannedChange(nil), (*applied)...), nil).WithCause(err)
			}
			if hook.RunOnce {
				if err := e.hookStore.Record(ctx, session.conn, e.namespace,
					hook.ID, phase, hook.Checksum); err != nil {
					return NewApplyError("namespace '"+e.namespace+"': hook '"+hook.ID+
						"' record failed in "+phase.String(), append([]model.PlannedChange(nil), (*applied)...), nil).WithCause(err)
				}
			}
		}
	}
	return nil
}

func (e *engine) validateApplied(ctx context.Context, session *engineSession,
	applied []model.PlannedChange) error {
	validator, ok := session.dialect.(spi.AppliedValidator)
	if !ok || len(applied) == 0 {
		return nil
	}
	if err := validator.ValidateApplied(ctx, session.conn, slices.Clone(applied), e.namespace); err != nil {
		return NewApplyError(fmt.Sprintf(
			"namespace '%s': the applied changes are not valid together: %s", e.namespace, err),
			slices.Clone(applied), nil).WithCause(err)
	}
	return nil
}

func (e *engine) executeChange(ctx context.Context, session *engineSession,
	change model.PlannedChange, applied *[]model.PlannedChange) error {
	if err := e.notifyApplying(change, *applied); err != nil {
		return err
	}
	t0 := time.Now()
	for _, sql := range change.Statements {
		if err := session.execute(ctx, sql); err != nil {
			return NewApplyError(fmt.Sprintf(
				"namespace '%s': change %d failed: %s", e.namespace, change.Order, err),
				append([]model.PlannedChange(nil), (*applied)...), &change).WithCause(err)
		}
	}
	if err := spi.ValidateChange(ctx, session.dialect, session.conn, change, e.namespace); err != nil {
		return NewApplyError(fmt.Sprintf(
			"namespace '%s': change %d failed validation: %s", e.namespace, change.Order, err),
			append([]model.PlannedChange(nil), (*applied)...), &change).WithCause(err)
	}
	*applied = append(*applied, change)
	return e.notifyApplied(change, time.Since(t0), *applied)
}

// verifyDeferred verifies the non-transactional phase inside a transaction: a
// dialect may read its snapshot under transaction-scoped settings.
func (e *engine) verifyDeferred(ctx context.Context, session *engineSession,
	applied []model.PlannedChange,
	coveredByParent coverage, desired model.SchemaSnapshot,
	unexpected []model.Difference) ([]model.Difference, error) {
	if err := session.autoCommit(ctx, false); err != nil {
		return nil, err
	}
	left, err := e.verify(ctx, session, applied, coveredByParent, desired, unexpected)
	if err != nil {
		return nil, err
	}
	if err := session.commit(ctx); err != nil {
		return nil, err
	}
	return left, session.autoCommit(ctx, true)
}

// verify checks that the applied changes had their effect. It returns which of
// the unexpected objects are still there, under their current names.
func (e *engine) verify(ctx context.Context, session *engineSession,
	applied []model.PlannedChange,
	coveredByParent coverage, desired model.SchemaSnapshot,
	unexpected []model.Difference) ([]model.Difference, error) {
	expectations := map[model.ObjectId]model.Definition{}
	var expectationOrder []model.ObjectId
	setExpected := func(id model.ObjectId, def model.Definition) {
		if _, seen := expectations[id]; !seen {
			expectationOrder = append(expectationOrder, id)
		}
		expectations[id] = def
	}
	var droppedTargets []model.ObjectId
	for _, change := range applied {
		if change.Expected != nil {
			setExpected(change.Target, *change.Expected)
		}
		if change.Action == model.ChangeDrop {
			if _, ok := desired.Objects[change.Target]; !ok {
				// a standalone (pruning) DROP — the target must be gone
				droppedTargets = append(droppedTargets, change.Target)
			}
		}
		if covered, ok := coveredByParent[change.Target]; ok {
			for id, def := range covered {
				if def == nil {
					droppedTargets = append(droppedTargets, id)
				} else {
					setExpected(id, *def)
				}
			}
		}
	}
	if len(expectations) == 0 && len(droppedTargets) == 0 &&
		(len(applied) == 0 || len(unexpected) == 0) {
		return unexpected, nil
	}
	after, err := session.readActual(ctx)
	if err != nil {
		return nil, err
	}
	var remaining []model.Difference
	for _, id := range expectationOrder {
		expected := expectations[id]
		exp := expected
		object, ok := after.Objects[id]
		if !ok {
			remaining = append(remaining, model.Difference{
				ID: id, Type: model.DifferenceMissing, Expected: &exp})
		} else if object.Definition != expected {
			actual := object.Definition
			remaining = append(remaining, model.Difference{
				ID: id, Type: model.DifferenceDrifted, Expected: &exp, Actual: &actual})
		}
	}
	for _, id := range droppedTargets {
		if object, ok := after.Objects[id]; ok {
			actual := object.Definition
			remaining = append(remaining, model.Difference{
				ID: id, Type: model.DifferenceUnexpected, Actual: &actual})
		}
	}
	if len(remaining) > 0 {
		return nil, NewVerificationError(fmt.Sprintf(
			"namespace '%s': %d object(s) did not converge after apply: %s",
			e.namespace, len(remaining), joinDifferenceIDs(remaining)), remaining)
	}
	if len(unexpected) == 0 {
		return nil, nil
	}
	return unexpectedDifferences(differDiff(e.effectiveActual(after, desired), desired, session.dialect)), nil
}

func joinDifferenceIDs(diffs []model.Difference) string {
	out := ""
	for i, d := range diffs {
		if i > 0 {
			out += ", "
		}
		out += d.ID.String()
	}
	return out
}

func (e *engine) verifyPlan(plan *model.ReconcilePlan, d spi.Dialect,
	actual model.SchemaSnapshot) error {
	if e.namespace != plan.TargetNamespace || d.ID() != plan.DialectID {
		return model.InvalidArgumentErrorf(
			"plan targets namespace '%s' on dialect '%s', this reconciler is bound to '%s' on '%s'",
			plan.TargetNamespace, plan.DialectID, e.namespace, d.ID())
	}
	if actual.Fingerprint != plan.ActualFingerprint {
		return NewStalePlanError(fmt.Sprintf(
			"namespace '%s': the target changed since this plan was issued",
			e.namespace), plan)
	}
	return nil
}

func (e *engine) desiredFor(ctx context.Context, plan *model.ReconcilePlan,
	session *engineSession) (desiredAndHints, error) {
	if meta, ok := e.planMeta.get(plan); ok {
		return meta.desired, nil
	}
	desired, err := e.loadDesired(ctx, session)
	if err != nil {
		return desiredAndHints{}, err
	}
	if desired.snapshot.Fingerprint != plan.DesiredFingerprint {
		return desiredAndHints{}, NewStalePlanError(fmt.Sprintf(
			"namespace '%s': the desired state differs from the one this plan was issued for",
			e.namespace), plan)
	}
	return desired, nil
}

// recompute refuses a plan this reconciler did not issue unless it is the one
// it computes for the same state (spec 5.7): the fingerprints bind the two
// states, not the statements and safety classes the plan carries.
func (e *engine) recompute(plan *model.ReconcilePlan, d spi.Dialect,
	actual model.SchemaSnapshot, desired desiredAndHints) (*builtPlan, error) {
	computed, err := e.buildPlan(d, actual, desired)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(plan.ToJSON(), computed.plan.ToJSON()) {
		return nil, NewStalePlanError(fmt.Sprintf(
			"namespace '%s': the plan is not the one this reconciler computes for the same state,"+
				" starting at %s: it was edited, or issued with other planning settings"+
				" or another library version",
			e.namespace, firstMismatch(plan.Changes, computed.plan.Changes)), plan)
	}
	return computed, nil
}

func firstMismatch(given, computed []model.PlannedChange) string {
	for i := range max(len(given), len(computed)) {
		if i < len(given) && i < len(computed) && sameChange(given[i], computed[i]) {
			continue
		}
		change := computed
		if i < len(given) {
			change = given
		}
		return fmt.Sprintf("change %d (%s)", i+1, change[i].Target)
	}
	return "its differences"
}

func sameChange(a, b model.PlannedChange) bool {
	one, _ := a.MarshalJSON()
	two, _ := b.MarshalJSON()
	return bytes.Equal(one, two)
}

func unexpectedDifferences(differences []model.Difference) []model.Difference {
	var out []model.Difference
	for _, d := range differences {
		if d.Type == model.DifferenceUnexpected {
			out = append(out, d)
		}
	}
	return out
}

func (e *engine) unsupportedDifferences(plan *model.ReconcilePlan) []model.Difference {
	var out []model.Difference
	for _, d := range plan.Differences {
		if d.Type == model.DifferenceUnsupported &&
			e.policy.UnsupportedDecision(d) == DecisionReport {
			out = append(out, d)
		}
	}
	return out
}

// logUnexpectedAndUnsupported emits the WARNING logs of spec 3.3 and 5.5:
// the unexpected objects that are still there and, under a REPORT unsupported
// policy, each UNSUPPORTED difference.
func (e *engine) logUnexpectedAndUnsupported(left, unsupported []model.Difference) {
	for _, d := range left {
		warnf("namespace '%s': unexpected object %s is not in the desired state and was left unchanged",
			e.namespace, d.ID)
	}
	for _, d := range unsupported {
		warnf("namespace '%s': unsupported object %s requires manual handling",
			e.namespace, d.ID)
	}
}

// desiredAndHints carries the scratch-derived snapshot plus the rename
// directives the script declared — per-run state, not engine state, so
// concurrent runs never exchange hints.
type desiredAndHints struct {
	snapshot model.SchemaSnapshot
	hints    []model.RenameHint
	retires  []model.ObjectId
}

func (e *engine) effectiveActual(actual, desired model.SchemaSnapshot) model.SchemaSnapshot {
	return suppressExternalPartitions(actual, &desired, e.externalPartitions, true)
}

func (e *engine) buildPlan(d spi.Dialect, actual model.SchemaSnapshot,
	desired desiredAndHints) (*builtPlan, error) {
	differences := differDiff(actual, desired.snapshot, d)
	hints := append(append([]model.RenameHint{}, e.renameHints...), desired.hints...)
	retires := append(append([]model.ObjectId{}, e.retireTargets...), desired.retires...)
	return newPlanBuilder(d, e.namespace, actual, desired.snapshot,
		e.policy.prune, hints, retires, e.pruneFilter,
		spi.RenderOptions{ConcurrentIndexes: e.concurrentIndexes,
			StagedConstraints: e.stagedConstraints}).build(differences)
}

func (e *engine) loadDesired(ctx context.Context, session *engineSession) (desiredAndHints, error) {
	separate := e.scratchDataSource != nil
	var scratch spi.Conn
	if separate {
		conn, err := e.scratchDataSource.Conn(ctx)
		if err != nil {
			return desiredAndHints{}, NewSchemaReconcilerError(
				"namespace '%s': could not obtain scratch connection",
				e.namespace).WithCause(err)
		}
		scratch = conn
	} else {
		scratch = session.conn
	}
	restoreAutoCommit := false
	defer func() {
		if !separate {
			return
		}
		// scratch cleanup on every path: roll back, restore autocommit,
		// then close — warn-only, since an error may already be in flight
		_ = scratch.Rollback(ctx)
		if restoreAutoCommit {
			if err := scratch.SetAutoCommit(ctx, true); err != nil {
				warnf("could not restore auto-commit on the scratch connection: %s", err)
			}
		}
		if err := scratch.Close(); err != nil {
			warnf("namespace '%s': could not close the scratch connection: %s", e.namespace, err)
		}
	}()
	desired, err := func() (out desiredAndHints, err error) {
		if separate {
			if err := e.checkSameEngine(ctx, session.conn, scratch, session.dialect); err != nil {
				return desiredAndHints{}, err
			}
			if err := spi.CheckAccess(ctx, session.dialect, scratch, "", true); err != nil {
				var configErr *ConfigurationError
				if errors.As(err, &configErr) && !namesNamespace(err.Error(), e.namespace) {
					return desiredAndHints{}, NewConfigurationErrorf(
						"namespace '%s': %s", e.namespace, err.Error()).WithCause(err)
				}
				return desiredAndHints{}, err
			}
			if session.dialect.Capabilities().TransactionalDDL {
				if err := scratch.SetAutoCommit(ctx, false); err != nil {
					return desiredAndHints{}, err
				}
				restoreAutoCommit = true
			}
			if e.statementTimeout != nil {
				// the separate connection never sees the target session's
				// SET LOCAL — the bound must be applied here too or the
				// desired script and scratch snapshot read run unbounded
				if err := spi.SetStatementTimeout(ctx, session.dialect, scratch,
					*e.statementTimeout); err != nil {
					return desiredAndHints{}, err
				}
			}
		}
		scratchNamespace, err := session.dialect.CreateScratchNamespace(ctx, scratch, e.namespace)
		if err != nil {
			return desiredAndHints{}, NewDesiredStateErrorf(
				"namespace '%s': could not create the scratch namespace",
				e.namespace).WithCause(err)
		}
		defer func() {
			// like the TypeScript finally throw: a drop failure replaces
			// whatever result or error was in flight
			if dropErr := session.dialect.DropScratchNamespace(ctx, scratch, scratchNamespace); dropErr != nil {
				out = desiredAndHints{}
				err = NewSchemaReconcilerError(
					"namespace '%s': could not drop scratch namespace '%s'",
					e.namespace, scratchNamespace).WithCause(dropErr)
			}
		}()
		processor, err := newScriptProcessor(e.desiredState.Script(), e.namespace,
			scratchNamespace, session.dialect)
		if err != nil {
			return desiredAndHints{}, err
		}
		if !processor.HasPlaceholder &&
			!session.dialect.Capabilities().SessionDefaultNamespace &&
			!session.dialect.Capabilities().LexicalNamespaceAnchoring {
			return desiredAndHints{}, NewDesiredStateErrorf(
				"namespace '%s': the script contains no ${namespace} placeholder and dialect '%s' has no session default namespace",
				e.namespace, session.dialect.ID())
		}
		if session.dialect.Capabilities().SessionDefaultNamespace {
			if err := spi.BindSessionNamespace(ctx, session.dialect, scratch, scratchNamespace); err != nil {
				return desiredAndHints{}, err
			}
		}
		if err := session.dialect.ExecuteScript(ctx, scratch, processor.Substituted,
			scratchNamespace); err != nil {
			var dse *DesiredStateError
			if errors.As(err, &dse) && namesNamespace(err.Error(), e.namespace) {
				return desiredAndHints{}, err
			}
			if errors.As(err, &dse) {
				return desiredAndHints{}, NewDesiredStateErrorf(
					"namespace '%s': %s", e.namespace, err.Error()).WithCause(err)
			}
			return desiredAndHints{}, NewDesiredStateErrorf(
				"namespace '%s': the desired-state script failed: %s",
				e.namespace, err.Error()).WithCause(err)
		}
		snapshot, err := session.dialect.ReadSnapshot(ctx, scratch, scratchNamespace)
		if err != nil {
			return desiredAndHints{}, err
		}
		return desiredAndHints{
			snapshot: applyObjectFilter(snapshot, e.objectFilter),
			hints:    processor.RenameHints,
			retires:  processor.RetireTargets,
		}, nil
	}()
	if err != nil {
		return desiredAndHints{}, err
	}
	return desired, nil
}

func (e *engine) checkSameEngine(ctx context.Context, target, scratch spi.Conn,
	d spi.Dialect) error {
	tm, err := target.Metadata(ctx)
	if err != nil {
		return err
	}
	sm, err := scratch.Metadata(ctx)
	if err != nil {
		return err
	}
	sameEngine := tm.DatabaseProductName == sm.DatabaseProductName &&
		tm.DatabaseMajorVersion == sm.DatabaseMajorVersion
	if !sameEngine || !d.Supports(sm) {
		return NewConfigurationErrorf("namespace '%s': the scratchDataSource is not the same engine and major version as the target dataSource",
			e.namespace)
	}
	return nil
}

// notifyPlanned is spec 3.6: a listener failure during Reconcile or Apply,
// from Planned too, aborts the run as ApplyError.
func (e *engine) notifyPlanned(plan *model.ReconcilePlan, applied []model.PlannedChange) error {
	if err := e.listener.Planned(plan); err != nil {
		return NewApplyError(e.named("listener aborted the run"),
			append([]model.PlannedChange(nil), applied...), nil).WithCause(err)
	}
	return nil
}

func (e *engine) notifyApplying(change model.PlannedChange, applied []model.PlannedChange) error {
	if err := e.listener.Applying(change); err != nil {
		return NewApplyError(e.named("listener aborted the run"),
			append([]model.PlannedChange(nil), applied...), &change).WithCause(err)
	}
	return nil
}

func (e *engine) notifyApplied(change model.PlannedChange, elapsed time.Duration,
	applied []model.PlannedChange) error {
	if err := e.listener.Applied(change, elapsed); err != nil {
		return NewApplyError(e.named("listener aborted the run"),
			append([]model.PlannedChange(nil), applied...), &change).WithCause(err)
	}
	return nil
}

func (e *engine) notifyReported(change model.PlannedChange, applied []model.PlannedChange) error {
	if err := e.listener.Reported(change); err != nil {
		return NewApplyError(e.named("listener aborted the run"),
			append([]model.PlannedChange(nil), applied...), nil).WithCause(err)
	}
	return nil
}

// named prefixes a message raised below the engine (resolver, dialect)
// with the target namespace (spec 7).
func (e *engine) named(message string) string {
	return "namespace '" + e.namespace + "': " + message
}
