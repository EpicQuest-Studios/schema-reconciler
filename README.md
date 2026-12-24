# schema-reconciler

[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

Declarative, data-safe schema reconciliation for relational databases. Brings a database to the state declared in a SQL script: plans, applies and verifies changes, and never drops data by default.

Inspired by the Kubernetes model: a manifest is the single source of truth and a reconciler drives actual state toward it. Here the manifest is `schema.sql` and the state is the database catalog — reconciled on demand, at startup or deploy time.

## Quick start

This example uses TypeScript and SQLite, so you need nothing but Node 22.18 or later. For [Java](#java-and-postgresql) and [Go](#go-and-sqlite), see below.

**1. Install.** The packages are served from this repository's GitHub Pages site, not from npmjs:

```bash
mkdir quickstart && cd quickstart
npm init -y
echo "@epicquest-studios:registry=https://epicquest-studios.github.io/schema-reconciler/npm" > .npmrc
npm install @epicquest-studios/schema-reconciler-core @epicquest-studios/schema-reconciler-sqlite
```

**2. Describe the schema you want** in `schema.sql`:

```sql
CREATE TABLE customers (
    id    INTEGER PRIMARY KEY,
    email TEXT NOT NULL
);
```

**3. Plan and apply it** with `migrate.mjs`:

```js
import { DesiredState, ReconcilePolicy, SchemaReconciler } from "@epicquest-studios/schema-reconciler-core";
import { SqliteDataSource, SqliteDialect } from "@epicquest-studios/schema-reconciler-sqlite";

const reconciler = SchemaReconciler.builder()
        .dataSource(new SqliteDataSource("app.db"))
        .namespace("main")
        .dialect(new SqliteDialect())
        .desiredState(DesiredState.ofPath("schema.sql"))
        .policy(ReconcilePolicy.defaults().withPrune(true))
        .build();

const plan = await reconciler.plan();
console.log(plan.toSql());

const report = await reconciler.apply(plan);
console.log(report.outcome);
```

```bash
node migrate.mjs
```

The first run creates the table and prints `RECONCILED`. Run it again and it prints `UP_TO_DATE`.

**4. Change the schema.** Edit the same file, there is no migration to write:

```sql
CREATE TABLE customers (
    id    INTEGER PRIMARY KEY,
    email TEXT NOT NULL,
    name  TEXT
);
CREATE UNIQUE INDEX customers_email ON customers (email);
```

The next run plans and applies only the difference:

```sql
-- [1] CREATE COLUMN customers.name (ADDITIVE); hazard: lock ACCESS_EXCLUSIVE
-- missing nullable column name
ALTER TABLE "main"."customers" ADD COLUMN name TEXT;

-- [2] CREATE INDEX customers.customers_email (ADDITIVE)
-- missing INDEX customers.customers_email
CREATE UNIQUE INDEX "main".customers_email ON customers (email);
```

**5. Try to lose data.** Remove the `name` line again (and the comma before it). The run now stops before it changes anything:

```text
PolicyViolationException: namespace 'main': plan contains changes or unsupported differences mapped to FAIL: DROP COLUMN customers.name (approval code 9e61dcea4e79014fac6b0149baf83410)
```

If you do want to drop the column, approve exactly that change with its code:

```js
.policy(ReconcilePolicy.defaults().withPrune(true)
        .withApprovedChange("9e61dcea4e79014fac6b0149baf83410"))
```

`withPrune(true)` lets the run drop what the script no longer mentions. It drops tables and columns only with your approval, but indexes, views and triggers without asking, because they hold no rows of their own. Leave it out when the database also holds objects that the script does not know.

**Renaming** needs a hint, because a new name otherwise looks like one column dropped and another added. Put it in `schema.sql` next to the new definition, and the rows keep their values:

```sql
-- @reconciler rename COLUMN customers.email -> address
```

To use PostgreSQL from TypeScript, you also need a small [adapter for the `pg` driver](typescript/packages/postgresql/README.md).

### Java and PostgreSQL

Java 21 or later. Add the repository, the dialect and the PostgreSQL driver to `pom.xml`:

```xml
<repositories>
    <repository>
        <id>epicquest-github</id>
        <url>https://epicquest-studios.github.io/schema-reconciler/maven</url>
    </repository>
</repositories>

<dependencies>
    <dependency>
        <groupId>studio.epicquest.schema</groupId>
        <artifactId>schema-reconciler-postgresql</artifactId>
        <version>0.14.1</version>
    </dependency>
    <dependency>
        <groupId>org.postgresql</groupId>
        <artifactId>postgresql</artifactId>
        <version>42.7.13</version>
    </dependency>
</dependencies>
```

The PostgreSQL schema named by `namespace` must exist already. In `public`, the run also logs a warning about the grants that PostgreSQL puts there; it leaves them unchanged.

```java
import java.nio.file.Path;
import org.postgresql.ds.PGSimpleDataSource;
import studio.epicquest.schema.reconciler.DesiredState;
import studio.epicquest.schema.reconciler.SchemaReconciler;

public class Migrate {
    public static void main(String[] args) {
        var dataSource = new PGSimpleDataSource();
        dataSource.setUrl("jdbc:postgresql://localhost:5432/postgres");
        dataSource.setUser("postgres");
        dataSource.setPassword("secret");

        var reconciler = SchemaReconciler.builder()
                .dataSource(dataSource)
                .namespace("public")
                .desiredState(DesiredState.ofPath(Path.of("schema.sql")))
                .build();

        System.out.println(reconciler.reconcile().outcome());
    }
}
```

### Go and SQLite

Go 1.26 or later. `GOPRIVATE` makes Go fetch the module straight from GitHub:

```bash
go mod init quickstart
export GOPRIVATE='github.com/EpicQuest-Studios/*'
go get github.com/EpicQuest-Studios/schema-reconciler/go@latest modernc.org/sqlite@latest
```

```go
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/sqlite"
	_ "modernc.org/sqlite"
)

func main() {
	db, err := sql.Open("sqlite", "file:app.db")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	desired, err := core.DesiredStateOfPath("schema.sql")
	if err != nil {
		log.Fatal(err)
	}
	reconciler, err := core.NewBuilder().
		DataSource(sqlite.NewDB(db)).
		Namespace("main").
		Dialect(sqlite.New()).
		DesiredState(desired).
		Build()
	if err != nil {
		log.Fatal(err)
	}
	report, err := reconciler.Reconcile(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(report.Outcome)
}
```

**Next:** the [Java](java/README.md#usage), [TypeScript](typescript/README.md#usage) and [Go](go/README.md#usage) guides show how to save a plan for review, prove it on a copy, and create the script from an existing database.

## The problem

A long-lived service typically owns a relational schema that must evolve with the code. Common approaches leave a gap:

- **Ordered migrations** answer "which deltas ran so far", not "make the database look like *this*". The desired end state lives only implicitly, spread across many ordered files.
- **Hand-written reconciliation** (comparing catalog rows against application-side constants) duplicates the desired state: once in `schema.sql`, once in hand-maintained maps of expected objects. The two copies can diverge, and such checkers tend not to cover function bodies, trigger definitions or view text.
- **Client-side SQL parsing** (introspecting a DDL script without running it) is brittle for vendor SQL: dollar-quoted function bodies, expression and partial indexes and dialect-specific syntax are hard for a general parser.
- **Dump-and-diff** (comparing two live databases or `pg_dump` outputs) generates migration scripts, but does not by itself give an embedded API with an explicit data-safety policy.

What is missing is an embeddable library where the *desired state is declared once, as ordinary DDL*; the target database itself parses it; and a deterministic, dependency-ordered, policy-gated plan brings the live schema to that state — while never deleting data the caller did not opt into losing.

## The goal

This repository contains two things:

1. **A specification** ([SPEC.md](SPEC.md)) that defines a vendor-neutral reconciliation contract: an API for applications, a `Dialect` SPI implemented once per database product, the reconciliation algorithm shared by all dialects, a 77-scenario conformance suite (TCK) every dialect must pass, and the PostgreSQL reference and SQLite profiles. The specification exists so the same contract can be implemented for other relational databases and other languages.
2. **Three implementations** of that specification: Java ([java/](java/)), TypeScript ([typescript/](typescript/)) and Go ([go/](go/)). Java currently ships the PostgreSQL dialect; TypeScript and Go ship PostgreSQL and SQLite dialects. Their language-specific API mappings are defined by the binding documents in each implementation directory.

## How it works

- **The engine is the parser.** The desired script executes inside the real database in a scratch namespace that is rolled back afterwards, so the library never parses vendor SQL itself.
- **Engine-canonical comparison.** Desired and actual objects are compared using definitions rendered by the same engine from its own catalog (`pg_get_*def` style), so a matching name is never mistaken for a matching definition.
- **Plan before apply.** Every run produces an inspectable, deterministic plan ordered by the real dependency graph (with per-change lock/rewrite/validation hazard metadata, plus `toSql()` and `toJson()`/`applyJson()` export); a saved plan is applied only if it is identical to the one the applying side computes, so an edited file is refused; applying is a separate step governed by an explicit `ReconcilePolicy` (`FAIL` / `REPORT` / `APPLY` for destructive, manual and unsupported changes).
- **Never lose data by default.** Destructive changes are rejected unless opted in. A plan and a refusal show an approval code for each one, and `withApprovedChange(code)` approves that one change of that object, from its old definition to its new one, whatever namespace or rows it applies to. Approvals as a whole, per kind of change (`column:alter`) or per object also exist, but stay valid for later changes; unexpected objects are reported by default (opt-in `prune` drops them by data risk); explicit rename hints (`-- @reconciler rename` or `Builder.rename`) avoid destructive drop+create; optional `concurrentIndexes(true)` runs `CREATE`/`DROP INDEX CONCURRENTLY` post-commit; optional `ddlLockTimeout` and `stagedConstraints(true)` keep applied DDL from blocking a busy table for long; `statementTimeout` bounds every statement, also index builds and validations after the commit; external dependents are detected before apply, not discovered as mid-apply errors.
- **Prove before you deploy.** Optional: `prove(plan)` runs a plan on a copy of the real schema in a scratch database, filled with your own seed rows, and fails if the result is not the desired schema or if a row or value is lost that you did not approve by name. The real database is only read.
- **Converge and verify.** After applying, the catalog is re-read and every applied object is proven to match its desired definition; re-running on a converged schema reports `UP_TO_DATE`. `MultiNamespaceReconciler` coordinates multi-schema runs in order.

## Dialect status

| Database | Java | TypeScript | Go | Profile |
|---|---|---|---|---|
| PostgreSQL 14+ | `schema-reconciler-postgresql` | `@epicquest-studios/schema-reconciler-postgresql` | `github.com/EpicQuest-Studios/schema-reconciler/go/postgresql` | [SPEC.md Appendix A](SPEC.md#appendix-a-postgresql-profile--reference-implementation) |
| SQLite 3.37+ | — | `@epicquest-studios/schema-reconciler-sqlite` (`node:sqlite`) | `github.com/EpicQuest-Studios/schema-reconciler/go/sqlite` (`database/sql`) | [SPEC.md Appendix D](SPEC.md#appendix-d-sqlite-profile) |

SQLite's ordinary target namespace is `main` (passed explicitly as the reconciler namespace). TypeScript applications use `SqliteDataSource` with `new SqliteDialect()`; Go applications use `sqlite.New()` with the `sqlite.NewDB` or `sqlite.NewConn` session adapters. SQLite dialect support detection requires exact engine metadata and accepts SQLite 3.37.0 or later. On SQLite 3.53.0 and later, the TypeScript and Go dialects render supported `ALTER TABLE ... ALTER COLUMN ... SET/DROP NOT NULL` and named `CHECK` constraint additions/drops in place; older supported engines use the generalized, data-copying table rebuild described in Appendix D. On SQLite 3.54.0 and later, direct `ADD COLUMN`/`DROP COLUMN`/`RENAME COLUMN` forms involving the special column names `ROWID`, `_ROWID_` or `OID` are never rendered; additions and removals use the safe table rebuild and such rename hints are manual destructive changes.

## Verifying a download

Releases after 0.12.2 are built, signed and published by [one workflow](.github/workflows/release.yml) on GitHub. It signs every file it publishes with a [GitHub artifact attestation](https://docs.github.com/en/actions/concepts/security/artifact-attestations), which ties the file to the commit and the workflow run it was built from. Versions up to 0.12.2 are not signed, and of 0.12.3 only the packages are, not the indexes.

Package managers do not check these signatures. To check a downloaded file yourself, use the [GitHub CLI](https://cli.github.com), signed in to any account:

```bash
gh attestation verify schema-reconciler-core-<version>.jar --repo EpicQuest-Studios/schema-reconciler --signer-workflow EpicQuest-Studios/schema-reconciler/.github/workflows/release.yml --source-ref refs/heads/main
```

The same command works for all other files, such as `.pom`, `.tgz`, `.mod`, `.zip` and the indexes (`maven-metadata.xml`, npm's package index, Go's `list` and `@latest`). Every release replaces the indexes, so only the current ones can be downloaded and checked. The signatures are also recorded in Sigstore's public transparency log.

## Repository layout

| Path | Contents |
|---|---|
| [SPEC.md](SPEC.md) | The language-neutral, vendor-neutral contract (normative) |
| [docs/adr/](docs/adr/) | Architectural decision records |
| [sql/postgresql/](sql/postgresql/) | Shared PostgreSQL catalog SQL queries loaded by all three implementations |
| [java/](java/README.md) | Java reference implementation — core, PostgreSQL dialect, TCK |
| [typescript/](typescript/README.md) | TypeScript implementation — core, PostgreSQL and SQLite dialects, TCK on `node:test` |
| [go/](go/README.md) | Go implementation — core, PostgreSQL and SQLite dialects, `testing`-based TCK |
| [java/fixtures/](java/fixtures/) | Shared test fixtures (deployment + obfuscated schema corpus) |

Language bindings are normative in [java/BINDING.md](java/BINDING.md), [typescript/BINDING.md](typescript/BINDING.md) and [go/BINDING.md](go/BINDING.md). Implementation usage and release mechanics are documented in [java/README.md](java/README.md), [typescript/README.md](typescript/README.md) and [go/README.md](go/README.md).

See [SPEC.md](SPEC.md) for the full contract — including the PostgreSQL reference profile in Appendix A, the SQLite profile in Appendix D, and the PostgreSQL 14–19 feature-coverage matrix and schema-corpus description in Appendix C.

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
