package reconciler

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
)

// ReconcilePolicy governs what a plan may do with each safety class of
// change, and with UNSUPPORTED differences (spec 3.3). The unsupported
// decision governs differences, not changes; DecisionApply is never
// permitted for it. UnsupportedCategories overrides Unsupported per
// difference category: for KindOther objects the category is the dialect's
// name prefix before ':' (for example "extension", "comment", "policy"; a
// name without a prefix is "relation"), for other kinds it is the lowercased
// ObjectKind name.
//
// The destructive decision can be narrowed: DestructiveObjects decides for one
// object, DestructiveCategories for a kind and action ("column:alter") or a
// whole kind ("column"). The most specific entry wins. These approvals stay
// valid for every later change they describe. ApprovedChanges approves single
// changes instead, by the ApprovalCode the plan shows, and comes before all of
// them.
//
// Build policies from DefaultPolicy or ReportOnlyPolicy and adjust them with
// the WithXxx methods, or validate a fully specified policy with
// NewReconcilePolicy. The zero value is not a policy: it has no decisions, and
// Builder.Build rejects it. A WithXxx method that fails returns it too, so an
// ignored error cannot approve anything.
type ReconcilePolicy struct {
	additive              Decision
	rebuild               Decision
	destructive           Decision
	unsupported           Decision
	unsupportedCategories map[string]Decision
	prune                 bool
	destructiveCategories map[string]Decision
	destructiveObjects    map[model.ObjectId]Decision
	approvedChanges       map[string]struct{}
}

var approvalCodePattern = regexp.MustCompile("^[0-9a-f]{32}$")

// DestructiveAction is what a DESTRUCTIVE change does to its target (spec 3.3).
type DestructiveAction string

const (
	DestructiveCreate   DestructiveAction = "create"
	DestructiveAlter    DestructiveAction = "alter"
	DestructiveDrop     DestructiveAction = "drop"
	DestructiveRecreate DestructiveAction = "recreate"
)

// validDestructiveCategory reports whether category is <kind> or
// <kind>:<action>.
func validDestructiveCategory(category string) bool {
	kind, action, hasAction := strings.Cut(category, ":")
	if hasAction {
		switch DestructiveAction(action) {
		case DestructiveCreate, DestructiveAlter, DestructiveDrop, DestructiveRecreate:
		default:
			return false
		}
	}
	for _, k := range model.AllObjectKinds() {
		if k != model.KindOther && strings.ToLower(k.String()) == kind {
			return true
		}
	}
	return false
}

// NewReconcilePolicy validates a fully specified policy: every decision must be
// set, and Unsupported and every UnsupportedCategories value must not be
// DecisionApply (ErrInvalidArgument). unsupportedCategories may be nil.
func NewReconcilePolicy(additive, rebuild, destructive, unsupported Decision,
	unsupportedCategories map[string]Decision, prune bool) (ReconcilePolicy, error) {
	p := ReconcilePolicy{
		additive:              additive,
		rebuild:               rebuild,
		destructive:           destructive,
		unsupported:           unsupported,
		unsupportedCategories: cloneMap(unsupportedCategories),
		prune:                 prune,
	}
	if name, d := p.missingDecision(); name != "" {
		return ReconcilePolicy{}, requireDecision(name, d)
	}
	if unsupported == DecisionApply {
		return ReconcilePolicy{}, model.InvalidArgumentErrorf("unsupported must not be APPLY")
	}
	for category, d := range unsupportedCategories {
		if err := requireUnsupportedCategory(category, d); err != nil {
			return ReconcilePolicy{}, err
		}
	}
	return p, nil
}

// missingDecision names the first of the four decisions that was never set or
// is unknown, or returns "".
func (p ReconcilePolicy) missingDecision() (string, Decision) {
	for _, c := range []struct {
		name     string
		decision Decision
	}{
		{"additive", p.additive}, {"rebuild", p.rebuild},
		{"destructive", p.destructive}, {"unsupported", p.unsupported},
	} {
		if !c.decision.valid() {
			return c.name, c.decision
		}
	}
	return "", 0
}

func requireUnsupportedCategory(category string, d Decision) error {
	if err := requireDecision("unsupported category '"+category+"'", d); err != nil {
		return err
	}
	if d == DecisionApply {
		return model.InvalidArgumentErrorf("unsupported categories must not be APPLY")
	}
	return nil
}

// DefaultPolicy is the spec's ReconcilePolicy.defaults(): APPLY additive,
// APPLY rebuild, FAIL destructive, FAIL unsupported, prune false.
func DefaultPolicy() ReconcilePolicy {
	return ReconcilePolicy{
		additive:              DecisionApply,
		rebuild:               DecisionApply,
		destructive:           DecisionFail,
		unsupported:           DecisionFail,
		unsupportedCategories: map[string]Decision{},
	}
}

// ReportOnlyPolicy is the spec's ReconcilePolicy.reportOnly(): REPORT for
// every class, prune false.
func ReportOnlyPolicy() ReconcilePolicy {
	return ReconcilePolicy{
		additive:              DecisionReport,
		rebuild:               DecisionReport,
		destructive:           DecisionReport,
		unsupported:           DecisionReport,
		unsupportedCategories: map[string]Decision{},
	}
}

// Additive is the decision for ADDITIVE changes.
func (p ReconcilePolicy) Additive() Decision { return p.additive }

// Rebuild is the decision for REBUILD changes.
func (p ReconcilePolicy) Rebuild() Decision { return p.rebuild }

// Destructive is the decision for DESTRUCTIVE changes.
func (p ReconcilePolicy) Destructive() Decision { return p.destructive }

// Unsupported is the fallback decision for UNSUPPORTED differences.
func (p ReconcilePolicy) Unsupported() Decision { return p.unsupported }

// UnsupportedCategories are the per-category overrides of Unsupported.
func (p ReconcilePolicy) UnsupportedCategories() map[string]Decision {
	return cloneMap(p.unsupportedCategories)
}

// DestructiveCategories are the overrides of Destructive per <kind> or
// <kind>:<action>.
func (p ReconcilePolicy) DestructiveCategories() map[string]Decision {
	return cloneMap(p.destructiveCategories)
}

// DestructiveObjects are the overrides of Destructive for single objects.
func (p ReconcilePolicy) DestructiveObjects() map[model.ObjectId]Decision {
	return cloneMap(p.destructiveObjects)
}

// ApprovedChanges are the codes of the changes approved on their own, sorted.
func (p ReconcilePolicy) ApprovedChanges() []string {
	return slices.Sorted(maps.Keys(p.approvedChanges))
}

// cloneMap copies m; unlike maps.Clone it never returns nil.
func cloneMap[K comparable](m map[K]Decision) map[K]Decision {
	out := make(map[K]Decision, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Prune is the opt-in DROP of UNEXPECTED objects (spec 5.5).
func (p ReconcilePolicy) Prune() bool { return p.prune }

func (p ReconcilePolicy) copy() ReconcilePolicy {
	p.unsupportedCategories = p.UnsupportedCategories()
	p.destructiveCategories = p.DestructiveCategories()
	p.destructiveObjects = p.DestructiveObjects()
	return p
}

// WithAdditive returns a copy with the additive decision replaced.
// Builder.Build rejects a decision that was never set.
func (p ReconcilePolicy) WithAdditive(d Decision) ReconcilePolicy {
	q := p.copy()
	q.additive = d
	return q
}

// WithRebuild returns a copy with the rebuild decision replaced.
// Builder.Build rejects a decision that was never set.
func (p ReconcilePolicy) WithRebuild(d Decision) ReconcilePolicy {
	q := p.copy()
	q.rebuild = d
	return q
}

// WithDestructive returns a copy with the destructive decision replaced.
// Builder.Build rejects a decision that was never set.
func (p ReconcilePolicy) WithDestructive(d Decision) ReconcilePolicy {
	q := p.copy()
	q.destructive = d
	return q
}

// WithDestructiveCategory overrides the destructive decision for one category
// of change: a lowercased ObjectKind name, optionally with an action, for
// example "column:alter" or "table:drop". An unknown category is rejected
// (ErrInvalidArgument).
func (p ReconcilePolicy) WithDestructiveCategory(category string, d Decision) (ReconcilePolicy, error) {
	// a misspelt category must not silently leave its changes to the fallback
	if !validDestructiveCategory(category) {
		return ReconcilePolicy{}, model.InvalidArgumentErrorf("unknown destructive category '%s',"+
			" expected <kind> or <kind>:<create|alter|drop|recreate>", category)
	}
	if err := requireDecision("destructive category '"+category+"'", d); err != nil {
		return ReconcilePolicy{}, err
	}
	q := p.copy()
	q.destructiveCategories[category] = d
	return q, nil
}

// WithDestructiveObject overrides the destructive decision for the changes to
// one object; an id that breaks the ObjectId contract is rejected.
func (p ReconcilePolicy) WithDestructiveObject(id model.ObjectId, d Decision) (ReconcilePolicy, error) {
	if err := id.Validate(); err != nil {
		return ReconcilePolicy{}, err
	}
	if err := requireDecision("decision for "+id.String(), d); err != nil {
		return ReconcilePolicy{}, err
	}
	q := p.copy()
	q.destructiveObjects[id] = d
	return q, nil
}

// WithApprovedChange approves one DESTRUCTIVE change of one object by its
// PlannedChange.ApprovalCode, whatever the other entries say. A change from or
// to another definition has another code. A malformed code is rejected
// (ErrInvalidArgument).
func (p ReconcilePolicy) WithApprovedChange(approvalCode string) (ReconcilePolicy, error) {
	if !approvalCodePattern.MatchString(approvalCode) {
		return ReconcilePolicy{}, model.InvalidArgumentErrorf(
			"invalid approval code '%s', expected 32 lowercase hexadecimal digits", approvalCode)
	}
	q := p.copy()
	q.approvedChanges = maps.Clone(p.approvedChanges)
	if q.approvedChanges == nil {
		q.approvedChanges = map[string]struct{}{}
	}
	q.approvedChanges[approvalCode] = struct{}{}
	return q, nil
}

// approves reports whether the change is approved by its own code.
func (p ReconcilePolicy) approves(change model.PlannedChange) bool {
	_, ok := p.approvedChanges[change.ApprovalCode]
	return ok
}

// WithUnsupported returns a copy with the unsupported decision replaced;
// DecisionApply is rejected.
func (p ReconcilePolicy) WithUnsupported(d Decision) (ReconcilePolicy, error) {
	if err := requireDecision("unsupported", d); err != nil {
		return ReconcilePolicy{}, err
	}
	if d == DecisionApply {
		return ReconcilePolicy{}, model.InvalidArgumentErrorf("unsupported must not be APPLY")
	}
	q := p.copy()
	q.unsupported = d
	return q, nil
}

// WithUnsupportedCategory overrides the unsupported decision for one
// difference category; DecisionApply is rejected.
func (p ReconcilePolicy) WithUnsupportedCategory(category string, d Decision) (ReconcilePolicy, error) {
	if err := requireUnsupportedCategory(category, d); err != nil {
		return ReconcilePolicy{}, err
	}
	q := p.copy()
	q.unsupportedCategories[category] = d
	return q, nil
}

// WithPrune returns a copy with prune replaced — the opt-in deletion of
// UNEXPECTED objects (spec 5.5).
func (p ReconcilePolicy) WithPrune(prune bool) ReconcilePolicy {
	q := p.copy()
	q.prune = prune
	return q
}

// DecisionFor is the decision governing a change of the given safety class.
func (p ReconcilePolicy) DecisionFor(safety model.ChangeSafety) Decision {
	switch safety {
	case model.SafetyAdditive:
		return p.additive
	case model.SafetyRebuild:
		return p.rebuild
	default:
		return p.destructive
	}
}

// DestructiveDecision is the decision governing a DESTRUCTIVE change: object,
// then kind and action, then kind, then Destructive.
func (p ReconcilePolicy) DestructiveDecision(target model.ObjectId, action DestructiveAction) Decision {
	if d, ok := p.destructiveObjects[target]; ok {
		return d
	}
	kind := strings.ToLower(target.Kind.String())
	if d, ok := p.destructiveCategories[kind+":"+string(action)]; ok {
		return d
	}
	if d, ok := p.destructiveCategories[kind]; ok {
		return d
	}
	return p.destructive
}

// UnsupportedDecision is the decision governing an UNSUPPORTED difference,
// per the category override — spec 3.3's
// unsupportedCategories.getOrDefault(category, unsupported).
func (p ReconcilePolicy) UnsupportedDecision(d model.Difference) Decision {
	if d, ok := p.unsupportedCategories[categoryOf(d)]; ok {
		return d
	}
	return p.unsupported
}

// categoryOf is the policy category of a difference's object: the OTHER name
// prefix before ':', else the lowercased kind name (spec 3.3).
func categoryOf(d model.Difference) string {
	id := d.ID
	if id.Kind == model.KindOther {
		if colon := strings.Index(id.Name, ":"); colon >= 0 {
			return id.Name[:colon]
		}
		return "relation"
	}
	return strings.ToLower(id.Kind.String())
}
