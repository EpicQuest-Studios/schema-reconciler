package reconciler

// proof_test.go — Prove runs a plan on a copy of the target and checks what
// became of the rows (spec 5.9).

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

const (
	proofNS      = "proven"
	proofOld     = "CREATE TABLE t DEF v1; CREATE COLUMN t.code DEF text; CREATE COLUMN t.id DEF int"
	proofWithout = "CREATE TABLE t DEF v1; CREATE COLUMN t.id DEF int"
	proofAdded   = proofOld + "; CREATE COLUMN t.n DEF int"
)

var proofSeed = ProofOfSeed("SEED")

// rowDialect holds the rows a test wants to be read before the plan and after it.
type rowDialect struct {
	*fakeDialect
	before, after map[string]spi.TableRows
	log           []string
	failCreate    error
	failApplied   error
	applied       bool
}

func (d *rowDialect) CreateProofNamespace(_ context.Context, _ spi.Conn, namespace string, target spi.Conn) error {
	d.applied = false
	d.log = append(d.log, fmt.Sprintf("create %s target open: %t", namespace, !fakeHandle(target).closed))
	return d.failCreate
}

func (d *rowDialect) DropProofNamespace(ctx context.Context, conn spi.Conn, namespace string) error {
	d.log = append(d.log, "drop "+namespace)
	return d.DropScratchNamespace(ctx, conn, namespace)
}

func (d *rowDialect) ReadRows(_ context.Context, _ spi.Conn, _ string, table model.ObjectId) (spi.TableRows, error) {
	d.log = append(d.log, "read "+table.Name)
	if d.applied {
		return d.after[table.Name], nil
	}
	return d.before[table.Name], nil
}

func (d *rowDialect) ExecuteScript(ctx context.Context, conn spi.Conn, script, namespace string) error {
	if rest, ok := strings.CutPrefix(script, "SEED"); ok {
		d.log = append(d.log, "seed")
		script = rest
	}
	return d.fakeDialect.ExecuteScript(ctx, conn, script, namespace)
}

func (d *rowDialect) ValidateApplied(context.Context, spi.Conn, []model.PlannedChange, string) error {
	d.applied = true
	return d.failApplied
}

// proofRows builds the rows of a table; "-" is NULL.
func proofRows(columns string, rows ...string) spi.TableRows {
	out := spi.TableRows{Columns: strings.Fields(columns)}
	for _, row := range rows {
		var values []*string
		for _, value := range strings.Fields(row) {
			if value == "-" {
				values = append(values, nil)
			} else {
				values = append(values, &value)
			}
		}
		out.Rows = append(out.Rows, values)
	}
	return out
}

func tableRows(rows spi.TableRows) map[string]spi.TableRows {
	return map[string]spi.TableRows{"t": rows}
}

var proofTwo = proofRows("id code", "1 a", "2 b")

type proofFixture struct {
	t           *testing.T
	real, proof *fakeDb
	dialect     *rowDialect
	script      string
	ran         []string
}

func newProofFixture(t *testing.T, script, old string) *proofFixture {
	f := &proofFixture{t: t, real: newFakeDb(), proof: newFakeDb(), script: script}
	f.real.executeDirect(proofNS, old)
	f.dialect = &rowDialect{fakeDialect: newFakeDialect(f.real)}
	return f
}

func (f *proofFixture) build(policy ReconcilePolicy, hooks ...SchemaHook) *SchemaReconciler {
	f.t.Helper()
	b := NewBuilder().DataSource(f.real.dataSource()).ScratchDataSource(f.proof.dataSource()).
		Namespace(proofNS).Dialect(f.dialect).DesiredState(DesiredStateOfScript(f.script)).Policy(policy)
	for _, hook := range hooks {
		hook.Run = func(context.Context, HookContext) error {
			f.ran = append(f.ran, hook.ID)
			return nil
		}
		b.Hook(hook)
	}
	return mustBuild(f.t, b)
}

func (f *proofFixture) plan(r *SchemaReconciler) *model.ReconcilePlan {
	f.t.Helper()
	plan, err := r.Plan(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return plan
}

func (f *proofFixture) proven(r *SchemaReconciler, plan *model.ReconcilePlan, options ProofOptions) ProofReport {
	f.t.Helper()
	report, err := r.Prove(context.Background(), plan, options)
	if err != nil {
		f.t.Fatal(err)
	}
	return report
}

// refused proves the plan, wants a ProofError naming every part, and returns it.
func (f *proofFixture) refused(r *SchemaReconciler, plan *model.ReconcilePlan,
	options ProofOptions, parts ...string) *ProofError {
	f.t.Helper()
	_, err := r.Prove(context.Background(), plan, options)
	var proof *ProofError
	if !errors.As(err, &proof) || !errors.Is(err, ErrProof) || !errors.Is(err, ErrSchemaReconciler) {
		f.t.Fatalf("err = %v, want a ProofError", err)
	}
	f.names(err, parts...)
	return proof
}

func (f *proofFixture) names(err error, parts ...string) {
	f.t.Helper()
	for _, part := range parts {
		if err == nil || !strings.Contains(err.Error(), part) {
			f.t.Fatalf("err = %v, want it to contain %q", err, part)
		}
	}
}

func (f *proofFixture) untouched() {
	f.t.Helper()
	if len(f.proof.objectsIn(proofNS)) != 0 {
		f.t.Error("the copy must be gone")
	}
	if f.proof.lockHeld(proofNS) || f.real.lockHeld(proofNS) {
		f.t.Error("no lock may be left")
	}
}

func proofApproveAll() ReconcilePolicy {
	return DefaultPolicy().WithPrune(true).WithDestructive(DecisionApply)
}

func proofTables(report ProofReport) string {
	var out []string
	for _, table := range report.Tables {
		after := "gone"
		if !table.Dropped {
			after = fmt.Sprint(table.RowsAfter)
		}
		out = append(out, fmt.Sprintf("%s %d %s", table.Table.Name, table.RowsBefore, after))
	}
	return strings.Join(out, ", ")
}

func TestProofOfGoodPlanChangesNothingOnTheTarget(t *testing.T) {
	f := newProofFixture(t, proofAdded, proofOld)
	r := f.build(DefaultPolicy())
	plan := f.plan(r)
	before := len(f.real.statements())
	f.dialect.before = tableRows(proofTwo)
	f.dialect.after = tableRows(proofRows("id code n", "1 a -", "2 b -"))
	report := f.proven(r, plan, proofSeed)
	if !report.Seeded || proofTables(report) != "t 2 2" || len(report.Losses) != 0 ||
		len(report.HooksNotRun) != 0 || len(report.Result.Applied) != 1 {
		t.Fatalf("report = %+v", report)
	}
	if len(f.real.statements()) != before {
		t.Error("no statement may run on the target")
	}
	if f.dialect.log[0] != "create "+proofNS+" target open: true" {
		t.Errorf("log = %v", f.dialect.log)
	}
	f.untouched()
	report, err := r.ProveJSON(context.Background(), string(plan.ToJSON()), proofSeed)
	if err != nil || !report.Seeded {
		t.Fatalf("report = %+v, err = %v", report, err)
	}
}

func TestProofWithoutSeedProvesOnlyTheSchema(t *testing.T) {
	f := newProofFixture(t, proofAdded, proofOld)
	r := f.build(DefaultPolicy())
	report := f.proven(r, f.plan(r), ProofOfSchema())
	if report.Seeded || len(report.Tables) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if slices.ContainsFunc(f.dialect.log, func(line string) bool { return strings.HasPrefix(line, "read") }) {
		t.Errorf("log = %v", f.dialect.log)
	}
}

func TestProofOptionsThatWereNeverSetAreRefused(t *testing.T) {
	f := newProofFixture(t, proofAdded, proofOld)
	r := f.build(DefaultPolicy())
	_, err := r.Prove(context.Background(), f.plan(r), ProofOptions{})
	if !errors.Is(err, ErrConfiguration) {
		t.Fatalf("err = %v, want ErrConfiguration", err)
	}
	f.names(err, "ProofOfSeed", "ProofOfSchema")
	if _, err := r.Prove(context.Background(), nil, proofSeed); !errors.Is(err, model.ErrInvalidArgument) {
		t.Fatalf("err = %v, want ErrInvalidArgument", err)
	}
}

func TestProofFailsOnLossesNoDestructiveChangeExplains(t *testing.T) {
	for name, c := range map[string]struct {
		after   spi.TableRows
		message string
	}{
		"a lost row":      {proofRows("id code", "2 b"), "TABLE t: 1 row lost"},
		"an extra row":    {proofRows("id code", "1 a", "2 b", "1 a"), "TABLE t: 1 row added"},
		"a changed value": {proofRows("id code", "1 a", "2 -"), "COLUMN t.code: 1 value changed"},
		"swapped values":  {proofRows("id code", "1 b", "2 a"), "TABLE t: 2 rows changed"},
		"every row lost":  {proofRows("id code"), "TABLE t: 2 rows lost"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newProofFixture(t, proofAdded, proofOld)
			f.dialect.before, f.dialect.after = tableRows(proofTwo), tableRows(c.after)
			r := f.build(proofApproveAll())
			e := f.refused(r, f.plan(r), proofSeed, c.message, "no approved change explains")
			if e.Report == nil || slices.ContainsFunc(e.Report.Losses,
				func(loss RowLoss) bool { return loss.Planned || loss.Approved }) {
				t.Errorf("report = %+v", e.Report)
			}
			f.untouched()
		})
	}
}

func TestProofOfPlannedLossNeedsApprovalByName(t *testing.T) {
	f := newProofFixture(t, proofWithout, proofOld)
	f.dialect.before = tableRows(proofRows("id code", "1 a", "2 b", "3 -"))
	f.dialect.after = tableRows(proofRows("id", "1", "2", "3"))
	all := proofApproveAll()
	plan := f.plan(f.build(all))
	code := plan.Changes[0].ApprovalCode
	kind, err := all.WithDestructiveCategory("column:drop", DecisionApply)
	if err != nil {
		t.Fatal(err)
	}
	for _, general := range []ReconcilePolicy{all, kind} {
		e := f.refused(f.build(general), plan, proofSeed, "COLUMN t.code: 2 values lost", code)
		column := model.ObjectId{Kind: model.KindColumn, Name: "code", Parent: "t"}
		if want := (RowLoss{Object: column, Effect: RowsLost, Count: 2, Planned: true, ApprovalCode: code}); e.Report.Losses[0] != want {
			t.Errorf("loss = %+v, want %+v", e.Report.Losses[0], want)
		}
	}
	byCode, err := all.WithApprovedChange(code)
	if err != nil {
		t.Fatal(err)
	}
	byObject, err := all.WithDestructiveObject(model.ObjectId{Kind: model.KindColumn, Name: "code", Parent: "t"}, DecisionApply)
	if err != nil {
		t.Fatal(err)
	}
	for _, named := range []ReconcilePolicy{byCode, byObject} {
		report := f.proven(f.build(named), plan, proofSeed)
		if len(report.Losses) != 1 || !report.Losses[0].Approved {
			t.Errorf("losses = %+v", report.Losses)
		}
	}
}

func TestProofOfDroppedTableNeedsApprovalOnlyIfItHeldRows(t *testing.T) {
	f := newProofFixture(t, proofOld, proofOld+"; CREATE TABLE gone DEF v1")
	f.dialect.before = map[string]spi.TableRows{"t": proofTwo, "gone": proofRows("x", "1")}
	f.dialect.after = tableRows(proofTwo)
	r := f.build(proofApproveAll())
	e := f.refused(r, f.plan(r), proofSeed, "TABLE gone: 1 row lost")
	if got := proofTables(*e.Report); got != "gone 1 gone, t 2 2" {
		t.Errorf("tables = %s", got)
	}
	f.dialect.before = tableRows(proofTwo)
	if report := f.proven(r, f.plan(r), proofSeed); len(report.Losses) != 0 {
		t.Errorf("losses = %+v", report.Losses)
	}
}

func TestProofFollowsRowsThroughRenames(t *testing.T) {
	f := newProofFixture(t, "-- @reconciler rename TABLE t -> n\nCREATE TABLE n DEF v1;"+
		" CREATE COLUMN n.code DEF text; CREATE COLUMN n.id DEF int", "CREATE TABLE t DEF v1")
	f.dialect.before = tableRows(proofTwo)
	f.dialect.after = map[string]spi.TableRows{"n": proofTwo}
	r := f.build(DefaultPolicy())
	report := f.proven(r, f.plan(r), proofSeed)
	if len(report.Losses) != 0 || proofTables(report) != "n 2 2" {
		t.Errorf("report = %+v", report)
	}
}

func TestProofFailsOnHookThePlanMayDependOn(t *testing.T) {
	for script, change := range map[string]string{
		proofOld + "; CREATE INDEX t.u DEF unique": "INDEX t.u",
		proofWithout: "COLUMN t.code",
	} {
		for _, phase := range []HookPhase{HookPreApply, HookPostApply} {
			f := newProofFixture(t, script, proofOld)
			r := f.build(proofApproveAll(), SchemaHook{ID: "fill", Phase: phase})
			plan := f.plan(r)
			f.refused(r, plan, ProofOfSchema(), "'fill'", change, "hooksInSeed")
			if len(f.dialect.log) != 0 {
				t.Errorf("refused after the copy was made: %v", f.dialect.log)
			}
			report := f.proven(r, plan, ProofOfSchema().WithHooksInSeed("fill"))
			if !slices.Equal(report.HooksNotRun, []string{"fill"}) || len(f.ran) != 0 {
				t.Errorf("not run = %v, ran = %v", report.HooksNotRun, f.ran)
			}
		}
	}
}

func TestProofListsOtherHooksAndRefusesUnknownOnes(t *testing.T) {
	f := newProofFixture(t, proofOld+"; CREATE VIEW v DEF q", proofOld)
	r := f.build(DefaultPolicy(), SchemaHook{ID: "fill", Phase: HookPreApply},
		SchemaHook{ID: "tell", Phase: HookPostCommit})
	plan := f.plan(r)
	if report := f.proven(r, plan, ProofOfSchema()); !slices.Equal(report.HooksNotRun, []string{"fill", "tell"}) {
		t.Errorf("not run = %v", report.HooksNotRun)
	}
	_, err := r.Prove(context.Background(), plan, ProofOfSchema().WithHooksInSeed("fil"))
	if !errors.Is(err, ErrConfiguration) {
		t.Fatalf("err = %v, want ErrConfiguration", err)
	}
	f.names(err, "'fil'")
	late := newProofFixture(t, proofOld+"; CREATE INDEX t.i DEF x", proofOld)
	r = late.build(DefaultPolicy(), SchemaHook{ID: "tell", Phase: HookPostCommit})
	if report := late.proven(r, late.plan(r), ProofOfSchema()); !slices.Equal(report.HooksNotRun, []string{"tell"}) {
		t.Errorf("not run = %v", report.HooksNotRun)
	}
}

func TestProofRefusesCopyThatIsNotIdentical(t *testing.T) {
	f := newProofFixture(t, proofAdded, proofOld)
	f.real.putObject(proofNS, fakeExternalDependent(
		model.ObjectId{Kind: model.KindView, Name: "other.v"}, savedTable("t")))
	r := f.build(DefaultPolicy())
	f.refused(r, f.plan(r), ProofOfSchema(), "missing VIEW other.v")
	f.untouched()
}

func TestProofRefusesBadSeed(t *testing.T) {
	f := newProofFixture(t, proofAdded, proofOld)
	r := f.build(DefaultPolicy())
	plan := f.plan(r)
	f.refused(r, plan, ProofOfSeed("SEED nonsense"), "seed script failed")
	f.untouched()
	f.dialect.before = tableRows(proofTwo)
	f.refused(r, plan, ProofOfSeed("SEED CREATE TABLE x DEF v"), "seed script changed the schema: ", "TABLE x")
	f.untouched()
	f.dialect.before = nil
	f.refused(r, plan, proofSeed, "inserted no rows")
	f.refused(r, plan, ProofOfSeed(""), "inserted no rows")
	f.untouched()
}

func TestProofFailsWhenThePlanFailsOnTheCopy(t *testing.T) {
	f := newProofFixture(t, proofAdded, proofOld)
	r := f.build(DefaultPolicy())
	plan := f.plan(r)
	f.dialect.failApplied = errors.New("duplicate key")
	f.refused(r, plan, ProofOfSchema(), "failed on the copy: ", "duplicate key")
	f.untouched()
}

func TestProofRefusesWhatTheRealRunRefuses(t *testing.T) {
	f := newProofFixture(t, proofWithout, proofOld)
	r := f.build(proofApproveAll())
	plan := f.plan(r)
	edited := savedEdit(plan, func(p *model.ReconcilePlan) { p.Changes[0].Reason = "harmless" })
	_, err := r.ProveJSON(context.Background(), edited, ProofOfSchema())
	wantStale(t, err)
	_, err = f.build(DefaultPolicy().WithPrune(true)).Prove(context.Background(), plan, ProofOfSchema())
	if !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("err = %v, want ErrPolicyViolation", err)
	}
	f.real.executeDirect(proofNS, "CREATE TABLE late DEF v1")
	_, err = r.Prove(context.Background(), plan, ProofOfSchema())
	wantStale(t, err)
	if len(f.dialect.log) != 0 {
		t.Errorf("log = %v", f.dialect.log)
	}
}

func TestProofLeavesWhatThePolicyOnlyReports(t *testing.T) {
	f := newProofFixture(t, proofWithout+"; CREATE VIEW v DEF q", proofOld)
	r := f.build(DefaultPolicy().WithPrune(true).WithDestructive(DecisionReport))
	report := f.proven(r, f.plan(r), ProofOfSchema())
	if len(report.Result.Reported) != 1 || report.Result.Reported[0].Target.String() != "COLUMN t.code" {
		t.Errorf("reported = %+v", report.Result.Reported)
	}
}

func TestProofNeedsScratchDatabaseSupportAndFreeNamespace(t *testing.T) {
	f := newProofFixture(t, proofOld, proofOld)
	r := f.build(DefaultPolicy())
	plan := f.plan(r)
	refused := func(r *SchemaReconciler, parts ...string) {
		t.Helper()
		_, err := r.Prove(context.Background(), plan, ProofOfSchema())
		if !errors.Is(err, ErrConfiguration) {
			t.Fatalf("err = %v, want ErrConfiguration", err)
		}
		f.names(err, append(parts, "namespace '"+proofNS+"'")...)
	}
	base := func(d spi.Dialect) *Builder {
		return NewBuilder().DataSource(f.real.dataSource()).Namespace(proofNS).Dialect(d).
			DesiredState(DesiredStateOfScript(proofOld))
	}
	refused(mustBuild(t, base(f.dialect)), "scratchDataSource")
	f.dialect.failCreate = NewConfigurationError("already has content")
	refused(r, "already has content")
	if len(f.dialect.log) != 1 {
		t.Errorf("never drops what it did not create: %v", f.dialect.log)
	}
	f.untouched()
	refused(mustBuild(t, base(f.dialect.fakeDialect).ScratchDataSource(newFakeDb().dataSource())),
		"does not support prove()")
}
