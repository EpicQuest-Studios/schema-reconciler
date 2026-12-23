package postgresql_test

// proof_test.go — what Prove has to get right on PostgreSQL beyond the shared
// scenarios (spec 5.9, A.8).

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/postgresql"
)

type proofRun struct {
	t          *testing.T
	real, copy testDB
	sequence   int
}

func newProofRun(t *testing.T) *proofRun {
	return &proofRun{t: t, real: createDatabase(t, "rcl_real"), copy: createDatabase(t, "rcl_copy")}
}

type configure = func(*core.Builder) *core.Builder

func asIs(b *core.Builder) *core.Builder { return b }

// prove loads the old schema into a new namespace and proves the plan for the
// new one.
func (r *proofRun) prove(old, script string, options core.ProofOptions, with configure) (core.ProofReport, error) {
	r.t.Helper()
	r.sequence++
	namespace := fmt.Sprintf("p%d", r.sequence)
	r.real.mustExecute(r.t, "CREATE SCHEMA "+namespace)
	return r.proveIn(namespace, old, script, options, with)
}

func (r *proofRun) proveIn(namespace, old, script string, options core.ProofOptions,
	with configure) (core.ProofReport, error) {
	r.t.Helper()
	on := func(script string) *core.SchemaReconciler {
		built, err := with(core.NewBuilder().DataSource(r.real.dataSource()).ScratchDataSource(r.copy.dataSource()).
			Namespace(namespace).Dialect(postgresql.Dialect{}).
			DesiredState(core.DesiredStateOfScript(script))).Build()
		if err != nil {
			r.t.Fatal(err)
		}
		return built
	}
	if _, err := on(old).Reconcile(context.Background()); err != nil {
		r.t.Fatal(err)
	}
	reconciler := on(script)
	plan, err := reconciler.Plan(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	return reconciler.ProveJSON(context.Background(), string(plan.ToJSON()), options)
}

func (r *proofRun) schemas(want string) {
	r.t.Helper()
	if got := r.copy.texts(r.t, "SELECT nspname FROM pg_namespace"+
		" WHERE nspname !~ '^pg_' AND nspname <> 'information_schema' ORDER BY 1"); got != want {
		r.t.Errorf("schemas of the scratch database = %q, want %q", got, want)
	}
}

func refusedAs(t *testing.T, err, kind error, message string) {
	t.Helper()
	if !errors.Is(err, kind) || !regexp.MustCompile(message).MatchString(err.Error()) {
		t.Errorf("err = %v, want %T matching %s", err, kind, message)
	}
}

func TestProofWidenedColumnsKeepTheirValues(t *testing.T) {
	r := newProofRun(t)
	table := func(n, c, v, i string) string {
		return fmt.Sprintf("CREATE DOMAIN money2 AS numeric(10,2); CREATE TABLE t (n %s, c %s, v %s, i %s,"+
			" d money2, g int GENERATED ALWAYS AS (1) STORED)", n, c, v, i)
	}
	report, err := r.prove(table("numeric(6,2)", "char(3)", "varchar(5)", "int"),
		table("numeric(12,5)", "char(9)", "text", "bigint"),
		core.ProofOfSeed("INSERT INTO t VALUES (1.50, 'a', 'b ', 7, 1.10), (NULL, '', '', -1, 100)"), asIs)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Losses) != 0 || len(report.Result.Applied) != 4 || report.Tables[0].RowsAfter != 2 {
		t.Errorf("report = %+v", report)
	}
	r.schemas("public")
}

func TestProofRunsTheStepsThatCommitOnTheCopyToo(t *testing.T) {
	r := newProofRun(t)
	old := "CREATE TYPE e AS ENUM ('a'); CREATE TABLE t (id int, e e); CREATE TABLE p (id int PRIMARY KEY)"
	report, err := r.prove(old, "CREATE TYPE e AS ENUM ('a', 'b'); CREATE TABLE t (id int, e e DEFAULT 'b',"+
		" CONSTRAINT pos CHECK (id > 0)); CREATE INDEX i ON t (id); CREATE TABLE p (id int PRIMARY KEY)",
		core.ProofOfSeed("INSERT INTO ${namespace}.t VALUES (1, 'a')"),
		func(b *core.Builder) *core.Builder { return b.ConcurrentIndexes(true).StagedConstraints(true) })
	if err != nil {
		t.Fatal(err)
	}
	if last := report.Tables[len(report.Tables)-1]; last.Table.Name != "t" || last.RowsAfter != 1 {
		t.Errorf("tables = %+v", report.Tables)
	}
	r.schemas("public")
	_, err = r.prove(old, old+"; CREATE UNIQUE INDEX i ON t (id)",
		core.ProofOfSeed("INSERT INTO t VALUES (1, 'a'), (1, 'a')"),
		func(b *core.Builder) *core.Builder { return b.ConcurrentIndexes(true) })
	refusedAs(t, err, core.ErrProof, `failed on the copy at CREATE INDEX t\.i: .*(duplicat|unique)`)
	r.schemas("public")
}

func TestProofDroppedPartitionExplainsTheRowsItsTableLost(t *testing.T) {
	r := newProofRun(t)
	kept := "CREATE TABLE m (id int) PARTITION BY RANGE (id);" +
		" CREATE TABLE m1 PARTITION OF m FOR VALUES FROM (0) TO (10)"
	old := kept + "; CREATE TABLE m2 PARTITION OF m FOR VALUES FROM (10) TO (20)"
	seed := core.ProofOfSeed("INSERT INTO m VALUES (1), (11), (12)")
	policy := core.DefaultPolicy().WithPrune(true).WithDestructive(core.DecisionApply)
	_, err := r.prove(old, kept, seed, func(b *core.Builder) *core.Builder { return b.Policy(policy) })
	refusedAs(t, err, core.ErrProof, "TABLE m: 2 rows lost as planned, but not approved by name")
	code := regexp.MustCompile("approval code ([0-9a-f]{32})").FindStringSubmatch(err.Error())
	if code == nil {
		t.Fatalf("no approval code in %v", err)
	}
	report, err := r.prove(old, kept, seed, func(b *core.Builder) *core.Builder {
		return b.Policy(approvingCode(t, policy, code[1]))
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Losses) != 1 || report.Losses[0].Count != 2 || !report.Losses[0].Approved {
		t.Errorf("losses = %+v", report.Losses)
	}
}

func TestProofDefaultEqualToTheNamespaceNameIsOrdinaryText(t *testing.T) {
	r := newProofRun(t)
	r.real.mustExecute(t, "CREATE SCHEMA shop; SET search_path = shop;"+
		" CREATE TABLE t (id int, kind text DEFAULT 'shop'); COMMENT ON TABLE t IS 'see shop.t'; RESET search_path")
	reconciler, err := core.NewBuilder().DataSource(r.real.dataSource()).ScratchDataSource(r.copy.dataSource()).
		Namespace("shop").Dialect(postgresql.Dialect{}).
		DesiredState(core.DesiredStateOfScript("CREATE TABLE t (id int, kind text DEFAULT 'shop', n int)")).Build()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := reconciler.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	report, err := reconciler.Prove(context.Background(), plan,
		core.ProofOfSeed("INSERT INTO t VALUES (1, 'shop'), (2, 'mail@shop.example')"))
	if err != nil || len(report.Losses) != 0 {
		t.Errorf("losses = %+v, err = %v", report.Losses, err)
	}
}

func TestProofNamesWhatIsInTheWayAndLeavesItAlone(t *testing.T) {
	r := newProofRun(t)
	const script = "CREATE TABLE t (id int)"
	inPublic := func() error {
		_, err := r.proveIn("public", "", script, core.ProofOfSchema(), asIs)
		return err
	}
	refusedAs(t, inPublic(), core.ErrConfiguration, "scratch database '"+r.copy.name+
		"' already has an empty schema \"public\", which PostgreSQL creates in every new database\\."+
		" .*DROP SCHEMA \"public\";")
	r.schemas("public")
	r.copy.mustExecute(t, "CREATE EXTENSION citext SCHEMA public; CREATE TABLE public.mine (id int PRIMARY KEY)")
	refusedAs(t, inPublic(), core.ErrConfiguration,
		`already has a schema "public" with 2 objects \(extension citext, table (public\.)?mine\); prove\(\) only`)
	if got := r.copy.texts(t, "SELECT extname FROM pg_extension WHERE extname = 'citext'"); got != "citext" {
		t.Error("the extension is gone")
	}
	r.copy.mustExecute(t, "DROP SCHEMA public CASCADE")
	if err := inPublic(); err != nil {
		t.Error(err)
	}
	r.schemas("")
	_, err := r.prove("", script, core.ProofOfSchema(), func(b *core.Builder) *core.Builder {
		return b.ScratchDataSource(r.real.dataSource())
	})
	refusedAs(t, err, core.ErrConfiguration, "points to the same database")
	if err != nil && strings.Contains(err.Error(), "DROP") {
		t.Errorf("must not suggest dropping anything: %v", err)
	}
}

func TestProofDoesNotMoveAnExtensionThatIsElsewhere(t *testing.T) {
	r := newProofRun(t)
	r.copy.mustExecute(t, "CREATE SCHEMA other; CREATE EXTENSION citext SCHEMA other")
	extension := "CREATE EXTENSION IF NOT EXISTS citext SCHEMA ${namespace}"
	_, err := r.prove(extension, extension+"; CREATE TABLE t (id int)", core.ProofOfSchema(), asIs)
	refusedAs(t, err, core.ErrProof, "not identical to the target: .*EXTENSION extension:citext")
	if got := r.copy.texts(t, "SELECT extnamespace::regnamespace::text FROM pg_extension"+
		" WHERE extname = 'citext'"); got != "other" {
		t.Errorf("the extension is now in %s", got)
	}
}
