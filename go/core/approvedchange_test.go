package reconciler

// approvedchange_test.go — approval of one exact destructive change by its
// code (3.3, 5.7): the Go port of test/Approvals.test.ts.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
)

const (
	keepScript  = "CREATE TABLE keep DEF k"
	extraScript = keepScript + "; CREATE TABLE extra DEF e; CREATE COLUMN extra.c REQUIRES TABLE:extra DEF int"
	// pinnedCode is the drop of extra in extraScript: every implementation
	// must compute this code.
	pinnedCode = "4afd0114a58f08cb21054aad2121579e"
)

var pruning = DefaultPolicy().WithPrune(true)

func approvalRun(t *testing.T, actual, script string, policy ReconcilePolicy) (*fakeDb, *SchemaReconciler) {
	t.Helper()
	return approvalRunIn(t, "approvals", actual, script, policy)
}

func approvalRunIn(t *testing.T, namespace, actual, script string, policy ReconcilePolicy) (*fakeDb, *SchemaReconciler) {
	t.Helper()
	db := newFakeDb()
	db.executeDirect(namespace, actual)
	kinds := slices.DeleteFunc(model.AllObjectKinds(), func(k model.ObjectKind) bool { return k == model.KindAggregate })
	return db, mustBuild(t, NewBuilder().DataSource(db.dataSource()).Namespace(namespace).
		DesiredState(DesiredStateOfScript(script)).Dialect(newFakeDialect(db, kinds...)).Policy(policy))
}

func approvalPlan(t *testing.T, namespace, actual, script string) *model.ReconcilePlan {
	t.Helper()
	_, r := approvalRunIn(t, namespace, actual, script, pruning)
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func approvalCodeIn(t *testing.T, namespace, actual, script string) string {
	t.Helper()
	for _, c := range approvalPlan(t, namespace, actual, script).Changes {
		if c.Target.Kind != model.KindColumn {
			if !approvalCodePattern.MatchString(c.ApprovalCode) {
				t.Fatalf("code = %q", c.ApprovalCode)
			}
			return c.ApprovalCode
		}
	}
	t.Fatal("no change")
	return ""
}

func approvalCode(t *testing.T, actual, script string) string {
	t.Helper()
	return approvalCodeIn(t, "approvals", actual, script)
}

func approveCode(t *testing.T, p ReconcilePolicy, code string) ReconcilePolicy {
	t.Helper()
	out, err := p.WithApprovedChange(code)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func refusal(t *testing.T, actual, script string, policy ReconcilePolicy) string {
	t.Helper()
	_, r := approvalRun(t, actual, script, policy)
	_, err := r.Reconcile(context.Background())
	if !errors.Is(err, ErrPolicyViolation) {
		t.Fatalf("err = %v, want ErrPolicyViolation", err)
	}
	return err.Error()
}

func TestApprovalCodeIsTheSameInEveryImplementation(t *testing.T) {
	if got := approvalCode(t, extraScript, keepScript); got != pinnedCode {
		t.Fatalf("code = %s, want %s", got, pinnedCode)
	}
}

func TestApprovalCodeBindsWhatTheChangeDestroys(t *testing.T) {
	seen := map[string]int{pinnedCode: -1}
	for i, c := range [][2]string{
		{strings.Replace(extraScript, "DEF e", "DEF e2", 1), keepScript},
		{strings.Replace(extraScript, "DEF int", "DEF text", 1), keepScript},
		{extraScript + "; CREATE COLUMN extra.d REQUIRES TABLE:extra DEF int", keepScript},
		{keepScript + "; CREATE TABLE extra DEF e", keepScript},
		{extraScript, keepScript + "; CREATE TABLE extra DEF e2"},
		{extraScript, keepScript + "; CREATE TABLE extra DEF e3"},
		{"CREATE SEQUENCE s DEF a", "CREATE SEQUENCE s DEF b"},
		{"CREATE SEQUENCE s DEF a", "CREATE SEQUENCE s DEF c"},
	} {
		code := approvalCode(t, c[0], c[1])
		if j, ok := seen[code]; ok {
			t.Errorf("cases %d and %d share the code %s", i, j, code)
		}
		seen[code] = i
	}
}

func TestApprovalCodeIgnoresNamespaceAnnotationsAndUnrelatedChanges(t *testing.T) {
	if got := approvalCodeIn(t, "elsewhere", extraScript, keepScript); got != pinnedCode {
		t.Errorf("other namespace: %s", got)
	}
	if got := approvalCode(t, extraScript+"; CREATE COMMENT extra.c REQUIRES TABLE:extra DEF hello", keepScript); got != pinnedCode {
		t.Errorf("with a comment: %s", got)
	}
	codeOf := func(actual, script, name string) string {
		for _, c := range approvalPlan(t, "approvals", actual, script).Changes {
			if c.Target.Name == name {
				return c.ApprovalCode
			}
		}
		return "none"
	}
	if got := codeOf(extraScript, keepScript+"; CREATE TABLE more DEF m", "extra"); got != pinnedCode {
		t.Errorf("with an unrelated change: %s", got)
	}
	columns := "CREATE TABLE t; CREATE COLUMN t.a REQUIRES TABLE:t DEF int; CREATE COLUMN t.b REQUIRES TABLE:t DEF int"
	one := codeOf(columns, "CREATE TABLE t; CREATE COLUMN t.b REQUIRES TABLE:t DEF int", "a")
	if both := codeOf(columns, "CREATE TABLE t", "a"); one != both || !approvalCodePattern.MatchString(one) {
		t.Errorf("another column dropped too: %s, want %s", both, one)
	}
}

func TestOnlyExecutableDestructiveChangesHaveAnApprovalCode(t *testing.T) {
	plan := approvalPlan(t, "approvals",
		"CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF old; CREATE VIEW v DEF old",
		"CREATE TABLE t; CREATE COLUMN t.c REQUIRES TABLE:t DEF new; CREATE VIEW v DEF new; CREATE TABLE added DEF a")
	if len(plan.Changes) != 4 {
		t.Fatalf("changes = %v", plan.Changes)
	}
	for _, c := range plan.Changes {
		if c.ApprovalCode != "" {
			t.Errorf("%s %s has the code %s", c.Action, c.Target, c.ApprovalCode)
		}
	}
}

func TestAnApprovedChangeRunsAndLeavesOtherDropsRefused(t *testing.T) {
	two := extraScript + "; CREATE TABLE other DEF o"
	policy := approveCode(t, pruning, pinnedCode)
	message := refusal(t, two, keepScript, policy)
	if !regexp.MustCompile(`DROP TABLE other \(approval code [0-9a-f]{32}\)$`).MatchString(message) ||
		strings.Contains(message, "extra") {
		t.Fatalf("message = %s", message)
	}
	_, r := approvalRun(t, two, keepScript, policy.WithDestructive(DecisionReport))
	report, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a, rep := targetNames(report.Applied), targetNames(report.Reported); !slices.Equal(a, []string{"extra"}) ||
		!slices.Equal(rep, []string{"other"}) {
		t.Fatalf("applied %v, reported %v", a, rep)
	}
}

func TestOneApprovalCodeCoversBothHalvesOfARecreate(t *testing.T) {
	plan := approvalPlan(t, "approvals", "CREATE TABLE t DEF old", "CREATE TABLE t DEF new")
	if len(plan.Changes) != 2 || plan.Changes[0].ApprovalCode != plan.Changes[1].ApprovalCode {
		t.Fatalf("changes = %v", plan.Changes)
	}
	policy := approveCode(t, DefaultPolicy(), plan.Changes[0].ApprovalCode)
	_, r := approvalRun(t, "CREATE TABLE t DEF old", "CREATE TABLE t DEF new", policy)
	if report, err := r.Reconcile(context.Background()); err != nil || len(report.Applied) != 2 {
		t.Fatalf("err = %v", err)
	}
	refusal(t, "CREATE TABLE t DEF old", "CREATE TABLE t DEF newer", policy)
}

func TestAnApprovalCodeIsTheMostSpecificDecision(t *testing.T) {
	policy := approveCode(t, approve(t, approveObject(t, pruning,
		model.ObjectId{Kind: model.KindTable, Name: "extra"}, DecisionFail), "table", DecisionReport), pinnedCode)
	// later edits keep it, and it never turns pruning on
	edited := policy.WithRebuild(DecisionReport).WithDestructive(DecisionFail)
	if !slices.Equal(edited.ApprovedChanges(), []string{pinnedCode}) || len(pruning.ApprovedChanges()) != 0 {
		t.Fatalf("approved = %v, original = %v", edited.ApprovedChanges(), pruning.ApprovedChanges())
	}
	for _, c := range []struct {
		policy ReconcilePolicy
		want   int
	}{{policy, 1}, {edited.WithPrune(false), 0}} {
		_, r := approvalRun(t, extraScript, keepScript, c.policy)
		if report, err := r.Reconcile(context.Background()); err != nil || len(report.Applied) != c.want {
			t.Fatalf("applied = %v, err = %v", report, err)
		}
	}
}

func TestAMalformedApprovalCodeIsRejected(t *testing.T) {
	for _, bad := range []string{"", "abc", strings.ToUpper(pinnedCode), pinnedCode + "0", " " + pinnedCode,
		pinnedCode + "\n", strings.Repeat("g", 32)} {
		if _, err := pruning.WithApprovedChange(bad); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%q: err = %v, want ErrInvalidArgument", bad, err)
		}
	}
}

func TestTheRefusalNamesWhatWasRefused(t *testing.T) {
	message := refusal(t, extraScript+"; CREATE TABLE t DEF old; CREATE COLUMN keep.c REQUIRES TABLE:keep DEF old",
		keepScript+"; CREATE TABLE t DEF new; CREATE COLUMN keep.c REQUIRES TABLE:keep DEF new; CREATE VIEW v DEF fine", pruning)
	want := "namespace 'approvals': plan contains changes or unsupported differences mapped to FAIL: " +
		"DROP TABLE extra (approval code " + pinnedCode + "), RECREATE TABLE t (approval code " +
		approvalCode(t, "CREATE TABLE t DEF old", "CREATE TABLE t DEF new") +
		"), ALTER COLUMN keep.c (manual: drifted column requires manual change)"
	if message != want {
		t.Fatalf("message = %s\nwant      %s", message, want)
	}
	many := keepScript
	for i := 10; i < 23; i++ {
		many += fmt.Sprintf("; CREATE TABLE t%d DEF x", i)
	}
	for _, c := range [][3]string{
		{many, keepScript, `DROP TABLE t19 \([^)]*\) and 3 more$`},
		{keepScript, keepScript + "; CREATE AGGREGATE a DEF x", `: unsupported AGGREGATE a$`},
	} {
		if message := refusal(t, c[0], c[1], pruning); !regexp.MustCompile(c[2]).MatchString(message) {
			t.Errorf("message = %s, want %s", message, c[2])
		}
	}
}

func TestAPlanShowsItsApprovalCodesAndKeepsThemInJSON(t *testing.T) {
	plan := approvalPlan(t, "approvals", extraScript, keepScript+"; CREATE TABLE more DEF m")
	if sql := plan.ToSQL(); !strings.Contains(sql, "-- unexpected TABLE extra\n-- approval code: "+pinnedCode+"\n") ||
		strings.Count(sql, "approval code") != 1 {
		t.Fatalf("sql = %s", sql)
	}
	json := string(plan.ToJSON())
	quoted := `"approvalCode":"` + pinnedCode + `"`
	if !strings.Contains(json, quoted) || !strings.Contains(json, `"approvalCode":null`) {
		t.Fatalf("json = %s", json)
	}
	if parsed, err := model.ParseReconcilePlanJSON(json); err != nil || string(parsed.ToJSON()) != json {
		t.Fatalf("round trip: err = %v", err)
	}
	// a plan saved before the codes existed still parses
	old := regexp.MustCompile(`,"approvalCode":[^}]*`).ReplaceAllString(json, "")
	if parsed, err := model.ParseReconcilePlanJSON(old); err != nil || parsed.Changes[0].ApprovalCode != "" {
		t.Fatalf("old plan: %v, err = %v", parsed.Changes, err)
	}
	if _, err := model.ParseReconcilePlanJSON(strings.Replace(json, quoted, `"approvalCode":7`, 1)); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("err = %v, want ErrInvalidArgument", err)
	}
}

func TestASavedPlanWithAnEditedApprovalCodeIsRefused(t *testing.T) {
	harmless := approvalCode(t, keepScript+"; CREATE TABLE empty DEF e", keepScript)
	json := string(approvalPlan(t, "approvals", extraScript, keepScript).ToJSON())
	db, r := approvalRun(t, extraScript, keepScript, approveCode(t, pruning, harmless))
	if _, err := r.ApplyJSON(context.Background(), strings.Replace(json, pinnedCode, harmless, 1)); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("err = %v, want ErrStalePlan", err)
	}
	if _, ok := db.objectsIn("approvals")[model.ObjectId{Kind: model.KindTable, Name: "extra"}]; !ok {
		t.Fatal("extra must remain")
	}
}
