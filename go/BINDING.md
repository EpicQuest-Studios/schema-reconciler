# Schema Reconciler — Go binding

This document is the normative Go binding of the language-neutral [schema-reconciler specification](../SPEC.md). Behavioural semantics are defined by the root specification; this document defines their idiomatic Go representation.

| | |
|---|---|
| Specification version | 0.14.0 |
| Implementation version | v0.14.0 |
| Module | `github.com/EpicQuest-Studios/schema-reconciler/go` |
| Go baseline | Go 1.26 or later |
| Database access | `database/sql` through the SPI's `spi.DB`/`spi.Conn` abstraction |
| Test runner | the standard `testing` package |

## Packages

| Import path | Package name | Contents |
|---|---|---|
| `github.com/EpicQuest-Studios/schema-reconciler/go/core` | `reconciler` | Application API, engine, policy, reports, hooks, errors and dialect registry |
| `github.com/EpicQuest-Studios/schema-reconciler/go/core/model` | `model` | Object ids/kinds, definitions, differences, snapshots, plans and JSON serialization |
| `github.com/EpicQuest-Studios/schema-reconciler/go/core/spi` | `spi` | Dialect SPI, connection abstraction and `database/sql` adapters |
| `github.com/EpicQuest-Studios/schema-reconciler/go/postgresql` | `postgresql` | PostgreSQL 14+ reference dialect |
| `github.com/EpicQuest-Studios/schema-reconciler/go/sqlite` | `sqlite` | SQLite 3.37+ dialect and specialized `database/sql` adapters |
| `github.com/EpicQuest-Studios/schema-reconciler/go/tck` | `tck` | C-01 through C-77 conformance-suite runner |

The core and dialects have zero non-standard runtime dependencies. `github.com/jackc/pgx/v5` and `modernc.org/sqlite` are test-only dependencies used by the live PostgreSQL and SQLite tests; applications supply the `database/sql` driver appropriate to their database.

## Execution and error model

Every operation that performs I/O accepts `context.Context` as its first argument and returns Go `(value, error)` or `error`. Cancellation and deadlines propagate through the context, but cancellation cannot reorder the phases required by the root specification. The same invocation ordering and completion semantics apply as in a synchronous binding.

Errors are values. The concrete error types embed `SchemaReconcilerError`, implement `Unwrap`, and support classification with `errors.Is`/`errors.As`. Sentinel values (`ErrConfiguration`, `ErrPlanning`, and so on) classify by error type; `ErrSchemaReconciler` matches every reconciler domain failure.

| Specification error | Go type / sentinel |
|---|---|
| `ReconcileError` | `SchemaReconcilerError` / `ErrSchemaReconciler` |
| `ConfigurationError` | `ConfigurationError` / `ErrConfiguration` |
| `LockTimeoutError` | `LockTimeoutError` / `ErrLockTimeout` |
| `DesiredStateError` | `DesiredStateError` / `ErrDesiredState` |
| `PlanningError` | `PlanningError` / `ErrPlanning` |
| `PolicyViolationError` | `PolicyViolationError` / `ErrPolicyViolation` |
| `StalePlanError` | `StalePlanError` / `ErrStalePlan` |
| `ApplyError` | `ApplyError` / `ErrApply` |
| `VerificationError` | `VerificationError` / `ErrVerification` |
| `ProofError` | `ProofError` / `ErrProof` |

The carried data is idiomatic Go: `PolicyViolationError.Plan`, `StalePlanError.Plan`, `ApplyError.Applied`/`Failed`, `VerificationError.Remaining`, `ProofError.Report` (nil unless the plan ran to its end) and `SchemaReconcilerError.Timings()`. `UnsafePlanError`, `UnsupportedConstructError` and `DialectError` remain the root specification's abstract categories/reasons rather than additional concrete Go types. Driver errors are wrapped causes in the phase-appropriate error.

## Type mapping

| Specification concept | Go representation |
|---|---|
| `T or absent` | A pointer, `(value, bool)` result, empty string when the specification makes empty invalid, or nil interface — as documented per API |
| Lists | Slices; constructors and builders defensively copy inputs where mutation could violate immutability |
| Sets | `model.ObjectSet` or map-based sets |
| Maps | Go maps; exposed copies where mutation would violate immutability |
| Duration | `time.Duration` |
| Object identity | `model.ObjectId`, a comparable struct suitable as a map key |
| Enumerations | Typed integer constants with `String`/parse support, declared in specification order. `Decision` alone starts at 1: its zero value is a missing decision, which prints as `UNSET` and is rejected |
| Immutable structures | Exported structs treated as immutable values; constructors validate invariants, shared slices are copied, and mutation after construction is outside the API contract |
| Invalid arguments | `model.InvalidArgumentError`/`ErrInvalidArgument` rather than a domain reconcile error |

`ObjectId.Parent` uses the empty string for "absent" because the specification forbids an empty present parent. Lexicographic ordering follows the cross-language ordering rules of the specification, including UTF-16-compatible comparison where required for deterministic plans.

## Database abstraction and `database/sql`

`spi.DB` is the Go analog of the abstract data source: `Conn(ctx)` returns one pinned `spi.Conn`. `spi.Conn` exposes statement execution/query methods, metadata, auto-commit state, commit/rollback and close. `spi.DatabaseMetadata` carries `DatabaseProductName`, `DatabaseMajorVersion`, `DatabaseMinorVersion`, `DatabasePatchVersion` and `SQLiteVersion`.

`spi.NewDB(*sql.DB, probe)` adapts a standard `database/sql` pool; each run pins one `*sql.Conn`. `spi.NewConn(*sql.Conn, probe)` adapts an already pinned session. The adapter implements the specification's JDBC-like auto-commit semantics by lazily opening a `*sql.Tx` when auto-commit is disabled, routing statements through it, and ending it on commit/rollback. `postgresql.MetadataProbe` is the PostgreSQL metadata probe.

A separate scratch database is configured with `Builder.ScratchDataSource`. The application supplies the driver; the core never imports one.

## SQLite dialect and adapters

The SQLite dialect is `sqlite.Dialect`, normally constructed with `sqlite.New()` (equivalent to `sqlite.Dialect{}`). It implements [SPEC.md Appendix D](../SPEC.md#appendix-d-sqlite-profile), supports SQLite 3.37.0 and later, and uses SQLite's default `main` database schema as its normal target namespace (still passed explicitly to `Builder.Namespace`).

`sqlite.NewDB(*sql.DB)` adapts a standard pool and `sqlite.NewConn(*sql.Conn)` adapts an already pinned session. A custom `spi.Conn` that wraps one should forward its `DeferDetach` and `SuspendForeignKeys` methods (SPEC.md D.3). Use these SQLite adapters rather than generic `spi.NewDB`/`spi.NewConn` when adapting `database/sql`: the generic adapter lazily opens a `*sql.Tx` before the first statement, while the dialect must be able to execute `BEGIN IMMEDIATE` for lock acquisition. The SQLite adapters implement the same JDBC-like transaction surface with explicit transaction statements and defer scratch-schema `DETACH` cleanup until commit or rollback.

`sqlite.MetadataProbe` queries `SELECT sqlite_version()` and fills `spi.DatabaseMetadata`, including the exact `SQLiteVersion` required by `Dialect.Supports`. The provided adapters call it from `Conn.Metadata`; it is exported for custom adapters. The exact runtime version also gates SQLite 3.53.0 rendering of `ALTER TABLE ... ALTER COLUMN ... SET/DROP NOT NULL` and SQLite 3.53.1 rendering of named `CHECK` constraint DDL; older supported versions use the generalized table rebuild. SQLite 3.54.0+ rowid-alias column prohibitions are runtime-gated as well: direct add/drop/rename column DDL for `ROWID`, `_ROWID_` and `OID` is avoided.

The `sqlite` package contains no SQLite driver import. Tests blank-import `modernc.org/sqlite` (driver name `"sqlite"`); applications may supply another SQLite `database/sql` driver that honours explicit transaction statements.

## API spelling

`core.NewBuilder()` constructs the single-namespace builder. Setters use Go capitalization: `DataSource`, `Namespace`, `DesiredState`, `Dialect`, `ScratchDataSource`, `Policy`, `LockTimeout`, `StatementTimeout`, `ConcurrentIndexes`, `DDLLockTimeout`, `DDLLockRetries`, `StagedConstraints`, `Rename`, `Retire`, `ExternalPartitions`, `ExternalPartitionsPrefix`, `ExternalPartitionsFunc`, `PruneFilter`, `Hook`, `HookStore`, `Listener` and `Filter`. `Build()` validates configuration and returns `(*SchemaReconciler, error)` without opening a connection.

`ReconcilePolicy.WithDestructiveCategory(category, decision)` and `WithDestructiveObject(id, decision)` narrow the destructive decision, and `WithApprovedChange(code)` approves the one change whose `PlannedChange.ApprovalCode` (empty when absent, set by the core) is `code`. Unlike the other `With...` methods they return `(ReconcilePolicy, error)`, because an unknown category, an invalid object id or a malformed code is rejected. `ApprovedChanges()` returns the codes, sorted. `DestructiveAction` has the values `DestructiveCreate`, `DestructiveAlter`, `DestructiveDrop` and `DestructiveRecreate`. Cancelling the context ends the wait before a lock-timeout retry.

The zero values `ReconcilePolicy{}` and `DesiredState{}` count as missing (SPEC.md 3.1, 3.3), not as defaults. The functions that fail return them, so an ignored error is caught as well. `Build()` rejects both with `ConfigurationError`, along with a policy that lacks one of its four decisions, and so does the multi-namespace builder. The policy functions that return an error reject a missing decision with `ErrInvalidArgument`; `WithAdditive`, `WithRebuild` and `WithDestructive` leave it to `Build()`. `Filter(nil)` and `PruneFilter(nil)` fail at `Build()`; `Listener(nil)` keeps the listener that is set.

`SchemaReconciler` operations are `Plan(ctx)`, `PlanTimed(ctx)`, `Reconcile(ctx)`, `Apply(ctx, plan)`, `ApplyJSON(ctx, serializedPlan)`, `Prove(ctx, plan, options)`, `ProveJSON(ctx, serializedPlan, options)` and `Dump(ctx)`. `DesiredStateOfScript`, `DesiredStateOfReader` and `DesiredStateOfPath` construct desired state.

`core.ProofOptions` is made with `ProofOfSeed(script)` or `ProofOfSchema()`, and `WithHooksInSeed(ids...)`. Its zero value is rejected with `ConfigurationError`, so a seed that was never set cannot pass as a proof without rows. `RowEffect` has the values `RowsLost`, `RowsChanged` and `RowsAdded`; `ProvenTable.Dropped` stands for an absent `rowsAfter`, and `RowLoss.ApprovalCode` is empty when absent.

`core.NewMultiNamespaceBuilder()` constructs the multi-namespace API. Namespace registration uses `Namespace(name, WithDesiredState(...), WithCustomize(...))`; plans and dumps are returned as maps, with `Namespaces()` exposing deterministic configured order.

## Dialect SPI and registration

`spi.Dialect` contains the required operations. The specification's optional/default SPI operations are represented by small optional interfaces — `CoreVersioner`, `SessionNamespaceBinder`, `DeferredNamespaceBinder` (`bindDeferredNamespace` and `unbindDeferredNamespace`), `StatementTimeoutSetter`, `DeferredStatementTimeoutBinder` (`bindDeferredStatementTimeout` and `unbindDeferredStatementTimeout`), `AccessChecker`, `ActualRenderer`, `RenameRenderer`, `StatementDumper`, `ChildrenCoverer`, `NameScoper`, `CompoundCoverer`, `ChangeValidator`, `AppliedValidator` (`validateApplied`), `AroundRebuilder` (`mustRebuildAround`), `FirstCommitter` (`commitsFirst`), `DDLLockBounder` (`ddlLockTimeout` and `isLockTimeout`), `ObjectKeeper` (`keepsObject`), `ApprovalTargeter` (`approvalTarget`) and `ProofSupporter` (`createProofNamespace`, `dropProofNamespace` and `readRows`) — with helper functions in `spi` applying the required fallback when an interface is absent. `spi.RenderOptions` carries `ConcurrentIndexes`, `RenamedParents`, `StagedConstraints`, `ApprovedDrops` and `Renames`.

Go has no service-loader facility. Dialects are registered explicitly with `core.RegisterDialect` (both the PostgreSQL and SQLite dialects do so on package import) or supplied directly through `Builder.Dialect`. `core.RegisteredDialects` is the deterministic discovery candidate set; `core.UnregisterDialect` is available for tests. Selection semantics are unchanged: explicit first, otherwise the single candidate whose `Supports` accepts connection metadata.

## Lifecycle hooks and PostgreSQL support

`core.SchemaHook` is a struct with `ID`, `Phase`, `Order`, `RunOnce`, `Checksum` and `Run func(context.Context, HookContext) error`. `HookContext.Conn` is the run's `spi.Executor`; it is transactional for `PRE_APPLY`/`POST_APPLY` and in auto-commit mode for `POST_COMMIT`. `core.HookStore` returns `(checksum, found, error)` from `RecordedChecksum` and a nil/non-nil `*model.ObjectId` from `ManagedTable`.

The PostgreSQL dialect is `postgresql.Dialect`. Its hook store is constructed with `postgresql.NewHookStore(schema, table)`; an empty table selects `schema_reconciler_hooks`.

## Conformance

`tck.RunConformanceSuite(t, hooks)` registers scenarios C-01 through C-77 as subtests using the standard `testing` package. `tck.Hooks` supplies the data source, dialect, namespace lifecycle and optional capability hooks. Skips are allowed only for undeclared kinds/capabilities and must be visible as test skips.
