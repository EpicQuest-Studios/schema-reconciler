package sqlite_test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	sqlite "github.com/EpicQuest-Studios/schema-reconciler/go/sqlite"
)

var (
	fixtureRename = regexp.MustCompile(`^-- rename: (\S+) (\S+) -> (\S+)$`)
	fixtureCheck  = regexp.MustCompile(`^-- check: (.*) => (.*)$`)
)

func fixtureID(t *testing.T, kind, name string) model.ObjectId {
	t.Helper()
	k, err := model.ParseObjectKind(kind)
	if err != nil {
		t.Fatal(err)
	}
	id := model.ObjectId{Kind: k, Name: name}
	if parent, child, ok := strings.Cut(name, "."); ok {
		id.Name, id.Parent = child, parent
	}
	return id
}

// TestMigrationFixture runs the shared migrations in
// java/fixtures/migrations/sqlite.sql: each starts at "actual" and must
// converge on "desired".
func TestMigrationFixture(t *testing.T) {
	text, err := os.ReadFile("../../java/fixtures/migrations/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := applyAll().WithPrune(true).WithUnsupported(core.DecisionFail)
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range strings.Split(string(text), "\n-- case: ")[1:] {
		head, rest, _ := strings.Cut(block, "\n-- actual\n")
		actual, desired, ok := strings.Cut(rest+"\n", "\n-- desired\n")
		lines := strings.Split(head, "\n")
		if !ok {
			t.Fatalf("malformed case %q", lines[0])
		}
		t.Run(lines[0], func(t *testing.T) {
			db := openFileDB(t)
			mustExec(t, db, actual)
			run := func() core.ReconcileReport {
				b := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").
					Dialect(sqlite.New()).DesiredState(core.DesiredStateOfScript(desired)).
					Policy(policy)
				for _, line := range lines {
					if m := fixtureRename.FindStringSubmatch(line); m != nil {
						b.Rename(fixtureID(t, m[1], m[2]), fixtureID(t, m[1], m[3]))
					}
				}
				r, err := b.Build()
				if err != nil {
					t.Fatal(err)
				}
				report, err := r.Reconcile(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				return report
			}
			if report := run(); report.Outcome != core.OutcomeReconciled {
				t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
			}
			for _, c := range run().Applied {
				t.Errorf("second run still applied %s: %s", c.Target, c.Reason)
			}
			for _, line := range lines {
				if m := fixtureCheck.FindStringSubmatch(line); m != nil {
					var got any
					if err := db.QueryRow(m[1]).Scan(&got); err != nil {
						t.Fatal(err)
					}
					if fmt.Sprint(got) != m[2] {
						t.Errorf("%s = %v, want %s", m[1], got, m[2])
					}
				}
			}
		})
	}
}

func fixturePlan(t *testing.T, actual, desired string) *model.ReconcilePlan {
	t.Helper()
	db := openFileDB(t)
	mustExec(t, db, actual)
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").
		Dialect(sqlite.New()).DesiredState(core.DesiredStateOfScript(desired)).Policy(applyAll().WithPrune(true)).Build()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestSharedSchemaHasTheSharedFingerprint(t *testing.T) {
	schema, err := os.ReadFile("../../java/fixtures/fingerprint/sqlite-schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../../java/fixtures/fingerprint/sqlite-expected.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := fixturePlan(t, "", string(schema)).DesiredFingerprint; got != strings.TrimSpace(string(want)) {
		t.Errorf("fingerprint = %s, want %s", got, want)
	}
}

func TestRebuildCopiesTheColumnsInNameOrder(t *testing.T) {
	plan := fixturePlan(t, "CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT)",
		"CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER)")
	if !strings.Contains(plan.ToSQL(), `("a", "id") SELECT "a", "id"`) {
		t.Errorf("plan:\n%s", plan.ToSQL())
	}
	plan = fixturePlan(t, "CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT)",
		"CREATE TABLE t (d INTEGER, c INTEGER)")
	if !strings.HasSuffix(plan.Changes[0].Reason, "drops column a, id)") ||
		!strings.Contains(plan.ToSQL(), `(rowid) SELECT rowid FROM`) {
		t.Errorf("reason %q, plan:\n%s", plan.Changes[0].Reason, plan.ToSQL())
	}
}

func TestSavedPlanWithARenameAndARebuildKeepsTheData(t *testing.T) {
	db := openFileDB(t)
	mustExec(t, db, "CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT, b TEXT);"+
		" INSERT INTO t VALUES (1, 'kept', '7')")
	// approves rebuilding the table, not dropping a column
	policy, err := core.DefaultPolicy().WithDestructiveCategory("table:alter", core.DecisionApply)
	if err != nil {
		t.Fatal(err)
	}
	build := func() *core.SchemaReconciler {
		r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").
			Dialect(sqlite.New()).Policy(policy).
			Rename(fixtureID(t, "COLUMN", "t.a"), fixtureID(t, "COLUMN", "t.c")).
			DesiredState(core.DesiredStateOfScript(
				"CREATE TABLE t (id INTEGER PRIMARY KEY, c TEXT, b INTEGER)")).Build()
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	plan, err := build().Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := build().ApplyJSON(context.Background(), string(plan.ToJSON())); err != nil {
		t.Fatal(err)
	}
	var c string
	var b int
	if err := db.QueryRow("SELECT c, b FROM t WHERE id = 1").Scan(&c, &b); err != nil {
		t.Fatal(err)
	}
	if c != "kept" || b != 7 {
		t.Errorf("row = %q, %d", c, b)
	}
}
