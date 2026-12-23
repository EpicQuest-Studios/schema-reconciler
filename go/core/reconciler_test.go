package reconciler_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	reconciler "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

func TestErrorHierarchy(t *testing.T) {
	planning := reconciler.NewPlanningErrorf("cycle at %s", "TABLE t")

	// errors.Is with the subtype sentinel and the base sentinel.
	if !errors.Is(planning, reconciler.ErrPlanning) {
		t.Fatal("ErrPlanning must match *PlanningError")
	}
	if !errors.Is(planning, reconciler.ErrSchemaReconciler) {
		t.Fatal("ErrSchemaReconciler must match *PlanningError")
	}
	if errors.Is(planning, reconciler.ErrApply) {
		t.Fatal("ErrApply must not match *PlanningError")
	}

	// errors.As extracts the concrete subtype.
	var perr *reconciler.PlanningError
	if !errors.As(planning, &perr) {
		t.Fatal("As must extract *PlanningError")
	}
	var cerr *reconciler.ConfigurationError
	if errors.As(planning, &cerr) {
		t.Fatal("As must not extract *ConfigurationError from *PlanningError")
	}

	// Wrapped causes stay reachable.
	driver := errors.New("sqlstate 55P03")
	lock := reconciler.NewLockTimeoutError("lock wait exceeded").WithCause(driver)
	if !errors.Is(lock, driver) {
		t.Fatal("cause must be reachable via Unwrap")
	}

	// Timings: zero until attached.
	if lock.Timings() != (reconciler.RunTimings{}) {
		t.Fatal("unmeasured timings must be zero")
	}
	with := reconciler.RunTimings{LockWait: 5}
	lock.WithTimings(with)
	if lock.Timings() != with {
		t.Fatal("timings not attached")
	}
}

func TestErrorPayloads(t *testing.T) {
	plan := &model.ReconcilePlan{TargetNamespace: "app", DialectID: "pg"}
	pv := reconciler.NewPolicyViolationError("destructive change blocked", plan)
	if pv.Plan.TargetNamespace != "app" {
		t.Fatal("plan not carried")
	}

	change := model.PlannedChange{Order: 1}
	apply := reconciler.NewApplyError("stmt failed", []model.PlannedChange{change}, &change)
	if len(apply.Applied) != 1 || apply.Failed == nil {
		t.Fatal("apply payload missing")
	}

	stale := reconciler.NewStalePlanError("target drifted", nil)
	if stale.Plan != nil {
		t.Fatal("unbound stale plan must be nil")
	}

	ver := reconciler.NewVerificationError("did not converge",
		[]model.Difference{{ID: model.MustObjectId(model.KindTable, "t", "")}})
	if len(ver.Remaining) != 1 {
		t.Fatal("verification payload missing")
	}
}

// stubDialect is a minimal Dialect for builder/registry tests.
type stubDialect struct{ id string }

func (d stubDialect) ID() string                         { return d.id }
func (d stubDialect) Supports(spi.DatabaseMetadata) bool { return true }
func (d stubDialect) Capabilities() spi.DialectCapabilities {
	return spi.NewDialectCapabilities(true, true)
}
func (d stubDialect) AcquireLock(context.Context, spi.Conn, string, time.Duration) error {
	return nil
}
func (d stubDialect) ReleaseLock(context.Context, spi.Conn, string) error { return nil }
func (d stubDialect) CreateScratchNamespace(context.Context, spi.Conn, string) (string, error) {
	return "s", nil
}
func (d stubDialect) DropScratchNamespace(context.Context, spi.Conn, string) error { return nil }
func (d stubDialect) ExecuteScript(context.Context, spi.Conn, string, string) error {
	return nil
}
func (d stubDialect) ReadSnapshot(context.Context, spi.Conn, string) (model.SchemaSnapshot, error) {
	return model.NewSchemaSnapshot(map[model.ObjectId]model.SchemaObject{}), nil
}
func (d stubDialect) Render(model.Difference, model.SchemaSnapshot, string, spi.RenderOptions) ([]model.PlannedChange, error) {
	return nil, nil
}
func (d stubDialect) QuoteIdentifier(s string) (string, error) { return `"` + s + `"`, nil }

func TestBuilderValidation(t *testing.T) {
	if _, err := reconciler.NewBuilder().Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("missing dataSource: %v", err)
	}
	db := spi.NewDB(nil, nil)
	if _, err := reconciler.NewBuilder().DataSource(db).Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("missing namespace: %v", err)
	}
	if _, err := reconciler.NewBuilder().DataSource(db).Namespace("app").
		LockTimeout(0).Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("zero lockTimeout: %v", err)
	}
	if _, err := reconciler.NewBuilder().DataSource(db).Namespace("app").
		StatementTimeout(-time.Second).Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("negative statementTimeout: %v", err)
	}
	if _, err := reconciler.NewBuilder().DataSource(db).Namespace("app").
		StatementTimeout(0).Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("zero statementTimeout: %v", err)
	}
	// No explicit dialect and none registered.
	if _, err := reconciler.NewBuilder().DataSource(db).Namespace("app").
		Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("no dialect: %v", err)
	}
	// An explicit dialect builds.
	d := stubDialect{id: "stub"}
	if _, err := reconciler.NewBuilder().DataSource(db).Namespace("app").
		Dialect(d).DesiredState(reconciler.DesiredStateOfScript("select 1")).
		Build(); err != nil {
		t.Fatalf("explicit dialect build: %v", err)
	}
	// Registered dialect counts too.
	reconciler.RegisterDialect(d)
	t.Cleanup(func() { reconciler.UnregisterDialect(d) })
	if _, err := reconciler.NewBuilder().DataSource(db).Namespace("app").
		DesiredState(reconciler.DesiredStateOfScript("select 1")).Build(); err != nil {
		t.Fatalf("registered dialect build: %v", err)
	}
}

func TestBuilderRenameValidation(t *testing.T) {
	db := spi.NewDB(nil, nil)
	_, err := reconciler.NewBuilder().DataSource(db).Namespace("app").
		Dialect(stubDialect{id: "s"}).
		Rename(model.MustObjectId(model.KindTable, "a", ""),
			model.MustObjectId(model.KindView, "b", "")).
		Build()
	if !errors.Is(err, model.ErrInvalidArgument) {
		t.Fatalf("mismatched rename kinds must fail: %v", err)
	}
}

func TestReconcilePolicy(t *testing.T) {
	p := reconciler.DefaultPolicy()
	if p.DecisionFor(model.SafetyAdditive) != reconciler.DecisionApply ||
		p.DecisionFor(model.SafetyRebuild) != reconciler.DecisionApply ||
		p.DecisionFor(model.SafetyDestructive) != reconciler.DecisionFail {
		t.Fatal("default decisions wrong")
	}
	if p.Unsupported() != reconciler.DecisionFail || p.Prune() {
		t.Fatal("default unsupported/prune wrong")
	}

	r := reconciler.ReportOnlyPolicy()
	if r.DecisionFor(model.SafetyAdditive) != reconciler.DecisionReport {
		t.Fatal("reportOnly wrong")
	}

	// APPLY for unsupported is rejected.
	if _, err := reconciler.NewReconcilePolicy(reconciler.DecisionApply, reconciler.DecisionApply,
		reconciler.DecisionFail, reconciler.DecisionApply, nil, false); !errors.Is(err, model.ErrInvalidArgument) {
		t.Fatalf("unsupported=APPLY must fail: %v", err)
	}
	if _, err := p.WithUnsupported(reconciler.DecisionApply); !errors.Is(err, model.ErrInvalidArgument) {
		t.Fatalf("WithUnsupported APPLY must fail: %v", err)
	}
	if _, err := p.WithUnsupportedCategory("comment", reconciler.DecisionApply); !errors.Is(err, model.ErrInvalidArgument) {
		t.Fatalf("category APPLY must fail: %v", err)
	}

	// Category overrides: OTHER prefix, else lowercased kind.
	p2, err := p.WithUnsupportedCategory("comment", reconciler.DecisionReport)
	if err != nil {
		t.Fatalf("with category: %v", err)
	}
	other := model.MustObjectId(model.KindOther, "comment:plans", "")
	if got := p2.UnsupportedDecision(model.Difference{ID: other}); got != reconciler.DecisionReport {
		t.Fatalf("category override: %v", got)
	}
	table := model.MustObjectId(model.KindTable, "t", "")
	if got := p2.UnsupportedDecision(model.Difference{ID: table}); got != reconciler.DecisionFail {
		t.Fatalf("uncategorised must fall back to unsupported: %v", got)
	}
	if got := p2.UnsupportedDecision(model.Difference{
		ID: model.MustObjectId(model.KindOther, "weird", "")}); got != reconciler.DecisionFail {
		t.Fatalf("OTHER without prefix is 'relation', falls back: %v", got)
	}
}

func TestMultiNamespaceBuilderValidation(t *testing.T) {
	db := spi.NewDB(nil, nil)
	if _, err := reconciler.NewMultiNamespaceBuilder().Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("missing dataSource: %v", err)
	}
	if _, err := reconciler.NewMultiNamespaceBuilder().DataSource(db).
		Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("no namespaces: %v", err)
	}
	if _, err := reconciler.NewMultiNamespaceBuilder().DataSource(db).
		Dialect(stubDialect{id: "s"}).
		Namespace("a").Namespace("a").
		Build(); !errors.Is(err, reconciler.ErrConfiguration) {
		t.Fatalf("duplicate namespace: %v", err)
	}
	m, err := reconciler.NewMultiNamespaceBuilder().DataSource(db).
		Dialect(stubDialect{id: "s"}).
		Namespace("b").Namespace("a", reconciler.WithDesiredState(reconciler.DesiredStateOfScript("select 1"))).
		Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	got := m.Namespaces()
	if len(got) != 2 || got[0] != "b" || got[1] != "a" {
		t.Fatalf("registration order not preserved: %v", got)
	}
}

// failed is the policy a caller holds after ignoring the error of a With...
// call.
func failed(p reconciler.ReconcilePolicy, _ error) reconciler.ReconcilePolicy { return p }

// buildBoth builds with one namespace and through the multi-namespace builder,
// which must judge a setting the same way.
func buildBoth(policy *reconciler.ReconcilePolicy, state *reconciler.DesiredState,
	filter *reconciler.ObjectFilter) map[string]error {
	db, d := spi.NewDB(nil, nil), stubDialect{id: "s"}
	one := reconciler.NewBuilder().DataSource(db).Namespace("app").Dialect(d)
	many := reconciler.NewMultiNamespaceBuilder().DataSource(db).Dialect(d)
	var options []reconciler.NamespaceOption
	if policy != nil {
		one.Policy(*policy)
		many.Policy(*policy)
	}
	if filter != nil {
		one.Filter(*filter)
		many.Filter(*filter)
	}
	if state != nil {
		one.DesiredState(*state)
		options = append(options, reconciler.WithDesiredState(*state))
	}
	_, oneErr := one.Build()
	_, manyErr := many.Namespace("app", options...).Build()
	return map[string]error{"Builder": oneErr, "MultiNamespaceBuilder": manyErr}
}

func wantConfigurationErrors(t *testing.T, errs map[string]error, message string) {
	t.Helper()
	for builder, err := range errs {
		if !errors.Is(err, reconciler.ErrConfiguration) || !strings.Contains(err.Error(), message) {
			t.Errorf("%s: err = %v, want a ConfigurationError containing %q", builder, err, message)
		}
	}
}

func TestAPolicyWithAMissingDecisionIsRefused(t *testing.T) {
	var unset reconciler.Decision
	base := reconciler.DefaultPolicy()
	for name, c := range map[string]struct {
		policy  reconciler.ReconcilePolicy
		missing string
	}{
		"empty":                     {reconciler.ReconcilePolicy{}, "additive"},
		"empty with prune":          {reconciler.ReconcilePolicy{}.WithPrune(true), "additive"},
		"malformed approval code":   {failed(base.WithApprovedChange("3F9A")), "additive"},
		"misspelt category":         {failed(base.WithDestructiveCategory("colum:drop", reconciler.DecisionFail)), "additive"},
		"invalid object":            {failed(base.WithDestructiveObject(model.ObjectId{}, reconciler.DecisionFail)), "additive"},
		"unsupported set to apply":  {failed(base.WithUnsupported(reconciler.DecisionApply)), "additive"},
		"additive unset":            {base.WithAdditive(unset), "additive"},
		"rebuild unset":             {base.WithRebuild(unset), "rebuild"},
		"destructive unset":         {base.WithDestructive(unset), "destructive"},
		"destructive from a map":    {base.WithDestructive(map[string]reconciler.Decision{}["staging"]), "destructive"},
		"destructive unknown":       {base.WithDestructive(reconciler.Decision(7)), "destructive"},
		"only unsupported left out": {reconciler.ReconcilePolicy{}.WithAdditive(reconciler.DecisionApply).WithRebuild(reconciler.DecisionApply).WithDestructive(reconciler.DecisionFail), "unsupported"},
	} {
		t.Run(name, func(t *testing.T) {
			wantConfigurationErrors(t, buildBoth(&c.policy, nil, nil), "policy has no "+c.missing+" decision")
		})
	}

	var zero reconciler.Builder
	_, err := zero.DataSource(spi.NewDB(nil, nil)).Namespace("app").Dialect(stubDialect{id: "s"}).
		LockTimeout(time.Second).Build()
	wantConfigurationErrors(t, map[string]error{"zero Builder": err}, "policy has no additive decision")
}

func TestOnlyTheFinalPolicyCounts(t *testing.T) {
	db, d := spi.NewDB(nil, nil), stubDialect{id: "s"}
	if _, err := reconciler.NewBuilder().DataSource(db).Namespace("app").Dialect(d).
		Policy(reconciler.ReconcilePolicy{}).Policy(reconciler.DefaultPolicy()).Build(); err != nil {
		t.Fatalf("a later policy must replace an empty one: %v", err)
	}
	if _, err := reconciler.NewMultiNamespaceBuilder().DataSource(db).Dialect(d).
		Policy(reconciler.ReconcilePolicy{}).
		Namespace("app", reconciler.WithCustomize(func(b *reconciler.Builder) {
			b.Policy(reconciler.ReportOnlyPolicy())
		})).Build(); err != nil {
		t.Fatalf("a namespace's own policy must replace an empty shared one: %v", err)
	}
}

func TestPolicyOperationsRejectAMissingDecision(t *testing.T) {
	const apply, fail = reconciler.DecisionApply, reconciler.DecisionFail
	base := reconciler.DefaultPolicy()
	column := model.MustObjectId(model.KindColumn, "v", "t")
	for _, bad := range []reconciler.Decision{0, -1, 7} {
		for name, call := range map[string]func() (reconciler.ReconcilePolicy, error){
			"additive": func() (reconciler.ReconcilePolicy, error) {
				return reconciler.NewReconcilePolicy(bad, apply, fail, fail, nil, false)
			},
			"rebuild": func() (reconciler.ReconcilePolicy, error) {
				return reconciler.NewReconcilePolicy(apply, bad, fail, fail, nil, false)
			},
			"destructive": func() (reconciler.ReconcilePolicy, error) {
				return reconciler.NewReconcilePolicy(apply, apply, bad, fail, nil, false)
			},
			"unsupported": func() (reconciler.ReconcilePolicy, error) {
				return reconciler.NewReconcilePolicy(apply, apply, fail, bad, nil, false)
			},
			"unsupportedCategories": func() (reconciler.ReconcilePolicy, error) {
				return reconciler.NewReconcilePolicy(apply, apply, fail, fail,
					map[string]reconciler.Decision{"comment": bad}, false)
			},
			"WithDestructiveCategory": func() (reconciler.ReconcilePolicy, error) {
				return base.WithDestructiveCategory("column:drop", bad)
			},
			"WithDestructiveObject": func() (reconciler.ReconcilePolicy, error) {
				return base.WithDestructiveObject(column, bad)
			},
			"WithUnsupported": func() (reconciler.ReconcilePolicy, error) {
				return base.WithUnsupported(bad)
			},
			"WithUnsupportedCategory": func() (reconciler.ReconcilePolicy, error) {
				return base.WithUnsupportedCategory("comment", bad)
			},
		} {
			if _, err := call(); !errors.Is(err, model.ErrInvalidArgument) {
				t.Errorf("%s with %s: err = %v, want ErrInvalidArgument", name, bad, err)
			}
		}
	}
}

func TestDecisionText(t *testing.T) {
	for d, name := range map[reconciler.Decision]string{reconciler.DecisionApply: "APPLY",
		reconciler.DecisionReport: "REPORT", reconciler.DecisionFail: "FAIL"} {
		text, err := d.MarshalText()
		if err != nil || string(text) != name {
			t.Errorf("MarshalText = %q, %v, want %q", text, err, name)
		}
		var back reconciler.Decision
		if err := back.UnmarshalText(text); err != nil || back != d {
			t.Errorf("UnmarshalText(%q) = %s, %v", text, back, err)
		}
	}
	var unset reconciler.Decision
	if unset.String() != "UNSET" {
		t.Errorf("unset decision prints as %q", unset)
	}
	for _, bad := range []reconciler.Decision{unset, -1, 7} {
		if _, err := bad.MarshalText(); !errors.Is(err, model.ErrInvalidArgument) {
			t.Errorf("MarshalText of %s: err = %v, want ErrInvalidArgument", bad, err)
		}
	}
	for _, bad := range []string{"", "UNSET", "apply"} {
		if d, err := reconciler.ParseDecision(bad); !errors.Is(err, model.ErrInvalidArgument) {
			t.Errorf("ParseDecision(%q) = %s, %v, want ErrInvalidArgument", bad, d, err)
		}
	}
}

func TestAnUnreadDesiredStateIsRefused(t *testing.T) {
	unread, err := reconciler.DesiredStateOfPath(filepath.Join(t.TempDir(), "missing.sql"))
	if !errors.Is(err, reconciler.ErrDesiredState) {
		t.Fatalf("missing file: %v", err)
	}
	for _, state := range []reconciler.DesiredState{unread, {}} {
		wantConfigurationErrors(t, buildBoth(nil, &state, nil), "desiredState was never read")
	}
	fromReader, err := reconciler.DesiredStateOfReader(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	empty := reconciler.DesiredStateOfScript("")
	for name, state := range map[string]*reconciler.DesiredState{
		"empty script": &empty, "empty reader": &fromReader, "left out": nil} {
		for builder, err := range buildBoth(nil, state, nil) {
			if err != nil {
				t.Errorf("%s, %s: %v", builder, name, err)
			}
		}
	}
}

func TestANilFilterIsRefused(t *testing.T) {
	var none reconciler.ObjectFilter
	wantConfigurationErrors(t, buildBoth(nil, nil, &none), "filter must not be nil")
}
