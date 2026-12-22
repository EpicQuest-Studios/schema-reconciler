package reconciler

// savedplan_test.go — a plan another reconciler issued is applied only when it
// is the plan this one computes (spec 5.7).

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
)

const (
	savedTwo     = "CREATE TABLE a DEF v1; CREATE TABLE b DEF v1"
	savedIndexed = "CREATE TABLE t DEF v1; CREATE INDEX t.i DEF v1"
	savedKeep    = "CREATE TABLE keep DEF k"
)

func savedTable(name string) model.ObjectId {
	return model.ObjectId{Kind: model.KindTable, Name: name}
}

func savedPlan(t *testing.T, b *Builder) *model.ReconcilePlan {
	t.Helper()
	plan, err := mustBuild(t, b).Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// savedEdit returns the JSON of a copy of the plan that edit has changed.
func savedEdit(plan *model.ReconcilePlan, edit func(p *model.ReconcilePlan)) string {
	edited := *plan
	edited.Changes = slices.Clone(plan.Changes)
	edit(&edited)
	return string(edited.ToJSON())
}

func applySaved(t *testing.T, b *Builder, planJSON string) error {
	t.Helper()
	report, err := mustBuild(t, b).ApplyJSON(context.Background(), planJSON)
	if err == nil && report.Outcome != OutcomeReconciled {
		t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	return err
}

func wantStale(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrStalePlan) {
		t.Fatalf("err = %v, want ErrStalePlan", err)
	}
}

func TestSavedPlanEditedIsRefusedAndNamesWhereItDiffers(t *testing.T) {
	db, dialect := featFixture()
	plan := savedPlan(t, featReconciler(db, dialect, savedTwo))
	for _, c := range []struct {
		where string
		edit  func(p *model.ReconcilePlan)
	}{
		{"change 2 (TABLE b)", func(p *model.ReconcilePlan) {
			p.Changes[1].Statements = append(slices.Clone(p.Changes[1].Statements), "CREATE TABLE c DEF v1")
		}},
		{"change 2 (TABLE b)", func(p *model.ReconcilePlan) { p.Changes = p.Changes[:1] }},
		{"change 1 (TABLE a)", func(p *model.ReconcilePlan) { p.Changes = nil }},
		{"change 3 (TABLE b)", func(p *model.ReconcilePlan) {
			extra := p.Changes[1]
			extra.Order = 3
			p.Changes = append(p.Changes, extra)
		}},
		{"change 1 (TABLE a)", func(p *model.ReconcilePlan) { p.Changes[0].Reason = "harmless" }},
		{"differences", func(p *model.ReconcilePlan) { p.Differences = nil }},
	} {
		err := applySaved(t, featReconciler(db, dialect, savedTwo), savedEdit(plan, c.edit))
		wantStale(t, err)
		if !strings.Contains(err.Error(), c.where) {
			t.Errorf("err = %v, want it to name %s", err, c.where)
		}
		if n := len(db.objectsIn(featNS)); n != 0 {
			t.Fatalf("%s: %d objects were created", c.where, n)
		}
	}
}

func TestSavedPlanRelabelledDestructiveChangeIsRefused(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e")
	pruning := DefaultPolicy().WithPrune(true)
	plan := savedPlan(t, featReconciler(db, dialect, savedKeep, pruning))
	wantStale(t, applySaved(t, featReconciler(db, dialect, savedKeep, pruning),
		savedEdit(plan, func(p *model.ReconcilePlan) {
			for i := range p.Changes {
				p.Changes[i].Safety = model.SafetyAdditive
			}
		})))
	if _, ok := db.objectsIn(featNS)[savedTable("extra")]; !ok {
		t.Fatal("extra was dropped")
	}
}

func TestSavedPlanMadeWithOtherPlanningSettingsIsRefused(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e")
	pruned := savedPlan(t, featReconciler(db, dialect, savedKeep, DefaultPolicy().WithPrune(true)))
	wantStale(t, applySaved(t, featReconciler(db, dialect, savedKeep,
		DefaultPolicy().WithDestructive(DecisionApply)), string(pruned.ToJSON())))
	if _, ok := db.objectsIn(featNS)[savedTable("extra")]; !ok {
		t.Fatal("extra was dropped")
	}

	db, dialect = featFixture()
	concurrent := savedPlan(t, featReconciler(db, dialect, savedIndexed).ConcurrentIndexes(true))
	wantStale(t, applySaved(t, featReconciler(db, dialect, savedIndexed), string(concurrent.ToJSON())))
	if err := applySaved(t, featReconciler(db, dialect, savedIndexed).ConcurrentIndexes(true),
		string(concurrent.ToJSON())); err != nil {
		t.Fatal(err)
	}
}

func TestSavedPlanApplyingSideMayApproveMore(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE keep DEF k; CREATE TABLE extra DEF e")
	pruning := DefaultPolicy().WithPrune(true)
	plan := savedPlan(t, featReconciler(db, dialect, savedKeep, pruning))
	if err := applySaved(t, featReconciler(db, dialect, savedKeep,
		pruning.WithDestructive(DecisionApply)), string(plan.ToJSON())); err != nil {
		t.Fatal(err)
	}
	if _, ok := db.objectsIn(featNS)[savedTable("extra")]; ok {
		t.Fatal("extra was not dropped")
	}
}

func TestSavedPlanRefusedReachesNeitherListenersNorHooks(t *testing.T) {
	db, dialect := featFixture()
	plan := savedPlan(t, featReconciler(db, dialect, savedTwo))
	var events []string
	applier := func() *Builder {
		return featReconciler(db, dialect, savedTwo).
			Listener(ListenerFuncs{PlannedFunc: func(*model.ReconcilePlan) error {
				events = append(events, "planned")
				return nil
			}}).
			Hook(SchemaHook{ID: "h", Phase: HookPreApply, Run: func(context.Context, HookContext) error {
				events = append(events, "hook")
				return nil
			}})
	}
	wantStale(t, applySaved(t, applier(), savedEdit(plan, func(p *model.ReconcilePlan) {
		p.Changes = p.Changes[:1]
	})))
	if len(events) != 0 {
		t.Fatalf("events = %v", events)
	}
	if err := applySaved(t, applier(), string(plan.ToJSON())); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(events, ","); got != "planned,hook" {
		t.Fatalf("events = %s", got)
	}
}

func TestSavedPlanObjectFromAnotherReconcilerIsCheckedToo(t *testing.T) {
	db, dialect := featFixture()
	ctx := context.Background()
	plan := savedPlan(t, featReconciler(db, dialect, savedIndexed).ConcurrentIndexes(true))
	_, err := mustBuild(t, featReconciler(db, dialect, savedIndexed)).Apply(ctx, plan)
	wantStale(t, err)
	if _, err := mustBuild(t, featReconciler(db, dialect, savedIndexed).
		ConcurrentIndexes(true)).Apply(ctx, plan); err != nil {
		t.Fatal(err)
	}
}

func TestSavedPlanWithRenamesAndRetirementsStillApplies(t *testing.T) {
	db, dialect := featFixture()
	db.executeDirect(featNS, "CREATE TABLE old DEF v1; CREATE TABLE gone DEF g")
	builder := func() *Builder {
		return featReconciler(db, dialect, "CREATE TABLE new DEF v2",
			DefaultPolicy().WithDestructive(DecisionApply)).
			Rename(savedTable("old"), savedTable("new")).Retire(savedTable("gone"))
	}
	if err := applySaved(t, builder(), string(savedPlan(t, builder()).ToJSON())); err != nil {
		t.Fatal(err)
	}
	objects := db.objectsIn(featNS)
	if _, ok := objects[savedTable("new")]; !ok || len(objects) != 1 {
		t.Fatalf("objects = %v", objects)
	}
}
