# schema-reconciler — Go

Go implementation of the language-neutral [SPEC.md](../SPEC.md), under the
normative [Go binding](BINDING.md). See the [root README](../README.md)
for what schema reconciliation is and how the engine works.

## Packages

| Package | Contents |
|---|---|
| `…/go/core` (`reconciler`) | API, core algorithm (`NewBuilder`, `SchemaReconciler`, policy, reports) |
| `…/go/core/model` | Object ids/kinds, definitions, differences, plans (spec §4) |
| `…/go/core/spi` | Dialect SPI + the `database/sql` adapter (`spi.NewDB`) |
| `…/go/postgresql` | PostgreSQL 14+ dialect |
| `…/go/sqlite` | SQLite 3.37+ dialect and `database/sql` session adapters |
| `…/go/tck` | Dialect conformance suite (`testing`, C-01…C-77) |

Zero runtime dependencies — the core and dialects build on `database/sql`
alone. `github.com/jackc/pgx/v5` and `modernc.org/sqlite` are **test-only**
dependencies used by the live PostgreSQL and SQLite suites; applications
supply their own driver.

## Getting started

The module is published **on GitHub only**. `GOPRIVATE` makes Go fetch it
straight from GitHub instead of asking Go's public proxy and checksum
database:

```bash
go env -w GOPRIVATE='github.com/EpicQuest-Studios/*'   # add to an existing value, if any
go get github.com/EpicQuest-Studios/schema-reconciler/go@v0.14.1
```

Or through the **static GOPROXY on GitHub Pages** — the same mechanism
as the Maven and npm registries (leave `GOPRIVATE` unset for this one, it
bypasses the proxy):

```bash
export GOPROXY=https://epicquest-studios.github.io/schema-reconciler/go,https://proxy.golang.org,direct
export GONOSUMDB='github.com/EpicQuest-Studios/*'
go get github.com/EpicQuest-Studios/schema-reconciler/go@v0.14.1
```

Implementing a dialect for another database? Depend on `…/go/core` +
`…/go/core/spi`, and use `…/go/tck` to run the conformance suite against it.

### Publishing

The [release workflow](../.github/workflows/release.yml) builds, signs and
publishes this module together with the Java and TypeScript packages (see
[Verifying a download](../README.md#verifying-a-download)). `go get` fetches
module source, so the proxy can be static files:
`scripts/publish-pages.sh` writes the `@v/` layout (`list`,
`<version>.info`, `.mod`, `.zip`, `@latest`) into a checkout of the
`gh-pages` branch. `go get` straight from GitHub needs the tag
`go/v<version>`, which the workflow pushes too.

To remove a version, `git rm` its files on `gh-pages`, drop the entry from
`@v/list`, and push.

## Usage

### PostgreSQL

```go
db, _ := sql.Open("pgx", "postgres://app:app@localhost/appdb")
ds := spi.NewDB(db, postgresql.MetadataProbe)

desired, err := core.DesiredStateOfPath("db/schema.sql")
if err != nil {
	log.Fatal(err)
}
reconciler, err := core.NewBuilder().
	DataSource(ds).
	Namespace("svc").
	DesiredState(desired).
	Dialect(postgresql.Dialect{}).
	Build()
if err != nil {
	log.Fatal(err)
}

report, err := reconciler.Reconcile(context.Background())
if err != nil {
	log.Fatal(err)
}
fmt.Printf("schema svc: %d applied, %d reported, %d unexpected\n",
	len(report.Applied), len(report.Reported), len(report.Unexpected))
```

### SQLite

With a SQLite `database/sql` driver registered by the application (the
repository's tests blank-import `modernc.org/sqlite`, whose driver name is
`"sqlite"`):

```go
db, _ := sql.Open("sqlite", "file:app.db")
ds := sqlite.NewDB(db)

desired, err := core.DesiredStateOfPath("db/schema.sql")
if err != nil {
	log.Fatal(err)
}
sqliteReconciler, err := core.NewBuilder().
	DataSource(ds).
	Namespace("main").
	DesiredState(desired).
	Dialect(sqlite.New()).
	Build()
if err != nil {
	log.Fatal(err)
}

report, err := sqliteReconciler.Reconcile(context.Background())
if err != nil {
	log.Fatal(err)
}
fmt.Printf("schema main: %d applied, %d reported, %d unexpected\n",
	len(report.Applied), len(report.Reported), len(report.Unexpected))
```

SQLite's default target namespace is the `main` database schema; it is
passed explicitly — the builder itself has no namespace default.
`sqlite.New()` returns the stateless SQLite `Dialect` (equivalent to
`sqlite.Dialect{}`).

Use `sqlite.NewDB(db)` rather than the generic `spi.NewDB` adapter for
SQLite. The generic adapter lazily opens a `database/sql` transaction on
the first statement, and that transaction uses SQLite's deferred `BEGIN`;
the dialect would then be unable to execute its required `BEGIN IMMEDIATE`
lock acquisition. The SQLite adapter implements the JDBC-like transaction
surface with explicit transaction statements and defers scratch-schema
`DETACH` cleanup until commit or rollback.
`sqlite.NewConn(conn)` adapts an already pinned `*sql.Conn`.

`sqlite.MetadataProbe` queries `SELECT sqlite_version()` and fills the
exact `spi.DatabaseMetadata.SQLiteVersion` required by dialect selection;
the adapters call it from their `Metadata` method, so applications
normally do not call it directly. SQLite 3.37.0 and later is supported.
On SQLite 3.53.0 and later, supported `ALTER TABLE ... ALTER COLUMN ...
SET/DROP NOT NULL` changes render in place, as do named `CHECK` constraint
additions/drops on SQLite 3.53.1 and later; older supported engines use the generalized table rebuild of
[SPEC.md Appendix D](../SPEC.md#appendix-d-sqlite-profile). On SQLite 3.54.0+,
direct column add/drop/rename involving `ROWID`, `_ROWID_` or `OID` is avoided
as required by SQLite.

A rebuild keeps the row ids, so full-text tables over the table stay valid.
When a new column type converts stored values, the plan names the column and
the conversion, for example `converts stored values of v from TEXT to INTEGER
('007' becomes 7)`. A change that only spells a type differently, such as
`VARCHAR(50)` to `VARCHAR(100)`, alters no value and runs under the default
policy; the table is still copied, which takes time on a large one.

Of the conformance scenarios C-01…C-77, SQLite skips C-10 and
C-37…C-67. They cover objects SQLite does not have, such as routines,
enums, domains, sequences, policies and grants. All others run.

### Common operations

Dry run for review:

```go
plan, _ := reconciler.Plan(context.Background())
os.WriteFile("schema-plan.sql", []byte(plan.ToSQL()), 0o644)
```

Limit how long a statement may run on PostgreSQL with `StatementTimeout`. It covers every statement of the run,
also the index builds of `ConcurrentIndexes(true)` and the validations of `StagedConstraints(true)`, which run after the
main changes are committed. If one of those takes too long, the run fails but the main changes stay. Run it
again with a higher limit to complete the rest.

Save a plan and apply it later:

```go
plan, _ := reconciler.Plan(context.Background())
os.WriteFile("schema-plan.json", plan.ToJSON(), 0o644)
// later, with a reconciler configured the same way
saved, _ := os.ReadFile("schema-plan.json")
report, err := reconciler.ApplyJSON(context.Background(), string(saved))
```

The two sides may run in different processes, for example a review step and a deployment. The applying
side computes the plan itself and refuses the saved one with `ErrStalePlan` unless both are identical,
so an edited file never reaches the database. Use the same desired script, library version and planning
settings (`WithPrune`, `Rename`, `Retire`, `ConcurrentIndexes` and so on) on both sides. What the
policy approves may differ.

Approve destructive changes. The default policy refuses anything that can lose data. The error names each
refused change with its approval code, for example `DROP COLUMN orders.note (approval code 3f9a…)`, and so
does the saved plan. Pass the code to approve that one change:

```go
policy, err := core.DefaultPolicy().WithPrune(true).
	WithApprovedChange("<approval code>")
```

Start every policy from `core.DefaultPolicy()` or `core.ReportOnlyPolicy()`, and check the errors. An empty
`core.ReconcilePolicy{}` is not the default policy. It has no decisions, and a `With...` call that fails
returns it, so `Build()` refuses it. `Build()` also refuses a `DesiredState` that could not be read.

A change from another old definition or to another new one has another code and is refused again. Codes that
no longer match anything do no harm, so they can stay in the policy. A partition that is dropped with its
table has its own code. Limits:

- A code covers definitions, not rows. It does not notice that a table has gained data.
- It does not tell which comments, grants and owners go with a dropped object. The plan's differences do.
- An exact repetition of the same change matches the same code again.
- The namespace is not part of the code, so a code from staging also works in production. To approve a
  change in one namespace only, set the policy for that namespace only.

To approve exactly one reviewed plan as a whole, save it and apply it as above: it is refused once the
schema has changed.

Approvals by object, by kind or for everything are *standing*: they also allow every later change that they
describe.

```go
note := model.MustObjectId(model.KindColumn, "note", "orders")
byObject, err := policy.WithDestructiveObject(note, core.DecisionApply)
byKind, err := policy.WithDestructiveCategory("column:alter", core.DecisionApply)
everything := policy.WithDestructive(core.DecisionApply)
```

`WithPrune(true)` drops objects that the script does not mention. Under the default policy that includes indexes, views,
triggers and, on PostgreSQL, constraints, because they hold no rows of their own; only drops that lose data need approval.
To limit it, pass a `PruneFilter`, or leave pruning off and name single objects with `Retire`.

Prove a plan on a copy before you apply it. `Prove(ctx, plan, options)` recreates the current schema in a scratch database, inserts
your seed rows, runs the plan there, and checks that the schema is the desired one and that the rows are still there.
The real database is only read:

```go
reconciler, err := core.NewBuilder().
	DataSource(ds).
	ScratchDataSource(scratchDatabase). // another, empty database
	Namespace("svc").
	DesiredState(desired).
	Dialect(postgresql.Dialect{}).
	Build()
// ...
plan, err := reconciler.Plan(ctx)
// ...
if _, err := reconciler.Prove(ctx, plan, core.ProofOfSeed(`
	INSERT INTO customers (id, email) VALUES (1, 'a@example.com'), (2, NULL);
	INSERT INTO orders (id, customer_id) VALUES (10, 1);`)); err != nil {
	return err // errors.Is(err, core.ErrProof)
}
_, err = reconciler.Apply(ctx, plan)
```

The proof fails if the plan fails on the copy, or if a row or value is lost or changed. If the plan drops or converts
seeded values on purpose, approve that change by its code or its object; "allow everything destructive" is not enough. So a
forgotten rename hint is found here, not in production. The error gives the object, the number of values and the code.

Hooks do not run in a proof. If the plan may depend on one, for example a backfill before a new unique index, the proof
fails until you seed the rows as they are *after* the hook and name the hook:

```go
// the hook "backfill-email" gives every customer an e-mail address
seed := "INSERT INTO customers (id, email) VALUES (1, 'a@example.com'), (2, 'unknown-2')"
_, err = reconciler.Prove(ctx, plan, core.ProofOfSeed(seed).WithHooksInSeed("backfill-email"))
```

`ScratchDataSource` must point to another database than the real one, in which the schema does not exist yet. A new PostgreSQL
database already has an empty schema `public`; to prove that one, remove it there once with `DROP SCHEMA public;`. The
scratch server needs the same major version, roles and extensions. A proof finds only what your seed rows contain, and says
nothing about how long the plan takes on a large table.

In a build pipeline, `ProveJSON(ctx, savedPlan, options)` proves a plan saved in an earlier step.
`core.ProofOfSchema()` proves the schema without rows. An empty `core.ProofOptions{}` is refused.

Bootstrap a desired-state script from an existing schema (no `DesiredState` needed):

```go
dumper, _ := core.NewBuilder().
	DataSource(ds).
	Namespace("svc").
	Dialect(postgresql.Dialect{}).
	Build()
script, _ := dumper.Dump(context.Background()) // namespace-neutral script
```

`Dump` reads the catalog under the namespace lock and renders it as a
`${namespace}`-placeholder script in dependency order — feeding it back
via `core.DesiredStateOfScript(script)` converges the same schema with
an empty plan. Objects the dialect cannot express as DDL become
`-- folded:` / `-- unsupported:` comment lines rather than being
silently dropped.

For PostgreSQL, the connecting role can be least-privilege:

```sql
GRANT USAGE, CREATE ON SCHEMA svc TO app_reconciler;
GRANT CREATE ON DATABASE appdb TO app_reconciler;  -- scratch replay only; see SPEC.md A.4
```

PostgreSQL environments that cannot grant `CREATE ON DATABASE` point
`ScratchDataSource` at a separate scratch database instead.

Objects managed by another tool can be left out of the reconcile entirely:

```go
scoped, _ := core.NewBuilder().
	DataSource(ds).
	Namespace("svc").
	DesiredState(desired).
	Dialect(postgresql.Dialect{}).
	Filter(func(id model.ObjectId) bool {
		return !strings.HasPrefix(id.Name, "staging_")
	}).
	Build()
```

`Filter` hides the rejected objects — plus their children, mirrored
annotations and followers — from both snapshots, so an
externally-managed object produces no difference, no change and no
unexpected report, and plan staleness is scoped to what remains visible.

## Connecting a driver

The API is driver-agnostic: `spi.DB`/`spi.Conn` abstract `database/sql`,
with the same session semantics JDBC exposes (`AutoCommit`/`SetAutoCommit`
modeled as explicit `BEGIN`/`COMMIT`). PostgreSQL uses the generic
`spi.NewDB(db, postgresql.MetadataProbe)` adapter; its tests use
`github.com/jackc/pgx/v5/stdlib`.

SQLite uses the specialized `sqlite.NewDB(db)` and `sqlite.NewConn(conn)`
adapters described above. The `go/sqlite` package's database access uses
only the standard-library `database/sql` API, and the package never imports
a SQLite driver. Its tests blank-import `modernc.org/sqlite`; applications
may use another SQLite `database/sql` driver when it honours explicit
transaction statements.

## Build and test

From this directory:

```bash
go generate ./...   # sync sql/postgresql/*.sql for //go:embed
go vet ./...
go test ./...
```

Core tests run against an in-memory fake database — no real DB needed.
The PostgreSQL tests use the pgx driver against a PostgreSQL 14+
database and skip when none answers. Point them at one via env vars:

```bash
RECONCILER_TEST_URL=postgres://rcl:rcl@localhost:55999/rcl?sslmode=disable \
    go test ./...
```

(`RECONCILER_TEST_USER`/`RECONCILER_TEST_PASSWORD` override credentials
separately.) The fixtures in [`../java/fixtures/`](../java/fixtures/) —
deployment and the obfuscated schema corpus — are shared with the Java
and TypeScript implementations; corpus-01 needs `vector`/`pg_trgm` and
skips otherwise.

SQLite tests use embedded databases through `modernc.org/sqlite`, so no
external service, container or `RECONCILER_TEST_URL` is required. They
are included in `go test ./...`; run `go test ./sqlite` for just the
SQLite package.

## License

Licensed under the [Apache License, Version 2.0](../LICENSE).
