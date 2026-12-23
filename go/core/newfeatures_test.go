package reconciler

// newfeatures_test.go — Go port of test/NewFeatures.test.ts: unit coverage
// for the spec 5.5–5.6 and serialisation features on fakeDb — the prune
// policy, JSON plans, hazard metadata, concurrent indexes and rename hints.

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

const featNS = "featx"

func featFixture() (*fakeDb, *fakeDialect) {
	db := newFakeDb()
	return db, newFakeDialect(db)
}

func featReconciler(db *fakeDb, dialect *fakeDialect, script string,
	policy ...ReconcilePolicy) *Builder {
	b := NewBuilder().
		DataSource(db.dataSource()).
		Namespace(featNS).
		DesiredState(DesiredStateOfScript(script)).
		Dialect(dialect)
	if len(policy) > 0 {
		b.Policy(policy[0])
	}
	return b
}

func mustBuild(t *testing.T, b *Builder) *SchemaReconciler {
	t.Helper()
	r, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// ---- prune (5.5) ------------------------------------------------------

func TestFeatPruneOffLeavesUnexpectedObjectsAlone(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k")).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeUpToDate {
		t.Fatalf("outcome = %s, want UP_TO_DATE", report.Outcome)
	}
	if _, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindTable, Name: "extra"}]; !ok {
		t.Fatal("extra must remain")
	}
}

func TestFeatPruneDropsAnUnexpectedTableDestructively(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithPrune(true).WithDestructive(DecisionApply))).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	if _, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindTable, Name: "extra"}]; ok {
		t.Fatal("extra must be dropped")
	}
	var drop *model.PlannedChange
	for i, c := range report.Applied {
		if c.Action == model.ChangeDrop && c.Target.Name == "extra" {
			drop = &report.Applied[i]
		}
	}
	if drop == nil {
		t.Fatal("no drop applied for extra")
	}
	if drop.Safety != model.SafetyDestructive {
		t.Fatalf("safety = %s, want DESTRUCTIVE", drop.Safety)
	}
}

func TestFeatWarningNamesOnlyUnexpectedObjectsThatAreStillThere(t *testing.T) {
	original := warnf
	defer func() { warnf = original }()
	for _, c := range []struct {
		before, after string
		prune         bool
		destructive   Decision
		left          []string
	}{
		{"CREATE TABLE keep DEF k; CREATE TABLE gone DEF g; CREATE TABLE guarded DEF s",
			"CREATE TABLE keep DEF k", true, DecisionApply, []string{"TABLE guarded"}},
		{"CREATE TABLE keep DEF k; CREATE TABLE gone DEF g",
			"CREATE TABLE keep DEF k", true, DecisionReport, []string{"TABLE gone"}},
		{"CREATE TABLE keep DEF k; CREATE TABLE extra DEF e",
			"CREATE TABLE keep DEF k; CREATE TABLE added DEF a", false, DecisionReport, []string{"TABLE extra"}},
		{"CREATE TABLE keep DEF k; CREATE TABLE extra DEF e",
			"CREATE TABLE keep DEF k", false, DecisionReport, []string{"TABLE extra"}},
		{"CREATE TABLE old DEF v",
			"-- @reconciler rename TABLE old -> new\nCREATE TABLE new DEF v", false, DecisionReport, nil},
	} {
		var left []string
		warnf = func(format string, args ...any) {
			if strings.Contains(format, "unexpected object") {
				left = append(left, fmt.Sprint(args[1]))
			}
		}
		db, dialect := featFixture()
		db.executeDirect(featNS, c.before)
		if _, err := mustBuild(t, featReconciler(db, dialect, c.after,
			DefaultPolicy().WithPrune(c.prune).WithDestructive(c.destructive)).
			PruneFilter(func(id model.ObjectId) bool { return id.Name != "guarded" })).
			Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(left, c.left) {
			t.Errorf("%s: warned about %v, want %v", c.before, left, c.left)
		}
	}
}

func TestFeatUnexpectedObjectThatOnlyRestatesTheDefaultsIsNoDifference(t *testing.T) {
	db, dialect := featFixture()
	db.putObject(featNS, model.NewSchemaObject(model.ObjectId{Kind: model.KindPrivileges, Name: "t"},
		"defaults", nil, map[string]string{spi.ImplicitAttribute: "true"}))
	for script, want := range map[string][]model.DifferenceType{
		"": nil, "CREATE PRIVILEGES t DEF more": {model.DifferenceDrifted},
	} {
		plan, err := mustBuild(t, featReconciler(db, dialect, script)).Plan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var got []model.DifferenceType
		for _, d := range plan.Differences {
			got = append(got, d.Type)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%q: differences = %v, want %v", script, got, want)
		}
	}
}

func TestFeatPruneDropsAnUnexpectedViewAsRebuild(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k;"+
		" CREATE VIEW stray REQUIRES TABLE:keep DEF v")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithPrune(true))).Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	if _, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindView, Name: "stray"}]; ok {
		t.Fatal("stray must be dropped")
	}
	var drop *model.PlannedChange
	for i, c := range report.Applied {
		if c.Action == model.ChangeDrop && c.Target.Kind == model.KindView {
			drop = &report.Applied[i]
		}
	}
	if drop == nil {
		t.Fatal("no view drop applied")
	}
	if drop.Safety != model.SafetyRebuild {
		t.Fatalf("safety = %s, want REBUILD", drop.Safety)
	}
}

func TestFeatPruneSuppressesChildDropsCoveredByAnUnexpectedParent(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k;"+
		" CREATE TABLE stray DEF s; CREATE COLUMN stray.c DEF c")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithPrune(true).WithDestructive(DecisionApply))).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	var drops []model.PlannedChange
	for _, c := range report.Plan.Changes {
		if c.Action == model.ChangeDrop {
			drops = append(drops, c)
		}
	}
	if len(drops) != 1 {
		t.Fatalf("the table's drop covers its column, got %d drops", len(drops))
	}
	if drops[0].Target.Kind != model.KindTable {
		t.Fatalf("drop kind = %s, want TABLE", drops[0].Target.Kind)
	}
}

func TestFeatPruneColumnOnExpectedTableRendersDropColumn(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE COLUMN keep.c DEF c")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithPrune(true).WithDestructive(DecisionApply))).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	if _, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindColumn, Name: "c", Parent: "keep"}]; ok {
		t.Fatal("column must be dropped")
	}
	var drop *model.PlannedChange
	for i, c := range report.Applied {
		if c.Action == model.ChangeDrop {
			drop = &report.Applied[i]
		}
	}
	if drop == nil {
		t.Fatal("no drop applied")
	}
	if drop.Target.Kind != model.KindColumn {
		t.Fatalf("drop kind = %s, want COLUMN", drop.Target.Kind)
	}
	if drop.Safety != model.SafetyDestructive {
		t.Fatalf("safety = %s, want DESTRUCTIVE", drop.Safety)
	}
}

func TestFeatPruneDropsOrdinaryDependentsInReverseDependencyOrder(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k;"+
		" CREATE TABLE victim DEF v; CREATE VIEW dependent REQUIRES TABLE:victim DEF d")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithPrune(true).WithDestructive(DecisionApply))).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	viewAt, tableAt := -1, -1
	for i, c := range report.Plan.Changes {
		if c.Action == model.ChangeDrop && c.Target.Kind == model.KindView && c.Target.Name == "dependent" {
			viewAt = i
		}
		if c.Action == model.ChangeDrop && c.Target.Kind == model.KindTable && c.Target.Name == "victim" {
			tableAt = i
		}
	}
	if viewAt < 0 || tableAt < 0 {
		t.Fatalf("dependent and victim must both have standalone drops: %#v", report.Plan.Changes)
	}
	if viewAt > tableAt {
		t.Fatalf("dependent drop at %d must precede prerequisite drop at %d", viewAt, tableAt)
	}
}

func TestFeatPruneStillFailsOnExternalDependent(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE victim DEF v")
	db.putObject(featNS, fakeExternalDependent(
		model.ObjectId{Kind: model.KindOther, Name: "foreign.obj"},
		model.ObjectId{Kind: model.KindTable, Name: "victim"}))
	_, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithPrune(true).WithDestructive(DecisionApply))).
		Reconcile(context.Background())
	var pe *PlanningError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want PlanningError", err)
	}
}

func TestFeatPruneStillFailsOnUnprunableOtherDependent(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE victim DEF v;"+
		" CREATE OTHER sticky REQUIRES TABLE:victim DEF o")
	_, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithPrune(true).WithDestructive(DecisionApply))).
		Reconcile(context.Background())
	var pe *PlanningError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want PlanningError", err)
	}
}

// ---- machine-readable plans (JSON) -------------------------------------

func TestFeatPlanJsonRoundTripsAndApplyJsonApplies(t *testing.T) {
	db, dialect := featFixture()
	planned, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE t DEF v1")).
		Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	jsonPlan := planned.ToJSON()
	restored, err := model.ParseReconcilePlan(jsonPlan)
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.Differences) != len(planned.Differences) {
		t.Fatal("differences count mismatch")
	}
	if len(restored.Changes) != len(planned.Changes) {
		t.Fatal("changes count mismatch")
	}
	if string(restored.ToJSON()) != string(jsonPlan) {
		t.Fatal("serialisation is not stable")
	}

	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE t DEF v1")).
		ApplyJSON(context.Background(), string(jsonPlan))
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	if _, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindTable, Name: "t"}]; !ok {
		t.Fatal("t missing")
	}
}

func TestFeatFromJsonRejectsInvalidDocuments(t *testing.T) {
	for _, bad := range []string{
		"", "{}", "[]", "null", "42",
		`{"schemaVersion":2}`,
		`{"schemaVersion":1,"targetNamespace":"x"}`,
		`{"schemaVersion":1,"targetNamespace":"x","dialectId":"fake",` +
			`"actualFingerprint":"fp","desiredFingerprint":"fp2",` +
			`"differences":{},"changes":[]}`,
		`{"schemaVersion":1,"targetNamespace":"x","dialectId":"fake",` +
			`"actualFingerprint":"fp","desiredFingerprint":"fp2",` +
			`"differences":[],"changes":[{"order":"1"}]}`,
	} {
		if _, err := model.ParseReconcilePlanJSON(bad); !errors.Is(err, model.ErrInvalidArgument) {
			t.Fatalf("input %q: err = %v, want ErrInvalidArgument", bad, err)
		}
	}
}

func TestFeatApplyJsonRejectsAStalePlan(t *testing.T) {
	db, dialect := featFixture()
	planned, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE t DEF v1")).
		Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	db.executeDirect(featNS, "CREATE TABLE other DEF o")
	_, err = mustBuild(t, featReconciler(db, dialect, "CREATE TABLE t DEF v1")).
		ApplyJSON(context.Background(), string(planned.ToJSON()))
	if err == nil {
		t.Fatal("expected an error")
	}
}

// ---- hazard metadata ---------------------------------------------------

func TestFeatHazardDefaultsAreTrivial(t *testing.T) {
	c, err := model.NewPlannedChange(1, model.ObjectId{Kind: model.KindTable, Name: "t"},
		model.ChangeCreate, model.SafetyAdditive, nil, nil, "r", false, model.HazardNone)
	if err != nil {
		t.Fatal(err)
	}
	if c.NonTransactional {
		t.Fatal("nonTransactional must default false")
	}
	if !c.Hazard.IsTrivial() {
		t.Fatal("hazard must be trivial")
	}
	if model.HazardNone.LockLevel != model.LockNone {
		t.Fatal("HazardNone lock level must be NONE")
	}
}

func TestFeatPlanSqlHeadersCarryNonTrivialHazards(t *testing.T) {
	db, dialect := featFixture()
	planned, err := mustBuild(t, featReconciler(db, dialect,
		"CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1").
		ConcurrentIndexes(true)).Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sql := planned.ToSQL()
	if !strings.Contains(sql, "hazard: lock SHARE_UPDATE_EXCLUSIVE") {
		t.Fatalf("plan SQL missing hazard header:\n%s", sql)
	}
	if !strings.Contains(sql, "non-transactional") {
		t.Fatalf("plan SQL missing non-transactional marker:\n%s", sql)
	}
	// a hazard-aware change surfaces its lock in the header
	hazard, err := model.NewPlannedChange(1,
		model.ObjectId{Kind: model.KindTable, Name: "x"},
		model.ChangeAlter, model.SafetyRebuild, []string{"ALTER TABLE x"}, nil,
		"r", false, model.ChangeHazard{
			LockLevel:     model.LockAccessExclusive,
			RewritesTable: true,
			Notes:         []string{"heavy"},
		})
	if err != nil {
		t.Fatal(err)
	}
	if !hazard.Hazard.RewritesTable {
		t.Fatal("rewritesTable must be true")
	}
	if hazard.Hazard.LockLevel != model.LockAccessExclusive {
		t.Fatalf("lockLevel = %s, want ACCESS_EXCLUSIVE", hazard.Hazard.LockLevel)
	}
}

// ---- concurrent indexes (5.6) -------------------------------------------

func TestFeatConcurrentIndexesRunsTheIndexCreateNonTransactionally(t *testing.T) {
	db, dialect := featFixture()
	report, err := mustBuild(t, featReconciler(db, dialect,
		"CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1").
		ConcurrentIndexes(true)).Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	var index *model.PlannedChange
	for i, c := range report.Applied {
		if c.Target.Kind == model.KindIndex {
			index = &report.Applied[i]
		}
	}
	if index == nil {
		t.Fatal("no index applied")
	}
	if !index.NonTransactional {
		t.Fatal("index create must be non-transactional")
	}
	if index.Hazard.LockLevel != model.LockShareUpdateExclusive {
		t.Fatalf("lockLevel = %s, want SHARE_UPDATE_EXCLUSIVE", index.Hazard.LockLevel)
	}
	// a second run stays converged
	again, err := mustBuild(t, featReconciler(db, dialect,
		"CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1").
		ConcurrentIndexes(true)).Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again.Outcome != OutcomeUpToDate {
		t.Fatalf("outcome = %s, want UP_TO_DATE", again.Outcome)
	}
}

func TestFeatConcurrentIndexesOffKeepsIndexCreatesTransactional(t *testing.T) {
	db, dialect := featFixture()
	report, err := mustBuild(t, featReconciler(db, dialect,
		"CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1")).Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var index *model.PlannedChange
	for i, c := range report.Applied {
		if c.Target.Kind == model.KindIndex {
			index = &report.Applied[i]
		}
	}
	if index == nil {
		t.Fatal("no index applied")
	}
	if index.NonTransactional {
		t.Fatal("index create must be transactional")
	}
}

// ---- rename hints (5.5.1) -------------------------------------------------

func TestFeatBuilderRenameTurnsDropCreateIntoARename(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE old DEF v1")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE new DEF v1").
		Rename(model.ObjectId{Kind: model.KindTable, Name: "old"},
			model.ObjectId{Kind: model.KindTable, Name: "new"})).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	objects := db.objectsIn(featNS)
	if _, ok := objects[model.ObjectId{Kind: model.KindTable, Name: "new"}]; !ok {
		t.Fatal("new must exist")
	}
	if _, ok := objects[model.ObjectId{Kind: model.KindTable, Name: "old"}]; ok {
		t.Fatal("old must be gone")
	}
	var rename *model.PlannedChange
	for i, c := range report.Applied {
		if c.Target.Name == "new" {
			rename = &report.Applied[i]
		}
	}
	if rename == nil {
		t.Fatal("no rename change applied")
	}
	if rename.Action != model.ChangeAlter {
		t.Fatalf("action = %s, want ALTER", rename.Action)
	}
	if !strings.HasPrefix(rename.Statements[0], "RENAME TABLE old TO new") {
		t.Fatalf("rename statement = %q", rename.Statements[0])
	}
	// no drop+create pair survived
	for _, c := range report.Applied {
		if c.Action == model.ChangeDrop {
			t.Fatalf("unexpected drop in applied: %s", c.Target)
		}
	}
}

func TestFeatScriptRenameDirectiveIsPickedUp(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE old DEF v1")
	script := "-- @reconciler rename TABLE old -> new\n" +
		"CREATE TABLE new DEF v1"
	report, err := mustBuild(t, featReconciler(db, dialect, script)).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	objects := db.objectsIn(featNS)
	if _, ok := objects[model.ObjectId{Kind: model.KindTable, Name: "new"}]; !ok {
		t.Fatal("new must exist")
	}
	if _, ok := objects[model.ObjectId{Kind: model.KindTable, Name: "old"}]; ok {
		t.Fatal("old must be gone")
	}
}

func TestFeatRenameWithDriftAppliesTheFollowUpChange(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k;"+
		" CREATE VIEW old REQUIRES TABLE:keep DEF v1")
	report, err := mustBuild(t, featReconciler(db, dialect,
		"CREATE TABLE keep DEF k; CREATE VIEW new REQUIRES TABLE:keep DEF v2").
		Rename(model.ObjectId{Kind: model.KindView, Name: "old"},
			model.ObjectId{Kind: model.KindView, Name: "new"})).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	renamed, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindView, Name: "new"}]
	if !ok {
		t.Fatal("new view must exist")
	}
	if renamed.Definition.Canonical() != "v2" {
		t.Fatalf("definition = %q, want v2", renamed.Definition.Canonical())
	}
	// the rename ran before the recreate pair
	var rename *model.PlannedChange
	for i, c := range report.Applied {
		if c.Action == model.ChangeAlter && rename == nil {
			rename = &report.Applied[i]
		}
	}
	if rename == nil {
		t.Fatal("no rename applied")
	}
	if !strings.HasPrefix(rename.Statements[0], "RENAME VIEW old TO new") {
		t.Fatalf("rename statement = %q", rename.Statements[0])
	}
}

func TestFeatARenamedTableKeepsTheChangesInsideIt(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE old DEF t; CREATE COLUMN old.a DEF v1;"+
		" CREATE COLUMN old.b DEF b; CREATE INDEX old.i DEF v1")
	planned := func(script string) []string {
		plan, err := mustBuild(t, featReconciler(db, dialect,
			"-- @reconciler rename TABLE old -> new\n"+script)).Plan(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range plan.Changes {
			out = append(out, c.Action.String()+" "+c.Target.String())
		}
		return out
	}
	got := planned("CREATE TABLE new DEF t; CREATE COLUMN new.a DEF v2;" +
		" CREATE COLUMN new.b DEF b; CREATE COLUMN new.c DEF c; CREATE INDEX new.i DEF v2")
	if got[0] != "ALTER TABLE new" {
		t.Errorf("first change = %s, want the rename", got[0])
	}
	slices.Sort(got)
	if want := []string{"ALTER COLUMN new.a", "ALTER TABLE new", "CREATE COLUMN new.c",
		"CREATE INDEX new.i", "DROP INDEX new.i"}; !slices.Equal(got, want) {
		t.Errorf("changes = %v, want %v", got, want)
	}
	got = planned("CREATE TABLE new DEF t; CREATE COLUMN new.a DEF v1;" +
		" CREATE COLUMN new.b DEF b; CREATE INDEX new.i DEF v1")
	if !slices.Equal(got, []string{"ALTER TABLE new"}) {
		t.Errorf("a plain rename = %v", got)
	}
}

func TestFeatARenameBringsAlongTheNamesMadeFromIt(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE old DEF t; CREATE COLUMN old.v DEF c; CREATE COLUMN old.v_id DEF c;"+
		" CREATE INDEX old.old_v_idx DEF v1; CREATE INDEX old.old_v_id_idx DEF v1;"+
		" CREATE INDEX old.old_v_key DEF v1; CREATE INDEX old.mine DEF v1")
	plan, err := mustBuild(t, featReconciler(db, dialect, "-- @reconciler rename TABLE old -> new\n"+
		"-- @reconciler rename COLUMN old.v -> new.w\n"+
		"CREATE TABLE new DEF t; CREATE COLUMN new.w DEF c; CREATE COLUMN new.v_id DEF c;"+
		" CREATE INDEX new.new_w_idx DEF v1; CREATE INDEX new.new_v_id_idx DEF v1;"+
		" CREATE INDEX new.new_w_key DEF v2; CREATE INDEX new.mine DEF v1")).Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range plan.Changes {
		got = append(got, c.Action.String()+" "+c.Target.String())
	}
	slices.Sort(got)
	// new_w_key has another definition, so it is not the old one under a new name
	if want := []string{"ALTER COLUMN new.w", "ALTER INDEX new.new_v_id_idx", "ALTER INDEX new.new_w_idx",
		"ALTER TABLE new", "CREATE INDEX new.new_w_key"}; !slices.Equal(got, want) {
		t.Errorf("changes = %v, want %v", got, want)
	}
}

// indexSkipper renders nothing for an index.
type indexSkipper struct{ *fakeDialect }

func (d indexSkipper) Render(difference model.Difference, snapshot model.SchemaSnapshot,
	targetNamespace string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	if difference.ID.Kind == model.KindIndex {
		return nil, nil
	}
	return d.fakeDialect.Render(difference, snapshot, targetNamespace, options)
}

func TestFeatADialectMayRenderNothingForWhatARenameBringsAlong(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE t DEF t; CREATE COLUMN t.v DEF c; CREATE INDEX t.i DEF v1")
	renamed := mustBuild(t, featReconciler(db, dialect, "-- @reconciler rename COLUMN t.v -> w\n"+
		"CREATE TABLE t DEF t; CREATE COLUMN t.w DEF c; CREATE INDEX t.i DEF w1").Dialect(indexSkipper{dialect}))
	plan, err := renamed.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || plan.Changes[0].Target.String() != "COLUMN t.w" || len(plan.Differences) != 0 {
		t.Errorf("changes = %v, differences = %v", plan.Changes, plan.Differences)
	}
	// the fake database leaves the index as it was, which must not go unnoticed
	var verification *VerificationError
	if _, err := renamed.Reconcile(context.Background()); !errors.As(err, &verification) {
		t.Errorf("err = %v, want a verification error", err)
	}
	var planning *PlanningError
	if _, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE t DEF t; CREATE COLUMN t.v DEF c;"+
		" CREATE INDEX t.i DEF w1").Dialect(indexSkipper{dialect})).Plan(context.Background()); !errors.As(err, &planning) {
		t.Errorf("err = %v, want a planning error", err)
	}
}

func TestFeatARenamedTableWithAColumnTheScriptDoesNotListIsRefused(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE old DEF t; CREATE COLUMN old.a DEF a; CREATE COLUMN old.z DEF z")
	r := mustBuild(t, featReconciler(db, dialect, "-- @reconciler rename TABLE old -> new\n"+
		"CREATE TABLE new DEF t; CREATE COLUMN new.a DEF a"))
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var refused []string
	for _, c := range plan.Changes {
		if len(c.Statements) == 0 {
			refused = append(refused, c.Target.String()+": "+c.Reason)
		}
	}
	if !slices.Equal(refused, []string{"TABLE new: unexpected column z"}) {
		t.Errorf("refused = %v", refused)
	}
	var violation *PolicyViolationError
	if _, err := r.Reconcile(context.Background()); !errors.As(err, &violation) {
		t.Errorf("err = %v, want a policy violation", err)
	}
	if _, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindTable, Name: "old"}]; !ok {
		t.Error("the table was renamed")
	}
}

func TestFeatDirectivesTakeQuotedNamesWithSpaces(t *testing.T) {
	hints, err := parseRenameDirectives(`-- @reconciler rename INDEX "my table"."an ""old"" one" -> "the new one"`)
	if err != nil {
		t.Fatal(err)
	}
	want := model.RenameHint{From: model.ObjectId{Kind: model.KindIndex, Parent: "my table", Name: `an "old" one`},
		To: model.ObjectId{Kind: model.KindIndex, Parent: "my table", Name: "the new one"}}
	if len(hints) != 1 || hints[0] != want {
		t.Errorf("hints = %v", hints)
	}
	directives, err := parseScriptDirectives(`-- @reconciler retire VIEW "last year"`)
	if err != nil {
		t.Fatal(err)
	}
	if targets := directives.retires; len(targets) != 1 || targets[0].Name != "last year" {
		t.Errorf("targets = %v", targets)
	}
	if _, err := parseRenameDirectives(`-- @reconciler rename TABLE "a -> b`); err == nil {
		t.Error("an unterminated quote was accepted")
	}
}

func TestFeatAnAlreadyAppliedRenameHintIsAnIdempotentNoOp(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE new DEF v1")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE new DEF v1").
		Rename(model.ObjectId{Kind: model.KindTable, Name: "old"},
			model.ObjectId{Kind: model.KindTable, Name: "new"})).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeUpToDate {
		t.Fatalf("outcome = %s, want UP_TO_DATE", report.Outcome)
	}
}

func TestFeatRenameWithBothSidesPresentIsAPlanningError(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE old DEF v1; CREATE TABLE new DEF v2")
	_, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE new DEF v2").
		Rename(model.ObjectId{Kind: model.KindTable, Name: "old"},
			model.ObjectId{Kind: model.KindTable, Name: "new"})).
		Reconcile(context.Background())
	var pe *PlanningError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want PlanningError", err)
	}
}

func TestFeatPlanJsonStrictFields(t *testing.T) {
	valid := `{"schemaVersion":1,"targetNamespace":"x","dialectId":"fake","actualFingerprint":"fp","desiredFingerprint":"fp2","differences":[],"changes":[{"order":1,"target":{"kind":"TABLE","name":"t","parent":null},"action":"CREATE","safety":"ADDITIVE","statements":[],"expected":"x","reason":"r","nonTransactional":false,"hazard":{"lockLevel":"NONE","rewritesTable":false,"validatesRows":false,"notes":[]}}]}`
	bad := []string{
		strings.Replace(valid, `"expected":"x"`, `"expected":42`, 1),
		strings.Replace(valid, `"hazard":{"lockLevel":"NONE","rewritesTable":false,"validatesRows":false,"notes":[]}`, ``, 1),
		strings.Replace(valid, `"order":1`, `"order":2`, 1),
	}
	for _, text := range bad {
		if _, err := model.ParseReconcilePlanJSON(text); !errors.Is(err, model.ErrInvalidArgument) {
			t.Fatalf("err = %v, want ErrInvalidArgument for %s", err, text)
		}
	}
	nonStringDifference := `{"schemaVersion":1,"targetNamespace":"x","dialectId":"fake","actualFingerprint":"fp","desiredFingerprint":"fp2","differences":[{"id":{"kind":"TABLE","name":"t","parent":null},"type":"MISSING","expected":42,"actual":null}],"changes":[]}`
	if _, err := model.ParseReconcilePlanJSON(nonStringDifference); !errors.Is(err, model.ErrInvalidArgument) {
		t.Fatalf("err = %v, want ErrInvalidArgument", err)
	}
}

// ---- 0.11 targeted retirement, scoped prune and hooks -------------------

func TestFeatRetireDropsWithoutPruneAndRejectsContradictions(t *testing.T) {
	db, dialect := featFixture()
	old := model.ObjectId{Kind: model.KindTable, Name: "old"}
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE old DEF o")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithDestructive(DecisionApply)).Retire(old)).Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s", report.Outcome)
	}
	if _, ok := db.objectsIn(featNS)[old]; ok {
		t.Fatal("retired table must be dropped")
	}
	seen := false
	for _, ch := range report.Applied {
		if ch.Action == model.ChangeDrop && ch.Target == old && strings.Contains(ch.Reason, "retired") {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("retired drop missing: %#v", report.Applied)
	}
	contradictory := featReconciler(db, dialect, "CREATE TABLE old DEF o").Retire(old)
	r, err := contradictory.Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Plan(context.Background())
	var pe *PlanningError
	if !errors.As(err, &pe) {
		t.Fatalf("contradictory retire err = %v, want PlanningError", err)
	}
	bad := featReconciler(db, dialect, "CREATE TABLE keep DEF k").Retire(
		model.ObjectId{Kind: model.KindOther, Name: "x"})
	if _, err := bad.Build(); err == nil {
		t.Fatal("retire of OTHER must fail at Build")
	}
}

func TestFeatPruneFilterProtectsContainerTreeButKeepsItVisible(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE stray DEF s;"+
		" CREATE COLUMN stray.c DEF c")
	report, err := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE keep DEF k",
		DefaultPolicy().WithPrune(true).WithDestructive(DecisionApply)).
		PruneFilter(func(id model.ObjectId) bool { return id.Name != "stray" })).
		Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeUpToDate {
		t.Fatalf("outcome = %s", report.Outcome)
	}
	if _, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindTable, Name: "stray"}]; !ok {
		t.Fatal("protected table must remain")
	}
	if _, ok := db.objectsIn(featNS)[model.ObjectId{Kind: model.KindColumn, Name: "c", Parent: "stray"}]; !ok {
		t.Fatal("protected column must remain")
	}
	tableVisible, columnVisible := false, false
	for _, d := range report.Unexpected {
		if d.ID.Name == "stray" {
			tableVisible = true
		}
		if d.ID.Kind == model.KindColumn && d.ID.Parent == "stray" {
			columnVisible = true
		}
	}
	if !tableVisible || !columnVisible {
		t.Fatalf("protected objects must stay visible: %#v", report.Unexpected)
	}
	for _, ch := range report.Plan.Changes {
		if ch.Action == model.ChangeDrop {
			t.Fatalf("protected tree produced a drop: %#v", report.Plan.Changes)
		}
	}
}

func TestFeatHooksRunInDeterministicOrderButNeverDuringPlanning(t *testing.T) {
	db, dialect := featFixture()
	events := []string{}
	hook := func(id string, phase HookPhase, order int) SchemaHook {
		return SchemaHook{ID: id, Phase: phase, Order: order,
			Run: func(context.Context, HookContext) error {
				events = append(events, id)
				return nil
			}}
	}
	r := mustBuild(t, featReconciler(db, dialect, "CREATE TABLE t DEF v").
		Hook(hook("b", HookPreApply, 2)).
		Hook(hook("c", HookPostApply, 0)).
		Hook(hook("a", HookPreApply, 1)))
	report, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s", report.Outcome)
	}
	if strings.Join(events, ",") != "a,b,c" {
		t.Fatalf("hook order = %v", events)
	}
	count := len(events)
	if _, err := r.Plan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(events) != count {
		t.Fatal("plan() must not run hooks")
	}
	withoutStore := featReconciler(db, dialect, "CREATE TABLE x DEF v").Hook(
		SchemaHook{ID: "x", Phase: HookPreApply, RunOnce: true,
			Run: func(context.Context, HookContext) error { return nil }})
	if _, err := withoutStore.Build(); err == nil {
		t.Fatal("runOnce without HookStore must fail at Build")
	}
	duplicate := featReconciler(db, dialect, "CREATE TABLE x DEF v").
		Hook(hook("x", HookPreApply, 0)).
		Hook(hook("x", HookPostApply, 0))
	if _, err := duplicate.Build(); err == nil {
		t.Fatal("duplicate hook ids must fail at Build")
	}
}
