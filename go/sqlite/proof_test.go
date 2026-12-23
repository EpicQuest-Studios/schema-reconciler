package sqlite_test

// proof_test.go — what Prove finds on SQLite beyond the shared scenarios: type
// conversions, rebuilds and files (spec 5.9, D.7).

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	sqlite "github.com/EpicQuest-Studios/schema-reconciler/go/sqlite"
)

const proofTable = "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT)"

func openDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// proveOn proves the plan from the old schema to the new one.
func proveOn(t *testing.T, scratch *sql.DB, old, script string, options core.ProofOptions) (core.ProofReport, error) {
	t.Helper()
	target := openFileDB(t)
	mustExec(t, target, old)
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(target)).ScratchDataSource(sqlite.NewDB(scratch)).
		Namespace("main").Dialect(sqlite.New()).
		Policy(core.DefaultPolicy().WithPrune(true).WithDestructive(core.DecisionApply)).
		DesiredState(core.DesiredStateOfScript(script)).Build()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return r.ProveJSON(context.Background(), string(plan.ToJSON()), options)
}

func proveSeeded(t *testing.T, old, script, seed string) (core.ProofReport, error) {
	t.Helper()
	return proveOn(t, openDB(t, ":memory:"), old, script, core.ProofOfSeed(seed))
}

func proofRefused(t *testing.T, err, kind error, message string) {
	t.Helper()
	if !errors.Is(err, kind) || !regexp.MustCompile(message).MatchString(err.Error()) {
		t.Errorf("err = %v, want %T matching %s", err, kind, message)
	}
}

func TestProofFailsOnATypeConversionOnlyWhenItChangesAValue(t *testing.T) {
	const script = "CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER)"
	_, err := proveSeeded(t, proofTable, script, "INSERT INTO t VALUES (1, '007'), (2, '42'), (3, NULL)")
	proofRefused(t, err, core.ErrProof, `COLUMN t\.a: 1 value changed as planned, but not approved by name`)
	_, err = proveSeeded(t, proofTable, script, "INSERT INTO t VALUES (1, '12345678901234567890')")
	proofRefused(t, err, core.ErrProof, `COLUMN t\.a: 1 value changed`)
	report, err := proveSeeded(t, proofTable, script, "INSERT INTO t VALUES (1, '7'), (2, 'x')")
	if err != nil || len(report.Losses) != 0 {
		t.Errorf("losses = %+v, err = %v", report.Losses, err)
	}
}

func TestProofFailsOnRowsThatDoNotFitTheNewSchema(t *testing.T) {
	_, err := proveSeeded(t, proofTable, "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT NOT NULL)",
		"INSERT INTO t VALUES (1, NULL)")
	proofRefused(t, err, core.ErrProof, `failed on the copy at \w+ (TABLE t|COLUMN t\.a): .*constraint failed`)
	_, err = proveSeeded(t, proofTable, proofTable+"; CREATE UNIQUE INDEX u ON t(a)",
		"INSERT INTO t VALUES (1, 'x'), (2, 'x')")
	proofRefused(t, err, core.ErrProof, `failed on the copy at CREATE INDEX t\.u: `)
}

func TestProofEveryStorageClassSurvivesARebuild(t *testing.T) {
	report, err := proveSeeded(t, "CREATE TABLE t(a, b VARCHAR(5), g AS (a || b));"+
		" CREATE TABLE w(k TEXT PRIMARY KEY, v BLOB) WITHOUT ROWID",
		"CREATE TABLE t(a, b VARCHAR(9), g AS (a || b), CHECK (b <> ''));"+
			" CREATE TABLE w(k TEXT PRIMARY KEY, v BLOB, CHECK (k <> '')) WITHOUT ROWID",
		"INSERT INTO t(a, b) VALUES (x'00ff', 'é'), (1.5, NULL), (9007199254740993, 'x'), ('', 'y');"+
			" INSERT INTO w VALUES ('k', x'')")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Losses) != 0 || len(report.Tables) != 2 || report.Tables[0].Table.Name != "t" ||
		report.Tables[0].RowsBefore != 4 || report.Tables[0].RowsAfter != 4 || report.Tables[1].RowsAfter != 1 {
		t.Errorf("report = %+v", report)
	}
}

func TestProofCopiesASchemaWithVirtualTables(t *testing.T) {
	const virtual = "; CREATE VIRTUAL TABLE f USING fts5(a, content='t', content_rowid='id');" +
		" CREATE VIRTUAL TABLE r USING rtree(id, x0, x1)"
	report, err := proveSeeded(t, proofTable+virtual, strings.Replace(proofTable, "a TEXT", "a TEXT, n INT", 1)+virtual,
		"INSERT INTO t VALUES (1, 'x')")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Result.Applied) != 1 {
		t.Errorf("applied = %+v", report.Result.Applied)
	}
}

func TestProofScratchFile(t *testing.T) {
	name := "file:" + filepath.Join(t.TempDir(), "scratch.db")
	scratch := openDB(t, name)
	const more = "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, a TEXT, n INT); CREATE VIEW v AS SELECT a FROM t"
	old := strings.Replace(more, ", n INT", "", 1)
	for range 2 {
		if _, err := proveOn(t, scratch, old, more, core.ProofOfSeed("INSERT INTO t(a) VALUES ('x')")); err != nil {
			t.Fatal(err)
		}
	}
	_, err := proveOn(t, scratch, old, more, core.ProofOfSeed("INSERT INTO nothing VALUES (1)"))
	proofRefused(t, err, core.ErrProof, "seed script failed")
	if n := queryInt(t, scratch, "SELECT count(*) FROM sqlite_schema WHERE name NOT LIKE 'sqlite%'"); n != 0 {
		t.Errorf("%d objects left", n)
	}

	mustExec(t, scratch, "CREATE TABLE mine(x)", "INSERT INTO mine VALUES (1)")
	_, err = proveOn(t, scratch, proofTable, proofTable, core.ProofOfSchema())
	proofRefused(t, err, core.ErrConfiguration,
		`the scratch database already holds 1 object \(table mine\); prove\(\) needs an empty one`)
	if n := queryInt(t, scratch, "SELECT count(*) FROM mine"); n != 1 {
		t.Errorf("%d rows left in mine", n)
	}

	same, err := core.NewBuilder().DataSource(sqlite.NewDB(scratch)).ScratchDataSource(sqlite.NewDB(openDB(t, name))).
		Namespace("main").Dialect(sqlite.New()).DesiredState(core.DesiredStateOfScript("CREATE TABLE mine(x)")).Build()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := same.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = same.Prove(context.Background(), plan, core.ProofOfSchema())
	proofRefused(t, err, core.ErrConfiguration, "scratchDataSource points to the same database as the target")
}

func TestProofWaitsForNoOtherConnectionForever(t *testing.T) {
	name := "file:" + filepath.Join(t.TempDir(), "scratch.db")
	holder, err := openDB(t, name).Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	_, err = proveOn(t, openDB(t, name), proofTable, proofTable, core.ProofOfSchema())
	proofRefused(t, err, core.ErrConfiguration, "the scratch database is in use by another connection")
}

func TestDumpLeavesOutTheInternalTablesOfVirtualTables(t *testing.T) {
	db := openFileDB(t)
	mustExec(t, db, "CREATE VIRTUAL TABLE f USING fts5(a)")
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript("")).Build()
	if err != nil {
		t.Fatal(err)
	}
	dump, err := r.Dump(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	created := slices.DeleteFunc(strings.Split(dump, "\n"), func(line string) bool {
		return !strings.HasPrefix(line, "CREATE")
	})
	if len(created) != 1 {
		t.Errorf("dump = %s", dump)
	}
}
