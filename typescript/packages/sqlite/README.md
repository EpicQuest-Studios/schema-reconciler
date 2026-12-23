# @epicquest-studios/schema-reconciler-sqlite

SQLite 3.37+ dialect for the schema reconciler — TypeScript binding
of [SPEC.md](../../../SPEC.md) ([Appendix D](../../../SPEC.md#appendix-d-sqlite-profile)) under the
[TypeScript binding](../../BINDING.md).

```ts
import { SchemaReconciler, DesiredState }
        from "@epicquest-studios/schema-reconciler-core";
import { SqliteDataSource, SqliteDialect }
        from "@epicquest-studios/schema-reconciler-sqlite";

const reconciler = SchemaReconciler.builder()
        .dataSource(new SqliteDataSource("db/app.db"))
        .namespace("main")
        .desiredState(DesiredState.ofPath("db/schema.sql"))
        .dialect(new SqliteDialect())
        .build();

await reconciler.reconcile();
```

SQLite's default target namespace is the `main` database schema. It is
still passed explicitly — `SchemaReconciler.builder()` itself has no
namespace default. An attached database's schema name may also be
reconciled when the application attaches the same database under the
same name on every connection its data source issues.

## Connecting

The package ships a ready adapter over Node's built-in `node:sqlite`
module — no external database service, driver package or hand-written
`SqlDataSource` is needed. `SqliteDataSource` accepts either a database
file path or a `() => DatabaseSync` factory and creates one dedicated
connection per `connect()`:

```ts
import { DatabaseSync } from "node:sqlite";
import { SqliteDataSource }
        from "@epicquest-studios/schema-reconciler-sqlite";

const fileBacked = new SqliteDataSource("db/app.db");
const customOpen = new SqliteDataSource(() => new DatabaseSync("db/app.db"));
```

`SqliteDataSource.memory()` is convenient for tests and one-shot runs.
Each connection to `:memory:` owns a distinct database, so it is not a
persistent store across connections or reconcile runs. `SqliteConnection`
is also exported for advanced integrations; `SqliteConnection.memory()`
and `SqliteConnection.file(path)` wrap individual `DatabaseSync`
sessions.

SQLite has no session default schema. Desired scripts may use the
`${namespace}` placeholder explicitly; unqualified object-creating DDL
is lexically anchored to the scratch namespace by the dialect as a
compatibility aid. Rendered target DDL is explicitly qualified. The
exported `sqliteScriptCheck` and `anchorSqliteScript` helpers are the
frozen lexical guard/anchoring implementation described in Appendix D —
best-effort script handling, not a security sandbox.

## Version gates

`SqliteConnection.metadata()` reports the exact `sqliteVersion` exposed
by `node:sqlite`. `SqliteDialect.supports` fails closed when exact
version metadata is absent and accepts SQLite 3.37.0 or later.

On SQLite 3.53.0 and later, supported column-nullability changes render
natively as `ALTER TABLE ... ALTER COLUMN ... SET/DROP NOT NULL`, and
on SQLite 3.53.1 and later named `CHECK` constraints can be added or
dropped with native constraint DDL. On older supported engines — and for type, collation, default,
primary-key, unique, foreign-key and table-option changes — the dialect
uses the generalized data-copying table rebuild defined by Appendix D. On SQLite 3.54.0 and later, direct column add/drop/rename involving `ROWID`, `_ROWID_` or `OID` is never rendered.
That rebuild is `DESTRUCTIVE` and remains policy-gated even though it is
atomic within the run's transaction.

A rebuild keeps the row ids, so full-text tables over the table stay
valid. When a new column type converts stored values, the plan names the
column and the conversion, for example `converts stored values of v from
TEXT to INTEGER ('007' becomes 7)`. A change that only spells a type
differently, such as `VARCHAR(50)` to `VARCHAR(100)`, alters no value and
runs under the default policy; the table is still copied, which takes
time on a large one.

## Tests

The suite uses embedded `node:sqlite` databases (in-memory plus
temporary files), so no external database service or test container is
required. From the `typescript/` workspace root:

```bash
npm run build
npm test -w @epicquest-studios/schema-reconciler-sqlite
```

`npm test` at the workspace root also builds first and runs this package
together with core, PostgreSQL and TCK tests.

Of the conformance scenarios C-01…C-70, SQLite skips C-10 and
C-37…C-67. They cover objects SQLite does not have, such as routines,
enums, domains, sequences, policies and grants. All others run.

Requires Node ≥ 22.18 (compiled ESM + `.d.ts`). Depends only on
`@epicquest-studios/schema-reconciler-core`; `node:sqlite` is part of
Node, so there are no third-party runtime dependencies.
