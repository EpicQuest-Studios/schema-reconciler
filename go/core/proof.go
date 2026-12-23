package reconciler

import (
	"slices"
	"time"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
)

// ProofOptions says what a proof runs on (spec 5.9): ProofOfSeed or
// ProofOfSchema. Prove refuses the zero value, so that a seed that got lost on
// the way cannot turn into a proof of the schema alone.
type ProofOptions struct {
	seed        *string
	set         bool
	hooksInSeed []string
}

// ProofOfSeed proves the schema and the rows that a SQL script inserts. It runs
// against the schema as it is before the plan, with ${namespace} or unqualified
// names.
func ProofOfSeed(script string) ProofOptions {
	return ProofOptions{seed: &script, set: true}
}

// ProofOfSchema proves only the schema: nothing is said about rows.
func ProofOfSchema() ProofOptions { return ProofOptions{set: true} }

// WithHooksInSeed names the hooks whose effect the seeded rows already show.
// Hooks do not run in a proof, so one the plan may depend on fails it unless it
// is named here.
func (o ProofOptions) WithHooksInSeed(ids ...string) ProofOptions {
	o.hooksInSeed = append(slices.Clone(o.hooksInSeed), ids...)
	return o
}

// RowEffect is what happened to seeded rows or values (spec 5.9).
type RowEffect int

const (
	RowsLost RowEffect = iota
	RowsChanged
	RowsAdded
)

func (e RowEffect) String() string {
	switch e {
	case RowsLost:
		return "LOST"
	case RowsChanged:
		return "CHANGED"
	case RowsAdded:
		return "ADDED"
	default:
		return "UNKNOWN"
	}
}

// ProvenTable is one table of the copy, under the name it has after the plan.
type ProvenTable struct {
	Table      model.ObjectId
	RowsBefore int
	// RowsAfter is 0 when the plan dropped the table.
	RowsAfter int
	Dropped   bool
}

// RowLoss counts seeded rows of a table, or values of a column, that the plan
// did not keep.
type RowLoss struct {
	Object model.ObjectId
	Effect RowEffect
	// Count is the number of rows of a table, or of values of a column.
	Count int
	// Planned: a destructive change of the plan explains it.
	Planned bool
	// Approved: the policy approves that change by its code or its object.
	Approved bool
	// ApprovalCode is the code of that change, or empty.
	ApprovalCode string
}

// ProofReport is the result of Prove (spec 3.5, 5.9). It holds counts, never
// values.
type ProofReport struct {
	// Result says how the plan ran on the copy.
	Result ReconcileReport
	// Seeded: rows were checked, not only the schema.
	Seeded bool
	Tables []ProvenTable
	Losses []RowLoss
	// HooksNotRun are the registered hooks: none of them ran, so none is proven.
	HooksNotRun []string
	Elapsed     time.Duration
}
