package tck

// suite3.go — C-71…C-77: Prove (spec 5.9).

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// assumeProof skips the test for a dialect without Prove; its hooks are not
// optional.
func (s *suite) assumeProof() spi.ProofSupporter {
	s.t.Helper()
	d, ok := s.dialect().(spi.ProofSupporter)
	if !ok {
		s.t.Skip("the dialect does not support prove()")
	}
	if s.h.ProofDataSource == nil || s.h.CloneFixtures == nil {
		s.t.Fatal("a dialect that supports prove() needs ProofDataSource and CloneFixtures")
	}
	return d
}

func (s *suite) prover(script string, policy core.ReconcilePolicy,
	with ...func(*core.Builder) *core.Builder) *core.SchemaReconciler {
	s.t.Helper()
	if !s.dialect().Capabilities().SessionDefaultNamespace {
		script += "\n-- " + model.NamespaceToken + "\n"
	}
	b := s.reconcilerBuilder().ScratchDataSource(s.h.ProofDataSource()).Policy(policy).
		DesiredState(core.DesiredStateOfScript(script))
	for _, change := range with {
		b = change(b)
	}
	r, err := b.Build()
	if err != nil {
		s.t.Fatal(err)
	}
	return r
}

func (s *suite) plan(r *core.SchemaReconciler) *model.ReconcilePlan {
	s.t.Helper()
	plan, err := r.Plan(s.ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	return plan
}

func (s *suite) proves(r *core.SchemaReconciler, plan *model.ReconcilePlan, options core.ProofOptions) core.ProofReport {
	s.t.Helper()
	report, err := r.Prove(s.ctx, plan, options)
	if err != nil {
		s.t.Fatal(err)
	}
	return report
}

// refuses asserts that the proof fails with an error of the kind whose message
// matches.
func (s *suite) refuses(sentinel error, message string, r *core.SchemaReconciler, plan *model.ReconcilePlan,
	options core.ProofOptions) error {
	s.t.Helper()
	err := s.rejects(sentinel, func() error {
		_, err := r.Prove(s.ctx, plan, options)
		return err
	})
	if !regexp.MustCompile(message).MatchString(err.Error()) {
		s.t.Fatalf("err = %v, want one matching %s", err, message)
	}
	return err
}

func pruneAnything() core.ReconcilePolicy {
	return core.DefaultPolicy().WithPrune(true).WithDestructive(core.DecisionApply)
}

func c71(s *suite) {
	s.assumeProof()
	missing := map[model.ObjectKind]bool{}
	for kind := range s.dialect().Capabilities().SupportedKinds {
		missing[kind] = true
	}
	for _, fixture := range s.h.CloneFixtures() {
		if err := fixture.Load(s.ctx, s.namespace); err != nil {
			s.t.Fatalf("%s: %v", fixture.Name, err)
		}
		for id := range s.snapshot().Objects {
			delete(missing, id.Kind)
		}
		r := s.prover("", core.ReportOnlyPolicy())
		if _, err := r.Prove(s.ctx, s.plan(r), core.ProofOfSchema()); err != nil {
			s.t.Errorf("%s: %v", fixture.Name, err)
		}
		if err := s.h.DropNamespace(s.ctx, s.namespace); err != nil {
			s.t.Fatal(err)
		}
		namespace, err := s.h.CreateNamespace(s.ctx)
		if err != nil {
			s.t.Fatal(err)
		}
		s.namespace = namespace
	}
	if s.h.KindsWithoutCloneFixture != nil {
		for kind := range s.h.KindsWithoutCloneFixture() {
			if !missing[kind] {
				s.t.Errorf("%s does not need an exception", kind)
			}
			delete(missing, kind)
		}
	}
	for kind := range missing {
		s.t.Errorf("no fixture holds the supported kind %s", kind)
	}
}

func c72(s *suite) {
	s.assumeProof()
	t := s.t
	s.reconcile("CREATE TABLE a72 (id bigint NOT NULL, name text)")
	before := s.snapshot().Fingerprint
	proven := s.prover("CREATE TABLE a72 (id bigint NOT NULL, name text, extra bigint);\n"+
		"CREATE VIEW v72 AS SELECT id FROM a72", core.DefaultPolicy())
	plan := s.plan(proven)
	// the second proof finds the namespace free again
	for _, c := range []struct {
		seed string
		rows int
	}{
		{"INSERT INTO a72 VALUES (1, 'x'), (2, NULL)", 2},
		{"INSERT INTO ${namespace}.a72 VALUES (1, 'x')", 1},
	} {
		report := s.proves(proven, plan, core.ProofOfSeed(c.seed))
		if !report.Seeded || len(report.Losses) != 0 || len(report.Tables) != 1 ||
			report.Tables[0].Table.Name != "a72" || report.Tables[0].RowsBefore != c.rows ||
			report.Tables[0].RowsAfter != c.rows {
			t.Errorf("%s: report = %+v", c.seed, report)
		}
		if got := s.snapshot().Fingerprint; got != before {
			t.Error("the target must not change")
		}
		if got := s.count("a72"); got != 0 {
			t.Errorf("%d rows: the seed belongs to the copy only", got)
		}
	}
	report, err := proven.ProveJSON(s.ctx, string(plan.ToJSON()), core.ProofOfSchema())
	if err != nil || report.Seeded {
		t.Errorf("seeded = %v, err = %v", report.Seeded, err)
	}
	applied, err := proven.Apply(s.ctx, plan)
	if err != nil || applied.Outcome != core.OutcomeReconciled {
		t.Errorf("outcome = %v, err = %v", applied.Outcome, err)
	}
}

func c73(s *suite) {
	s.assumeProof()
	if !s.assumeKind(model.KindColumn) {
		return
	}
	t := s.t
	s.reconcile("CREATE TABLE a73 (id bigint, name text)")
	const script = "CREATE TABLE a73 (id bigint, title text)"
	seed := core.ProofOfSeed("INSERT INTO a73 VALUES (1, 'x'), (2, 'y'), (3, NULL)")
	r := s.prover(script, pruneAnything())
	err := s.refuses(core.ErrProof, "", r, s.plan(r), seed)
	var failed *core.ProofError
	if !errors.As(err, &failed) || failed.Report == nil || len(failed.Report.Losses) != 1 {
		t.Fatalf("err = %#v", err)
	}
	loss := failed.Report.Losses[0]
	if loss.Object != columnID("a73", "name") || loss.Count != 2 || !loss.Planned || loss.Approved {
		t.Errorf("loss = %+v", loss)
	}
	if loss.ApprovalCode == "" || !strings.Contains(err.Error(), loss.ApprovalCode) {
		t.Errorf("err = %v, want one with the code %q", err, loss.ApprovalCode)
	}
	approved, err := pruneAnything().WithApprovedChange(loss.ApprovalCode)
	if err != nil {
		t.Fatal(err)
	}
	r = s.prover(script, approved)
	if report := s.proves(r, s.plan(r), seed); len(report.Losses) != 1 || !report.Losses[0].Approved {
		t.Errorf("losses = %+v", report.Losses)
	}
	r = s.prover("-- @reconciler rename COLUMN a73.name -> title\n"+script, pruneAnything())
	if report := s.proves(r, s.plan(r), seed); len(report.Losses) != 0 {
		t.Errorf("losses = %+v", report.Losses)
	}
}

func c74(s *suite) {
	s.assumeProof()
	if !s.assumeKind(model.KindIndex) {
		return
	}
	s.reconcile("CREATE TABLE a74 (id bigint)")
	r := s.prover("CREATE TABLE a74 (id bigint); CREATE UNIQUE INDEX u74 ON a74 (id)", core.DefaultPolicy())
	plan := s.plan(r)
	s.refuses(core.ErrProof, `failed on the copy at CREATE INDEX a74\.u74: `, r, plan,
		core.ProofOfSeed("INSERT INTO a74 VALUES (1), (1)"))
	s.proves(r, plan, core.ProofOfSeed("INSERT INTO a74 VALUES (1), (2)"))
	if s.present(indexID("a74", "u74")) {
		s.t.Error("the target must not change")
	}
}

func c75(s *suite) {
	s.assumeProof()
	s.reconcile("CREATE TABLE a75 (id bigint)")
	r := s.prover("CREATE TABLE a75 (id bigint); CREATE TABLE b75 (id bigint)", core.DefaultPolicy())
	plan := s.plan(r)
	edited := &model.ReconcilePlan{}
	*edited = *plan
	edited.Changes = nil
	s.refuses(core.ErrStalePlan, "", r, edited, core.ProofOfSchema())
	for _, c := range [][2]string{
		{"CREATE TABLE c75 (id bigint)", `seed script changed the schema: .*TABLE c75`},
		{"INSERT INTO nowhere VALUES (1)", `seed script failed`},
		{"DELETE FROM a75", `inserted no rows`},
	} {
		s.refuses(core.ErrProof, c[1], r, plan, core.ProofOfSeed(c[0]))
	}
	s.proves(r, plan, core.ProofOfSchema())
	s.execute("CREATE TABLE " + s.qualified("late75") + " (id bigint)")
	s.refuses(core.ErrStalePlan, "", r, plan, core.ProofOfSchema())
}

func c76(s *suite) {
	s.assumeProof()
	if !s.assumeKind(model.KindIndex) {
		return
	}
	t := s.t
	s.reconcile("CREATE TABLE a76 (id bigint)")
	ran := 0
	hooked := func(script string) *core.SchemaReconciler {
		return s.prover(script, core.DefaultPolicy(), func(b *core.Builder) *core.Builder {
			return b.Hook(core.SchemaHook{ID: "fill", Phase: core.HookPreApply,
				Run: func(context.Context, core.HookContext) error { ran++; return nil }})
		})
	}
	notRun := func(report core.ProofReport) {
		t.Helper()
		if !slices.Equal(report.HooksNotRun, []string{"fill"}) {
			t.Errorf("hooks not run = %v", report.HooksNotRun)
		}
	}
	unique := hooked("CREATE TABLE a76 (id bigint); CREATE UNIQUE INDEX u76 ON a76 (id)")
	plan := s.plan(unique)
	s.refuses(core.ErrProof, `(?s)'fill'.*INDEX a76\.u76|INDEX a76\.u76.*'fill'`, unique, plan, core.ProofOfSchema())
	notRun(s.proves(unique, plan, core.ProofOfSchema().WithHooksInSeed("fill")))
	s.refuses(core.ErrConfiguration, "", unique, plan, core.ProofOfSchema().WithHooksInSeed("fil"))
	harmless := hooked("CREATE TABLE a76 (id bigint); CREATE VIEW v76 AS SELECT id FROM a76")
	notRun(s.proves(harmless, s.plan(harmless), core.ProofOfSchema()))
	if ran != 0 {
		t.Error("no hook may run in a proof")
	}
}

func c77(s *suite) {
	d := s.assumeProof()
	t := s.t
	const script = "CREATE TABLE a77 (id bigint)"
	s.reconcile(script)
	before := s.snapshot().Fingerprint
	free := s.prover(script, core.DefaultPolicy())
	plan := s.plan(free)
	same := s.prover(script, core.DefaultPolicy(), func(b *core.Builder) *core.Builder {
		return b.ScratchDataSource(s.dataSource())
	})
	s.refuses(core.ErrConfiguration, "same database", same, plan, core.ProofOfSchema())
	if got := s.snapshot().Fingerprint; got != before {
		t.Error("the target must not change")
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	other, err := s.h.ProofDataSource().Conn(s.ctx)
	must(err)
	defer other.Close()
	transaction := func(work func()) {
		t.Helper()
		must(other.SetAutoCommit(s.ctx, false))
		work()
		must(other.Commit(s.ctx))
		must(other.SetAutoCommit(s.ctx, true))
	}
	transaction(func() {
		own, err := s.dataSource().Conn(s.ctx)
		must(err)
		defer own.Close()
		must(d.CreateProofNamespace(s.ctx, other, s.namespace, own))
		_, err = other.ExecContext(s.ctx, "CREATE TABLE "+s.qualified("mine77")+" (id bigint)")
		must(err)
	})
	s.refuses(core.ErrConfiguration, `already .*1 object \(.*mine77`, free, plan, core.ProofOfSchema())
	var rows int
	must(other.QueryRowContext(s.ctx, "SELECT count(*) FROM "+s.qualified("mine77")).Scan(&rows))
	transaction(func() { must(d.DropProofNamespace(s.ctx, other, s.namespace)) })
	s.proves(free, plan, core.ProofOfSchema())
}
