import { ObjectId } from "../model/ObjectId.ts";
import type { RenameHint } from "../model/RenameHint.ts";
import { SchemaObject } from "../model/SchemaObject.ts";
import { SchemaSnapshot } from "../model/SchemaSnapshot.ts";

/** The id an object has once the active rename hints have run (spec 5.5.1). */
export function renamedId(id: ObjectId, renames: readonly RenameHint[]): ObjectId {
    const exact = renames.find(hint => hint.from.equals(id));
    if (exact !== undefined) {
        return exact.to;
    }
    const parent = renames.find(hint => hint.from.parent === undefined
            && hint.from.name === id.parent);
    return parent === undefined ? id : new ObjectId(id.kind, id.name, parent.to.name);
}

/** The snapshot as the active rename hints leave it: ids and dependencies only. */
export function renamedSnapshot(snapshot: SchemaSnapshot,
        renames: readonly RenameHint[]): SchemaSnapshot {
    if (renames.length === 0) {
        return snapshot;
    }
    const objects: [ObjectId, SchemaObject][] = [];
    for (const object of snapshot.objects.values()) {
        const id = renamedId(object.id, renames);
        objects.push([id, new SchemaObject(id, object.definition,
                [...object.dependsOn].map(dep => renamedId(dep, renames)), object.attributes)]);
    }
    return SchemaSnapshot.of(objects);
}
