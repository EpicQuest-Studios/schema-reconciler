package reconciler

// approvals_test.go — destructive approvals (3.3) and the DDL lock timeout
// (5.1) on fakeDb: the Go port of the 0.12 block of test/NewFeatures.test.ts.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

func approve(t *testing.T, p ReconcilePolicy, category string, d Decision) ReconcilePolicy {
	t.Helper()
	out, err := p.WithDestructiveCategory(category, d)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func approveObject(t *testing.T, p ReconcilePolicy, id model.ObjectId, d Decision) ReconcilePolicy {
	t.Helper()
	out, err := p.WithDestructiveObject(id, d)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDestructiveApprovalsPickTheMostSpecificDecision(t *testing.T) {
	id := model.ObjectId{Kind: model.KindColumn, Name: "c", Parent: "t"}
	other := model.ObjectId{Kind: model.KindColumn, Name: "d", Parent: "t"}
	p := approve(t, DefaultPolicy(), "column", DecisionReport)
	p = approve(t, p, "column:alter", DecisionApply)
	p = approveObject(t, p, other, DecisionFail)
	for _, c := range []struct {
		policy ReconcilePolicy
		target model.ObjectId
		action DestructiveAction
		want   Decision
	}{
		{p, id, DestructiveAlter, DecisionApply},
		{p, id, DestructiveDrop, DecisionReport},
		{p, other, DestructiveAlter, DecisionFail},
		{p, model.ObjectId{Kind: model.KindTable, Name: "t"}, DestructiveDrop, DecisionFail},
		// later edits keep the approvals
		{p.WithPrune(true).WithRebuild(DecisionReport), id, DestructiveAlter, DecisionApply},
	} {
		if got := c.policy.DestructiveDecision(c.target, c.action); got != c.want {
			t.Errorf("%s %s = %s, want %s", c.target, c.action, got, c.want)
		}
	}
	// and the original policy is untouched by edits to a copy
	approve(t, p, "column:alter", DecisionFail)
	if got := p.DestructiveDecision(id, DestructiveAlter); got != DecisionApply {
		t.Errorf("a copy changed the original: %s", got)
	}
}

func TestDestructiveCategoryRejectsUnknownNames(t *testing.T) {
	for _, bad := range []string{"colum", "COLUMN", "column:remove", "column:", ":drop", "other", ""} {
		if _, err := DefaultPolicy().WithDestructiveCategory(bad, DecisionFail); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%q: err = %v, want ErrInvalidArgument", bad, err)
		}
	}
	approve(t, DefaultPolicy(), "materialized_view:recreate", DecisionApply)
	if _, err := DefaultPolicy().WithDestructiveObject(model.ObjectId{Kind: model.KindColumn, Name: "c"},
		DecisionApply); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("a column without a table: err = %v, want ErrInvalidArgument", err)
	}
}

func targetNames(changes []model.PlannedChange) []string {
	var out []string
	for _, c := range changes {
		out = append(out, c.Target.Name)
	}
	return out
}

func TestAnApprovedTableDropLeavesOtherDropsRefused(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE a DEF a; CREATE TABLE b DEF b; CREATE TABLE keep DEF k")
	policy := approveObject(t, DefaultPolicy().WithPrune(true),
		model.ObjectId{Kind: model.KindTable, Name: "a"}, DecisionApply)
	_, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k", policy)).
		Reconcile(context.Background())
	if !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("err = %v, want ErrPolicyViolation", err)
	}
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		policy.WithDestructive(DecisionReport))).Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a, r := targetNames(report.Applied), targetNames(report.Reported); !slices.Equal(a, []string{"a"}) ||
		!slices.Equal(r, []string{"b"}) {
		t.Fatalf("applied %v, reported %v", a, r)
	}
}

func TestADestructiveRecreateIsApprovedAsRecreateInBothHalves(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE t DEF old")
	for _, half := range []string{"table:drop", "table:create", "table:alter"} {
		_, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE t DEF new",
			approve(t, DefaultPolicy(), half, DecisionApply))).Reconcile(context.Background())
		if !errors.Is(err, ErrPolicyViolation) {
			t.Fatalf("%s: err = %v, want ErrPolicyViolation", half, err)
		}
	}
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE t DEF new",
		approve(t, DefaultPolicy(), "table:recreate", DecisionApply))).Reconcile(context.Background())
	if err != nil || len(report.Applied) != 2 {
		t.Fatalf("applied %v, err = %v", report.Applied, err)
	}
}

// an approval never turns a manual change into an executable one
func TestAnApprovedManualChangeStillFails(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF old")
	_, err := mustBuild(t, featReconciler(db, dialect,
		"CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF new",
		approveObject(t, DefaultPolicy(), model.ObjectId{Kind: model.KindColumn, Name: "c", Parent: "t"},
			DecisionApply))).Reconcile(context.Background())
	if !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("err = %v, want ErrPolicyViolation", err)
	}
}

// ---- DDL lock timeout (5.1) ---------------------------------------------

var errLockedOut = errors.New("canceling statement due to lock timeout")

// busyDialect's applied statements hit a lock timeout failures times.
type busyDialect struct {
	*fakeDialect
	failures int
	timeouts int
	validate func(change model.PlannedChange) error
	first    string
}

func (d *busyDialect) SetDDLLockTimeout(context.Context, spi.Conn, time.Duration) error {
	d.timeouts++
	return nil
}

func (d *busyDialect) IsLockTimeout(err error) bool { return errors.Is(err, errLockedOut) }

func (d *busyDialect) ValidateChange(_ context.Context, _ spi.Conn, change model.PlannedChange, _ string) error {
	if d.validate != nil {
		return d.validate(change)
	}
	if d.failures > 0 {
		d.failures--
		return errLockedOut
	}
	return nil
}

func (d *busyDialect) CommitsFirst(index int, applying []model.PlannedChange) bool {
	return applying[index].Target.Name == d.first
}

func busy(failures int) (*fakeDb, *busyDialect) {
	db, dialect := featFixture()
	return db, &busyDialect{fakeDialect: dialect, failures: failures}
}

func busyRun(t *testing.T, db *fakeDb, d *busyDialect, script string, retries int) *SchemaReconciler {
	t.Helper()
	return mustBuild(t, featReconciler(db, d.fakeDialect, script).Dialect(d).
		DDLLockTimeout(5*time.Millisecond).DDLLockRetries(retries))
}

func TestALockTimeoutRollsBackAndRunsAgain(t *testing.T) {
	db, d := busy(2)
	report, err := busyRun(t, db, d, "CREATE TABLE t DEF x", 2).Reconcile(context.Background())
	if err != nil || report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, err = %v", report.Outcome, err)
	}
	if d.timeouts != 3 || db.lockHeld(featNS) {
		t.Fatalf("timeouts = %d, lock held = %v", d.timeouts, db.lockHeld(featNS))
	}
}

func TestALockTimeoutFailsOnceRetriesAreUsedUp(t *testing.T) {
	db, d := busy(2)
	_, err := busyRun(t, db, d, "CREATE TABLE t DEF x", 1).Reconcile(context.Background())
	if !errors.Is(err, ErrApply) {
		t.Fatalf("err = %v, want ErrApply", err)
	}
	if d.timeouts != 2 || len(db.objectsIn(featNS)) != 0 {
		t.Fatalf("timeouts = %d, objects = %v", d.timeouts, db.objectsIn(featNS))
	}
}

func TestApplyRetriesALockTimeoutWithTheSamePlan(t *testing.T) {
	db, d := busy(1)
	r := busyRun(t, db, d, "CREATE TABLE t DEF x", 1)
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Apply(context.Background(), plan)
	if err != nil || report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, err = %v", report.Outcome, err)
	}
}

func TestOtherFailuresAreNotRetried(t *testing.T) {
	db, d := busy(0)
	calls := 0
	d.validate = func(model.PlannedChange) error { calls++; return errors.New("boom") }
	if _, err := busyRun(t, db, d, "CREATE TABLE t DEF x", 3).Reconcile(context.Background()); err == nil || calls != 1 {
		t.Fatalf("calls = %d, err = %v", calls, err)
	}
}

func TestNothingIsRetriedAfterAPartialCommit(t *testing.T) {
	db, d := busy(0)
	d.first = "a"
	var seen []string
	d.validate = func(c model.PlannedChange) error {
		seen = append(seen, c.Target.Name)
		if c.Target.Name == "b" {
			return errLockedOut
		}
		return nil
	}
	_, err := busyRun(t, db, d, "CREATE TABLE a DEF x; CREATE TABLE b DEF x", 3).Reconcile(context.Background())
	if !errors.Is(err, ErrApply) || !slices.Equal(seen, []string{"a", "b"}) {
		t.Fatalf("seen = %v, err = %v", seen, err)
	}
}

func TestACancelledContextEndsTheWaitBeforeARetry(t *testing.T) {
	db, d := busy(1)
	ctx, cancel := context.WithCancel(context.Background())
	d.validate = func(model.PlannedChange) error { cancel(); return errLockedOut }
	start := time.Now()
	_, err := busyRun(t, db, d, "CREATE TABLE t DEF x", 10).Reconcile(ctx)
	if !errors.Is(err, ErrApply) || time.Since(start) > 5*time.Second || d.timeouts != 1 {
		t.Fatalf("err = %v after %s and %d attempts", err, time.Since(start), d.timeouts)
	}
}

func TestDDLLockSettingsAreValidated(t *testing.T) {
	db, dialect := featFixture()
	base := func() *Builder { return featReconciler(db, dialect, "CREATE TABLE t DEF x") }
	for name, b := range map[string]*Builder{
		"zero timeout":            base().DDLLockTimeout(0),
		"negative retries":        base().DDLLockTimeout(time.Millisecond).DDLLockRetries(-1),
		"retries without timeout": base().DDLLockRetries(1),
	} {
		if _, err := b.Build(); !errors.Is(err, ErrConfiguration) {
			t.Errorf("%s: err = %v, want ErrConfiguration", name, err)
		}
	}
	// the plain fake cannot bound lock waits
	_, err := mustBuild(t, base().DDLLockTimeout(time.Millisecond)).Reconcile(context.Background())
	if !errors.Is(err, ErrConfiguration) {
		t.Errorf("err = %v, want ErrConfiguration", err)
	}
}

func TestMultiNamespaceForwardsDDLLockSettings(t *testing.T) {
	db, d := busy(1)
	multi, err := NewMultiNamespaceBuilder().DataSource(db.dataSource()).Dialect(d).
		DDLLockTimeout(5*time.Millisecond).DDLLockRetries(1).StagedConstraints(true).
		Namespace(featNS, WithDesiredState(DesiredStateOfScript("CREATE TABLE t DEF x"))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := multi.Reconcile(context.Background()); err != nil || d.timeouts != 2 {
		t.Fatalf("timeouts = %d, err = %v", d.timeouts, err)
	}
}
