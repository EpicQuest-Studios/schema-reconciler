package reconciler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// evaluation is the result of policy evaluation: a decision per change
// (parallel to plan.Changes), and the blocked object that demoted each
// demoted change.
type evaluation struct {
	decisions []Decision
	demotedBy map[int]model.ObjectId
}

// evaluatePolicy is the policy evaluation of spec 3.3, in the spec's exact
// order: fail check, recreate pairing, then prerequisite closure to a fixed
// point.
func evaluatePolicy(d spi.Dialect, policy ReconcilePolicy, plan *model.ReconcilePlan,
	actual, desired model.SchemaSnapshot, covered coverage) (*evaluation, error) {
	byTarget := map[model.ObjectId][]int{}
	for i, c := range plan.Changes {
		byTarget[c.Target] = append(byTarget[c.Target], i)
	}
	decisions := make([]Decision, len(plan.Changes))
	var refused []string
	refuse := func(what string) {
		if !slices.Contains(refused, what) {
			refused = append(refused, what)
		}
	}
	for i, change := range plan.Changes {
		var siblings []model.PlannedChange
		for _, at := range byTarget[change.Target] {
			siblings = append(siblings, plan.Changes[at])
		}
		decision := decisionFor(d, policy, change, siblings)
		// a compound change that also drops columns needs their approval too
		for id, expected := range covered[change.Target] {
			if id.Kind == model.KindColumn && expected == nil && id != change.Target && !policy.approves(change) {
				decision = stricter(decision, policy.DestructiveDecision(id, DestructiveDrop))
			}
		}
		if change.IsManual() && decision == DecisionApply {
			decision = DecisionFail
		}
		decisions[i] = decision
		if decision == DecisionFail {
			refuse(describeRefused(d, change, siblings))
		}
	}
	for _, diff := range plan.Differences {
		if diff.Type == model.DifferenceUnsupported &&
			policy.UnsupportedDecision(diff) == DecisionFail {
			refuse("unsupported " + diff.ID.String())
		}
	}
	if len(refused) > 0 {
		more := ""
		if len(refused) > maxRefused {
			more = fmt.Sprintf(" and %d more", len(refused)-maxRefused)
			refused = refused[:maxRefused]
		}
		return nil, NewPolicyViolationError(fmt.Sprintf(
			"namespace '%s': plan contains changes or unsupported differences mapped to FAIL: %s%s",
			plan.TargetNamespace, strings.Join(refused, ", "), more), plan)
	}

	blocked := model.NewObjectSet()
	for i, decision := range decisions {
		if decision != DecisionApply {
			blocked.Add(plan.Changes[i].Target)
		}
	}
	for _, diff := range plan.Differences {
		if diff.Type == model.DifferenceUnsupported && !equalInActual(diff, actual) {
			blocked.Add(diff.ID)
		}
	}

	demotedBy := map[int]model.ObjectId{}
	actualDeps := prerequisitesOf(d, actual)
	actualDependents := reverseDeps(actualDeps)
	desiredDeps := withPreserved(plan.Changes, prerequisitesOf(d, desired), actualDeps)
	for changed := true; changed; {
		changed = false
		for i, change := range plan.Changes {
			if decisions[i] != DecisionApply {
				continue
			}
			// a standalone drop has no prerequisites left to wait for
			drop := change.Action == model.ChangeDrop
			var blocker model.ObjectId
			found := false
			if !drop || contains(desired, change.Target) {
				blocker, found = blockedPrerequisite(change.Target, desiredDeps, blocked)
			}
			if !found {
				blocker, found = blockedUser(d, change, actualDependents, blocked)
			}
			if !found {
				continue
			}
			halves, ok := byTarget[change.Target]
			if !ok {
				halves = []int{i}
			}
			for _, half := range halves {
				if decisions[half] == DecisionApply {
					decisions[half] = DecisionReport
					if _, has := demotedBy[half]; !has {
						demotedBy[half] = blocker
					}
				}
			}
			blocked.Add(change.Target)
			changed = true
		}
	}
	return &evaluation{decisions: decisions, demotedBy: demotedBy}, nil
}

// blockedUser finds a blocked dependent the change needs out of the way: a drop
// needs every change that ends a use of its target, and an alteration those of
// the dependents that are rebuilt around it.
func blockedUser(d spi.Dialect, change model.PlannedChange,
	dependents map[model.ObjectId]model.ObjectSet, blocked model.ObjectSet) (model.ObjectId, bool) {
	for _, id := range edgesOf(dependents, change.Target).Sorted() {
		if !blocked.Has(id) {
			continue
		}
		if change.Action == model.ChangeDrop {
			if !spi.KeepsObject(d, change) {
				return id, true
			}
		} else if spi.MustRebuildAround(d, change, id) {
			return id, true
		}
	}
	return model.ObjectId{}, false
}

// stricter returns the stricter of two decisions: FAIL, then REPORT.
func stricter(a, b Decision) Decision {
	rank := func(d Decision) int {
		return slices.Index([]Decision{DecisionApply, DecisionReport, DecisionFail}, d)
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// decisionFor: an approved code decides first, else the entries for the object
// the change answers for. siblings are the changes with the same target.
func decisionFor(d spi.Dialect, policy ReconcilePolicy, change model.PlannedChange,
	siblings []model.PlannedChange) Decision {
	if change.Safety != model.SafetyDestructive {
		return policy.DecisionFor(change.Safety)
	}
	if policy.approves(change) {
		return DecisionApply
	}
	return policy.DestructiveDecision(spi.ApprovalTarget(d, change), destructiveAction(d, change, siblings))
}

// maxRefused is how many refused changes and objects the error message names.
const maxRefused = 10

// describeRefused names a refused change in the error message, never its
// statements.
func describeRefused(d spi.Dialect, change model.PlannedChange, siblings []model.PlannedChange) string {
	action := change.Action.String()
	if change.Safety == model.SafetyDestructive &&
		destructiveAction(d, change, siblings) == DestructiveRecreate {
		action = "RECREATE"
	}
	what := action + " " + change.Target.String()
	switch {
	case change.IsManual():
		return what + " (manual: " + change.Reason + ")"
	case change.ApprovalCode != "":
		return what + " (approval code " + change.ApprovalCode + ")"
	}
	return what
}

func equalInActual(difference model.Difference, actual model.SchemaSnapshot) bool {
	object, ok := actual.Objects[difference.ID]
	return ok && difference.Expected != nil &&
		*difference.Expected == object.Definition
}

// blockedPrerequisite finds the first blocked object reachable from target
// over desired deps, if any.
func blockedPrerequisite(target model.ObjectId,
	desiredDeps map[model.ObjectId]model.ObjectSet,
	blocked model.ObjectSet) (model.ObjectId, bool) {
	var stack []model.ObjectId
	for id := range desiredDeps[target] {
		stack = append(stack, id)
	}
	seen := model.NewObjectSet()
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen.Has(id) || id == target {
			continue
		}
		seen.Add(id)
		if blocked.Has(id) {
			return id, true
		}
		for next := range desiredDeps[id] {
			stack = append(stack, next)
		}
	}
	return model.ObjectId{}, false
}
