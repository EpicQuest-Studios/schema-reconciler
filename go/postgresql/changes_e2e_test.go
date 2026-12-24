package postgresql_test

// changes_e2e_test.go — the 0.12 block of FeatureE2E.test.ts: changes that
// used to be refused or lost data, destructive approvals, the DDL lock
// timeout and staged constraints, against a live server.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
	"github.com/EpicQuest-Studios/schema-reconciler/go/postgresql"
)

// changeRun is one namespace under test.
type changeRun struct {
	t  *testing.T
	ns string
}

func newChangeRun(t *testing.T) changeRun {
	t.Helper()
	requireDB(t)
	ns := createFeatureNamespace(t)
	t.Cleanup(func() { dropFeatureNamespace(t, ns) })
	return changeRun{t, ns}
}

// setup runs sql with the namespace as search_path.
func (r changeRun) setup(sql string) {
	r.t.Helper()
	if err := execute(context.Background(), "SET search_path = "+
		quoteID(r.t, postgresql.Dialect{}, r.ns)+"; "+sql+"; RESET search_path"); err != nil {
		r.t.Fatal(err)
	}
}

// value reads one text value; $ns stands for the namespace.
func (r changeRun) value(sql string) string {
	r.t.Helper()
	c, err := scratchPool.Conn(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	defer c.Close()
	var out string
	if err := c.QueryRowContext(context.Background(), strings.ReplaceAll(sql, "$ns",
		quoteID(r.t, postgresql.Dialect{}, r.ns))).Scan(&out); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r changeRun) wantValue(want, sql string) {
	r.t.Helper()
	if got := r.value(sql); got != want {
		r.t.Fatalf("%s = %s, want %s", sql, got, want)
	}
}

func (r changeRun) builder(script string, policy core.ReconcilePolicy) *core.Builder {
	return core.NewBuilder().DataSource(dataSource()).Namespace(r.ns).Policy(policy).
		DesiredState(core.DesiredStateOfScript(script)).Dialect(postgresql.Dialect{})
}

func (r changeRun) reconcile(b *core.Builder) (core.ReconcileReport, error) {
	r.t.Helper()
	built, err := b.Build()
	if err != nil {
		r.t.Fatal(err)
	}
	return built.Reconcile(context.Background())
}

func (r changeRun) refused(script string, policy core.ReconcilePolicy, want error) {
	r.t.Helper()
	if _, err := r.reconcile(r.builder(script, policy)); !errors.Is(err, want) {
		r.t.Fatalf("err = %v, want %T", err, want)
	}
}

// converges reconciles, then expects a second run to find nothing to do.
func (r changeRun) converges(script string, policy core.ReconcilePolicy) core.ReconcileReport {
	r.t.Helper()
	return r.convergesWith(r.builder(script, policy), r.builder(script, policy))
}

func (r changeRun) convergesWith(first, second *core.Builder) core.ReconcileReport {
	r.t.Helper()
	report, err := r.reconcile(first)
	if err != nil {
		r.t.Fatal(err)
	}
	if report.Outcome != core.OutcomeReconciled {
		r.t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
	}
	again, err := r.reconcile(second)
	if err != nil {
		r.t.Fatal(err)
	}
	if again.Outcome != core.OutcomeUpToDate {
		r.t.Fatalf("second outcome = %s, want UP_TO_DATE: %v", again.Outcome, again.Plan.Changes)
	}
	return report
}

func approveAll() core.ReconcilePolicy {
	return core.DefaultPolicy().WithDestructive(core.DecisionApply)
}

func approving(t *testing.T, p core.ReconcilePolicy, category string) core.ReconcilePolicy {
	t.Helper()
	out, err := p.WithDestructiveCategory(category, core.DecisionApply)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sqlOf(c model.PlannedChange) string { return strings.Join(c.Statements, ";") }

// ---- columns ----------------------------------------------------------

func TestChangeAddsTransactionTimeColumnUnderTheDefaultPolicy(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (id int); INSERT INTO t VALUES (1), (2)")
	r.converges("CREATE TABLE t (id int, at timestamptz NOT NULL DEFAULT now())", core.DefaultPolicy())
	r.wantValue("2", "SELECT count(at) FROM $ns.t")
}

func TestChangeAddsVolatileDefaultColumnOnceApproved(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (id int); INSERT INTO t VALUES (1), (2)")
	script := "CREATE TABLE t (id int, u uuid NOT NULL DEFAULT gen_random_uuid())"
	r.refused(script, core.DefaultPolicy(), core.ErrPolicyViolation)
	r.converges(script, approveAll())
	r.wantValue("2", "SELECT count(DISTINCT u) FROM $ns.t")
}

func TestChangeNewColumnWarnsOfATableRewriteExactlyWhenThereIsOne(t *testing.T) {
	r := newChangeRun(t)
	cases := []struct {
		definition string
		rewrites   bool
	}{
		{"int", false},
		{"int DEFAULT 1", false},
		{"timestamptz DEFAULT now()", false},
		{"text DEFAULT lower('X')", false},
		{"int NOT NULL DEFAULT 1", false},
		{"plain_d", false},
		{"default_d", false},
		{"uuid DEFAULT gen_random_uuid()", true},
		{"timestamptz DEFAULT clock_timestamp()", true},
		{"bigint DEFAULT nextval('sq')", true},
		{"float8 DEFAULT 1 + random()", true},
		{"int GENERATED ALWAYS AS (id * 2) STORED", true},
		{"checked_d", true},
		{"checked_d NOT NULL DEFAULT 1", true},
		{"nested_d", true},
		{"volatile_d", true},
	}
	if r.value("SELECT current_setting('server_version_num')::int >= 180000") == "true" {
		cases = append(cases, struct {
			definition string
			rewrites   bool
		}{"int GENERATED ALWAYS AS (id * 2) VIRTUAL", false})
	}
	types := "CREATE SEQUENCE sq;" +
		"CREATE DOMAIN plain_d AS int;" +
		"CREATE DOMAIN default_d AS int DEFAULT 5;" +
		"CREATE DOMAIN checked_d AS int CHECK (VALUE > 0);" +
		"CREATE DOMAIN nested_d AS checked_d;" +
		"CREATE DOMAIN volatile_d AS float8 DEFAULT random();"
	before, script := types, types
	for i, c := range cases {
		before += fmt.Sprintf("CREATE TABLE t%d (id int); INSERT INTO t%d VALUES (1), (2);", i, i)
		script += fmt.Sprintf("CREATE TABLE t%d (id int, c %s);", i, c.definition)
	}
	r.setup(before)
	file := func(i int) string {
		return r.value(fmt.Sprintf("SELECT pg_relation_filenode('$ns.t%d')", i))
	}
	var files []string
	for i := range cases {
		files = append(files, file(i))
	}
	report := r.converges(script, core.DefaultPolicy())
	for i, c := range cases {
		n := slices.IndexFunc(report.Plan.Changes, func(p model.PlannedChange) bool {
			return p.Target.Parent == fmt.Sprintf("t%d", i)
		})
		if n < 0 {
			t.Fatalf("%s: no change", c.definition)
		}
		if got := files[i] != file(i); got != c.rewrites {
			t.Errorf("%s: PostgreSQL rewrote the table: %t, want %t", c.definition, got, c.rewrites)
		}
		if got := report.Plan.Changes[n].Hazard.RewritesTable; got != c.rewrites {
			t.Errorf("%s: warns of a rewrite: %t, want %t", c.definition, got, c.rewrites)
		}
	}
}

func TestChangeAddsColumnWithoutDefaultToAnEmptyTableOnly(t *testing.T) {
	r := newChangeRun(t)
	script := "CREATE TABLE t (id int, must int NOT NULL)"
	r.setup("CREATE TABLE t (id int); INSERT INTO t VALUES (1)")
	r.refused(script, approveAll(), core.ErrApply)
	r.wantValue("1", "SELECT count(*) FROM $ns.t")
	r.setup("DELETE FROM t")
	r.converges(script, approveAll())
}

func TestChangeAddsSerialAndIdentityColumnsToATableWithRows(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (a int); INSERT INTO t VALUES (1), (2)")
	r.converges("CREATE TABLE t (a int, s bigserial, i bigint GENERATED ALWAYS AS IDENTITY)", approveAll())
	r.setup("INSERT INTO t (a) VALUES (3)")
	r.wantValue("3", "SELECT count(DISTINCT (s, i)) FROM $ns.t")
}

func TestChangeAddsANullableColumnThatOwnsItsSequence(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (a int)")
	r.converges("CREATE TABLE t (a int, id bigint); CREATE SEQUENCE s OWNED BY t.id;"+
		" ALTER TABLE t ALTER id SET DEFAULT nextval('s')", core.DefaultPolicy())
}

// ---- partitions -------------------------------------------------------

const partitioned = "CREATE TABLE p (k int, note text) PARTITION BY RANGE (k);" +
	" CREATE INDEX p_k ON p (k);"

func TestChangeMovesPartitionBoundsWithoutLosingRowsOrDependents(t *testing.T) {
	r := newChangeRun(t)
	r.setup(partitioned + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (10);" +
		" CREATE TABLE b PARTITION OF p FOR VALUES FROM (10) TO (20);" +
		" CREATE INDEX a_note ON a (note);" +
		" INSERT INTO p SELECT g, 'x' FROM generate_series(0, 4) g; INSERT INTO p VALUES (17, 'x')")
	// the shared border moves, so neither side fits before the other left
	script := partitioned + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (15);" +
		" CREATE TABLE b PARTITION OF p FOR VALUES FROM (15) TO (20); CREATE INDEX a_note ON a (note);"
	r.refused(script, core.DefaultPolicy(), core.ErrPolicyViolation)
	report := r.converges(script, approving(t, core.DefaultPolicy(), "partition:alter"))
	r.wantValue("6", "SELECT count(*) FROM $ns.p")
	for _, c := range report.Applied {
		if c.Target.Kind != model.KindPartition {
			t.Errorf("unexpected change %s", c.Target)
		}
	}
}

func TestChangeSplitsAPartitionIntoTheSpaceItLeaves(t *testing.T) {
	r := newChangeRun(t)
	r.setup(partitioned + " CREATE TABLE b PARTITION OF p FOR VALUES FROM (0) TO (20);" +
		" INSERT INTO p VALUES (15, 'x')")
	r.converges(partitioned+" CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (10);"+
		" CREATE TABLE b PARTITION OF p FOR VALUES FROM (10) TO (20);", approveAll())
	r.wantValue("1", "SELECT count(*) FROM $ns.b")
}

func TestChangeKeepsEveryRowWhenANarrowerBoundDoesNotFitThem(t *testing.T) {
	r := newChangeRun(t)
	r.setup(partitioned + " CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (10);" +
		" INSERT INTO p VALUES (9, 'x')")
	r.refused(partitioned+" CREATE TABLE a PARTITION OF p FOR VALUES FROM (0) TO (5);",
		approveAll(), core.ErrApply)
	r.wantValue("1", "SELECT count(*) FROM $ns.p")
}

func TestChangeKeepsASubPartitionedPartitionsWholeSubtree(t *testing.T) {
	r := newChangeRun(t)
	script := func(to string) string {
		return "CREATE TABLE p (k int, j int) PARTITION BY RANGE (k);" +
			" CREATE TABLE c PARTITION OF p FOR VALUES FROM (0) TO (" + to + ") PARTITION BY RANGE (j);" +
			" CREATE TABLE cc PARTITION OF c FOR VALUES FROM (0) TO (10)"
	}
	r.setup(script("10") + "; INSERT INTO p VALUES (1, 1)")
	r.converges(script("20"), approveAll())
	r.wantValue("1", "SELECT count(*) FROM $ns.cc")
}

// ---- annotations of recreated objects ---------------------------------

const (
	viewSetup  = "CREATE TABLE t (a int, b int); CREATE VIEW v AS SELECT a FROM t;"
	viewWanted = "CREATE TABLE t (a int, b int); CREATE VIEW v AS SELECT a, b FROM t;"
)

func TestChangeKeepsAnnotationsOfAViewTheScriptDoesNotMention(t *testing.T) {
	r := newChangeRun(t)
	ctx := context.Background()
	role := "rcl_keep_" + r.ns
	if err := execute(ctx, "CREATE ROLE "+role); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := execute(ctx, "DROP OWNED BY "+role+" CASCADE; DROP ROLE "+role); err != nil {
			t.Log(err)
		}
	}()
	r.setup("GRANT ALL ON SCHEMA " + quoteID(t, postgresql.Dialect{}, r.ns) + " TO " + role + "; " + viewSetup +
		" GRANT SELECT ON v TO PUBLIC; GRANT SELECT (a) ON v TO PUBLIC; COMMENT ON VIEW v IS 'by hand';" +
		" ALTER VIEW v OWNER TO " + role + "; GRANT SELECT ON t TO " + role)
	state := "SELECT concat_ws('|', relowner::regrole, relacl, obj_description(oid)," +
		" (SELECT attacl FROM pg_attribute WHERE attrelid = pg_class.oid AND attname = 'a'))" +
		" FROM pg_class WHERE oid = '$ns.v'::regclass"
	before := r.value(state)
	r.converges(viewWanted, core.DefaultPolicy())
	r.wantValue(before, state)
	if strings.Count(before, "|") != 3 {
		t.Fatalf("setup incomplete: %s", before)
	}
}

func TestChangeRecreatesAViewWhoseGrantAndCommentAreInTheScript(t *testing.T) {
	r := newChangeRun(t)
	notes := " GRANT SELECT ON v TO PUBLIC; COMMENT ON VIEW v IS 'x'"
	r.setup(viewSetup + notes)
	r.converges(viewWanted+notes, core.DefaultPolicy())
}

func TestChangeChangesAViewAndItsGrantInTheSameRun(t *testing.T) {
	r := newChangeRun(t)
	r.setup(viewSetup + " GRANT SELECT ON v TO PUBLIC")
	r.converges(viewWanted+" GRANT SELECT, INSERT ON v TO PUBLIC", core.DefaultPolicy())
}

func TestChangeAppliesAPreservingPlanIssuedByAnotherReconciler(t *testing.T) {
	r := newChangeRun(t)
	ctx := context.Background()
	r.setup(viewSetup + " GRANT SELECT ON v TO PUBLIC")
	issuer, err := r.builder(viewWanted, core.DefaultPolicy()).Build()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := issuer.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	applier, err := r.builder(viewWanted, core.DefaultPolicy()).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applier.ApplyJSON(ctx, string(plan.ToJSON())); err != nil {
		t.Fatal(err)
	}
	r.wantValue("true", "SELECT (relacl IS NOT NULL)::text FROM pg_class WHERE oid = '$ns.v'::regclass")
}

func TestChangeCreatesAndRecreatesAFunctionPublicMayNotExecute(t *testing.T) {
	r := newChangeRun(t)
	revoke := "; REVOKE ALL ON FUNCTION f() FROM PUBLIC"
	r.converges("CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'select 1'"+revoke, core.DefaultPolicy())
	r.converges("CREATE FUNCTION f() RETURNS bigint LANGUAGE sql AS 'select 1::bigint'"+revoke, core.DefaultPolicy())
	// and when the script no longer mentions it
	r.converges("CREATE FUNCTION f() RETURNS smallint LANGUAGE sql AS 'select 1::smallint'", core.DefaultPolicy())
	r.wantValue("false", "SELECT has_function_privilege('pg_monitor', '$ns.f()', 'EXECUTE')::text")
}

// ---- approvals --------------------------------------------------------

func TestChangeApprovalForOneKindOfChangeDoesNotCoverAnother(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (id int, old int); INSERT INTO t VALUES (1, 1)")
	prune := core.DefaultPolicy().WithPrune(true)
	alterOnly := approving(t, prune, "column:alter")
	r.converges("CREATE TABLE t (id int NOT NULL, old int)", alterOnly)
	r.refused("CREATE TABLE t (id int NOT NULL)", alterOnly, core.ErrPolicyViolation)
	object, err := prune.WithDestructiveObject(
		model.MustObjectId(model.KindColumn, "old", "t"), core.DecisionApply)
	if err != nil {
		t.Fatal(err)
	}
	r.converges("CREATE TABLE t (id int NOT NULL)", object)
}

// codeOf is the approval code of the change to one object.
func (r changeRun) codeOf(script, name string) string {
	r.t.Helper()
	built, err := r.builder(script, core.DefaultPolicy().WithPrune(true)).Build()
	if err != nil {
		r.t.Fatal(err)
	}
	plan, err := built.Plan(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	for _, c := range plan.Changes {
		if c.Target.Name == name {
			return c.ApprovalCode
		}
	}
	r.t.Fatalf("no change of %s", name)
	return ""
}

func approvingCode(t *testing.T, p core.ReconcilePolicy, code string) core.ReconcilePolicy {
	t.Helper()
	out, err := p.WithApprovedChange(code)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestChangeApprovalCodeOfARefilledViewDependsOnTheViewThatChanged(t *testing.T) {
	r := newChangeRun(t)
	script := func(typ string) string {
		return "CREATE TABLE t (id int); CREATE VIEW v AS SELECT id::" + typ + " AS id FROM t;" +
			" CREATE MATERIALIZED VIEW m AS SELECT id FROM v"
	}
	r.converges(script("int"), core.DefaultPolicy())
	approved := approvingCode(t, core.DefaultPolicy(), r.codeOf(script("bigint"), "m"))
	r.refused(script("text"), approved, core.ErrPolicyViolation)
	r.converges(script("bigint"), approved)
}

func TestChangeApprovalCodeAllowsItsDropNextToARenameAndNothingMore(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE old (id int, gone int, kept int)")
	rename := "-- @reconciler rename TABLE old -> t\n-- @reconciler rename COLUMN old.id -> t.key\n"
	script := rename + "CREATE TABLE t (key int, kept int)"
	approved := approvingCode(t, core.DefaultPolicy().WithPrune(true), r.codeOf(script, "gone"))
	r.refused(rename+"CREATE TABLE t (key int)", approved, core.ErrPolicyViolation)
	r.converges(script, approved)
}

// ---- DDL lock timeout -------------------------------------------------

// whileReading runs body while another session holds an ACCESS SHARE lock on t.
func (r changeRun) whileReading(body func(release func())) {
	r.t.Helper()
	ctx := context.Background()
	tx, err := scratchPool.BeginTx(ctx, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+quoteID(r.t, postgresql.Dialect{}, r.ns)+
		".t IN ACCESS SHARE MODE"); err != nil {
		r.t.Fatal(err)
	}
	body(func() { _ = tx.Rollback() })
}

const widerTable = "CREATE TABLE t (id int, extra int)"

func TestChangeDDLLockTimeoutRetriesUntilTheLockIsFree(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (id int)")
	r.whileReading(func(release func()) {
		time.AfterFunc(600*time.Millisecond, release)
		report, err := r.reconcile(r.builder(widerTable, core.DefaultPolicy()).
			DDLLockTimeout(100 * time.Millisecond).DDLLockRetries(20))
		if err != nil || report.Outcome != core.OutcomeReconciled {
			t.Fatalf("outcome = %s, err = %v", report.Outcome, err)
		}
	})
}

func TestChangeDDLLockTimeoutFailsOnceItsRetriesAreUsedUp(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (id int)")
	r.whileReading(func(release func()) {
		// without a bound the statement would wait for the reader, then succeed
		unblock := time.AfterFunc(30*time.Second, release)
		defer unblock.Stop()
		_, err := r.reconcile(r.builder(widerTable, core.DefaultPolicy()).
			DDLLockTimeout(100 * time.Millisecond).DDLLockRetries(1))
		if !errors.Is(err, core.ErrApply) {
			t.Fatalf("err = %v, want ErrApply", err)
		}
	})
}

// ---- staged constraints -----------------------------------------------

const stagedScript = "CREATE TABLE r (id int PRIMARY KEY);" +
	" CREATE TABLE t (id int, r int, CONSTRAINT c CHECK (id > 0)," +
	" CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id));"

func TestChangeStagedConstraintsAddNotValidCommitThenValidate(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE r (id int PRIMARY KEY); CREATE TABLE t (id int, r int); INSERT INTO t VALUES (1, NULL)")
	report := r.convergesWith(r.builder(stagedScript, core.DefaultPolicy()).StagedConstraints(true),
		r.builder(stagedScript, core.DefaultPolicy()))
	added, validated := 0, 0
	for _, c := range report.Applied {
		switch {
		case strings.HasSuffix(sqlOf(c), " NOT VALID"):
			added++
		case strings.Contains(sqlOf(c), "VALIDATE CONSTRAINT"):
			validated++
			if !c.NonTransactional || !c.Hazard.ValidatesRows ||
				c.Hazard.LockLevel != model.LockShareUpdateExclusive {
				t.Errorf("validation of %s: %+v", c.Target, c)
			}
		}
	}
	if added != 2 || validated != 2 {
		t.Fatalf("added %d, validated %d", added, validated)
	}
	var actions []model.ChangeAction
	for _, c := range report.Plan.Changes {
		if c.Target.Name == "c" {
			actions = append(actions, c.Action)
		}
	}
	if !slices.Equal(actions, []model.ChangeAction{model.ChangeCreate, model.ChangeAlter}) {
		t.Fatalf("actions = %v", actions)
	}
}

func TestChangeAStagedConstraintRowsViolateIsFinishedByALaterRun(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE r (id int PRIMARY KEY); CREATE TABLE t (id int, r int); INSERT INTO t VALUES (-1, NULL)")
	if _, err := r.reconcile(r.builder(stagedScript, core.DefaultPolicy()).
		StagedConstraints(true)); !errors.Is(err, core.ErrApply) {
		t.Fatalf("err = %v, want ErrApply", err)
	}
	r.setup("UPDATE t SET id = 1")
	for _, c := range r.converges(stagedScript, core.DefaultPolicy()).Applied {
		if c.Safety != model.SafetyRebuild || !strings.Contains(sqlOf(c), "VALIDATE CONSTRAINT") {
			t.Errorf("unexpected change %s %s", c.Target, sqlOf(c))
		}
	}
}

func TestChangeATableCreatedInTheRunGetsItsConstraintsInOneStep(t *testing.T) {
	r := newChangeRun(t)
	r.inOneStep(stagedScript)
}

func TestChangeStagedConstraintsLeaveWhatPostgreSQLCannotStage(t *testing.T) {
	r := newChangeRun(t)
	table := "CREATE TABLE r (id int PRIMARY KEY);"
	parent := " CREATE TABLE p (id int, r int"
	r.setup(table + parent + ") PARTITION BY RANGE (id)")
	r.inOneStep(table + " ALTER TABLE r ADD CONSTRAINT nv CHECK (id > 0) NOT VALID;" + parent +
		", CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id)) PARTITION BY RANGE (id)")
}

func (r changeRun) inOneStep(script string) {
	r.t.Helper()
	report := r.convergesWith(r.builder(script, core.DefaultPolicy()).StagedConstraints(true),
		r.builder(script, core.DefaultPolicy()))
	for _, c := range report.Applied {
		if c.NonTransactional {
			r.t.Errorf("staged change %s", c.Target)
		}
	}
}

func TestChangeStagedForeignKeyOfASubPartitionedPartition(t *testing.T) {
	r := newChangeRun(t)
	script := func(fk string) string {
		return "CREATE TABLE r (id int PRIMARY KEY); CREATE TABLE p (id int, r int) PARTITION BY RANGE (id);" +
			" CREATE TABLE c PARTITION OF p" + fk + " FOR VALUES FROM (0) TO (9) PARTITION BY RANGE (r)"
	}
	r.setup(script(""))
	r.inOneStep(script(" (CONSTRAINT f FOREIGN KEY (r) REFERENCES r (id))"))
}

// ---- 6.4: namespace of the non-transactional phase -------------------------

const indexedScript = "CREATE TABLE t (name text); CREATE FUNCTION up(text) RETURNS text" +
	" IMMUTABLE LANGUAGE sql AS 'SELECT upper($1)'; CREATE UNIQUE INDEX i ON t (up(name))"

const sessionPath = `pg_catalog, "$user"`

// pooledSession is a pool of exactly one session with its own settings.
func (r changeRun) pooledSession() *sql.DB {
	r.t.Helper()
	pool, err := sql.Open("pgx", testURL())
	if err != nil {
		r.t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	r.t.Cleanup(func() { pool.Close() })
	if _, err := pool.Exec("SET search_path = " + sessionPath + "; SET statement_timeout = '7min'"); err != nil {
		r.t.Fatal(err)
	}
	return pool
}

func (r changeRun) onPooledSession(pool *sql.DB) error {
	r.t.Helper()
	_, err := r.reconcile(r.builder(indexedScript, core.DefaultPolicy()).ConcurrentIndexes(true).
		DataSource(spi.NewDB(pool, postgresql.MetadataProbe)))
	r.settingsKept(pool)
	return err
}

func (r changeRun) settingsKept(pool *sql.DB) {
	r.t.Helper()
	var path, timeout string
	if err := pool.QueryRow("SELECT current_setting('search_path'), current_setting('statement_timeout')").
		Scan(&path, &timeout); err != nil {
		r.t.Fatal(err)
	}
	if path != sessionPath || timeout != "7min" {
		r.t.Errorf("session left with search_path %s and statement_timeout %s", path, timeout)
	}
}

func TestChangeAConcurrentIndexMayCallAFunctionOfTheNamespace(t *testing.T) {
	r := newChangeRun(t)
	if err := r.onPooledSession(r.pooledSession()); err != nil {
		t.Fatal(err)
	}
	again, err := r.reconcile(r.builder(indexedScript, core.DefaultPolicy()))
	if err != nil || again.Outcome != core.OutcomeUpToDate {
		t.Fatalf("second run: %v %v", again.Outcome, err)
	}
}

func TestChangeAFailedConcurrentIndexRestoresTheSearchPath(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (name text); INSERT INTO t VALUES ('a'), ('A')")
	err := r.onPooledSession(r.pooledSession())
	if !errors.Is(err, core.ErrApply) || !strings.Contains(err.Error(), "could not create unique index") {
		t.Fatalf("err = %v", err)
	}
}

// ---- 5.1: statementTimeout after the commit --------------------------------

// The limit also covers catalog reads, and a concurrent build waits for other
// transactions of the database, so both waits are far from the limit.
const slowScript = "CREATE FUNCTION slow(int) RETURNS boolean IMMUTABLE LANGUAGE plpgsql" +
	" AS 'BEGIN PERFORM pg_sleep($1); RETURN true; END'; CREATE TABLE t (v int"

func TestChangeStatementTimeoutBoundsOnlineWorkAndALaterRunCompletesIt(t *testing.T) {
	for name, script := range map[string]string{
		"constraint validation":  slowScript + ", CONSTRAINT c CHECK (slow(v)))",
		"concurrent index build": slowScript + "); CREATE INDEX i ON t (slow(v))",
	} {
		t.Run(name, func(t *testing.T) {
			r := newChangeRun(t)
			if _, err := r.reconcile(r.builder(slowScript+")", core.DefaultPolicy())); err != nil {
				t.Fatal(err)
			}
			r.setup("INSERT INTO t VALUES (60)")
			pool := r.pooledSession()
			run := func(limit time.Duration) error {
				_, err := r.reconcile(r.builder(script, core.DefaultPolicy()).StagedConstraints(true).
					ConcurrentIndexes(true).StatementTimeout(limit).
					DataSource(spi.NewDB(pool, postgresql.MetadataProbe)))
				r.settingsKept(pool)
				return err
			}
			if err := run(5 * time.Second); !errors.Is(err, core.ErrApply) ||
				!strings.Contains(err.Error(), "statement timeout") {
				t.Fatalf("err = %v, want a statement timeout", err)
			}
			r.setup("UPDATE t SET v = 0")
			if err := run(120 * time.Second); err != nil {
				t.Fatal(err)
			}
			again, err := r.reconcile(r.builder(script, core.DefaultPolicy()))
			if err != nil || again.Outcome != core.OutcomeUpToDate {
				t.Fatalf("third run: %v %v", again.Outcome, err)
			}
		})
	}
}

// slowCheck reads the snapshot slowly once the constraint d is validated.
type slowCheck struct {
	postgresql.Dialect
	table string
}

func (d slowCheck) ReadSnapshot(ctx context.Context, conn spi.Conn, namespace string) (model.SchemaSnapshot, error) {
	if _, err := conn.ExecContext(ctx, "SELECT pg_sleep(60) FROM pg_constraint"+
		" WHERE conrelid = to_regclass('"+d.table+"') AND conname = 'd' AND convalidated"); err != nil {
		return model.SchemaSnapshot{}, err
	}
	return d.Dialect.ReadSnapshot(ctx, conn, namespace)
}

func TestChangeStatementTimeoutBoundsTheCheckAfterTheCommitAndPostCommitHooks(t *testing.T) {
	r := newChangeRun(t)
	const table = "CREATE TABLE t (v int)"
	if _, err := r.reconcile(r.builder(table, core.DefaultPolicy())); err != nil {
		t.Fatal(err)
	}
	pool := r.pooledSession()
	online := func(script string) *core.Builder {
		return r.builder(script, core.DefaultPolicy()).StagedConstraints(true).StatementTimeout(5 * time.Second).
			DataSource(spi.NewDB(pool, postgresql.MetadataProbe))
	}
	var seen string
	const checked = "CREATE TABLE t (v int, CONSTRAINT c CHECK (v > 0)"
	if _, err := r.reconcile(online(checked + ")").Hook(core.SchemaHook{ID: "look", Phase: core.HookPostCommit,
		Run: func(ctx context.Context, c core.HookContext) error {
			return c.Conn.QueryRowContext(ctx, "SHOW statement_timeout").Scan(&seen)
		}})); err != nil {
		t.Fatal(err)
	}
	if seen != "5s" {
		t.Errorf("a hook saw statement_timeout %s, want 5s", seen)
	}
	r.settingsKept(pool)
	_, err := r.reconcile(online(checked + ", CONSTRAINT d CHECK (v > 1))").Dialect(slowCheck{table: r.ns + ".t"}))
	if err == nil || !strings.Contains(fmt.Sprint(err, errors.Unwrap(err)), "statement timeout") {
		t.Errorf("err = %v, want a statement timeout", err)
	}
	r.settingsKept(pool)
}

// A run whose context ends after the commit still releases its lock.
func TestChangeACancelledRunReleasesItsLock(t *testing.T) {
	r := newChangeRun(t)
	pool := r.pooledSession()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	built, err := r.builder("CREATE TABLE t (id int)", core.DefaultPolicy()).
		DataSource(spi.NewDB(pool, postgresql.MetadataProbe)).
		Hook(core.SchemaHook{ID: "cancel", Phase: core.HookPostCommit,
			Run: func(context.Context, core.HookContext) error { cancel(); return context.Canceled }}).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := built.Reconcile(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var locks int
	if err := pool.QueryRow("SELECT count(*) FROM pg_locks" +
		" WHERE locktype = 'advisory' AND pid = pg_backend_pid()").Scan(&locks); err != nil {
		t.Fatal(err)
	}
	if locks != 0 {
		t.Fatalf("session returned to its pool with %d advisory locks", locks)
	}
}

// TestSnapshotDoesNotDependOnTheSessionsSettings: A.5, definitions are the
// same whatever the session's settings, which the read leaves alone.
func TestSnapshotDoesNotDependOnTheSessionsSettings(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE TABLE t (id int, at timestamptz DEFAULT '2020-01-01 00:00:00+00', d date DEFAULT '2020-02-01', i interval DEFAULT '1 day 02:03', f float8 DEFAULT 0.1)")
	ctx := context.Background()
	conn, err := scratch().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	read := func(settings string) (fingerprint, after string) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, "BEGIN; "+settings); err != nil {
			t.Fatal(err)
		}
		snapshot, err := postgresql.Dialect{}.ReadSnapshot(ctx, conn, r.ns)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "SELECT current_setting('TimeZone') || ' ' ||"+
			" current_setting('DateStyle')").Scan(&after); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		return snapshot.Fingerprint, after
	}
	want, _ := read("SET LOCAL TimeZone = 'UTC'")
	got, after := read("SET LOCAL TimeZone = 'Asia/Tokyo'; SET LOCAL DateStyle = 'German, DMY';" +
		" SET LOCAL IntervalStyle = 'iso_8601'; SET LOCAL extra_float_digits = -15;" +
		" SET LOCAL quote_all_identifiers = on")
	if got != want {
		t.Errorf("fingerprint %s, want %s", got, want)
	}
	if after != "Asia/Tokyo German, DMY" {
		t.Errorf("settings after the read = %s", after)
	}
}

// PostgreSQL 14 would drop the other schema's column with the function (5.8.3).
func TestExternalGeneratedColumnBlocksRoutineRecreate(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE FUNCTION f(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1'")
	other := newChangeRun(t)
	ns := quoteID(t, postgresql.Dialect{}, r.ns)
	other.setup("CREATE TABLE t (x int, g int GENERATED ALWAYS AS (" + ns + ".f(x)) STORED)")
	_, err := r.reconcile(r.builder("CREATE FUNCTION f(int) RETURNS bigint IMMUTABLE"+
		" LANGUAGE sql AS 'SELECT 1::bigint'", approveAll()))
	var planning *core.PlanningError
	if !errors.As(err, &planning) || !strings.Contains(err.Error(), other.ns+".t.g") {
		t.Fatalf("err = %v, want a PlanningError naming %s.t.g", err, other.ns)
	}
	other.wantValue("2", "SELECT count(*)::text FROM pg_attribute WHERE attrelid = '$ns.t'::regclass"+
		" AND attnum > 0 AND NOT attisdropped")
}

func TestPublicationBindingConvergesOnEveryVersion(t *testing.T) {
	r := newChangeRun(t)
	pub := quoteID(t, postgresql.Dialect{}, "pub_"+r.ns)
	if err := execute(context.Background(), "CREATE PUBLICATION "+pub); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := execute(context.Background(), "DROP PUBLICATION "+pub); err != nil {
			t.Error(err)
		}
	}()
	r.converges("CREATE TABLE t (a int); ALTER PUBLICATION "+pub+" ADD TABLE t", core.DefaultPolicy())
}

// A publication of everything belongs to no namespace, not even through the
// tables it excludes on PostgreSQL 19+ (5.4).
func TestPublicationOfEverythingBelongsToNoNamespace(t *testing.T) {
	r := newChangeRun(t)
	ctx := context.Background()
	if major, err := serverMajor(ctx); err != nil || major < 19 {
		t.Skipf("EXCEPT and ALL SEQUENCES exist on PostgreSQL 19+ (server %d, %v)", major, err)
	}
	pub := quoteID(t, postgresql.Dialect{}, "pub_"+r.ns)
	r.setup("CREATE TABLE t (id serial)")
	// published updates and deletes would need a replica identity in all other tests
	r.setup("CREATE PUBLICATION " + pub + " FOR ALL TABLES EXCEPT (TABLE t), ALL SEQUENCES WITH (publish = 'insert')")
	defer func() {
		if err := execute(ctx, "DROP PUBLICATION "+pub); err != nil {
			t.Error(err)
		}
	}()
	report, err := r.reconcile(r.builder("CREATE TABLE t (id serial)", core.DefaultPolicy()))
	if err != nil || report.Outcome != core.OutcomeUpToDate || len(report.Unexpected) != 0 {
		t.Errorf("report = %v %v, want nothing to do and nothing unexpected", report, err)
	}
}

// A dump has to load on the version it came from: PostgreSQL 14 and 15 have no
// STORAGE in CREATE TABLE.
func TestDumpKeepsColumnStorage(t *testing.T) {
	r := newChangeRun(t)
	script := "CREATE TABLE t (id int, body text COMPRESSION pglz);" +
		" ALTER TABLE t ALTER COLUMN body SET STORAGE EXTERNAL"
	r.converges(script, core.DefaultPolicy())
	built, err := r.builder(script, core.DefaultPolicy()).Build()
	if err != nil {
		t.Fatal(err)
	}
	dump, err := built.Dump(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	copied := newChangeRun(t)
	copied.converges(dump, core.DefaultPolicy())
	copied.wantValue("e", "SELECT attstorage::text FROM pg_attribute"+
		" WHERE attrelid = '$ns.t'::regclass AND attname = 'body'")
}

func TestDumpKeepsPartitioning(t *testing.T) {
	r := newChangeRun(t)
	script := "CREATE TABLE p (id int, d int) PARTITION BY RANGE (id);" +
		" CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (10)"
	r.converges(script, core.DefaultPolicy())
	built, err := r.builder(script, core.DefaultPolicy()).Build()
	if err != nil {
		t.Fatal(err)
	}
	dump, err := built.Dump(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	copied := newChangeRun(t)
	copied.converges(dump, core.DefaultPolicy())
	copied.wantValue("p", "SELECT relkind::text FROM pg_class WHERE oid = '$ns.p'::regclass")
}

func TestDumpKeepsRevokedAndDefaultPrivileges(t *testing.T) {
	r := newChangeRun(t)
	r.setup("CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1';" +
		" REVOKE EXECUTE ON FUNCTION f() FROM PUBLIC; CREATE TYPE e AS ENUM ('a');" +
		" REVOKE USAGE ON TYPE e FROM PUBLIC; CREATE TABLE t (a int);" +
		" GRANT SELECT ON t TO PUBLIC; REVOKE SELECT ON t FROM PUBLIC;" +
		" ALTER DEFAULT PRIVILEGES IN SCHEMA " + quoteID(t, postgresql.Dialect{}, r.ns) +
		" GRANT SELECT ON TABLES TO PUBLIC")
	built, err := r.builder("", core.DefaultPolicy()).Build()
	if err != nil {
		t.Fatal(err)
	}
	dump, err := built.Dump(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`REVOKE EXECUTE ON FUNCTION .*f"?\(\) FROM PUBLIC`, `REVOKE USAGE ON TYPE .* FROM PUBLIC`,
		`REVOKE ALL PRIVILEGES ON .*"t" FROM PUBLIC`, `ALTER DEFAULT PRIVILEGES .* GRANT SELECT ON TABLES TO PUBLIC`} {
		if !regexp.MustCompile(want).MatchString(dump) {
			t.Errorf("dump lacks %s", want)
		}
	}
	if strings.Contains(dump, "-- unsupported") {
		t.Error("dump has unsupported objects")
	}
	if t.Failed() {
		t.Fatal(dump)
	}
	again, err := r.builder(dump, core.DefaultPolicy()).Build()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := again.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Differences) != 0 {
		t.Errorf("differences = %v", plan.Differences)
	}
}

func TestExtensionIsCreatedBeforeWhatUsesIt(t *testing.T) {
	db := createDatabase(t, "feat_ext")
	db.mustExecute(t, "CREATE SCHEMA n")
	r, err := core.NewBuilder().DataSource(db.dataSource()).Namespace("n").Dialect(postgresql.Dialect{}).
		DesiredState(core.DesiredStateOfScript("CREATE EXTENSION IF NOT EXISTS citext SCHEMA ${namespace};" +
			" CREATE DOMAIN d AS citext; CREATE TABLE t (a d, b citext[]);" +
			" CREATE VIEW v AS SELECT 'x'::citext AS c")).Build()
	if err != nil {
		t.Fatal(err)
	}
	mustReconcile(t, r, core.OutcomeReconciled)
}

func TestDependencyEdges(t *testing.T) {
	db := createDatabase(t, "ext_edges")
	extension := model.ObjectId{Kind: model.KindExtension, Name: "extension:seg"}
	for i, c := range []struct {
		script string
		from   model.ObjectId
		to     model.ObjectId
	}{
		{"CREATE TYPE pair AS (a int, b int); " +
			"CREATE FUNCTION pair_from(internal) RETURNS internal LANGUAGE internal IMMUTABLE AS 'textin'; " +
			"CREATE TRANSFORM FOR pair LANGUAGE plpgsql (FROM SQL WITH FUNCTION pair_from(internal))",
			model.ObjectId{Kind: model.KindTransform, Name: "pair/plpgsql"},
			model.ObjectId{Kind: model.KindRoutine, Name: "pair_from(internal)"}},
		{"CREATE TABLE x (s seg)", model.ObjectId{Kind: model.KindColumn, Name: "s", Parent: "x"}, extension},
		{"CREATE TABLE x (s seg)", model.ObjectId{Kind: model.KindTable, Name: "x"}, extension},
		{"CREATE TABLE x (s seg[])", model.ObjectId{Kind: model.KindColumn, Name: "s", Parent: "x"}, extension},
		{"CREATE TABLE x (b boolean DEFAULT seg_lt('1', '2'))", model.ObjectId{Kind: model.KindTable, Name: "x"}, extension},
		{"CREATE VIEW x AS SELECT '1'::seg AS s", model.ObjectId{Kind: model.KindView, Name: "x"}, extension},
		{"CREATE FUNCTION x(seg) RETURNS int LANGUAGE sql AS 'SELECT 1'", model.ObjectId{Kind: model.KindRoutine, Name: "x(seg)"}, extension},
		{"CREATE DOMAIN x AS seg", model.ObjectId{Kind: model.KindDomain, Name: "x"}, extension},
		{"CREATE DOMAIN x AS text CHECK (seg_lt(VALUE::seg, '2'))", model.ObjectId{Kind: model.KindDomain, Name: "x"}, extension},
		{"CREATE TYPE x AS (s seg)", model.ObjectId{Kind: model.KindType, Name: "x"}, extension},
		{"CREATE TABLE y (s seg); CREATE INDEX x ON y USING gist (s)", model.ObjectId{Kind: model.KindIndex, Name: "x", Parent: "y"}, extension},
		{"CREATE TABLE y (s seg, CONSTRAINT x CHECK (s <> '1'))", model.ObjectId{Kind: model.KindCheck, Name: "x", Parent: "y"}, extension},
		{"CREATE TABLE y (s text); CREATE POLICY x ON y USING (s::seg <> '1')", model.ObjectId{Kind: model.KindPolicy, Name: "x", Parent: "y"}, extension},
	} {
		ns := fmt.Sprintf("e%d", i)
		db.mustExecute(t, "CREATE SCHEMA "+ns+"; SET search_path = "+ns+"; CREATE EXTENSION seg; "+c.script+"; RESET search_path")
		conn, err := db.dataSource().Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.SetAutoCommit(context.Background(), false); err != nil {
			t.Fatal(err)
		}
		snapshot, err := postgresql.Dialect{}.ReadSnapshot(context.Background(), conn, ns)
		conn.Rollback(context.Background())
		conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		object, ok := snapshot.Object(c.from)
		if !ok || !object.DependsOn.Has(c.to) {
			t.Errorf("%s: %s (found: %t) has no edge to %s", c.script, c.from, ok, c.to)
		}
		db.mustExecute(t, "DROP SCHEMA "+ns+" CASCADE")
	}
}

func TestTextSearchMappingReadsTheSameUnderEveryQueryPlan(t *testing.T) {
	db := createDatabase(t, "ts_order")
	db.mustExecute(t, "CREATE SCHEMA e; SET search_path = e; "+
		"CREATE TEXT SEARCH CONFIGURATION c (PARSER = pg_catalog.default); "+
		"ALTER TEXT SEARCH CONFIGURATION c ADD MAPPING FOR word WITH simple, english_stem; "+
		"ALTER TEXT SEARCH CONFIGURATION c ADD MAPPING FOR asciiword WITH simple; RESET search_path")
	ctx := context.Background()
	read := func(settings ...string) string {
		conn, err := db.dataSource().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetAutoCommit(ctx, false); err != nil {
			t.Fatal(err)
		}
		defer conn.Rollback(ctx)
		for _, setting := range settings {
			if _, err := conn.ExecContext(ctx, "SET LOCAL "+setting+" = off"); err != nil {
				t.Fatal(err)
			}
		}
		snapshot, err := postgresql.Dialect{}.ReadSnapshot(ctx, conn, "e")
		if err != nil {
			t.Fatal(err)
		}
		object, _ := snapshot.Object(model.ObjectId{Kind: model.KindTextSearchConfiguration, Name: "c"})
		return fmt.Sprint(object.Definition)
	}
	if table, index := read("enable_indexscan", "enable_bitmapscan", "enable_nestloop"), read("enable_seqscan"); table != index {
		t.Errorf("read %s from the table, but %s through the index", table, index)
	}
}
