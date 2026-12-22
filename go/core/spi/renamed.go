package spi

import "github.com/EpicQuest-Studios/schema-reconciler/go/core/model"

// RenamedID returns the id an object has once the active rename hints have run
// (spec 5.5.1).
func RenamedID(id model.ObjectId, renames []model.RenameHint) model.ObjectId {
	for _, hint := range renames {
		if hint.From == id {
			return hint.To
		}
	}
	for _, hint := range renames {
		if hint.From.Parent == "" && id.Parent != "" && hint.From.Name == id.Parent {
			id.Parent = hint.To.Name
			break
		}
	}
	return id
}

// RenamedSnapshot returns the snapshot as the active rename hints leave it:
// ids and dependencies only.
func RenamedSnapshot(snapshot model.SchemaSnapshot, renames []model.RenameHint) model.SchemaSnapshot {
	if len(renames) == 0 {
		return snapshot
	}
	objects := make(map[model.ObjectId]model.SchemaObject, len(snapshot.Objects))
	for _, object := range snapshot.Objects {
		deps := model.NewObjectSet()
		for dep := range object.DependsOn {
			deps.Add(RenamedID(dep, renames))
		}
		object.ID = RenamedID(object.ID, renames)
		object.DependsOn = deps
		objects[object.ID] = object
	}
	return model.NewSchemaSnapshot(objects)
}
