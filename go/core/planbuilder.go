package reconciler

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// builtPlan is the result of plan building: the plan plus covered-child
// expectations per parent.
// coverage is what each change also settles: the definition expected of an
// object, or nil when it must be gone.
type coverage map[model.ObjectId]map[model.ObjectId]*model.Definition

func (c coverage) set(parent, child model.ObjectId, expected *model.Definition) {
	m := c[parent]
	if m == nil {
		m = map[model.ObjectId]*model.Definition{}
		c[parent] = m
	}
	m[child] = expected
}

// definitionIn returns the definition of an object, or nil.
func definitionIn(snapshot model.SchemaSnapshot, id model.ObjectId) *model.Definition {
	if object, ok := snapshot.Objects[id]; ok {
		return &object.Definition
	}
	return nil
}

func contains(snapshot model.SchemaSnapshot, id model.ObjectId) bool {
	_, ok := snapshot.Objects[id]
	return ok
}

// isActiveRename reports whether a hint applies: from exists in the actual
// snapshot, to does not, to is desired and from is not.
func isActiveRename(hint model.RenameHint, actual, desired model.SchemaSnapshot) bool {
	return contains(actual, hint.From) && !contains(actual, hint.To) &&
		contains(desired, hint.To) && !contains(desired, hint.From)
}

// compoundCoverage tells what a dialect's compound changes settle besides
// their target. The dialect sees the names the rename hints leave behind;
// objects outside the desired state come back under the id the actual snapshot
// has.
func compoundCoverage(d spi.Dialect, desired, before model.SchemaSnapshot,
	renames []model.RenameHint) func(model.PlannedChange) []model.ObjectId {
	actual := spi.RenamedSnapshot(before, renames)
	oldIDs := make(map[model.ObjectId]model.ObjectId, len(before.Objects))
	for id := range before.Objects {
		oldIDs[spi.RenamedID(id, renames)] = id
	}
	return func(change model.PlannedChange) []model.ObjectId {
		out := slices.Clone(spi.CoveredByCompoundChange(d, change, desired, actual))
		for i, id := range out {
			if old, ok := oldIDs[id]; ok && !contains(desired, id) {
				out[i] = old
			}
		}
		return out
	}
}

func removeChanges(changes []model.PlannedChange, target model.ObjectId) []model.PlannedChange {
	return slices.DeleteFunc(changes, func(c model.PlannedChange) bool { return c.Target == target })
}

func hasDrop(changes []model.PlannedChange, target model.ObjectId) bool {
	return slices.ContainsFunc(changes, func(c model.PlannedChange) bool {
		return c.Target == target && c.Action == model.ChangeDrop
	})
}

// holdsRows reports the kinds that are altered in place, never rebuilt for a
// dependency.
func holdsRows(kind model.ObjectKind) bool {
	switch kind {
	case model.KindTable, model.KindPartition, model.KindForeignTable, model.KindColumn:
		return true
	}
	return false
}

type builtPlan struct {
	plan            *model.ReconcilePlan
	coveredByParent coverage
	// renames are the renames the plan runs, those of dependent names included
	renames []model.RenameHint
}

// tieCompare breaks topological-order ties per spec 5.8.5: kind ordinal,
// then object-id order, then transactional before non-transactional, then
// action rank (ALTER before CREATE before DROP).
func tieCompare(a, b model.PlannedChange) int {
	if a.Target.Kind != b.Target.Kind {
		return int(a.Target.Kind) - int(b.Target.Kind)
	}
	if c := a.Target.Compare(b.Target); c != 0 {
		return c
	}
	if a.NonTransactional != b.NonTransactional {
		if b.NonTransactional {
			return -1
		}
		return 1
	}
	return actionRank(a.Action) - actionRank(b.Action)
}

// isAnnotation reports the kinds that vanish with the object they describe.
func isAnnotation(kind model.ObjectKind) bool {
	switch kind {
	case model.KindComment, model.KindSecurityLabel, model.KindOwnership, model.KindPrivileges:
		return true
	}
	return false
}

func actionRank(action model.ChangeAction) int {
	switch action {
	case model.ChangeAlter:
		return 0
	case model.ChangeCreate:
		return 1
	default:
		return 2
	}
}

// planBuilder turns differences into an ordered ReconcilePlan: covered-child
// suppression (5.8.4), dependent-rebuild expansion (5.8.2, 5.8.3),
// drop/create pairing (4.4), name-collision detection (5.8.7) and two-phase
// ordering (5.8.5). With prune on, UNEXPECTED objects produce standalone
// DROPs (5.5); with rename hints, matching from/to pairs collapse to an
// ALTER ... RENAME plus a drift fix when the definition moved.
type planBuilder struct {
	dialect         spi.Dialect
	targetNamespace string
	actual          model.SchemaSnapshot
	desired         model.SchemaSnapshot
	prune           bool
	renameHints     []model.RenameHint
	retireTargets   []model.ObjectId
	pruneFilter     ObjectFilter
	options         spi.RenderOptions
	activeHints     []model.RenameHint
	// settledByRename are the differences that the renames settle: the dialect
	// rendered nothing for them.
	settledByRename []model.Difference
	renamedParents  map[string]string
	approvedDrops   model.ObjectSet
	// moved is the actual snapshot under the ids the changes use: a renamed
	// object and what it carries along have their new ids, and children the
	// script does not mention keep their old ones.
	moved model.SchemaSnapshot
	// movedAnnotations are the new ids of moved annotations that the script
	// does not have.
	movedAnnotations map[model.ObjectId]model.ObjectId
}

func newPlanBuilder(d spi.Dialect, targetNamespace string,
	actual, desired model.SchemaSnapshot, prune bool,
	renameHints []model.RenameHint, retireTargets []model.ObjectId,
	pruneFilter ObjectFilter, options spi.RenderOptions) *planBuilder {
	if pruneFilter == nil {
		pruneFilter = func(model.ObjectId) bool { return true }
	}
	return &planBuilder{
		dialect: d, targetNamespace: targetNamespace, actual: actual, moved: actual,
		desired: desired, prune: prune, renameHints: renameHints,
		retireTargets: retireTargets, pruneFilter: pruneFilter,
		options: options, renamedParents: map[string]string{},
	}
}

func (pb *planBuilder) build(differences []model.Difference) (*builtPlan, error) {
	renamed, err := pb.activeRenames()
	if err != nil {
		return nil, err
	}
	// a parent rename carries its same-named children along: their
	// UNEXPECTED(old.x)/MISSING(new.x) pairs are the same object with a
	// moved parent, not a drop+create; a def change still gets a DRIFTED
	// fix on the new id. Children dropped under prune with no desired
	// counterpart render through the NEW parent name — the old one is gone
	// once the rename ran (5.5.1)
	carried := pb.carriedChildren(renamed)
	coveredByParent, err := pb.coverage(differences, carried.newIDs)
	if err != nil {
		return nil, err
	}
	covered := model.NewObjectSet()
	for _, m := range coveredByParent {
		for child := range m {
			covered.Add(child)
		}
	}

	// active rename hints hide the UNEXPECTED(from)/MISSING(to) pair (and
	// the unexpected-column table-shape conflict) behind one RENAME change
	// plus an optional drift fix (5.5.1)
	pb.activeHints = renamed
	for _, hint := range renamed {
		covered.Add(hint.From)
		covered.Add(hint.To)
	}
	for _, d := range differences {
		if d.Type == model.DifferenceDrifted && d.ID.Kind == model.KindTable &&
			pb.sameButForNames(pb.desired.Objects[d.ID], pb.actual.Objects[d.ID], renamed) {
			covered.Add(d.ID)
		}
	}
	// prune: an UNEXPECTED object dropped because another UNEXPECTED object
	// it depends on is dropped needs no DROP of its own — the parent's drop
	// takes it down (indexes and constraints on a dropped table, owned
	// sequences, mirrored annotations)
	retired, err := pb.activeRetireTargets()
	if err != nil {
		return nil, err
	}
	retireSet := model.NewObjectSet()
	for _, id := range retired {
		retireSet.Add(id)
	}
	pruneApproved := pb.pruneApproved(differences, retireSet)
	for moved := range carried.newIDs {
		delete(pruneApproved, moved)
	}
	for from, to := range carried.annotations {
		if pruneApproved.Has(from) {
			pruneApproved.Add(to)
		}
	}
	pb.approvedDrops = pruneApproved
	pruned := pb.suppressedUnexpected(differences, pruneApproved)

	if err := pb.requireHintsForAutomaticNames(carried.newIDs); err != nil {
		return nil, err
	}
	for id := range carried.suppressed {
		covered.Add(id)
	}
	pb.renamedParents = carried.parentNames
	pb.moved = pb.relabelled(carried.newIDs)
	pb.movedAnnotations = carried.annotations

	var changes []model.PlannedChange
	for _, target := range retired {
		if covered.Has(target) || pruned.Has(target) {
			continue
		}
		have := pb.actual.Objects[target]
		rendered, err := pb.renderRetired(model.Difference{
			ID: target, Type: model.DifferenceUnexpected, Actual: &have.Definition,
		})
		if err != nil {
			return nil, err
		}
		changes = append(changes, rendered...)
	}
	for _, d := range differences {
		if covered.Has(d.ID) || pruned.Has(d.ID) {
			continue
		}
		switch {
		case d.Type == model.DifferenceMissing || d.Type == model.DifferenceDrifted:
			rendered, err := pb.render(d)
			if err != nil {
				return nil, err
			}
			changes = append(changes, rendered...)
		case d.Type == model.DifferenceUnexpected && pruneApproved.Has(d.ID) && !retireSet.Has(d.ID):
			rendered, err := pb.render(d)
			if err != nil {
				return nil, err
			}
			if len(rendered) == 0 {
				pruned.Add(d.ID) // nothing to do: another drop removes it
			}
			changes = append(changes, rendered...)
		}
	}
	kept := changes[:0]
	for _, c := range changes {
		if !covered.Has(c.Target) {
			kept = append(kept, c)
		}
	}
	// these may target a renamed table, which is covered
	changes = append(kept, pb.tableShapeConflicts(differences, covered, pruneApproved)...)
	// these target carried children, whose own differences are covered
	for _, drift := range carried.drift {
		rendered, err := pb.render(drift)
		if err != nil {
			return nil, err
		}
		changes = append(changes, rendered...)
	}
	// rename changes arrive after the covered-children splice: they
	// legitimately target to, which covered holds to suppress the MISSING
	// difference — splicing them away with it would silently drop the rename
	var renameChanges []model.PlannedChange
	for _, hint := range renamed {
		early, late, err := pb.renderRename(hint)
		if err != nil {
			return nil, err
		}
		// the ALTER ... RENAME must precede everything else that touches
		// to — a drift recreate's DROP targets the new name, which only
		// exists after the rename ran
		renameChanges = append(renameChanges, early...)
		changes = append(changes, late...)
	}
	for _, d := range pb.settledByRename {
		covered.Add(d.ID)
	}
	for _, d := range differences {
		if d.Type != model.DifferenceUnexpected || covered.Has(d.ID) {
			continue
		}
		away, err := pb.isRenamedAway(d)
		if err != nil {
			return nil, err
		}
		if away {
			covered.Add(d.ID)
			pruned.Add(d.ID)
		}
	}

	settled, err := pb.applyCompoundCoverage(&changes, coveredByParent)
	if err != nil {
		return nil, err
	}
	if err := pb.addDependentRebuilds(&changes, coveredByParent, pruned, settled); err != nil {
		return nil, err
	}
	if err := pb.validatePairs(changes); err != nil {
		return nil, err
	}
	if err := pb.checkNameCollisions(changes); err != nil {
		return nil, err
	}
	oldNames := map[string]string{}
	for _, hint := range renamed {
		if hint.From.Parent == "" {
			oldNames[hint.To.Name] = hint.From.Name
		}
	}
	codes := (&approvalCodes{dialect: pb.dialect, actual: pb.moved, desired: pb.desired,
		covered: coveredByParent, oldNames: oldNames}).of(changes)
	ordered, err := pb.orderChanges(changes, renameChanges)
	if err != nil {
		return nil, err
	}
	for i, c := range ordered {
		// only the core assigns codes
		ordered[i].ApprovalCode = ""
		if c.Safety == model.SafetyDestructive {
			ordered[i].ApprovalCode = codes[c.Target]
		}
	}

	for _, d := range pb.settledByRename {
		verified := coveredByParent[renamed[0].To]
		if verified == nil {
			verified = map[model.ObjectId]*model.Definition{}
			coveredByParent[renamed[0].To] = verified
		}
		definition := pb.desired.Objects[d.ID].Definition
		verified[d.ID] = &definition
	}
	var visible []model.Difference
	for _, d := range differences {
		if !covered.Has(d.ID) {
			visible = append(visible, d)
		}
	}
	return &builtPlan{
		plan: &model.ReconcilePlan{
			TargetNamespace:    pb.targetNamespace,
			DialectID:          pb.dialect.ID(),
			ActualFingerprint:  pb.actual.Fingerprint,
			DesiredFingerprint: pb.desired.Fingerprint,
			Differences:        visible,
			Changes:            ordered,
		},
		coveredByParent: coveredByParent,
		renames:         renamed,
	}, nil
}

// activeRenames are the hints active in this diff: from exists in the actual
// snapshot, to does not, to is desired and from is not. Both sides present
// in actual is a conflict a rename cannot resolve.
func (pb *planBuilder) activeRenames() ([]model.RenameHint, error) {
	var active []model.RenameHint
	for _, hint := range pb.renameHints {
		if contains(pb.actual, hint.From) && contains(pb.actual, hint.To) {
			return nil, NewPlanningErrorf("namespace '%s': rename %s -> %s is ambiguous, both objects exist",
				pb.targetNamespace, hint.From, hint.To)
		}
		if isActiveRename(hint, pb.actual, pb.desired) {
			active = append(active, hint)
		}
	}
	implied, err := pb.impliedRenames(active)
	if err != nil {
		return nil, err
	}
	active = append(active, implied...)
	// a child is renamed through its parent's new name, so parents go first
	slices.SortFunc(active, func(a, b model.RenameHint) int {
		if (a.From.Parent == "") != (b.From.Parent == "") {
			if a.From.Parent == "" {
				return -1
			}
			return 1
		}
		return a.From.Compare(b.From)
	})
	return active, nil
}

// namedAfterColumns are the objects that a database names after a table and
// its columns when the script does not.
var namedAfterColumns = map[model.ObjectKind]struct{}{
	model.KindPrimaryKey: {}, model.KindUnique: {}, model.KindForeignKey: {}, model.KindCheck: {},
	model.KindExclusion: {}, model.KindIndex: {}, model.KindSequence: {}, model.KindStatistics: {},
}

// impliedRenames are the renames of what the database named after a renamed
// table or column, when the desired state has it under the name that follows,
// and the renames leave no other difference.
func (pb *planBuilder) impliedRenames(active []model.RenameHint) ([]model.RenameHint, error) {
	if len(active) == 0 {
		return nil, nil
	}
	mentioned := model.NewObjectSet(pb.retireTargets...)
	for _, hint := range pb.renameHints {
		mentioned.Add(hint.From)
		mentioned.Add(hint.To)
	}
	var implied []model.RenameHint
	sources := map[model.ObjectId]int{}
	for id, object := range pb.actual.Objects {
		table := id.Parent
		for _, on := range object.DependsOn.Sorted() {
			if _, container := pruneContainers[on.Kind]; container && table == "" {
				table = on.Name
			}
		}
		if _, named := namedAfterColumns[id.Kind]; !named || table == "" || contains(pb.desired, id) ||
			mentioned.Has(id) {
			continue
		}
		newTable := table
		for _, hint := range active {
			if _, container := pruneContainers[hint.From.Kind]; container && hint.From.Name == table {
				newTable = hint.To.Name
				break
			}
		}
		to := model.ObjectId{Kind: id.Kind}
		if id.Parent != "" {
			to.Parent = newTable
		}
		// "t_user_id_idx" can be about the columns user and id, or about user_id
		found := false
		for _, others := range []bool{false, true} {
			if !found {
				to.Name = automaticName(id.Name, table, newTable, pb.columnNames(table, active, others))
				found = to.Name != id.Name && contains(pb.desired, to)
			}
		}
		if !found || contains(pb.actual, to) ||
			contains(pb.actual, model.ObjectId{Kind: id.Kind, Name: to.Name, Parent: id.Parent}) || mentioned.Has(to) {
			continue
		}
		can, err := pb.canRename(id, to)
		if err != nil {
			return nil, err
		}
		if can {
			implied = append(implied, model.RenameHint{From: id, To: to})
			sources[to]++
		}
	}
	renames := slices.Concat(active, implied)
	var out []model.RenameHint
	for _, hint := range implied {
		want, have := pb.desired.Objects[hint.To], pb.actual.Objects[hint.From]
		if sources[hint.To] > 1 {
			continue
		}
		settled := pb.sameButForNames(want, have, renames)
		if !settled {
			options := pb.options
			options.Renames = renames
			changes, err := renderWith(pb.dialect, pb.targetNamespace, model.Difference{ID: hint.To,
				Type: model.DifferenceDrifted, Expected: &want.Definition, Actual: &have.Definition},
				pb.desired, pb.desired, pb.actual, options, false)
			if err != nil && !errors.Is(err, ErrPlanning) {
				return nil, err
			}
			settled = err == nil && len(changes) == 0
		}
		if settled {
			out = append(out, hint)
		}
	}
	return out, nil
}

// columnNames are the new column names that can be part of a name on table,
// and with others also those that stay. The columns of a materialized view
// follow those of any table.
func (pb *planBuilder) columnNames(table string, active []model.RenameHint, others bool) map[string]string {
	names := map[string]string{}
	isView := contains(pb.actual, model.ObjectId{Kind: model.KindMaterializedView, Name: table})
	for table != "" {
		for id := range pb.actual.Objects {
			if _, known := names[id.Name]; others && !known && id.Kind == model.KindColumn && id.Parent == table {
				names[id.Name] = id.Name
			}
		}
		for _, hint := range active {
			if hint.From.Kind == model.KindColumn && (isView || hint.From.Parent == table) {
				names[hint.From.Name] = hint.To.Name
			}
		}
		parent := ""
		for id := range pb.actual.Objects {
			if id.Kind == model.KindPartition && id.Name == table {
				parent = id.Parent
			}
		}
		table = parent
	}
	return names
}

// automaticName is an automatic name like "<table>_<column>_<column>_key"
// with the new names in it.
func automaticName(name, table, newTable string, columns map[string]string) string {
	rest, ok := strings.CutPrefix(name, table+"_")
	if !ok {
		return name
	}
	out := newTable + "_"
	for rest != "" {
		longest := ""
		for from := range columns {
			if len(from) > len(longest) && strings.HasPrefix(rest, from+"_") {
				longest = from
			}
		}
		if longest != "" {
			out += columns[longest] + "_"
			rest = rest[len(longest)+1:]
			continue
		}
		next := strings.Index(rest, "_") + 1
		if next == 0 {
			next = len(rest)
		}
		out += rest[:next]
		rest = rest[next:]
	}
	return out
}

// renderRename produces one rename change, then a drift fix on to when the
// definition moved. early runs before all drops (the rename makes to
// exist); late joins the normal phases.
func (pb *planBuilder) renderRename(hint model.RenameHint) (early, late []model.PlannedChange, err error) {
	renderer, ok := pb.dialect.(spi.RenameRenderer)
	if !ok {
		return nil, nil, NewPlanningErrorf("namespace '%s': dialect '%s' does not support renames",
			pb.targetNamespace, pb.dialect.ID())
	}
	early, err = renderer.RenderRename(hint.From, hint.To, pb.actual, pb.desired, pb.targetNamespace)
	if err != nil {
		var planning *PlanningError
		if errors.As(err, &planning) {
			return nil, nil, err
		}
		return nil, nil, NewPlanningErrorf("namespace '%s': dialect failed to render rename %s -> %s",
			pb.targetNamespace, hint.From, hint.To).WithCause(err)
	}
	if len(early) == 0 {
		return nil, nil, NewPlanningErrorf("namespace '%s': dialect rendered no changes for rename %s -> %s",
			pb.targetNamespace, hint.From, hint.To)
	}
	want := pb.desired.Objects[hint.To]
	have := pb.actual.Objects[hint.From]
	if !pb.sameButForNames(want, have, pb.activeHints) {
		drift := model.Difference{
			ID: hint.To, Type: model.DifferenceDrifted,
			Expected: &want.Definition, Actual: &have.Definition,
		}
		late, err = pb.render(drift)
		if err != nil {
			return nil, nil, err
		}
	}
	if len(late) == 0 && want.Definition != have.Definition {
		// the rename also changes the name inside the definition
		for i := range early {
			early[i].Expected = &want.Definition
		}
	}
	return early, late, nil
}

// carriedChildren are the children of renamed parents: suppressed holds
// both sides of each UNEXPECTED(old.x)/MISSING(new.x) pair the rename
// carries, drift the synthetic DRIFTED differences for carried children
// whose definition also changed, parentNames the old-to-new parent name map
// for prune renders, newIDs the new id of everything the renames move, and
// annotations that of moved annotations without a desired counterpart.
type carriedChildrenResult struct {
	suppressed  model.ObjectSet
	drift       []model.Difference
	parentNames map[string]string
	newIDs      map[model.ObjectId]model.ObjectId
	annotations map[model.ObjectId]model.ObjectId
}

func (pb *planBuilder) carriedChildren(renamed []model.RenameHint) carriedChildrenResult {
	out := carriedChildrenResult{
		suppressed:  model.NewObjectSet(),
		parentNames: map[string]string{},
		newIDs:      map[model.ObjectId]model.ObjectId{},
		annotations: map[model.ObjectId]model.ObjectId{},
	}
	carry := func(have model.SchemaObject, wantID model.ObjectId) bool {
		want, ok := pb.desired.Objects[wantID]
		if !ok {
			return false
		}
		out.suppressed.Add(have.ID)
		out.suppressed.Add(wantID)
		out.newIDs[have.ID] = wantID
		if !pb.sameButForNames(want, have, renamed) {
			out.drift = append(out.drift, model.Difference{
				ID: wantID, Type: model.DifferenceDrifted,
				Expected: &want.Definition, Actual: &have.Definition,
			})
		}
		return true
	}
	for _, hint := range renamed {
		out.newIDs[hint.From] = hint.To
		if hint.From.Parent != "" {
			if hint.From.Kind == model.KindColumn {
				for _, partition := range pb.partitionsOf(hint.From.Parent) {
					id := model.ObjectId{Kind: model.KindColumn, Name: hint.From.Name, Parent: partition}
					if have, ok := pb.actual.Objects[id]; ok {
						id.Name = hint.To.Name
						carry(have, id)
					}
				}
			}
			continue
		}
		out.parentNames[hint.From.Name] = hint.To.Name
		for _, have := range pb.actual.Objects {
			if have.ID.Parent == hint.From.Name {
				carry(have, model.ObjectId{Kind: have.ID.Kind, Name: have.ID.Name, Parent: hint.To.Name})
			}
		}
	}
	for _, have := range pb.actual.Objects {
		if _, _, wantID, ok := movedAnnotation(have, out.newIDs); ok && !carry(have, wantID) {
			out.annotations[have.ID] = wantID
		}
	}
	slices.SortFunc(out.drift, func(a, b model.Difference) int {
		return a.ID.Compare(b.ID)
	})
	return out
}

// partitionsOf lists the partitions of a table at every level: a column rename
// reaches them too.
func (pb *planBuilder) partitionsOf(table string) []string {
	var out []string
	for id := range pb.actual.Objects {
		if id.Kind == model.KindPartition && id.Parent == table {
			out = append(append(out, id.Name), pb.partitionsOf(id.Name)...)
		}
	}
	return out
}

// isRenamedAway reports whether an unexpected object is the old side of a
// missing one that the renames settle: a dialect can derive a name from those
// of the columns.
func (pb *planBuilder) isRenamedAway(difference model.Difference) (bool, error) {
	parent := difference.ID.Parent
	if to, ok := pb.renamedParents[parent]; ok {
		parent = to
	}
	if parent == "" || !slices.ContainsFunc(pb.settledByRename, func(d model.Difference) bool {
		return d.Type == model.DifferenceMissing && d.ID.Kind == difference.ID.Kind && d.ID.Parent == parent
	}) {
		return false, nil
	}
	changes, err := pb.render(difference)
	var planning *PlanningError
	if errors.As(err, &planning) {
		return false, nil // it has no drop, so it is not gone either
	}
	return len(changes) == 0, err
}

// movedAnnotation is the rename that moves what an annotation describes, and
// the annotation's new id.
func movedAnnotation(annotation model.SchemaObject,
	newIDs map[model.ObjectId]model.ObjectId) (from, to, id model.ObjectId, ok bool) {
	id = annotation.ID
	if _, carried := newIDs[id]; carried || !isAnnotation(id.Kind) {
		return from, to, id, false
	}
	find := func(moves func(model.ObjectId) bool) bool {
		for candidate := range newIDs {
			if !isAnnotation(candidate.Kind) && moves(candidate) && (!ok || candidate.Compare(from) < 0) {
				from, to, ok = candidate, newIDs[candidate], true
			}
		}
		return ok
	}
	if find(func(moved model.ObjectId) bool { return moved.Name == id.Name && moved.Parent == id.Parent }) {
		id.Name, id.Parent = to.Name, to.Parent
		return from, to, id, true
	}
	// the column of a view has no object of its own to move
	if find(func(moved model.ObjectId) bool {
		return moved.Parent == "" && moved.Name == id.Parent && annotation.DependsOn.Has(moved)
	}) {
		id.Parent = to.Name
	}
	return from, to, id, ok
}

// sameButForNames reports whether two definitions differ in nothing but the
// names that the renames change. The database keeps those up to date, except in
// the text of a comment or a routine.
func (pb *planBuilder) sameButForNames(want, have model.SchemaObject, renamed []model.RenameHint) bool {
	return want.Definition == have.Definition ||
		!isAnnotation(have.ID.Kind) && have.ID.Kind != model.KindRoutine &&
			pb.renamedText(pb.withoutOwnName(want), renamed, renameTo) ==
				pb.renamedText(pb.withoutOwnName(have), renamed, renameFrom)
}

// withoutOwnName is a canonical definition; an index's one (A.5) contains the
// name of the index.
func (pb *planBuilder) withoutOwnName(object model.SchemaObject) string {
	canonical := object.Definition.Canonical()
	if object.ID.Kind == model.KindIndex {
		for _, create := range []string{"CREATE INDEX ", "CREATE UNIQUE INDEX "} {
			for _, name := range []string{pb.quoted(object.ID.Name), object.ID.Name} {
				if rest, ok := strings.CutPrefix(canonical, create+name+" ON "); ok {
					return create + " ON " + rest
				}
			}
		}
	}
	return canonical
}

// renamedText is a text of a snapshot in which the renamed tables and other
// relations have their new names; side picks the name the text has now.
func (pb *planBuilder) renamedText(text string, renamed []model.RenameHint,
	side func(model.RenameHint) model.ObjectId) string {
	for _, hint := range renamed {
		now := side(hint).Name
		if hint.From.Parent != "" {
			// a table's definition (A.5) names its replica identity index
			text = strings.ReplaceAll(text, ";replindex="+now+";", ";replindex="+hint.To.Name+";")
			continue
		}
		next := model.NamespaceToken + "." + pb.quoted(hint.To.Name)
		text = strings.ReplaceAll(text, model.NamespaceToken+"."+pb.quoted(now), next)
		text = regexp.MustCompile(regexp.QuoteMeta(model.NamespaceToken+"."+now)+`([^A-Za-z0-9_$]|$)`).
			ReplaceAllString(text, strings.ReplaceAll(next, "$", "$$")+"$1")
	}
	return text
}

func renameFrom(hint model.RenameHint) model.ObjectId { return hint.From }
func renameTo(hint model.RenameHint) model.ObjectId   { return hint.To }

func (pb *planBuilder) quoted(name string) string {
	quoted, err := pb.dialect.QuoteIdentifier(name)
	if err != nil {
		return name // no snapshot can hold a name the dialect cannot quote
	}
	return quoted
}

// relabelled is the actual snapshot with the moved objects under their new
// ids, also where others depend on them, and with their annotations moved
// along.
func (pb *planBuilder) relabelled(newIDs map[model.ObjectId]model.ObjectId) model.SchemaSnapshot {
	if len(newIDs) == 0 {
		return pb.actual
	}
	idOf := func(id model.ObjectId) model.ObjectId {
		if to, ok := newIDs[id]; ok {
			return to
		}
		return id
	}
	objects := make(map[model.ObjectId]model.SchemaObject, len(pb.actual.Objects))
	for _, object := range pb.actual.Objects {
		from, to, id, moved := movedAnnotation(object, newIDs)
		deps := model.NewObjectSet()
		for dep := range object.DependsOn {
			deps.Add(idOf(dep))
		}
		object.DependsOn = deps
		if moved {
			attributes := make(map[string]string, len(object.Attributes))
			for key, text := range object.Attributes {
				if from.Parent != "" {
					text = pb.withOwnName(text, from, to)
				}
				attributes[key] = pb.renamedText(text, pb.activeHints, renameFrom)
			}
			object.ID = id
			object.Attributes = attributes
		}
		object.ID = idOf(object.ID)
		objects[object.ID] = object
	}
	return model.NewSchemaSnapshot(objects)
}

// withOwnName renames a table's child in an annotation's text. That names a
// column after its table, which can have the same name.
func (pb *planBuilder) withOwnName(text string, from, to model.ObjectId) string {
	old, start := pb.quoted(from.Name), 0
	for {
		at := strings.Index(text[start:], old)
		if at < 0 {
			return text
		}
		at += start
		if from.Kind != model.KindColumn || !strings.HasSuffix(text[:at], model.NamespaceToken+".") {
			return text[:at] + pb.quoted(to.Name) + text[at+len(old):]
		}
		start = at + len(old)
	}
}

func sortedKeys(ids map[model.ObjectId]model.ObjectId) []model.ObjectId {
	return slices.SortedFunc(maps.Keys(ids), model.ObjectId.Compare)
}

// requireHintsForAutomaticNames: a rename leaves the names the database
// derived from the old one, such as a primary key a_pkey or a sequence
// a_id_seq. Creating the desired one beside it fails, or starts its ids again
// at 1, so the script has to say that it is the same object. That goes for
// every sequence a column takes its default from, owned or not, unless the old
// one is retired.
func (pb *planBuilder) requireHintsForAutomaticNames(newIDs map[model.ObjectId]model.ObjectId) error {
	taken := model.NewObjectSet()
	for _, to := range newIDs {
		taken.Add(to)
	}
	for _, from := range sortedKeys(newIDs) {
		var wanted []model.ObjectId
		for _, id := range pb.automaticallyNamed(newIDs[from], pb.desired) {
			if !contains(pb.actual, id) && !taken.Has(id) {
				wanted = append(wanted, id)
			}
		}
		for _, old := range pb.automaticallyNamed(from, pb.actual) {
			if _, moved := newIDs[old]; moved || contains(pb.desired, old) ||
				old.Kind == model.KindPrimaryKey && pb.approvedDrops.Has(old) ||
				slices.Contains(pb.retireTargets, old) {
				continue
			}
			i := slices.IndexFunc(wanted, func(id model.ObjectId) bool { return id.Kind == old.Kind })
			if i < 0 {
				continue
			}
			can, err := pb.canRename(old, wanted[i])
			if err != nil {
				return err
			}
			if !can {
				continue
			}
			path := wanted[i].Name
			if wanted[i].Parent != "" {
				path = wanted[i].Parent + "." + path
			}
			return NewPlanningErrorf("namespace '%s': renaming %s leaves %s under its old name, but the desired state has %s; add \"-- @reconciler rename %s -> %s\"",
				pb.targetNamespace, from, old, path, old, path)
		}
	}
	return nil
}

func (pb *planBuilder) automaticallyNamed(id model.ObjectId, snapshot model.SchemaSnapshot) []model.ObjectId {
	var out []model.ObjectId
	switch {
	case isAnnotation(id.Kind):
	case id.Parent == "":
		for child := range snapshot.Objects {
			if child.Kind == model.KindPrimaryKey && child.Parent == id.Name {
				out = append(out, child)
			}
		}
	case id.Kind == model.KindColumn:
		for _, child := range spi.CoveredChildren(pb.dialect, model.Difference{ID: id,
			Type: model.DifferenceMissing, Expected: definitionIn(snapshot, id)}, snapshot) {
			if child != id {
				out = append(out, child)
			}
		}
		for on := range snapshot.Objects[id].DependsOn {
			if on.Kind == model.KindSequence && !slices.Contains(out, on) {
				out = append(out, on)
			}
		}
	}
	slices.SortFunc(out, model.ObjectId.Compare)
	return out
}

func (pb *planBuilder) canRename(from, to model.ObjectId) (bool, error) {
	renderer, ok := pb.dialect.(spi.RenameRenderer)
	if !ok {
		return false, nil
	}
	changes, err := renderer.RenderRename(from, to, pb.actual, pb.desired, pb.targetNamespace)
	if errors.Is(err, ErrPlanning) {
		return false, nil
	}
	return len(changes) > 0, err
}

var pruneContainers = map[model.ObjectKind]struct{}{
	model.KindTable: {}, model.KindPartition: {}, model.KindForeignTable: {},
	model.KindView: {}, model.KindMaterializedView: {},
}

var pruneContained = map[model.ObjectKind]struct{}{
	model.KindColumn: {}, model.KindPrimaryKey: {}, model.KindUnique: {},
	model.KindForeignKey: {}, model.KindCheck: {}, model.KindExclusion: {},
	model.KindIndex: {}, model.KindTrigger: {}, model.KindPolicy: {},
	model.KindRule: {}, model.KindComment: {}, model.KindSecurityLabel: {},
	model.KindPrivileges: {}, model.KindOwnership: {},
}

var pruneMirrored = map[model.ObjectKind]struct{}{
	model.KindComment: {}, model.KindSecurityLabel: {}, model.KindOwnership: {},
	model.KindPrivileges: {}, model.KindPublication: {},
}

// suppressedUnexpected are the UNEXPECTED objects implicitly removed by
// another UNEXPECTED object's DROP. No CASCADE is ever rendered, so
// ordinary dependents need their own standalone DROP (5.5); only
// containment, serial ownership and mirrored annotations are implicit
// removals.
func (pb *planBuilder) suppressedUnexpected(differences []model.Difference,
	approved model.ObjectSet) model.ObjectSet {
	unexpected := model.NewObjectSet()
	for _, d := range differences {
		if d.Type == model.DifferenceUnexpected && d.ID.Kind != model.KindOther {
			unexpected.Add(d.ID)
		}
	}
	suppressed := model.NewObjectSet()
	if len(unexpected) == 0 || len(approved) == 0 {
		return suppressed
	}
	prereqs := prerequisitesOf(pb.dialect, pb.actual)
	for id := range unexpected {
		deps := prereqs[id]
		if !tiesTables(id, prereqs, approved) && containedInUnexpectedParent(id, deps, approved) ||
			serialOwnedByUnexpectedTable(id, deps, approved) ||
			mirroredOnUnexpected(id, deps, approved) {
			suppressed.Add(id)
		}
	}
	return suppressed
}

// tiesTables reports an object that ties its table to another dropped one and
// therefore goes first: a foreign key, or a policy calling a routine over the
// table.
func tiesTables(id model.ObjectId, prereqs map[model.ObjectId]model.ObjectSet,
	approved model.ObjectSet) bool {
	if _, contained := pruneContained[id.Kind]; !contained || isAnnotation(id.Kind) {
		return false
	}
	for dep := range prereqs[id] {
		if !approved.Has(dep) || dep.Name == id.Parent || dep.Parent == id.Parent {
			continue
		}
		if id.Kind == model.KindForeignKey {
			return true
		}
		for p := range reachable(dep, prereqs) {
			if _, container := pruneContainers[p.Kind]; container && p.Name == id.Parent {
				return true
			}
		}
	}
	return false
}

func (pb *planBuilder) activeRetireTargets() ([]model.ObjectId, error) {
	var active []model.ObjectId
	seen := model.NewObjectSet()
	for _, target := range pb.retireTargets {
		if _, ok := pb.desired.Objects[target]; ok {
			return nil, NewPlanningErrorf("namespace '%s': retire target %s is present in the desired state",
				pb.targetNamespace, target)
		}
		for _, hint := range pb.renameHints {
			if target == hint.From || target == hint.To {
				return nil, NewPlanningErrorf("namespace '%s': %s is both a retire target and a rename endpoint",
					pb.targetNamespace, target)
			}
		}
		if _, ok := pb.actual.Objects[target]; ok && !seen.Has(target) {
			seen.Add(target)
			active = append(active, target)
		}
	}
	slices.SortFunc(active, func(a, b model.ObjectId) int { return a.Compare(b) })
	return active, nil
}

func (pb *planBuilder) pruneApproved(differences []model.Difference, retired model.ObjectSet) model.ObjectSet {
	unexpected := model.NewObjectSet()
	for _, d := range differences {
		if d.Type == model.DifferenceUnexpected && d.ID.Kind != model.KindOther {
			unexpected.Add(d.ID)
		}
	}
	approved := model.NewObjectSet()
	for id := range retired {
		approved.Add(id)
	}
	if !pb.prune {
		return approved
	}
	protectedObjects := pb.protectedUnexpected(unexpected)
	prereqs := prerequisitesOf(pb.dialect, pb.actual)
	for id := range unexpected {
		// what an unsupported object contains stays with it: it has no drop
		inUnsupported := false
		for dep := range prereqs[id] {
			inUnsupported = inUnsupported || dep.Kind == model.KindOther && !contains(pb.desired, dep)
		}
		if pb.pruneFilter(id) && !protectedObjects.Has(id) && !inUnsupported {
			approved.Add(id)
		}
	}
	return approved
}

func (pb *planBuilder) protectedUnexpected(unexpected model.ObjectSet) model.ObjectSet {
	prereqs := prerequisitesOf(pb.dialect, pb.actual)
	protectedObjects := model.NewObjectSet()
	for id := range unexpected {
		if _, container := pruneContainers[id.Kind]; container && !pb.pruneFilter(id) {
			protectedObjects.Add(id)
		}
	}
	containment := map[model.ObjectKind]bool{}
	for kind := range pruneContained {
		containment[kind] = true
	}
	containment[model.KindPartition] = true
	for changed := true; changed; {
		changed = false
		for id := range unexpected {
			if protectedObjects.Has(id) {
				continue
			}
			deps := prereqs[id]
			contained := false
			serial := false
			mirrored := false
			for dep := range deps {
				if !protectedObjects.Has(dep) {
					continue
				}
				if id.Parent != "" && containment[id.Kind] && dep.Name == id.Parent {
					contained = true
				}
				if id.Kind == model.KindSequence {
					serial = true
				}
				if _, mirroredKind := pruneMirrored[id.Kind]; mirroredKind {
					mirrored = true
				}
			}
			if contained || serial || mirrored {
				protectedObjects.Add(id)
				changed = true
			}
		}
	}
	return protectedObjects
}

func (pb *planBuilder) renderRetired(difference model.Difference) ([]model.PlannedChange, error) {
	rendered, err := pb.render(difference)
	if err != nil {
		return nil, err
	}
	for i := range rendered {
		rendered[i].Reason = "retired " + difference.ID.String()
	}
	return rendered, nil
}

func containedInUnexpectedParent(id model.ObjectId, prereqs model.ObjectSet,
	unexpected model.ObjectSet) bool {
	if _, containedKind := pruneContained[id.Kind]; !containedKind || id.Parent == "" {
		return false
	}
	for dep := range prereqs {
		if _, container := pruneContainers[dep.Kind]; unexpected.Has(dep) && container && dep.Name == id.Parent {
			return true
		}
	}
	return false
}

func serialOwnedByUnexpectedTable(id model.ObjectId, prereqs model.ObjectSet,
	unexpected model.ObjectSet) bool {
	if id.Kind != model.KindSequence {
		return false
	}
	for dep := range prereqs {
		if unexpected.Has(dep) && dep.Kind == model.KindTable {
			return true
		}
	}
	return false
}

func mirroredOnUnexpected(id model.ObjectId, prereqs model.ObjectSet,
	unexpected model.ObjectSet) bool {
	if _, mirroredKind := pruneMirrored[id.Kind]; !mirroredKind {
		return false
	}
	for dep := range prereqs {
		if unexpected.Has(dep) {
			return true
		}
	}
	return false
}

// applyCompoundCoverage: a dialect compound change can recreate or remove
// objects inside one atomic unit (SQLite's replacement-table rebuild). Those
// objects must not also execute changes of their own; they verify through the
// compound change instead. It returns the settled objects.
func (pb *planBuilder) applyCompoundCoverage(changes *[]model.PlannedChange,
	coveredByParent coverage) (model.ObjectSet, error) {
	coveredTargets := model.NewObjectSet()
	if _, ok := pb.dialect.(spi.CompoundCoverer); !ok {
		return coveredTargets, nil
	}
	representatives := map[int]bool{}
	seen := map[string]bool{}
	children := map[int][]model.ObjectId{}
	compound := compoundCoverage(pb.dialect, pb.desired, pb.actual, pb.activeHints)
	// a drop stands for the compound change only when nothing else does
	for _, drops := range []bool{false, true} {
		for i, change := range *changes {
			if (change.Action == model.ChangeDrop) != drops {
				continue
			}
			settled := compound(change)
			if len(settled) == 0 {
				continue
			}
			children[i] = settled
			keys := make([]string, len(settled))
			for j, id := range settled {
				keys[j] = id.String()
			}
			slices.Sort(keys)
			if key := strings.Join(keys, "\x00"); !seen[key] {
				seen[key] = true
				representatives[i] = true
			}
			for _, child := range settled {
				coveredTargets.Add(child)
			}
		}
	}
	if len(coveredTargets) == 0 {
		return coveredTargets, nil
	}
	var kept []model.PlannedChange
	for i, change := range *changes {
		if coveredTargets.Has(change.Target) && !representatives[i] {
			continue
		}
		kept = append(kept, change)
		if !representatives[i] {
			continue
		}
		for _, child := range children[i] {
			expected := definitionIn(pb.desired, child)
			if expected == nil && !contains(pb.actual, child) {
				return nil, NewPlanningErrorf("namespace '%s': dialect claims compound change %s covers %s, which is in neither snapshot",
					pb.targetNamespace, change.Target, child)
			}
			coveredByParent.set(change.Target, child, expected)
		}
	}
	*changes = kept
	return coveredTargets, nil
}

func (pb *planBuilder) render(difference model.Difference) ([]model.PlannedChange, error) {
	return pb.renderFrom(difference, pb.desired, false)
}

// renderFrom is render with another desired snapshot, for an object that the
// script omits. mayBeEmpty: it is restored, and there may be nothing left to
// restore it on.
func (pb *planBuilder) renderFrom(difference model.Difference,
	desired model.SchemaSnapshot, mayBeEmpty bool) ([]model.PlannedChange, error) {
	options := pb.options
	options.StagedConstraints = options.StagedConstraints && pb.tableExists(difference.ID.Parent)
	if len(pb.approvedDrops) > 0 {
		options.ApprovedDrops = pb.approvedDrops.Sorted()
	}
	options.Renames = pb.activeHints
	if difference.Type == model.DifferenceUnexpected && len(pb.renamedParents) > 0 {
		options.RenamedParents = pb.renamedParents
	}
	snapshot, actual := desired, pb.actual
	if difference.Type == model.DifferenceUnexpected {
		if to, ok := pb.movedAnnotations[difference.ID]; ok {
			difference.ID, actual = to, pb.moved
		}
		snapshot = actual
	}
	changes, err := renderWith(pb.dialect, pb.targetNamespace, difference, snapshot, desired, actual, options, mayBeEmpty)
	if err == nil && len(changes) == 0 && !mayBeEmpty && difference.Type != model.DifferenceUnexpected {
		pb.settledByRename = append(pb.settledByRename, difference)
	}
	return changes, err
}

// tableExists reports whether a table of that name is there before the run,
// under it or its old name.
func (pb *planBuilder) tableExists(name string) bool {
	if name == "" {
		return false
	}
	names := []string{name}
	for from, to := range pb.renamedParents {
		if to == name {
			names = append(names, from)
		}
	}
	for id := range pb.actual.Objects {
		switch id.Kind {
		case model.KindTable, model.KindPartition, model.KindForeignTable:
			if slices.Contains(names, id.Name) {
				return true
			}
		}
	}
	return false
}

// tableShapeConflicts is spec 5.5: an unexpected COLUMN on an expected
// table is a table-shape conflict.
func (pb *planBuilder) tableShapeConflicts(differences []model.Difference,
	covered model.ObjectSet, pruneApproved model.ObjectSet) []model.PlannedChange {
	var out []model.PlannedChange
	for _, d := range differences {
		if d.Type != model.DifferenceUnexpected || d.ID.Kind != model.KindColumn ||
			covered.Has(d.ID) || pruneApproved.Has(d.ID) || d.ID.Parent == "" {
			continue
		}
		table := model.ObjectId{Kind: model.KindTable, Name: d.ID.Parent}
		if to, ok := pb.renamedParents[d.ID.Parent]; ok {
			table.Name = to
		}
		if _, ok := pb.desired.Objects[table]; ok {
			out = append(out, model.PlannedChange{
				Target: table, Action: model.ChangeAlter,
				Safety: model.SafetyDestructive,
				Reason: "unexpected column " + d.ID.Name,
			})
		}
	}
	return out
}

// addDependentRebuilds is spec 5.8.2 and 5.8.3: every dependent of a dropped
// or recreated object is recreated via a synthetic DRIFTED render;
// dependents outside the desired and actual snapshots, or UNEXPECTED ones,
// fail planning.
func (pb *planBuilder) addDependentRebuilds(changes *[]model.PlannedChange,
	coveredByParent coverage,
	pruned, settled model.ObjectSet) error {
	actualDeps := prerequisitesOf(pb.dialect, pb.moved)
	dependents := reverseDeps(actualDeps)
	if err := pb.rebuildAroundAlterations(changes, dependents); err != nil {
		return err
	}

	targets := model.NewObjectSet()
	for _, c := range *changes {
		targets.Add(c.Target)
	}
	var extra []model.PlannedChange
	for _, change := range slices.Clone(*changes) {
		if change.Action != model.ChangeDrop || spi.KeepsObject(pb.dialect, change) {
			continue
		}
		dropped := change.Target
		// a DROP that is half of a recreate: the object's CREATE fragment
		// re-materializes its covered children, so those dependents need no
		// rebuild of their own — they verify through the parent's
		// covered-children expectations
		if _, ok := pb.desired.Objects[dropped]; ok {
			coverRecreatedChildren(pb.dialect, dropped, pb.desired, coveredByParent)
			if covered, ok := coveredByParent[dropped]; ok {
				for child := range covered {
					targets.Add(child)
				}
			}
		}
		// what replaces a standalone drop's last reference in a table is an
		// alteration in place, which the drop waits for (5.8.5)
		altered := func(id model.ObjectId) bool {
			return !contains(pb.desired, dropped) && holdsRows(id.Kind) && contains(pb.desired, id)
		}
		for _, dependent := range reachableUntil(dropped, dependents, altered).Sorted() {
			if dependent == dropped || isAnnotation(dependent.Kind) || settled.Has(dependent) {
				continue
			}
			have, haveOk := pb.moved.Objects[dependent]
			if !haveOk {
				continue
			}
			want, wantOk := pb.desired.Objects[dependent]
			if targets.Has(dependent) {
				if wantOk {
					if err := pb.recreateInstead(changes, dropped, want); err != nil {
						return err
					}
				}
				continue
			}
			if !wantOk {
				// an out-of-namespace dependent can never be pruned —
				// dropping the prerequisite would break it silently
				if have.Attributes[spi.ExternalDependentAttribute] == "true" {
					return NewPlanningErrorf("namespace '%s': %s depends on %s but is not part of the desired state",
						pb.targetNamespace, dependent, dropped)
				}
				if pruned.Has(dependent) {
					// under prune this in-namespace dependent is itself
					// being dropped (or implicitly removed); no rebuild
					continue
				}
				return NewPlanningErrorf("namespace '%s': %s depends on %s but is not part of the desired state",
					pb.targetNamespace, dependent, dropped)
			}
			targets.Add(dependent)
			rendered, err := pb.renderDependent(want, dropped)
			if err != nil {
				return err
			}
			for _, c := range rendered {
				extra = append(extra, c)
				targets.Add(c.Target)
			}
		}
	}
	*changes = append(*changes, extra...)
	return pb.restoreAnnotations(changes, actualDeps, pruned)
}

// rebuildAroundAlterations is spec 5.8.2: objects in the way of an alteration
// in place are recreated around it.
func (pb *planBuilder) rebuildAroundAlterations(changes *[]model.PlannedChange,
	dependents map[model.ObjectId]model.ObjectSet) error {
	if _, ok := pb.dialect.(spi.AroundRebuilder); !ok {
		return nil
	}
	for _, change := range slices.Clone(*changes) {
		if change.Action == model.ChangeDrop {
			continue
		}
		for _, dependent := range edgesOf(dependents, change.Target).Sorted() {
			if !spi.MustRebuildAround(pb.dialect, change, dependent) || hasDrop(*changes, dependent) {
				continue
			}
			want, ok := pb.desired.Objects[dependent]
			if !ok {
				return NewPlanningErrorf("namespace '%s': %s depends on %s but is not part of the desired state",
					pb.targetNamespace, dependent, change.Target)
			}
			rendered, err := pb.renderDependent(want, change.Target)
			if err != nil {
				return err
			}
			*changes = append(removeChanges(*changes, dependent), rendered...)
		}
	}
	return nil
}

// renderDependent renders the changes that rebuild an object for a
// prerequisite: as drift to itself.
func (pb *planBuilder) renderDependent(want model.SchemaObject,
	prerequisite model.ObjectId) ([]model.PlannedChange, error) {
	rendered, err := pb.render(model.Difference{ID: want.ID, Type: model.DifferenceDrifted,
		Expected: &want.Definition, Actual: &want.Definition})
	if err != nil {
		return nil, err
	}
	for i := range rendered {
		rendered[i].Order = 0
		rendered[i].Reason = "dependency of " + prerequisite.String()
	}
	return rendered, nil
}

// recreateInstead is spec 5.8.2: a dependent altered in place still uses the
// prerequisite when that is dropped. It is recreated instead where the dialect
// can; an object that holds rows, or that has no recreate, keeps its
// alteration.
func (pb *planBuilder) recreateInstead(changes *[]model.PlannedChange,
	dropped model.ObjectId, want model.SchemaObject) error {
	if !contains(pb.desired, dropped) || holdsRows(want.ID.Kind) || hasDrop(*changes, want.ID) ||
		!slices.ContainsFunc(*changes, func(c model.PlannedChange) bool { return c.Target == want.ID }) {
		return nil
	}
	recreate, err := pb.renderDependent(want, dropped)
	if err != nil {
		return err
	}
	if hasDrop(recreate, want.ID) {
		*changes = append(removeChanges(*changes, want.ID), recreate...)
	}
	return nil
}

// restoreAnnotations is spec 5.8.2: a recreated object comes back without its
// annotations, so each is issued in full — with its desired content, or as it
// was when the script does not mention it. Its own difference, if any,
// assumed that the object stays and is replaced. A column that the recreated
// object no longer has takes its annotations with it.
func (pb *planBuilder) restoreAnnotations(changes *[]model.PlannedChange,
	actualDeps map[model.ObjectId]model.ObjectSet, pruned model.ObjectSet) error {
	recreated := model.NewObjectSet()
	for _, c := range *changes {
		if _, ok := pb.desired.Objects[c.Target]; ok && c.Action == model.ChangeDrop &&
			!spi.KeepsObject(pb.dialect, c) {
			recreated.Add(c.Target)
		}
	}
	if len(recreated) == 0 {
		return nil
	}
	// what the script leaves out, on the objects as the script has them
	objects := maps.Clone(pb.desired.Objects)
	for id, have := range pb.moved.Objects {
		if _, wanted := objects[id]; !wanted && isAnnotation(id.Kind) {
			objects[id] = have
		}
	}
	restored := model.NewSchemaSnapshot(objects)
	for _, have := range sortedObjects(pb.moved.Objects) {
		if !isAnnotation(have.ID.Kind) || pruned.Has(have.ID) || pb.approvedDrops.Has(have.ID) {
			continue
		}
		owner, ok := recreatedOwner(have.ID, actualDeps, recreated)
		if !ok {
			continue
		}
		*changes = removeChanges(*changes, have.ID)
		content, source, reason := have, restored, "preserved on recreated "+owner.String()
		want, wanted := pb.desired.Objects[have.ID]
		if wanted {
			content, source, reason = want, pb.desired, "dependency of "+owner.String()
		}
		rendered, err := pb.renderFrom(model.Difference{ID: have.ID,
			Type: model.DifferenceMissing, Expected: &content.Definition}, source, !wanted)
		if err != nil {
			return err
		}
		for _, c := range rendered {
			c.Reason = reason
			*changes = append(*changes, c)
		}
	}
	return nil
}

// recreatedOwner finds the recreated object an annotation describes, directly
// or through one of its columns.
func recreatedOwner(annotation model.ObjectId, actualDeps map[model.ObjectId]model.ObjectSet,
	recreated model.ObjectSet) (model.ObjectId, bool) {
	for _, dep := range actualDeps[annotation].Sorted() {
		if recreated.Has(dep) {
			return dep, true
		}
		if dep.Kind != model.KindColumn {
			continue
		}
		for _, parent := range actualDeps[dep].Sorted() {
			if recreated.Has(parent) {
				return parent, true
			}
		}
	}
	return model.ObjectId{}, false
}

// validatePairs is spec 4.4: a DROP is only ever half of a recreate, paired
// with a CREATE — except a standalone DROP of an object the desired state
// does not contain (a pruning drop of an UNEXPECTED object, 5.5).
func (pb *planBuilder) validatePairs(changes []model.PlannedChange) error {
	var order []model.ObjectId
	byTarget := map[model.ObjectId][]model.PlannedChange{}
	for _, c := range changes {
		if _, ok := byTarget[c.Target]; !ok {
			order = append(order, c.Target)
		}
		byTarget[c.Target] = append(byTarget[c.Target], c)
	}
	for _, target := range order {
		list := byTarget[target]
		var drops, creates int
		for _, c := range list {
			switch c.Action {
			case model.ChangeDrop:
				drops++
			case model.ChangeCreate:
				creates++
			}
		}
		if drops == 0 {
			continue
		}
		if _, ok := pb.desired.Objects[target]; !ok {
			// standalone DROP of an absent-from-desired object (prune,
			// 5.5): valid only with no CREATE on the target
			if creates != 0 {
				return NewPlanningErrorf("namespace '%s': %s is dropped but also created while absent from the desired state",
					pb.targetNamespace, target)
			}
			continue
		}
		if drops != creates {
			return NewPlanningErrorf("namespace '%s': %s has %d DROP change(s) but %d CREATE change(s); a DROP is only ever half of a recreate",
				pb.targetNamespace, target, drops, creates)
		}
		// the halves must match — other actions on the same target (a
		// rename's ALTER followed by a drift recreate) carry their own
		// reason and safety
		var pair []model.PlannedChange
		for _, c := range list {
			if c.Action != model.ChangeAlter {
				pair = append(pair, c)
			}
		}
		safeties := map[model.ChangeSafety]struct{}{}
		reasons := map[string]struct{}{}
		for _, c := range pair {
			safeties[c.Safety] = struct{}{}
			reasons[c.Reason] = struct{}{}
		}
		if len(safeties) != 1 {
			return NewPlanningErrorf("namespace '%s': the DROP and CREATE halves of %s have different safety classes",
				pb.targetNamespace, target)
		}
		if len(reasons) != 1 {
			return NewPlanningErrorf("namespace '%s': the DROP and CREATE halves of %s have different reasons",
				pb.targetNamespace, target)
		}
	}
	return nil
}

// checkNameCollisions is spec 5.8.7: a CREATE must not collide on a name
// with anything not being dropped.
func (pb *planBuilder) checkNameCollisions(changes []model.PlannedChange) error {
	dropped := model.NewObjectSet()
	for _, c := range changes {
		if c.Action == model.ChangeDrop {
			dropped.Add(c.Target)
		}
	}
	actualByScope := map[string][]model.ObjectId{}
	for _, have := range pb.moved.Objects {
		for _, scope := range spi.NameScopes(pb.dialect, have.ID) {
			actualByScope[scope] = append(actualByScope[scope], have.ID)
		}
	}
	createScopes := map[string]model.ObjectId{}
	for _, change := range changes {
		if change.Action != model.ChangeCreate {
			continue
		}
		scopes := spi.NameScopes(pb.dialect, change.Target)
		for _, scope := range scopes {
			if earlier, ok := createScopes[scope]; ok {
				if earlier != change.Target {
					return NewPlanningErrorf("namespace '%s': %s collides with %s in name scope '%s'",
						pb.targetNamespace, change.Target, earlier, scope)
				}
			} else {
				createScopes[scope] = change.Target
			}
		}
		for _, scope := range scopes {
			for _, have := range actualByScope[scope] {
				if have != change.Target && !dropped.Has(have) {
					return NewPlanningErrorf("namespace '%s': %s collides with %s in name scope '%s'",
						pb.targetNamespace, change.Target, have, scope)
				}
			}
		}
	}
	return nil
}

// orderChanges is spec 5.8.5: all DROP changes in reverse dependency order
// of the actual snapshot, then all CREATE and ALTER changes in dependency
// order of the desired snapshot. early changes (rename ALTERs) run first,
// in hint order — a drift fix on the new name cannot touch it before the
// rename made it exist.
func (pb *planBuilder) orderChanges(changes, early []model.PlannedChange) ([]model.PlannedChange, error) {
	actualDeps := prerequisitesOf(pb.dialect, pb.moved)
	desiredDeps := withPreserved(changes, prerequisitesOf(pb.dialect, pb.desired), actualDeps)
	actualDependents := reverseDeps(actualDeps)

	// nothing else may run while a kept object is out of service
	kept := model.NewObjectSet()
	late := pb.lateDrops(changes, actualDeps, actualDependents)
	var drops, creates, lateDrops []model.PlannedChange
	dropTargets := model.NewObjectSet()
	for _, c := range changes {
		if c.Action == model.ChangeDrop {
			dropTargets.Add(c.Target)
			if late.Has(c.Target) {
				lateDrops = append(lateDrops, c)
			} else {
				drops = append(drops, c)
			}
			if spi.KeepsObject(pb.dialect, c) {
				kept.Add(c.Target)
			}
		} else {
			creates = append(creates, c)
		}
	}
	addContainedUses(actualDeps, actualDependents, dropTargets)
	ordered := slices.Clone(early)
	dropOrdered, err := topologicalOrder(drops, actualDependents, pb.targetNamespace, kept, 1)
	if err != nil {
		return nil, err
	}
	ordered = append(ordered, dropOrdered...)
	createOrdered, err := topologicalOrder(creates, desiredDeps, pb.targetNamespace, kept, -1)
	if err != nil {
		return nil, err
	}
	ordered = append(ordered, createOrdered...)
	lateOrdered, err := topologicalOrder(lateDrops, actualDependents, pb.targetNamespace, kept, 1)
	if err != nil {
		return nil, err
	}
	ordered = append(ordered, lateOrdered...)
	for i := range ordered {
		ordered[i].Order = i + 1
	}
	return ordered, nil
}

// addContainedUses: what a dropped table takes along still uses other objects
// until then, so the table takes over those uses unless that makes a cycle.
func addContainedUses(actualDeps, actualDependents map[model.ObjectId]model.ObjectSet,
	dropTargets model.ObjectSet) {
	ids := make([]model.ObjectId, 0, len(actualDeps))
	for id := range actualDeps {
		ids = append(ids, id)
	}
	model.SortObjectIDs(ids)
	for _, id := range ids {
		if _, contained := pruneContained[id.Kind]; !contained || dropTargets.Has(id) {
			continue
		}
		prereqs := actualDeps[id].Sorted()
		owner := slices.IndexFunc(prereqs, func(p model.ObjectId) bool {
			_, container := pruneContainers[p.Kind]
			return container && p.Name == id.Parent && dropTargets.Has(p)
		})
		if owner < 0 {
			continue
		}
		for _, used := range prereqs {
			if used != prereqs[owner] && dropTargets.Has(used) &&
				!reachable(prereqs[owner], actualDependents).Has(used) {
				actualDependents[used].Add(prereqs[owner])
			}
		}
	}
}

// lateDrops is spec 5.8.5: standalone drops of objects that a surviving object
// still refers to until its alteration in place has run, and of what only
// those need. A drop that frees a name for a create cannot wait.
func (pb *planBuilder) lateDrops(changes []model.PlannedChange,
	prerequisites, dependents map[model.ObjectId]model.ObjectSet) model.ObjectSet {
	dropped := model.NewObjectSet()
	created := map[string]bool{}
	for _, c := range changes {
		switch c.Action {
		case model.ChangeDrop:
			dropped.Add(c.Target)
		case model.ChangeCreate:
			for _, scope := range spi.NameScopes(pb.dialect, c.Target) {
				created[scope] = true
			}
		}
	}
	standalone := func(id model.ObjectId) bool {
		return dropped.Has(id) && !contains(pb.desired, id) &&
			!slices.ContainsFunc(spi.NameScopes(pb.dialect, id), func(s string) bool { return created[s] })
	}
	late := model.NewObjectSet()
	var queue []model.ObjectId
	for id := range dropped {
		if !standalone(id) {
			continue
		}
		for d := range dependents[id] {
			if !dropped.Has(d) && contains(pb.desired, d) {
				queue = append(queue, id)
				break
			}
		}
	}
	for len(queue) > 0 {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if late.Has(id) {
			continue
		}
		late.Add(id)
		for p := range prerequisites[id] {
			if standalone(p) {
				queue = append(queue, p)
			}
		}
	}
	return late
}

// topologicalOrder orders changes so each target comes after the targets in
// edges it can reach: for creates, its prerequisites (desired graph); for
// drops, its dependents (reversed actual graph). Ties per 5.8.5, with the
// changes of kept objects last (keptRank 1) or first (-1).
func topologicalOrder(changes []model.PlannedChange,
	edges map[model.ObjectId]model.ObjectSet, namespace string,
	kept model.ObjectSet, keptRank int) ([]model.PlannedChange, error) {
	targets := model.NewObjectSet()
	for _, c := range changes {
		targets.Add(c.Target)
	}
	predecessors := make([]model.ObjectSet, len(changes))
	dependentsOfTarget := map[model.ObjectId][]int{}
	for i, c := range changes {
		prereqs := reachable(c.Target, edges)
		for r := range prereqs {
			if !targets.Has(r) {
				delete(prereqs, r)
			}
		}
		predecessors[i] = prereqs
		for prereq := range prereqs {
			dependentsOfTarget[prereq] = append(dependentsOfTarget[prereq], i)
		}
	}
	ready := newMinHeap(func(a, b int) int {
		keptA, keptB := kept.Has(changes[a].Target), kept.Has(changes[b].Target)
		if keptA != keptB {
			if keptA {
				return keptRank
			}
			return -keptRank
		}
		// several alterations of one object keep the order they were rendered in
		if c := tieCompare(changes[a], changes[b]); c != 0 {
			return c
		}
		return a - b
	})
	for i := range predecessors {
		if len(predecessors[i]) == 0 {
			ready.add(i)
		}
	}
	var out []model.PlannedChange
	for {
		i, ok := ready.poll()
		if !ok {
			break
		}
		out = append(out, changes[i])
		for _, depIdx := range dependentsOfTarget[changes[i].Target] {
			if depIdx != i {
				if _, had := predecessors[depIdx][changes[i].Target]; had {
					delete(predecessors[depIdx], changes[i].Target)
					if len(predecessors[depIdx]) == 0 {
						ready.add(depIdx)
					}
				}
			}
		}
	}
	if len(out) < len(changes) {
		var cycle []string
		for i, c := range changes {
			if len(predecessors[i]) > 0 {
				cycle = append(cycle, c.Target.String())
			}
		}
		return nil, NewPlanningErrorf("namespace '%s': dependency cycle involving %s",
			namespace, joinComma(cycle))
	}
	return out, nil
}

func joinComma(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}

// coverRecreatedChildren records the children a recreated object's CREATE
// fragment re-materializes into coveredByParent — a partition's columns
// come back with its CREATE, exactly as a MISSING create's covered children
// do.
func coverRecreatedChildren(d spi.Dialect, dropped model.ObjectId,
	desired model.SchemaSnapshot,
	coveredByParent coverage) {
	synthetic := model.Difference{ID: dropped, Type: model.DifferenceMissing}
	for _, child := range spi.CoveredChildren(d, synthetic, desired) {
		if expected := definitionIn(desired, child); expected != nil {
			coveredByParent.set(dropped, child, expected)
		}
	}
}

// coverage is the covered-children map of spec 5.8.4 for a difference
// list and desired snapshot.
func (pb *planBuilder) coverage(differences []model.Difference, newIDs map[model.ObjectId]model.ObjectId) (coverage, error) {
	covered := coverage{}
	moved := model.NewObjectSet()
	for _, id := range newIDs {
		moved.Add(id)
	}
	for _, diff := range differences {
		// a renamed object is not created, so nothing comes with it
		if diff.Type != model.DifferenceMissing || moved.Has(diff.ID) {
			continue
		}
		for _, child := range spi.CoveredChildren(pb.dialect, diff, pb.desired) {
			if child == diff.ID {
				continue
			}
			expected := definitionIn(pb.desired, child)
			if expected == nil {
				return nil, NewPlanningErrorf("namespace '%s': dialect claims %s covers %s, which is not in the desired snapshot",
					pb.targetNamespace, diff.ID, child)
			}
			covered.set(diff.ID, child, expected)
		}
	}
	return covered, nil
}

// renderWith calls dialect.Render and classifies failures per spec 7: a
// PlanningError already naming this namespace passes through, one without
// it is prefixed, ErrInvalidArgument passes through, and anything else is
// wrapped as a render failure.
func renderWith(d spi.Dialect, targetNamespace string, difference model.Difference,
	snapshot, desired, actual model.SchemaSnapshot, options spi.RenderOptions,
	mayBeEmpty bool) ([]model.PlannedChange, error) {
	var rendered []model.PlannedChange
	var err error
	if richer, ok := d.(spi.ActualRenderer); ok {
		rendered, err = richer.RenderWithActual(difference, desired, actual, targetNamespace, options)
	} else {
		rendered, err = d.Render(difference, snapshot, targetNamespace, options)
	}
	if err != nil {
		var planning *PlanningError
		if errors.As(err, &planning) {
			if containsNamespace(err.Error(), targetNamespace) {
				return nil, err
			}
			return nil, NewPlanningErrorf("namespace '%s': %s",
				targetNamespace, planning.Error()).WithCause(err)
		}
		if errors.Is(err, ErrInvalidArgument) {
			return nil, err
		}
		return nil, NewPlanningErrorf("namespace '%s': dialect failed to render %s",
			targetNamespace, difference.ID).WithCause(err)
	}
	// nothing to remove, for example privileges equal to the defaults, or
	// nothing that the renames leave to do
	if len(rendered) == 0 && !mayBeEmpty && difference.Type != model.DifferenceUnexpected &&
		len(options.Renames) == 0 {
		return nil, NewPlanningErrorf("namespace '%s': dialect rendered no changes for %s",
			targetNamespace, difference.ID)
	}
	return rendered, nil
}

func containsNamespace(message, namespace string) bool {
	return strings.Contains(message, "namespace '"+namespace+"'")
}
