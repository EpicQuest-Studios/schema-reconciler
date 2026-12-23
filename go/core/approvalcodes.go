package reconciler

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// destructiveAction is what a DESTRUCTIVE change does to the object it answers
// for (3.3): both halves of a recreate share one action, a pair that keeps the
// object alters it, and a compound change alters its owner. siblings are the
// changes with the same target.
func destructiveAction(d spi.Dialect, change model.PlannedChange,
	siblings []model.PlannedChange) DestructiveAction {
	dropped, created, kept := false, false, false
	for _, c := range siblings {
		switch c.Action {
		case model.ChangeDrop:
			dropped = true
			kept = kept || spi.KeepsObject(d, c)
		case model.ChangeCreate:
			created = true
		}
	}
	switch {
	case kept || spi.ApprovalTarget(d, change) != change.Target:
		return DestructiveAlter
	case change.Action != model.ChangeAlter && dropped && created:
		return DestructiveRecreate
	}
	return DestructiveAction(strings.ToLower(change.Action.String()))
}

// approvalCodes computes the approval codes of spec 5.7. actual holds the
// objects under the ids the changes use, and oldNames the former name of each
// renamed one, which the children the script does not mention still refer to.
type approvalCodes struct {
	dialect         spi.Dialect
	actual, desired model.SchemaSnapshot
	covered         coverage
	oldNames        map[string]string
	contents        map[string][]model.ObjectId
	used            []map[model.ObjectId]model.ObjectSet
}

// of returns the code per target of an executable DESTRUCTIVE change.
func (a *approvalCodes) of(changes []model.PlannedChange) map[model.ObjectId]string {
	byTarget := map[model.ObjectId][]model.PlannedChange{}
	for _, c := range changes {
		byTarget[c.Target] = append(byTarget[c.Target], c)
	}
	out := map[model.ObjectId]string{}
	for target, siblings := range byTarget {
		var change *model.PlannedChange
		manual := false
		for i, c := range siblings {
			manual = manual || c.IsManual()
			if change == nil && c.Safety == model.SafetyDestructive {
				change = &siblings[i]
			}
		}
		if change != nil && !manual {
			out[target] = a.code(target, destructiveAction(a.dialect, *change, siblings))
		}
	}
	return out
}

func (a *approvalCodes) code(target model.ObjectId, action DestructiveAction) string {
	digest := sha256.New()
	put := func(fields ...string) {
		for _, field := range fields {
			fmt.Fprintf(digest, "%d:%s", len(field), field)
		}
	}
	put(a.dialect.ID(), string(action), target.Kind.String(), target.Parent, target.Name)
	for _, id := range a.affected(target, action).Sorted() {
		put(id.Kind.String(), id.Parent, id.Name)
		for _, snapshot := range []model.SchemaSnapshot{a.actual, a.desired} {
			if definition := definitionIn(snapshot, id); definition != nil {
				put(definition.Canonical())
			} else {
				_, _ = io.WriteString(digest, "-")
			}
		}
	}
	return hex.EncodeToString(digest.Sum(nil))[:32]
}

// affected is the target, what goes or changes with it, and else what makes it
// change.
func (a *approvalCodes) affected(target model.ObjectId, action DestructiveAction) model.ObjectSet {
	out := model.NewObjectSet()
	out.Add(target)
	differs := a.differs(target)
	add := func(id model.ObjectId) {
		out.Add(id)
		differs = differs || a.differs(id)
	}
	_, container := pruneContainers[target.Kind]
	if container && (action == DestructiveDrop || action == DestructiveRecreate) {
		for _, id := range a.contentsOf(target.Name) {
			add(id)
		}
		if old, ok := a.oldNames[target.Name]; ok {
			for _, id := range a.contentsOf(old) {
				add(id)
			}
		}
	}
	for id := range a.covered[target] {
		if !isAnnotation(id.Kind) && a.differs(id) {
			add(id)
		}
	}
	if !differs {
		if a.used == nil {
			a.used = []map[model.ObjectId]model.ObjectSet{
				prerequisitesOf(a.dialect, a.actual), prerequisitesOf(a.dialect, a.desired)}
		}
		for _, edges := range a.used {
			for id := range reachable(target, edges) {
				if !isAnnotation(id.Kind) && a.differs(id) {
					out.Add(id)
				}
			}
		}
	}
	return out
}

func (a *approvalCodes) differs(id model.ObjectId) bool {
	old, wanted := definitionIn(a.actual, id), definitionIn(a.desired, id)
	if old == nil || wanted == nil {
		return old != wanted
	}
	return *old != *wanted
}

func (a *approvalCodes) contentsOf(parent string) []model.ObjectId {
	if a.contents == nil {
		a.contents = map[string][]model.ObjectId{}
		for _, snapshot := range []model.SchemaSnapshot{a.actual, a.desired} {
			for id := range snapshot.Objects {
				if _, contained := pruneContained[id.Kind]; contained && id.Parent != "" && !isAnnotation(id.Kind) {
					a.contents[id.Parent] = append(a.contents[id.Parent], id)
				}
			}
		}
	}
	return a.contents[parent]
}
