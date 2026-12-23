# Schema Reconciler

Vendor-neutral, language-neutral, declarative, data-safe schema reconciler (spec: `SPEC.md`) with Java, TypeScript and Go implementations sharing one contract.

## Layout

- `java/` — Maven aggregator (Java 21+, Maven 3.9+): `schema-reconciler-core` (API `studio.epicquest.schema.reconciler`, model records, `Dialect` SPI), `schema-reconciler-postgresql` (PostgreSQL 14+ reference dialect), `schema-reconciler-tck` (`DialectConformanceTest`, C-01…C-77, automatic module).
- `typescript/` — npm workspaces (Node ≥ 22.18) implementing `@epicquest-studios/schema-reconciler-{core,postgresql,sqlite,tck}` under `typescript/BINDING.md`. `pg` is a PostgreSQL test-only devDep and SQLite uses built-in `node:sqlite` — third-party runtime deps are zero.
- `go/` — Go module `github.com/EpicQuest-Studios/schema-reconciler/go` (Go ≥ 1.26) implementing `core`, `core/model`, `core/spi`, `postgresql`, `sqlite` and `tck` under `go/BINDING.md`. `pgx` and `modernc.org/sqlite` are test-only — runtime deps are zero; `go/sqlite` uses the standard-library `database/sql` surface with a caller-supplied driver.
- `sql/postgresql/` — shared PostgreSQL catalog SQL queries loaded by Java (Maven resource), TypeScript (`dist/sql/postgresql`) and Go (`//go:embed` copy synced into `go/postgresql/internal/queries/sql/`).
- `java/fixtures/` — shared `corpus/corpus-*.sql`, `deployment/schema.sql` and `clone/*.sql` (every supported kind, for C-71) read by the test suites.
- `SPEC.md` — single language-neutral normative contract; `java/BINDING.md`, `typescript/BINDING.md` and `go/BINDING.md` hold language-specific API mappings; `docs/adr/` holds architectural decision records.

## Build & Test (TypeScript)

```bash
cd typescript
npm run build        # tsc emit to dist/ + copy shared sql/postgresql
npm run typecheck    # build + tsc --noEmit
RECONCILER_TEST_URL=postgresql://rcl:rcl@localhost:55999/rcl npm test
```

- Core (`packages/core`): pure unit tests (`FakeDb`/`FakeDialect`), no DB required.
- PostgreSQL (`packages/postgresql`): needs PostgreSQL 14+ (defaults to `localhost:55999`, skips if unreachable). `node --test --test-name-pattern "C-32"` filters.
- SQLite (`packages/sqlite`): uses embedded `node:sqlite` databases, so no external database service is required. After `npm run build`, `npm test -w @epicquest-studios/schema-reconciler-sqlite` runs only that package; the root `npm test` already builds and includes it.

## Build & Test (Java)

```bash
RECONCILER_TEST_URL=jdbc:postgresql://localhost:55999/rcl RECONCILER_TEST_USER=rcl RECONCILER_TEST_PASSWORD=rcl mvn -f java/pom.xml verify
```

- Core: pure unit tests (`FakeDb`/`FakeDialect`).
- PostgreSQL: falls back to Testcontainers `postgres:18` when `RECONCILER_TEST_URL` is unset (or run `docker run -d --name reconciler-tck -e POSTGRES_USER=rcl -e POSTGRES_PASSWORD=rcl -e POSTGRES_DB=rcl -p 55999:5432 postgres:18`).
- `corpus-01` requires `vector`/`pg_trgm` (skips on stock `postgres:18`; GitHub runs it on PostgreSQL 18 with the `pgvector/pgvector` image); `AppendixCoverageTest` / `CanonicalDefinitionTest` skip superuser-only cases when not superuser.

## Build & Test (Go)

```bash
cd go
go generate ./...   # sync shared PostgreSQL SQL for //go:embed
go vet ./...
go test ./...
```

- Core: pure unit tests (fake DB/dialect), no DB required.
- PostgreSQL: needs PostgreSQL 14+ (skips if unreachable). `RECONCILER_TEST_URL=postgres://rcl:rcl@localhost:55999/rcl?sslmode=disable go test ./...`.
- SQLite (`go/sqlite`): runs through `database/sql` with `modernc.org/sqlite` imported only by tests, so no external database service is required; `go test ./...` includes it (`go test ./sqlite` for the package alone).
- The SQLite version is the one built into Node or the Go driver. CI runs several of each (`.github/workflows/test.yml`); set `RECONCILER_SQLITE_VERSION` to make the suites fail on any other version.

## Releases

Published on GitHub only, to the `gh-pages` branch (`maven/`, `npm/` and `go/`) — never to npmjs, Maven Central or another public registry, and don't request the Go module through `proxy.golang.org` or `sum.golang.org` (test with `GOPRIVATE` or `GONOSUMDB` set).

1. On GitHub, run Actions → `release` → Run workflow and raise the prefilled version, for example to `0.12.3`. Without `publish` it is a rehearsal: it tests, builds and checks that version, but changes, signs and publishes nothing.
2. Run it again with the same version and `publish` on. If `main` has another version, that run sets it everywhere (`.github/scripts/set-version.mjs`), pushes `main` and continues in a second run. That one runs all suites, builds the packages, signs every file it adds or changes with a GitHub artifact attestation, pushes `gh-pages` with the tags `v<x.y.z>` and `go/v<x.y.z>` in one step, and verifies the public files.
3. Set the prefilled version (`inputs.version.default` in `.github/workflows/release.yml`) to the one just released and push `main`: the workflow may not change its own file. A stale one is harmless, since a released version is refused.

- Don't push changes to `.github/workflows/` while a release runs: GitHub then refuses its tags. Nothing gets published, but re-running that run can't work either. Start a new one with the same version.
- Don't publish by hand: packages built elsewhere can't be signed. The workflow runs `go/scripts/publish-pages.sh`, `mvn deploy` and `typescript/scripts/publish-pages.ts` through `.github/scripts/build-release.sh`.
- `.github/scripts/check-release.sh` rejects a release that changes or removes a published package. The Go package must have the checksum Go computes from the `go/v<x.y.z>` tag; the build compares them.
- Signing records the file names, checksums, commit and workflow in Sigstore's public log, permanently. The packages themselves stay on GitHub.
- Java, TypeScript and Go are always released together: the same version, built from the same commit, even when a change touches only one of them.
- Versioning: `SPEC.md` has the same full version as the packages, and the release sets both, also when `SPEC.md` did not change. Never edit it by hand. The spec change decides which part goes up — `0.9.x` patch bumps for small spec changes, bump minor (`0.10.0`) for bigger spec changes (new API surface, newly modeled catalog state, new features).

## Key Invariants

- No `CASCADE` in rendered drops; recreates are `DROP`+`CREATE` pairs ordered two-phase over the dependency graph (standalone drops only when `prune` is enabled).
- `SchemaObject.attributes` carries dialect-private render fragments (`${namespace}` tokens), bound at render time.
- Canonical definitions normalize namespace refs to `${namespace}` (`PgSql.normalize`).
- `PgScriptCheck` is a **frozen, best-effort lexical guard** (not a security sandbox); untrusted scripts should use `scratchDataSource` + a least-privilege role.
- See `docs/adr/` for detailed catalog, rendering, and script-check boundaries.

## Verification Notes

- Don't run the suites of two languages against the same database at the same time: an extension exists only once per database, so C-71 fails with `type "citext" does not exist`.
- PostgreSQL catalog SQL is shared through `sql/postgresql/`; after changing it, synchronize `go/postgresql/internal/queries/sql/` (normally via `go generate`/`go/scripts/sync-sql.sh`) before running Go tests.
