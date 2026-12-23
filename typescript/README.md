# schema-reconciler — TypeScript

TypeScript implementation of the language-neutral [SPEC.md](../SPEC.md),
under the normative [TypeScript binding](BINDING.md). See the
[root README](../README.md) for what schema reconciliation is and how the
engine works.

## Packages

| Package | Contents |
|---|---|
| `@epicquest-studios/schema-reconciler-core` | API, SPI, core algorithm (Promise-based; see [BINDING.md](BINDING.md)) |
| `@epicquest-studios/schema-reconciler-postgresql` | PostgreSQL dialect |
| `@epicquest-studios/schema-reconciler-sqlite` | SQLite 3.37+ dialect and `node:sqlite` adapter |
| `@epicquest-studios/schema-reconciler-tck` | Dialect conformance suite (`node:test`) |

Zero runtime dependencies. Packages publish compiled ESM (`dist/*.js`)
plus declaration files — plain JavaScript, loadable on any modern Node
(Node cannot type-strip `.ts` inside `node_modules`, so sources are
dev-only; **Node ≥ 22.18** is required for working in this repo).

## Getting started

Packages publish to a **static npm registry on GitHub Pages** — the
same mechanism as the Maven repository. Point your project at it:

```ini
# .npmrc (in the consuming project)
@epicquest-studios:registry=https://epicquest-studios.github.io/schema-reconciler/npm
```

```bash
npm install @epicquest-studios/schema-reconciler-postgresql@0.13.0   # brings -core transitively
# or, for SQLite:
npm install @epicquest-studios/schema-reconciler-sqlite@0.13.0
```

Implementing a dialect for another database? Depend on
`@epicquest-studios/schema-reconciler-core`, and use
`@epicquest-studios/schema-reconciler-tck` to run the
conformance suite against it.

### Publishing

The [release workflow](../.github/workflows/release.yml) builds, signs and
publishes these packages together with the Java and Go ones (see
[Verifying a download](../README.md#verifying-a-download)).

`npm publish` does not apply — the registry is static files. A script,
which the workflow runs, packs the tarballs, merges each version into the packument JSON
(keeping prior versions installable), and writes the registry layout
into a checkout of the `gh-pages` branch:

```bash
npm run build
node scripts/publish-pages.ts --pages <checkout-of-gh-pages> [--override]
# removal works the same as Maven: on gh-pages, git rm the tarball,
# drop the version from both packument files, and push
```

`--override` (alias `--force`) replaces an already-published version in
place; omit it for normal immutable version publishing.

The layout it writes: `npm/tarballs/*.tgz`, plus each packument twice —
`npm/@epicquest-studios/<name>` and `npm/@epicquest-studios%2f<name>` —
because whether `%2f` decodes to a path segment depends on the CDN.
It also creates `.nojekyll` so Pages serves files raw.

## Usage

### PostgreSQL

```ts
import { SchemaReconciler, DesiredState } from "@epicquest-studios/schema-reconciler-core";
import { PostgreSqlDialect } from "@epicquest-studios/schema-reconciler-postgresql";

const reconciler = SchemaReconciler.builder()
        .dataSource(dataSource)             // your SqlDataSource adapter
        .namespace("svc")
        .desiredState(DesiredState.ofPath("db/schema.sql"))
        .dialect(new PostgreSqlDialect())
        .build();

const report = await reconciler.reconcile();
console.log(`schema svc: ${report.applied.length} applied, `
        + `${report.reported.length} reported, `
        + `${report.unexpected.length} unexpected`);
```

### SQLite

SQLite uses the package's ready `node:sqlite` adapter. SQLite's default
target namespace is the `main` database schema; it is passed explicitly —
the builder itself has no namespace default:

```ts
import { SchemaReconciler, DesiredState } from "@epicquest-studios/schema-reconciler-core";
import { SqliteDataSource, SqliteDialect } from "@epicquest-studios/schema-reconciler-sqlite";

const sqliteReconciler = SchemaReconciler.builder()
        .dataSource(new SqliteDataSource("db/app.db"))
        .namespace("main")
        .desiredState(DesiredState.ofPath("db/schema.sql"))
        .dialect(new SqliteDialect())
        .build();

await sqliteReconciler.reconcile();
```

`SqliteDialect` supports SQLite 3.37.0 and later and requires the exact
engine version reported by `node:sqlite`. On SQLite 3.53.0 and later,
supported `ALTER TABLE ... ALTER COLUMN ... SET/DROP NOT NULL` changes
render in place, as do named `CHECK` constraint additions/drops on SQLite 3.53.1 and later; older supported
engines use the generalized table rebuild of [SPEC.md Appendix D](../SPEC.md#appendix-d-sqlite-profile). On SQLite 3.54.0+, direct column add/drop/rename involving `ROWID`, `_ROWID_` or `OID` is avoided as required by SQLite.

### Common operations

Dry run for review:

```ts
import { writeFile } from "node:fs/promises";

const plan = await reconciler.plan();
await writeFile("schema-plan.sql", plan.toSql());
```

Limit how long a statement may run on PostgreSQL with `statementTimeout`. It covers every statement of the run,
also the index builds of `concurrentIndexes(true)` and the validations of `stagedConstraints(true)`, which run after the
main changes are committed. If one of those takes too long, the run fails but the main changes stay. Run it
again with a higher limit to complete the rest.

Save a plan and apply it later:

```ts
import { readFile, writeFile } from "node:fs/promises";

await writeFile("schema-plan.json", (await reconciler.plan()).toJson());
// later, with a reconciler configured the same way
await reconciler.applyJson(await readFile("schema-plan.json", "utf8"));
```

The two sides may run in different processes, for example a review step and a deployment. The applying
side computes the plan itself and refuses the saved one with `StalePlanException` unless both are identical,
so an edited file never reaches the database. Use the same desired script, library version and planning
settings (`prune`, `rename`, `retire`, `concurrentIndexes` and so on) on both sides. What the
policy approves may differ.

Approve destructive changes. The default policy refuses anything that can lose data. The error names each
refused change with its approval code, for example `DROP COLUMN orders.note (approval code 3f9a…)`, and so
does the saved plan. Pass the code to approve that one change:

```ts
const policy = ReconcilePolicy.defaults().withPrune(true)
        .withApprovedChange("<approval code>");
```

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

```ts
policy.withDestructiveObject(new ObjectId(ObjectKind.COLUMN, "note", "orders"), Decision.APPLY);
policy.withDestructiveCategory("column:alter", Decision.APPLY);
policy.withDestructive(Decision.APPLY);
```

`withPrune(true)` drops objects that the script does not mention. Under the default policy that includes indexes, views,
triggers and, on PostgreSQL, constraints, because they hold no rows of their own; only drops that lose data need approval.
To limit it, pass a `pruneFilter`, or leave pruning off and name single objects with `retire`.

Prove a plan on a copy before you apply it. `prove(plan)` recreates the current schema in a scratch database, inserts
your seed rows, runs the plan there, and checks that the schema is the desired one and that the rows are still there.
The real database is only read:

```ts
const reconciler = SchemaReconciler.builder()
        .dataSource(dataSource)
        .scratchDataSource(scratchDatabase)     // another, empty database
        .namespace("svc")
        .desiredState(desired)
        .build();
const plan = await reconciler.plan();
await reconciler.prove(plan, { seed: `
    INSERT INTO customers (id, email) VALUES (1, 'a@example.com'), (2, NULL);
    INSERT INTO orders (id, customer_id) VALUES (10, 1);` });
await reconciler.apply(plan);
```

The proof fails if the plan fails on the copy, or if a row or value is lost or changed. If the plan drops or converts
seeded values on purpose, approve that change by its code or its object; "allow everything destructive" is not enough. So a
forgotten rename hint is found here, not in production. The error gives the object, the number of values and the code.

Hooks do not run in a proof. If the plan may depend on one, for example a backfill before a new unique index, the proof
fails until you seed the rows as they are *after* the hook and name the hook:

```ts
// the hook "backfill-email" gives every customer an e-mail address
await reconciler.prove(plan, {
    seed: "INSERT INTO customers (id, email) VALUES (1, 'a@example.com'), (2, 'unknown-2')",
    hooksInSeed: ["backfill-email"],
});
```

`scratchDataSource` must point to another database than the real one, in which the schema does not exist yet. A new PostgreSQL
database already has an empty schema `public`; to prove that one, remove it there once with `DROP SCHEMA public;`. The
scratch server needs the same major version, roles and extensions. A proof finds only what your seed rows contain, and says
nothing about how long the plan takes on a large table.

In a build pipeline, `proveJson(savedPlan, options)` proves a plan saved in an earlier step.

Bootstrap a desired-state script from an existing schema (no `desiredState` needed):

```ts
const dumper = SchemaReconciler.builder()
        .dataSource(dataSource)
        .namespace("svc")
        .build();
const script = await dumper.dump();   // namespace-neutral desired-state script
```

`dump()` reads the catalog under the namespace lock and renders it as a `${namespace}`-placeholder script in dependency order — feeding it back via `DesiredState.ofScript(script)` converges the same schema with an empty plan. Objects the dialect cannot express as DDL become `-- folded:` / `-- unsupported:` comment lines rather than being silently dropped.

For PostgreSQL, the connecting role can be least-privilege:

```sql
GRANT USAGE, CREATE ON SCHEMA svc TO app_reconciler;
GRANT CREATE ON DATABASE appdb TO app_reconciler;  -- scratch replay only; see SPEC.md A.4
```

PostgreSQL environments that cannot grant `CREATE ON DATABASE` point `scratchDataSource` at a separate scratch database instead.

Objects managed by another tool can be left out of the reconcile entirely:

```ts
const scoped = SchemaReconciler.builder()
        .dataSource(dataSource)
        .namespace("svc")
        .desiredState(desired)
        .filter(id => !id.name.startsWith("staging_"))
        .build();
```

`filter` hides the rejected objects — plus their children, mirrored annotations and followers — from both snapshots, so an externally-managed object produces no difference, no change and no unexpected report, and plan staleness is scoped to what remains visible.

## Connecting a driver

The API is driver-agnostic: it works against the `SqlDataSource` /
`SqlConnection` abstraction from `@epicquest-studios/schema-reconciler-core`, with the
same transaction semantics JDBC exposes (`setAutoCommit` modeled as
explicit `BEGIN`/`COMMIT`). A complete PostgreSQL `pg` adapter is a few
lines — see [packages/postgresql/README.md](packages/postgresql/README.md).
For SQLite, `SqliteDataSource` and `SqliteConnection` are already provided
by [packages/sqlite](packages/sqlite/README.md) over Node's built-in
`node:sqlite` module, so no external driver or database service is needed.

## Build and test

npm workspaces. From this directory:

```bash
npm run build       # tsc emit to each package's dist/ (needed first —
                    # package imports resolve through it)
npm run typecheck   # build + tsc --noEmit across all packages
npm test            # build + every workspace test (node:test)
```

Package `exports` resolve to `dist/` — the compiled artifact consumers
install — so tests and typecheck build first automatically. Working on
`src/` runs under native type stripping; publishing ships `dist/` only.

Core tests run against an in-memory fake database (`FakeDb`) — no real DB needed. The PostgreSQL tests use the `pg` driver against a PostgreSQL 14+ database and skip when none answers. Point them at one via env vars:

```bash
RECONCILER_TEST_URL=postgresql://rcl:rcl@localhost:55999/rcl npm test
```

(`RECONCILER_TEST_USER`/`RECONCILER_TEST_PASSWORD` override credentials separately.) The fixtures in [`../java/fixtures/`](../java/fixtures/) — deployment and the obfuscated schema corpus — are shared with the Java implementation; corpus-01 needs `pgvector/pgvector:pg*` for the `vector`/`pg_trgm` extension and skips otherwise.

SQLite tests use embedded `node:sqlite` databases (in-memory plus temporary files), so they need no external service and do not read `RECONCILER_TEST_URL`. To run just that package after building:

```bash
npm run build
npm test -w @epicquest-studios/schema-reconciler-sqlite
```

The root `npm test` command builds first and includes the SQLite suite.

Each package carries its own README with package-level usage:
[core](packages/core/README.md) · [postgresql](packages/postgresql/README.md) · [sqlite](packages/sqlite/README.md) · [tck](packages/tck/README.md).

## License

Licensed under the [Apache License, Version 2.0](../LICENSE).
