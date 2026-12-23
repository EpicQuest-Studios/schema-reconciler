package reconciler

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// seededTable is a table of the copy with its rows, in snapshot order.
type seededTable struct {
	name string
	rows spi.TableRows
}

// rowComparison compares the seeded rows before and after a plan, and says
// which change explains each loss (spec 5.9). Rows have no identity here: a
// table is a bag of rows, so a loss is a count and never an accusation of one
// row.
type rowComparison struct {
	dialect spi.Dialect
	policy  ReconcilePolicy
	built   *builtPlan
	// destructive are the applied changes that can lose data
	destructive     []model.PlannedChange
	actual, desired model.SchemaSnapshot
}

type foundLoss struct {
	object model.ObjectId
	effect RowEffect
	count  int
}

func newRowComparison(d spi.Dialect, policy ReconcilePolicy, built *builtPlan,
	applied []model.PlannedChange, actual, desired model.SchemaSnapshot) *rowComparison {
	c := &rowComparison{dialect: d, policy: policy, built: built, actual: actual, desired: desired}
	for _, change := range applied {
		if change.Safety == model.SafetyDestructive {
			c.destructive = append(c.destructive, change)
		}
	}
	return c
}

func (c *rowComparison) compare(before, after []seededTable) ([]ProvenTable, []RowLoss) {
	var tables []ProvenTable
	var losses []RowLoss
	for _, old := range before {
		table := c.renamed(model.ObjectId{Kind: model.KindTable, Name: old.name})
		proven := ProvenTable{Table: table, RowsBefore: len(old.rows.Rows), Dropped: true}
		var left spi.TableRows
		for _, now := range after {
			if now.name == table.Name {
				left = now.rows
				proven.RowsAfter, proven.Dropped = len(left.Rows), false
			}
		}
		tables = append(tables, proven)
		for _, found := range c.compareTable(old.name, table, old.rows, left) {
			losses = append(losses, c.explained(old.name, found))
		}
	}
	return tables, losses
}

func (c *rowComparison) compareTable(old string, table model.ObjectId, before, after spi.TableRows) []foundLoss {
	var found []foundLoss
	if difference := len(before.Rows) - len(after.Rows); difference > 0 {
		found = append(found, foundLoss{table, RowsLost, difference})
	} else if difference < 0 {
		found = append(found, foundLoss{table, RowsAdded, -difference})
	}
	if len(before.Rows) == 0 || len(after.Rows) == 0 {
		return found
	}
	var kept, keptNow []int
	for was, column := range before.Columns {
		now := c.renamed(model.ObjectId{Kind: model.KindColumn, Name: column, Parent: old}).Name
		object := model.ObjectId{Kind: model.KindColumn, Name: now, Parent: table.Name}
		at := slices.Index(after.Columns, now)
		if at < 0 {
			values := 0
			for _, row := range before.Rows {
				if row[was] != nil {
					values++
				}
			}
			if values > 0 {
				found = append(found, foundLoss{object, RowsLost, values})
			}
			continue
		}
		if count := changedRows(before, []int{was}, after, []int{at}); count > 0 {
			found = append(found, foundLoss{object, RowsChanged, count})
		} else {
			kept = append(kept, was)
			keptNow = append(keptNow, at)
		}
	}
	// values that all survived may still have moved to another row
	if count := changedRows(before, kept, after, keptNow); count > 0 {
		found = append(found, foundLoss{table, RowsChanged, count})
	}
	return found
}

// renamed returns the id an object of the actual snapshot has once the renames
// ran.
func (c *rowComparison) renamed(id model.ObjectId) model.ObjectId {
	table := ""
	if id.Parent != "" {
		table = c.renamed(model.ObjectId{Kind: model.KindTable, Name: id.Parent}).Name
	}
	for _, hint := range c.built.renames {
		if hint.From.Kind == id.Kind && hint.From.Name == id.Name &&
			(hint.From.Parent == id.Parent || hint.From.Parent == table) {
			return hint.To
		}
	}
	return model.ObjectId{Kind: id.Kind, Name: id.Name, Parent: table}
}

func (c *rowComparison) explained(oldTable string, found foundLoss) RowLoss {
	loss := RowLoss{Object: found.object, Effect: found.effect, Count: found.count}
	if change := c.cause(oldTable, found); change != nil {
		loss.Planned = true
		loss.Approved = c.approvedByName(*change, found.object)
		loss.ApprovalCode = change.ApprovalCode
	}
	return loss
}

// cause finds the destructive change that accounts for a loss, or nil.
func (c *rowComparison) cause(oldTable string, found foundLoss) *model.PlannedChange {
	if found.effect == RowsAdded {
		return nil
	}
	object := found.object
	tableName := object.Name
	if object.Parent != "" {
		tableName = object.Parent
	}
	drop := c.firstDestructive(func(change model.PlannedChange) bool {
		return change.Action == model.ChangeDrop && change.Target.Kind == model.KindTable &&
			change.Target.Name == tableName
	})
	if drop == nil && object.Kind == model.KindTable && found.effect == RowsLost {
		return c.partitionDrop(oldTable)
	}
	if drop != nil || object.Kind == model.KindTable {
		return drop
	}
	// a rebuild copies every column, so it explains only those it converts or drops
	for id, was := range c.actual.Objects {
		if id.Kind != model.KindColumn || id.Parent != oldTable || c.renamed(id) != object {
			continue
		}
		if wanted, ok := c.desired.Object(object); ok && wanted.Definition == was.Definition {
			return nil
		}
		return c.firstDestructive(func(change model.PlannedChange) bool {
			_, covered := c.built.coveredByParent[change.Target][object]
			return covered || change.Target == object
		})
	}
	return nil
}

// partitionDrop finds a dropped partition, which takes its rows out of the
// partitioned table.
func (c *rowComparison) partitionDrop(table string) *model.PlannedChange {
	parents := map[string]string{}
	for id := range c.actual.Objects {
		if id.Kind == model.KindPartition {
			parents[id.Name] = id.Parent
		}
	}
	return c.firstDestructive(func(change model.PlannedChange) bool {
		if change.Action != model.ChangeDrop || change.Target.Kind != model.KindPartition {
			return false
		}
		name := change.Target.Name
		for parent, ok := parents[name]; ok; parent, ok = parents[name] {
			name = parent
		}
		return name == table
	})
}

func (c *rowComparison) firstDestructive(matches func(model.PlannedChange) bool) *model.PlannedChange {
	if i := slices.IndexFunc(c.destructive, matches); i >= 0 {
		return &c.destructive[i]
	}
	return nil
}

// approvedByName: approval of the kind, or of everything, does not count.
func (c *rowComparison) approvedByName(change model.PlannedChange, object model.ObjectId) bool {
	return c.policy.approves(change) ||
		c.policy.destructiveObjects[spi.ApprovalTarget(c.dialect, change)] == DecisionApply ||
		c.policy.destructiveObjects[object] == DecisionApply
}

// changesHooksMayServe returns the changes a hook may have to prepare: those
// that can lose data, and new constraints and indexes on an existing table,
// which can fail on its rows.
func changesHooksMayServe(applying []model.PlannedChange, actual, desired model.SchemaSnapshot,
	renames []model.RenameHint) []model.PlannedChange {
	existing := map[string]bool{}
	for id := range actual.Objects {
		if id.Kind == model.KindTable || id.Kind == model.KindPartition {
			name := id.Name
			for _, hint := range renames {
				if hint.From == id {
					name = hint.To.Name
				}
			}
			existing[name] = true
		}
	}
	var out []model.PlannedChange
	for _, change := range applying {
		if change.Safety == model.SafetyDestructive ||
			change.Action == model.ChangeCreate && checkedOnRows(change.Target, desired, existing) {
			out = append(out, change)
		}
	}
	return out
}

func checkedOnRows(id model.ObjectId, desired model.SchemaSnapshot, existing map[string]bool) bool {
	switch id.Kind {
	case model.KindPrimaryKey, model.KindUnique, model.KindForeignKey, model.KindCheck,
		model.KindExclusion, model.KindIndex:
	default:
		return false
	}
	if id.Parent != "" {
		return existing[id.Parent]
	}
	object, _ := desired.Object(id)
	for on := range object.DependsOn {
		if existing[on.Name] {
			return true
		}
	}
	return false
}

// describeLoss is one line of the error message: what happened, how often, and
// what would allow it.
func describeLoss(loss RowLoss) string {
	unit := "row"
	if loss.Object.Kind == model.KindColumn {
		unit = "value"
	}
	if loss.Count != 1 {
		unit += "s"
	}
	what := fmt.Sprintf("%s: %d %s %s", loss.Object, loss.Count, unit, strings.ToLower(loss.Effect.String()))
	if !loss.Planned {
		return what + ", and no approved change explains it"
	}
	what += " as planned, but not approved by name"
	if loss.ApprovalCode != "" {
		what += " (approval code " + loss.ApprovalCode + ")"
	}
	if loss.Effect == RowsLost {
		what += "; if it was renamed, add a rename hint"
	}
	return what
}

// changedRows counts how many rows of one bag, reduced to the given columns,
// have no counterpart in the other, not counting a difference in size.
func changedRows(before spi.TableRows, was []int, after spi.TableRows, now []int) int {
	counts := map[string]int{}
	for _, row := range before.Rows {
		counts[rowText(row, was)]++
	}
	common := 0
	for _, row := range after.Rows {
		if entry := rowText(row, now); counts[entry] > 0 {
			counts[entry]--
			common++
		}
	}
	return min(len(before.Rows), len(after.Rows)) - common
}

// rowText writes values as one unambiguous text: each with its length, NULL
// without one.
func rowText(row []*string, columns []int) string {
	var out strings.Builder
	for _, column := range columns {
		if value := row[column]; value == nil {
			out.WriteString("-")
		} else {
			out.WriteString(strconv.Itoa(len(*value)) + ":" + *value)
		}
	}
	return out.String()
}
