package postgresql_test

import (
	"os"
	"strings"
	"testing"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
)

// TestMigrationFixture runs the shared migrations in
// java/fixtures/migrations/postgresql.sql.
func TestMigrationFixture(t *testing.T) {
	requireDB(t)
	text, err := os.ReadFile("../../java/fixtures/migrations/postgresql.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range strings.Split(string(text), "\n-- case: ")[1:] {
		head, rest, _ := strings.Cut(block, "\n-- actual\n")
		name, flags, _ := strings.Cut(head, "\n-- flags: ")
		actual, desired, ok := strings.Cut(rest, "\n-- desired\n")
		if !ok {
			t.Fatalf("malformed case %q", name)
		}
		t.Run(name, func(t *testing.T) {
			r := newChangeRun(t)
			r.setup(strings.TrimRight(strings.TrimSpace(actual), ";"))
			unsupported := core.DecisionFail
			if strings.Contains(flags, "unsupported") {
				unsupported = core.DecisionReport
			}
			policy, err := approveAll().WithPrune(true).WithUnsupported(unsupported)
			if err != nil {
				t.Fatal(err)
			}
			b := func() *core.Builder {
				return r.builder(desired, policy).ConcurrentIndexes(strings.Contains(flags, "concurrent"))
			}
			report, err := r.reconcile(b())
			if err != nil {
				t.Fatal(err)
			}
			if report.Outcome != core.OutcomeReconciled {
				t.Fatalf("outcome = %s, want RECONCILED", report.Outcome)
			}
			again, err := r.reconcile(b())
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range again.Plan.Changes {
				t.Errorf("second run still wants %s: %s", c.Target, sqlOf(c))
			}
		})
	}
}
