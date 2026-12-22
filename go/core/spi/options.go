package spi

import "github.com/EpicQuest-Studios/schema-reconciler/go/core/model"

// RenderOptions carries the optional render-time flags passed to
// Dialect.Render (spec 6.1). The zero value is the default — the analog of
// RenderOptions.DEFAULT.
type RenderOptions struct {
	// ConcurrentIndexes renders index creates and drops in their
	// CONCURRENTLY forms where the dialect supports them (PostgreSQL:
	// CREATE INDEX CONCURRENTLY — non-transactional, so the engine runs
	// those changes after the transactional phase commits).
	ConcurrentIndexes bool

	// StagedConstraints adds a constraint on an existing table without
	// checking the stored rows and validates it by a second,
	// non-transactional change, where the dialect supports it (PostgreSQL:
	// NOT VALID, then VALIDATE CONSTRAINT). Never set for a table the run
	// creates.
	StagedConstraints bool

	// RenamedParents maps parent names rewritten by an active rename hint,
	// old name to new — set on UNEXPECTED renders only. A pruned child of a
	// renamed parent (a COLUMN, TRIGGER and the like) must drop through the
	// new parent name: the old one no longer exists once the rename ran.
	RenamedParents map[string]string

	// ApprovedDrops are unexpected objects approved for prune/retire drops.
	ApprovedDrops []model.ObjectId

	// Renames are the rename hints that run before every other change. The
	// actual snapshot still carries the old names; a render that copies rows
	// or inspects the renamed object must look it up under the new one.
	Renames []model.RenameHint
}
