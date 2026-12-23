package reconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// proofSubject is what a proof learned from the target.
type proofSubject struct {
	copy    *proofCopy
	dialect spi.Dialect
	actual  model.SchemaSnapshot
	desired desiredAndHints
	// schema is the target's schema as a script
	schema string
	built  *builtPlan
}

// borrowedDB hands out one connection that belongs to the caller.
type borrowedDB struct{ conn spi.Conn }

func (b borrowedDB) Conn(context.Context) (spi.Conn, error) { return b.conn, nil }

// ProveJSON is spec 3.1 proveJson().
func (e *engine) ProveJSON(ctx context.Context, serializedPlan string, options ProofOptions) (ProofReport, error) {
	plan, err := model.ParseReconcilePlanJSON(serializedPlan)
	if err != nil {
		return ProofReport{}, err
	}
	return e.Prove(ctx, &plan, options)
}

// Prove is spec 5.9: it runs a plan on a copy of the target, which is only read.
func (e *engine) Prove(ctx context.Context, plan *model.ReconcilePlan, options ProofOptions) (report ProofReport, err error) {
	if err := e.requireDesiredState("prove"); err != nil {
		return ProofReport{}, err
	}
	if !options.set {
		return ProofReport{}, NewConfigurationErrorf(
			"namespace '%s': the ProofOptions were never set: use ProofOfSeed or ProofOfSchema", e.namespace)
	}
	start := time.Now()
	for _, id := range options.hooksInSeed {
		if !slices.ContainsFunc(e.hooks, func(hook SchemaHook) bool { return hook.ID == id }) {
			return ProofReport{}, NewConfigurationErrorf(
				"namespace '%s': hooksInSeed names '%s', but no hook with this id is registered", e.namespace, id)
		}
	}
	if err := e.refuseForeignPlan(plan); err != nil {
		return ProofReport{}, err
	}
	subject, err := e.copyTarget(ctx, plan, options.hooksInSeed)
	if err != nil {
		return ProofReport{}, err
	}
	defer func() {
		// a cancelled proof must not leave its copy behind
		dropErr := subject.copy.drop(context.WithoutCancel(ctx))
		e.closeScratch(subject.copy.conn)
		if dropErr == nil {
			return
		}
		failure := NewSchemaReconcilerError(
			"namespace '%s': could not remove the copy from the scratch database: %s",
			e.namespace, dropErr).WithCause(dropErr)
		if err != nil {
			warnf("%s", failure)
			return
		}
		report, err = ProofReport{}, failure
	}()
	return e.proveOn(ctx, plan, subject, options.seed, start)
}

// copyTarget is the part of a proof that needs the target: it checks that the
// plan would be applied there now, reads the schema, and creates the empty
// copy. The namespace lock is released before anything runs on the copy.
func (e *engine) copyTarget(ctx context.Context, plan *model.ReconcilePlan, answered []string) (*proofSubject, error) {
	if e.scratchDataSource == nil {
		return nil, NewConfigurationErrorf("namespace '%s': prove() needs a scratchDataSource"+
			" that points to another database than the target", e.namespace)
	}
	session, err := openSession(ctx, e.sessionConfig(), false)
	if err != nil {
		return nil, err
	}
	defer session.close(ctx)
	d := session.dialect
	support, ok := d.(spi.ProofSupporter)
	if _, dumps := d.(spi.StatementDumper); !ok || !dumps {
		return nil, NewConfigurationErrorf("namespace '%s': dialect '%s' does not support prove()",
			e.namespace, d.ID())
	}
	if err := session.lock(ctx); err != nil {
		return nil, err
	}
	actual, err := session.readActual(ctx)
	if err != nil {
		return nil, err
	}
	if len(e.externalPartitions) == 0 {
		if err := e.verifyPlan(plan, d, actual); err != nil {
			return nil, err
		}
	}
	desired, err := e.desiredFor(ctx, plan, session)
	if err != nil {
		return nil, err
	}
	effectiveActual := e.effectiveActual(actual, desired.snapshot)
	if err := e.verifyPlan(plan, d, effectiveActual); err != nil {
		return nil, err
	}
	built, err := e.recompute(plan, d, effectiveActual, desired)
	if err != nil {
		return nil, err
	}
	eval, err := evaluatePolicy(d, e.policy, plan, effectiveActual, desired.snapshot, built.coveredByParent)
	if err != nil {
		return nil, err
	}
	if err := e.refuseUnprovenHooks(changesHooksMayServe(applyingChanges(plan, eval), actual,
		desired.snapshot, built.renames), answered); err != nil {
		return nil, err
	}
	schema, err := renderDump(d, e.namespace, actual)
	if err != nil {
		return nil, err
	}
	conn, err := e.connectScratch(ctx, session)
	if err != nil {
		return nil, err
	}
	c := &proofCopy{conn: conn, dialect: d, support: support, namespace: e.namespace,
		statementTimeout: e.statementTimeout, filter: e.objectFilter}
	if err := c.create(ctx, session.conn); err != nil {
		_ = c.drop(context.WithoutCancel(ctx)) // nothing was created
		e.closeScratch(conn)
		switch {
		case errors.Is(err, ErrSchemaReconciler) && namesNamespace(err.Error(), e.namespace):
			return nil, err
		case errors.Is(err, ErrConfiguration):
			return nil, NewConfigurationErrorf("namespace '%s': %s", e.namespace, err).WithCause(err)
		}
		return nil, NewSchemaReconcilerError(
			"namespace '%s': could not create the copy in the scratch database: %s",
			e.namespace, err).WithCause(err)
	}
	return &proofSubject{copy: c, dialect: d, actual: actual, desired: desired, schema: schema, built: built}, nil
}

func (e *engine) proveOn(ctx context.Context, plan *model.ReconcilePlan, subject *proofSubject,
	seed *string, start time.Time) (ProofReport, error) {
	c, d, actual, desired := subject.copy, subject.dialect, subject.actual, subject.desired
	unproven := func(cause error, message string) (ProofReport, error) {
		return ProofReport{}, NewProofError(e.named(message), nil).WithCause(cause)
	}
	if err := c.run(ctx, subject.schema); err != nil {
		return unproven(err, "the target's schema could not be loaded into the copy: "+err.Error())
	}
	found, err := c.read(ctx)
	if err != nil {
		return ProofReport{}, err
	}
	if differs := describeDifferences(actual, found); differs != "" {
		return unproven(nil, "the copy is not identical to the target: "+differs)
	}
	var before, after []seededTable
	if seed != nil {
		if err := c.run(ctx, *seed); err != nil {
			return unproven(err, "the seed script failed: "+err.Error())
		}
		if found, err = c.read(ctx); err != nil {
			return ProofReport{}, err
		}
		if differs := describeDifferences(actual, found); differs != "" {
			return unproven(nil, "the seed script changed the schema: "+differs)
		}
		if before, err = c.rows(ctx, actual); err != nil {
			return ProofReport{}, err
		}
		if !slices.ContainsFunc(before, func(table seededTable) bool { return len(table.rows.Rows) > 0 }) {
			return unproven(nil, "the seed script inserted no rows")
		}
	}
	twin := e.on(c.conn, d)
	twin.planMeta.set(plan, planMeta{desired: desired, coveredByParent: subject.built.coveredByParent})
	var unfinished []model.PlannedChange
	result, err := twin.Apply(ctx, plan)
	if err == nil {
		found, err = c.read(ctx)
	}
	if err == nil {
		unfinished, err = twin.stillToApply(d, found, desired)
	}
	if err != nil {
		at := ""
		var apply *ApplyError
		if errors.As(err, &apply) && apply.Failed != nil {
			at = " at " + apply.Failed.Action.String() + " " + apply.Failed.Target.String()
		}
		return unproven(err, "the plan failed on the copy"+at+": "+err.Error())
	}
	if seed != nil {
		if after, err = c.rows(ctx, found); err != nil {
			return ProofReport{}, err
		}
	}
	report := ProofReport{Result: result, Seeded: seed != nil}
	report.Tables, report.Losses = newRowComparison(d, e.policy, subject.built, result.Applied,
		actual, desired.snapshot).compare(before, after)
	for _, hook := range e.hooks {
		report.HooksNotRun = append(report.HooksNotRun, hook.ID)
	}
	report.Elapsed = time.Since(start)
	var refused []string
	for _, change := range unfinished {
		refused = append(refused, change.Target.String()+" still needs a change after the plan ran")
	}
	for _, loss := range report.Losses {
		if !loss.Approved {
			refused = append(refused, describeLoss(loss))
		}
	}
	if len(refused) > 0 {
		return ProofReport{}, NewProofError(e.named("the plan is not proven: "+strings.Join(refused, "; ")), &report)
	}
	if len(e.hooks) > 0 {
		warnf("namespace '%s': the proof did not run the hooks %s, so what they do is not proven",
			e.namespace, quotedIDs(report.HooksNotRun))
	}
	return report, nil
}

// stillToApply returns what the policy would still apply once the plan ran;
// what it only reports may be left.
func (e *engine) stillToApply(d spi.Dialect, after model.SchemaSnapshot,
	desired desiredAndHints) ([]model.PlannedChange, error) {
	actual := e.effectiveActual(after, desired.snapshot)
	built, err := e.buildPlan(d, actual, desired)
	if err != nil {
		return nil, err
	}
	eval, err := evaluatePolicy(d, e.policy, built.plan, actual, desired.snapshot, built.coveredByParent)
	if err != nil {
		return nil, err
	}
	return applyingChanges(built.plan, eval), nil
}

func applyingChanges(plan *model.ReconcilePlan, eval *evaluation) []model.PlannedChange {
	var out []model.PlannedChange
	for i, change := range plan.Changes {
		if eval.decisions[i] == DecisionApply {
			out = append(out, change)
		}
	}
	return out
}

// on returns this engine on the copy: same settings, but no hooks and no
// listener.
func (e *engine) on(conn spi.Conn, d spi.Dialect) *engine {
	twin := *e
	twin.resolver = newDialectResolver(d, nil)
	twin.planMeta = newPlanMetaMap()
	twin.dataSource = borrowedDB{conn}
	twin.scratchDataSource = nil
	twin.keepOpen = true
	twin.listener = ListenerFuncs{}
	twin.hooks = nil
	twin.hookStore = nil
	return &twin
}

// refuseUnprovenHooks: a plan may depend on what a hook does to the rows, and
// hooks do not run in a proof.
func (e *engine) refuseUnprovenHooks(changes []model.PlannedChange, answered []string) error {
	var hooks, targets []string
	for _, hook := range e.hooks {
		if hook.Phase != HookPostCommit && !slices.Contains(answered, hook.ID) {
			hooks = append(hooks, hook.ID)
		}
	}
	for _, change := range changes {
		targets = append(targets, change.Target.String())
	}
	if len(hooks) == 0 || len(targets) == 0 {
		return nil
	}
	return NewProofError(fmt.Sprintf("namespace '%s': hooks do not run in a proof, and the plan may depend on %s"+
		" because it changes %s: seed the rows as they are after the hook and name it in hooksInSeed",
		e.namespace, quotedIDs(hooks), strings.Join(targets, ", ")), nil)
}

// connectScratch returns a checked connection to the scratch database, for the
// copy of a proof.
func (e *engine) connectScratch(ctx context.Context, session *engineSession) (spi.Conn, error) {
	conn, err := e.scratchDataSource.Conn(ctx)
	if err != nil {
		return nil, NewSchemaReconcilerError("namespace '%s': could not obtain scratch connection",
			e.namespace).WithCause(err)
	}
	if err = e.checkSameEngine(ctx, session.conn, conn, session.dialect); err == nil {
		err = spi.CheckAccess(ctx, session.dialect, conn, "", true)
	}
	if err == nil {
		return conn, nil
	}
	e.closeScratch(conn)
	if errors.Is(err, ErrConfiguration) && !namesNamespace(err.Error(), e.namespace) {
		return nil, NewConfigurationErrorf("namespace '%s': %s", e.namespace, err).WithCause(err)
	}
	return nil, err
}

func (e *engine) closeScratch(conn spi.Conn) {
	if err := conn.Close(); err != nil {
		warnf("namespace '%s': could not close the scratch connection: %s", e.namespace, err)
	}
}

func quotedIDs(ids []string) string { return "'" + strings.Join(ids, "', '") + "'" }

// describeDifferences names the objects in which a snapshot is not the expected
// one; empty when it is.
func describeDifferences(expected, found model.SchemaSnapshot) string {
	if expected.Fingerprint == found.Fingerprint {
		return ""
	}
	ids := model.NewObjectSet()
	for id := range expected.Objects {
		ids.Add(id)
	}
	for id := range found.Objects {
		ids.Add(id)
	}
	var out []string
	for _, id := range ids.Sorted() {
		want, wanted := expected.Object(id)
		have, there := found.Object(id)
		switch {
		case !wanted:
			out = append(out, "unexpected "+id.String())
		case !there:
			out = append(out, "missing "+id.String())
		case want.Definition != have.Definition:
			out = append(out, "different "+id.String())
		}
	}
	return strings.Join(out, ", ")
}
