# Schema Reconciler Specification

*Declarative, data-safe schema reconciliation for relational databases*

| | |
|---|---|
| **Version** | 0.14.1, Draft |
| **Date** | 2026-12-24 |
| **Reference profile** | PostgreSQL 14+ (Appendix A) |
| **Conformance scenarios** | C-01 through C-77 (section 9.2) |
| **Language bindings** | [Java](java/BINDING.md), [TypeScript](typescript/BINDING.md), [Go](go/BINDING.md) |

This document is the working specification of the schema-reconciler project: the language-neutral contract that cores, database dialects and conformance suites in every implementation language are held to, plus background appendices. It is a draft and may change until version 1.0.

The specification defines semantics, not a programming-language syntax. The normative mapping of these semantics onto a concrete programming language — package names, object construction syntax, error classes, discovery mechanisms and runtime baselines — is defined in that implementation's binding document:

- [Java binding](java/BINDING.md)
- [TypeScript binding](typescript/BINDING.md)
- [Go binding](go/BINDING.md)

## Document conventions

- Sections 1–11 define required behaviour. Appendix A defines required behaviour for PostgreSQL dialects and Appendix D for SQLite dialects. The preface, examples and rationale embedded in them, and Appendices B and C are background and establish no requirements.
- Requirements are stated in plain words: **must** is binding, **should** is a recommendation an implementation may deviate from for good reason, **may** marks a permitted option.
- Text in `monospace` is program text, SQL, a stable identifier or a conceptual type or operation name. Capitalization in this document is canonical for the specification, not a prescription for capitalization in any programming language.
- Structural definitions use language-neutral types: `string`, `boolean`, `integer`, `duration`, `list of T`, `set of T`, `ordered map of K to V`, and `T or absent`. They are semantic types, not references to a particular standard library.
- Operation descriptions name inputs, outputs, preconditions, postconditions and failure modes. An operation that performs I/O may be synchronous or asynchronous according to the language binding; concurrency style must not alter the required ordering, isolation or failure semantics.
- "Fail" means raise, return or otherwise surface the named error in the manner defined by the language binding. Database and driver failures are causes and must be wrapped in the domain error appropriate to the phase in which they occurred.

## Contents

- [1. Introduction](#1-introduction)
  - [1.1 Purpose](#11-purpose)
  - [1.2 Motivation](#12-motivation)
  - [1.3 Design principles](#13-design-principles)
  - [1.4 Terminology](#14-terminology)
  - [1.5 Scope](#15-scope)
  - [1.6 Platform dependencies](#16-platform-dependencies)
- [2. Architecture](#2-architecture)
  - [2.1 Modules](#21-modules)
  - [2.2 Language bindings](#22-language-bindings)
  - [2.3 General API rules](#23-general-api-rules)
- [3. API](#3-api)
  - [3.1 `SchemaReconciler`](#31-schemareconciler)
  - [3.2 `DesiredState`](#32-desiredstate)
  - [3.3 `ReconcilePolicy`](#33-reconcilepolicy)
  - [3.4 Dialect resolution](#34-dialect-resolution)
  - [3.5 Results](#35-results)
  - [3.6 `ReconcileListener`](#36-reconcilelistener)
  - [3.7 `MultiNamespaceReconciler`](#37-multinamespacereconciler)
  - [3.8 Lifecycle hooks](#38-lifecycle-hooks)
- [4. Model](#4-model)
  - [4.1 Object identity](#41-object-identity)
  - [4.2 Schema objects and snapshots](#42-schema-objects-and-snapshots)
  - [4.3 Differences](#43-differences)
  - [4.4 Plan](#44-plan)
- [5. Reconciliation semantics](#5-reconciliation-semantics)
  - [5.1 Algorithm](#51-algorithm)
  - [5.2 Determinism](#52-determinism)
  - [5.3 Canonical definitions](#53-canonical-definitions)
  - [5.4 Missing, drifted and unsupported objects](#54-missing-drifted-and-unsupported-objects)
  - [5.5 Unexpected objects](#55-unexpected-objects)
  - [5.6 Safety classes](#56-safety-classes)
  - [5.7 Fingerprints and stale plans](#57-fingerprints-and-stale-plans)
  - [5.8 Dependencies and ordering](#58-dependencies-and-ordering)
  - [5.9 Proving a plan](#59-proving-a-plan)
- [6. Service Provider Interface](#6-service-provider-interface)
  - [6.1 `Dialect`](#61-dialect)
  - [6.2 Locking](#62-locking)
  - [6.3 Scratch namespaces](#63-scratch-namespaces)
  - [6.4 Non-transactional DDL](#64-non-transactional-ddl)
- [7. Errors](#7-errors)
- [8. Security](#8-security)
- [9. Conformance](#9-conformance)
  - [9.1 The conformance suite](#91-the-conformance-suite)
  - [9.2 Required scenarios](#92-required-scenarios)
  - [9.3 Implementation conformance](#93-implementation-conformance)
  - [9.4 Deliverables](#94-deliverables)
- [10. Versioning and compatibility](#10-versioning-and-compatibility)
- [11. Open issues](#11-open-issues)
- [Appendix A. PostgreSQL profile — reference implementation](#appendix-a-postgresql-profile--reference-implementation)
  - [A.1 Capabilities](#a1-capabilities)
  - [A.2 Locking](#a2-locking)
  - [A.3 Scratch namespace](#a3-scratch-namespace)
  - [A.4 Script execution](#a4-script-execution)
  - [A.5 Catalog sources](#a5-catalog-sources)
  - [A.6 Rendering](#a6-rendering)
  - [A.7 Migration path for an existing deployment script](#a7-migration-path-for-an-existing-deployment-script)
  - [A.8 Proving a plan](#a8-proving-a-plan)
- [Appendix D. SQLite profile](#appendix-d-sqlite-profile)
  - [D.1 Capabilities](#d1-capabilities)
  - [D.2 Namespaces and scratch namespaces](#d2-namespaces-and-scratch-namespaces)
  - [D.3 Locking](#d3-locking)
  - [D.4 Catalog inspection and canonicalisation](#d4-catalog-inspection-and-canonicalisation)
  - [D.5 Script execution](#d5-script-execution)
  - [D.6 Rendering and table rebuilds](#d6-rendering-and-table-rebuilds)
  - [D.7 Proving a plan](#d7-proving-a-plan)
- [Appendix B. Example](#appendix-b-example)
- [Appendix C. PostgreSQL 14–19 feature coverage and test corpus](#appendix-c-postgresql-1419-feature-coverage-and-test-corpus)
  - [Reconciled constructs (managed kinds)](#reconciled-constructs-managed-kinds)
  - [Detected but unsupported (`OTHER` → `UNSUPPORTED` per 5.4)](#detected-but-unsupported-other--unsupported-per-54)
  - [Out of scope (cluster-level or statement-only, per 1.5/3.2)](#out-of-scope-cluster-level-or-statement-only-per-1532)
  - [Test corpus](#test-corpus)

## References

| Reference | Relevance |
|---|---|
| SQL:2023 (ISO/IEC 9075) | Namespace, schema-object and dependency terminology |
| PostgreSQL 14–19 documentation, SQL command reference | Versioned command coverage in Appendix C and the PostgreSQL profile in Appendix A |
| SQLite SQL and `PRAGMA` documentation, including `ALTER TABLE` | Versioned feature gates, catalog inspection and safe table-rebuild ordering in Appendix D |
| UTF-8 (RFC 3629) | Required encoding of scripts, SQL output and canonical text |
| SHA-256 (FIPS 180-4 / RFC 6234) | Snapshot fingerprints (5.7) |
| Semantic Versioning 2.0.0 | Version compatibility (10.1) |

## 1. Introduction

### 1.1 Purpose

This specification defines a library that brings a relational database schema to a *desired state* declared as a SQL script. It does so safely, repeatably, and without ever losing data unless a caller explicitly allows it. The model is the declarative one Kubernetes popularised: the script is the single source of truth, and a reconciler drives actual state toward it — here on demand rather than in a continuous control loop. The specification defines:

- a vendor-neutral **API** used by applications,
- a **Service Provider Interface (SPI)** implemented once per database product (a *dialect*),
- the **reconciliation algorithm** shared by all dialects,
- a **conformance suite** (TCK) that every dialect must pass,
- the **PostgreSQL profile**, which is the reference implementation (Appendix A), and the **SQLite profile** (Appendix D).

### 1.2 Motivation

Hand-written schema checkers keep their expected state in code (maps of tables, constraints, indexes and views) duplicated from the schema script, and rarely verify function bodies, trigger definitions or view bodies. This specification generalises the scratch-and-compare approach so that:

1. the expected state is derived from the script itself, never written twice, and
2. the same contract can be implemented for other relational databases and in other programming languages.

### 1.3 Design principles

| ID | Principle |
|---|---|
| P1 | **The engine is the parser.** The desired script is executed by the target database engine itself, in an isolated scratch namespace. The library never parses vendor SQL. |
| P2 | **Engine-canonical comparison.** Desired and actual objects are compared using definitions rendered by the same engine from its own catalog. A matching name is never proof of a matching definition. |
| P3 | **Never lose data by default.** Any change that can remove stored data is rejected unless the caller opts in explicitly. Unexpected objects are reported, never dropped. |
| P4 | **Fail loudly, never silently.** Unsupported constructs, unknown objects and failed verification are errors or explicit report entries, never ignored. |
| P5 | **Plan before apply.** Every run produces an inspectable plan. Applying is a separate, policy-governed step. |
| P6 | **Converge and verify.** After applying, the implementation re-reads the catalog and proves that the applied objects now match. |
| P7 | **Zero external runtime dependencies in the core.** The API, SPI and reconciliation core use only the implementation language's standard library and the connection abstraction defined by this specification. Database drivers are supplied by the application or dialect integration, never required as a core dependency. |

### 1.4 Terminology

| Term | Meaning |
|---|---|
| Namespace | The unit that groups schema objects: a schema in PostgreSQL and Oracle, a database in MySQL. |
| Target namespace | The namespace being reconciled. |
| Scratch namespace | A temporary namespace into which the desired script is loaded for introspection. |
| Desired state | The set of objects produced by executing the desired script in a scratch namespace. |
| Actual state | The set of objects found in the target namespace. |
| Snapshot | An immutable, namespace-neutral description of a set of schema objects. |
| Canonical definition | The engine-rendered definition of an object, after the normalisation rules in section 5.3. |
| Dialect | An SPI implementation for one database product. |
| Change | One planned unit of DDL, with an action and a safety class. |
| Data source | A factory or provider of dedicated database sessions. |
| Session | One pinned database connection used by at most one reconcile run at a time. |

### 1.5 Scope

In scope: tables, columns, primary-key, unique, foreign-key and check constraints, indexes (including partial and expression indexes where the dialect supports them), views, materialized views, sequences, routines (functions and procedures), triggers, enum types, domains, policies, extensions and comments.

Non-goals for version 1:

- versioned migrations or a migration history table (explicit, opt-in lifecycle hooks and `HookStore` records are defined in section 3.8),
- data migration or backfill (apart from explicit, opt-in lifecycle hooks as defined in section 3.8),
- translating a script from one dialect to another,
- automatic rename detection (a rename appears as one missing and one unexpected object unless the caller declares it with an explicit rename hint, 5.5),
- down-migrations or rollback scripts,
- base types, multiranges declared standalone, standalone operator-family members (`ALTER OPERATOR FAMILY … ADD|DROP`), languages and publication objects (`CREATE PUBLICATION` — publication *bindings* are managed). Dialects must report these as `UNSUPPORTED` if a desired script creates them (section 5.4).

### 1.6 Platform dependencies

The specification is database-driver-agnostic and language-agnostic. An implementation must satisfy these platform requirements:

1. **Database access abstraction.** The application supplies a data source that yields dedicated sessions. A session is pinned to one underlying database connection for the duration of a run and is never shared concurrently. The abstraction must expose statement execution, catalog querying, database product metadata (at minimum product name and major version), transaction state, commit and rollback, and session close.
2. **Transaction model.** The session model is the familiar auto-commit model: with auto-commit enabled each statement commits independently; with it disabled subsequent statements join one unit of work; commit or rollback ends that unit; re-enabling auto-commit commits any pending unit. A language binding may adapt a native transaction API to this model, but the observable semantics must be the same.
3. **Execution environment.** Implementations run on the stable, production runtime documented by their language binding. They must not depend on preview, experimental, incubator or deprecated-for-removal platform facilities.
4. **Standard library only in the core.** The core must have zero third-party runtime dependencies. Test-only and driver-integration dependencies do not violate this rule when they are not required to use the core API.
5. **Text encoding.** All scripts, catalog definitions, rendered statements, SQL output and JSON plan text are UTF-8.
6. **Time.** Run timings are monotonic elapsed durations, never wall-clock timestamps. Output that must be deterministic must not contain timestamps.
7. **Logging and diagnostics.** Diagnostic logging uses the language's standard-library or lowest-level logging facility and must not require a third-party logging framework. Logging is diagnostic only; reports and errors carry the normative result.
8. **Concurrency.** Public reconciler instances are immutable after construction and safe for concurrent use according to the binding's execution model. Concurrent runs against the same target namespace are serialised by the namespace lock (section 6.2).

No third-party schema-management tool is reused or depended on.

## 2. Architecture

### 2.1 Modules

Implementations are conceptually divided into three modules. A language binding may map them to packages, namespaces, libraries or artifacts as appropriate, but their dependency direction and responsibilities are fixed:

| Module | Contents | Dependencies |
|---|---|---|
| Core | Application API, snapshot and plan model, dialect SPI, reconciliation engine, dependency graph, diffing, policy evaluation, verification and transaction control | Standard library only |
| Dialect | Database-specific provider implementing the SPI; the PostgreSQL dialect is the reference profile | Core plus the database driver or driver adapter supplied by the application/dialect integration |
| TCK | Executable conformance suite implementing the scenarios of section 9.2 against a disposable database | Core plus the language binding's standard test runner |

The core owns diffing, dependency expansion, ordering, policy evaluation, verification and transaction control. A dialect owns only vendor-specific catalog access and SQL rendering.

### 2.2 Language bindings

The following bindings are part of this project and define the implementation-language-specific surface of this contract:

| Binding | Implementation | Normative binding document |
|---|---|---|
| Java | `java/` | [java/BINDING.md](java/BINDING.md) |
| TypeScript | `typescript/` | [typescript/BINDING.md](typescript/BINDING.md) |
| Go | `go/` | [go/BINDING.md](go/BINDING.md) |

A binding must preserve the semantics of this document exactly. It may choose idiomatic names, type representations, synchrony or asynchrony, error representation, construction syntax and dialect-registration mechanics, but it must not weaken validation, determinism, safety classification, ordering, transactional behaviour, verification or conformance requirements. Where this document and a binding appear to conflict, the semantic contract in this document controls; the binding controls only how that contract is spelled in the language.

### 2.3 General API rules

All public types must follow these rules:

1. Public operations must use an explicit representation of absence defined by the binding. They must not use an ambiguous null or missing value as a valid result. Empty collections are returned as empty immutable collections or the binding's closest immutable/read-only equivalent.
2. Public operations must reject missing or invalid arguments at the boundary closest to construction or invocation. Argument-validation failures are distinct from domain failures defined in section 7.
3. Data carriers are immutable values: construction validates their invariants, collection contents are defensively copied or otherwise protected from mutation, and equality is value-based where the language supports it.
4. Domain failures use the error taxonomy of section 7. Database/driver errors are wrapped as causes, never exposed unwrapped. Argument validation uses the binding's ordinary invalid-argument or missing-argument mechanism.
5. Logging uses the binding's standard-library diagnostic facility and carries no required behavioural information.
6. `SchemaReconciler` instances are immutable and thread-safe (or safe for concurrent use under the binding's execution model). Concurrent runs against the same target namespace are serialised by the namespace lock (section 6.2).
7. All text read or produced through the API — scripts, statements, definitions, SQL and JSON plan output — is UTF-8.
8. Public signatures expose only standard-library types and types defined by this specification or its binding; no third-party types appear in the core API surface.
9. An asynchronous binding must preserve callback ordering and must await or otherwise complete each asynchronous operation at the same point at which a synchronous binding would complete it.

## 3. API

The definitions below are the logical API surface. Bindings may use idiomatic capitalization, construction and error propagation, but every operation, input, output, validation and side effect named here is normative.

### 3.1 `SchemaReconciler`

`SchemaReconciler` is the application entry point. It is immutable after construction and safe for concurrent use.

| Operation | Input | Output | Contract |
|---|---|---|---|
| `plan` | none beyond configuration | `ReconcilePlan` | Computes a plan without changing the target namespace. Requires `desiredState`. |
| `planTimed` | none beyond configuration | `TimedPlan` | Like `plan`, also returning the phase timings of the planning run (3.5). |
| `reconcile` | none beyond configuration | `ReconcileReport` | Plans and applies under the configured policy, holding one namespace lock. Requires `desiredState`. |
| `apply` | `plan: ReconcilePlan` | `ReconcileReport` | Applies a plan previously returned by `plan`; fails if the target has changed since, or if another reconciler issued the plan and this one would not compute the same (5.7). Requires `desiredState`. |
| `applyJson` | `serializedPlan: string` | `ReconcileReport` | Deserialises a JSON plan produced by `ReconcilePlan.toJson` and applies it (4.4). Requires `desiredState` and the planning settings the plan was made with: the plan must be identical to the one this reconciler computes (5.7). |
| `prove` | `plan: ReconcilePlan`, `options: ProofOptions` | `ProofReport` | Runs a plan on a copy of the target namespace in the scratch database, and fails unless the result has the desired schema and keeps the seeded rows (5.9). Only reads the target. Requires `desiredState` and `scratchDataSource`. |
| `proveJson` | `serializedPlan: string`, `options: ProofOptions` | `ProofReport` | Like `prove`, for a JSON plan (4.4). |
| `dump` | none beyond configuration | UTF-8 `string` | Reads the target namespace under the lock and returns an equivalent namespace-neutral desired-state script. Does not require `desiredState` and never mutates the target. |

A reconciler is assembled through a builder or idiomatic equivalent. The configuration properties are:

| Property | Type | Required/default | Contract |
|---|---|---|---|
| `dataSource` | data source | required | Source of dedicated target-database sessions. |
| `namespace` | `string` | required, non-empty | Target namespace. |
| `desiredState` | `DesiredState` | required for `plan`, `reconcile`, `apply`, `applyJson`, `prove` and `proveJson`; optional for `dump` | Desired-state script. |
| `dialect` | `Dialect` | optional | Explicit dialect; otherwise resolved per 3.4. |
| `scratchDataSource` | data source | optional; required for `prove` and `proveJson` | Separate scratch-database source (6.3). For a proof it must lead to another database than `dataSource` (5.9). |
| `policy` | `ReconcilePolicy` | default `ReconcilePolicy.defaults()` | Apply/report/fail policy. |
| `lockTimeout` | `duration` | default 60 seconds | Maximum wait for the namespace lock; must be positive. |
| `statementTimeout` | `duration or absent` | absent, meaning unbounded | Per-statement bound when present; must be positive. It also covers what runs after the commit (5.1 step 10). |
| `concurrentIndexes` | `boolean` | default `false` | Enables non-transactional concurrent index forms where supported (6.4). |
| `ddlLockTimeout` | `duration or absent` | absent, meaning the session's own setting | Maximum wait of an applied statement for a lock; on expiry the run rolls back and starts again (5.1). Must be positive. |
| `ddlLockRetries` | `integer` | default 3 | How often a run restarts after `ddlLockTimeout` expired. Must not be negative, and requires `ddlLockTimeout`. |
| `stagedConstraints` | `boolean` | default `false` | Adds constraints to existing tables unvalidated and validates them after the commit, where supported (6.4). |
| `rename` | `(from: ObjectId, to: ObjectId)` | optional, repeatable | Explicit rename hint. |
| `retire` | `ObjectId` | optional, repeatable | Targeted retirement of one managed object. |
| `externalPartitions` | parent name, parent+prefix, or `(parentTable, partitionName)` predicate | optional, repeatable | Runtime-created partition coexistence rule. |
| `pruneFilter` | `ObjectId` predicate | default accepts every object | Restricts which unexpected objects may be dropped when pruning is enabled. |
| `hook` | `SchemaHook` | optional, repeatable | Lifecycle hook (3.8). |
| `hookStore` | `HookStore` | optional | Durable records for run-once hooks (3.8). |
| `listener` | `ReconcileListener` | optional no-op | Run callbacks (3.6). |
| `filter` | `ObjectId` predicate | default includes all objects | Visibility filter applied to both snapshots. |

`filter` excludes objects from both snapshots — actual and desired alike — before comparison: an object the predicate rejects produces no difference, no change and no unexpected-object report, and its children (`ObjectId.parent`), mirrored annotations — managed or `OTHER`-prefixed — (comments, security labels, ownership, privileges, publication bindings, `constraint:<target>.<member>` shadows) and follower objects it covers (a serial `SEQUENCE`'s `OWNED BY` dependency) are invisible with it. Dependency edges an excluded object records are invisible too, and the staleness fingerprint (5.7) covers only visible objects. Filtering is how a caller coexists with objects another tool manages; it is not a safety valve — an excluded object that should have been reconciled is simply never seen.

`externalPartitions` is the narrower coexistence API for runtime-created PostgreSQL partitions. Rules are repeatable and OR-matched: a rule either names a partitioned parent, names a parent plus a prefix, or is a `(parentTable, partitionName)` predicate. A matching actual `PARTITION` is hidden only when it is not declared in desired and its partitioned-table ancestor is declared in desired; hiding cascades to its columns, local indexes, constraints, triggers, annotations and sub-partitions through the same cascade as `filter`. A declared `DEFAULT` or bootstrap partition reconciles normally even when its name matches. If the partitioned parent itself is absent from desired, its partitions remain visible so `prune` never renders a parent `DROP TABLE` whose non-CASCADE semantics the hidden children would contradict. `dump()` omits rule-matching partitions and their children.

`retire` marks one managed object for targeted removal even when `policy.prune` is false. `pruneFilter` does not affect visibility: unexpected objects remain in plans and reports, but when pruning is enabled only objects accepted by the predicate receive standalone drops. Rejecting an unexpected container protects its contained columns, constraints, indexes, triggers, policies, mirrored annotations, serial-owned sequences and nested partitions transitively, unless such a child is explicitly retired.

Builder completion must fail with `ConfigurationError` if a required property is missing, if `lockTimeout`, `statementTimeout` or `ddlLockTimeout` is zero or negative, if `ddlLockRetries` is negative or set without `ddlLockTimeout`, or — when no dialect is set — if no dialect provider is registered or discoverable by the binding's mechanism. An empty namespace counts as missing. A missing value passed for `policy`, `desiredState` or `filter` must be rejected, by the setter or at builder completion, and must never be ignored or replaced: a missing filter would show the run objects it was meant to leave alone, and a script that was never read (3.2) is not an empty script. `desiredState` is required for `plan`, `reconcile`, `apply`, `applyJson`, `prove` and `proveJson` but may be omitted when the reconciler is built for `dump` alone; those operations then fail with `ConfigurationError` naming the missing property. Builder completion must not open a connection: dialect `supports` needs connection metadata, so final dialect selection is deferred to the first use of the reconciler.

`dump` performs steps 1 to 3 of 5.1 — connect, lock, read the actual snapshot — and renders the snapshot as a desired-state script: a deterministic header comment naming the dialect id, the target namespace and the actual fingerprint (never a timestamp), then for each object, in `dependsOn` order, the create-fragment statements the dialect returns from `dumpStatements` (6.1), each terminated by `;`. Objects whose `dumpStatements` is empty are emitted as comment lines — `-- folded: <id>` for an object folded into its parent's create fragment (columns, serial-owned sequences), `-- unsupported: <id>` for `ObjectKind.OTHER` objects and anything else the dialect cannot render — so nothing is silently dropped. Feeding the output back as a desired-state script on an equal database produces an empty plan and a byte-identical second dump.

`plan` and `planTimed` perform the planning steps of 5.1 without changing the target; `planTimed` additionally returns the run's `RunTimings` (3.5). A listener failure during planning aborts as `PlanningError` (3.6).

### 3.2 `DesiredState`

```text
structure DesiredState {
    script: string   // UTF-8 SQL script
}
```

Every binding must provide construction from an in-memory string and from a UTF-8 file or path. It may additionally provide resource- or stream-based construction idiomatic to the platform. Construction reads the complete script once; read failures surface as `DesiredStateError`.

Namespace references inside the script must be written as the placeholder `${namespace}`, for example `CREATE TABLE ${namespace}.plans (...)`. The core replaces every occurrence with the scratch namespace identifier, quoted by the dialect, before executing the script. The replacement is already quoted, so the script must not quote the placeholder itself: `"${namespace}"` would be quoted twice. The core must reject a placeholder directly enclosed in the dialect's identifier quotes with `DesiredStateError`. To write the literal text `${namespace}`, for example inside a routine body that builds SQL, the script writes `$${namespace}`, which the core emits as `${namespace}` without substitution. Only the exact token `${namespace}` is recognised; any other `${...}` text is left unchanged. A script may instead leave every object name unqualified; the core then binds the scratch connection's session namespace before executing it (`bindSessionNamespace`, 6.1), which requires `DialectCapabilities.sessionDefaultNamespace`. Independently, a dialect may declare `DialectCapabilities.lexicalNamespaceAnchoring`, meaning that it rewrites unqualified object-creating DDL to the scratch namespace itself before execution. If the script contains no `${namespace}` placeholder and the dialect supports neither mechanism, `plan` must fail with `DesiredStateError`.

The desired script is a trusted build artefact. It is executed with the privileges of the configured data source. Its content is constrained:

1. The script should create objects only inside `${namespace}` (or unqualified). A statement that creates an object in another namespace escapes the scratch namespace — it can neither be detected nor cleaned up — so its behaviour is undefined. A dialect may instead reject a statement it can determine would create an object with no namespace anchor at all — a role or a server, for example — since such an object could never appear in a snapshot (5.4).
2. The script must not create, alter or drop namespaces, must not acquire session-level locks (for example `pg_advisory_lock`), and must not change session state (for example `SET` without `LOCAL`, `RESET`, `LOAD`, or `set_config` with `is_local` other than the literal `true`): session-level effects can leak onto a pooled connection (C-21). A dialect should detect these statically, including inside anonymous code blocks, and must release any session-level lock a script took indirectly (for example inside a function it invoked) before the scratch connection is reused (A.2). A dialect may also reject a statement whose created, altered or dropped object name is qualified by a namespace other than the scratch namespace — the statement would escape the scratch namespace even though its text parses.
3. On transactional dialects, the script must not contain transaction control (`BEGIN`, `COMMIT`, `ROLLBACK`, `SAVEPOINT`), nor statements that cannot run inside a transaction block, for example `CREATE INDEX CONCURRENTLY` or `VACUUM` (OI-3). After executing the script, the dialect must check that the run's transaction and scratch savepoint are still intact. If they are not, it must remove the scratch namespace and fail with `DesiredStateError`.
4. Other non-DDL statements may appear; their effects are confined to the scratch connection. A dialect may instead reject a statement whose catalog effect its snapshot cannot represent — it would apply during the scratch replay yet leave no detectable trace, so a plan could claim success while the target never changed. The PostgreSQL check therefore rejects comments and security labels on the reconcile unit itself (`COMMENT ON SCHEMA`, `SECURITY LABEL ... ON SCHEMA` — its acl and owner are snapshot state, its annotations are not), storage-placement clauses (`TABLESPACE`, `REINDEX ... TABLESPACE`), typed tables (`OF`), non-heap access methods (`CREATE TABLE ... USING`), clustering-index membership (`CLUSTER ... USING`, `ALTER ... CLUSTER ON`), planner tuning (`SET STATISTICS`), sequence `RESTART`, `OWNER TO` on targets whose owner column is not modeled (including `ALTER INDEX`, whose owner silently follows its table), partition-index attach, operator member mutations beyond an operator class's `ADD|DROP OPERATOR|FUNCTION` forms (snapshot state — standalone `OPERATOR FAMILY` members stay unmodeled) and text-search member mutations beyond a configuration's `MAPPING` forms and a dictionary's option redefinition, `DEPENDS ON EXTENSION`, collation `REFRESH VERSION` and view column defaults.
5. The script must not refer to the target namespace by its literal name; it uses `${namespace}` or unqualified names instead. Before substitution, the core must search the script for the target namespace identifier — bare or enclosed in the dialect's identifier quotes, compared case-insensitively — immediately followed by `.` and not preceded by an identifier character (letter, digit, `_`, `$`) or by `.`. On a match, `plan` must fail with `DesiredStateError` giving the position of the first match.

   Rationale: in the scratch namespace a literal reference stays literal. In the actual snapshot, normalisation rule 5.3(1) turns the same reference into `${namespace}.`. The object would therefore be `DRIFTED` on every run and never pass verification. The check is lexical, so a match inside a comment or string literal also fails; this follows P4, and the script author can rewrite the text. The same failure has a second form on the placeholder side: substitution replaces `${namespace}` textually, so a bare token inside a string literal — `DEFAULT '${namespace}'` — bakes the scratch name itself into the catalog, where it stays literal and drifts on every run; and a literal the escape leaves behind — `DEFAULT '$${namespace}'` — stores the token text, which binding replaces with the quoted target on apply while normalisation sees no `.` qualifier, drifting forever. The PostgreSQL dialect therefore rejects a string literal whose whole content is the substituted scratch name (bare or in identifier quotes) and any literal containing the token text unless it is followed by `.`; the qualified form `'${namespace}.seq'` inside a literal stays legal because binding and normalisation both see the `.` qualifier.

### 3.3 `ReconcilePolicy`

```text
enumeration Decision { APPLY, REPORT, FAIL }

structure ReconcilePolicy {
    additive: Decision                                      // default APPLY
    rebuild: Decision                                       // default APPLY
    destructive: Decision                                   // default FAIL
    unsupported: Decision                                   // default FAIL; APPLY is not permitted
    unsupportedCategories: ordered map of string to Decision // per-category overrides; APPLY is not permitted
    prune: boolean                                          // default false; opt-in DROP for UNEXPECTED objects
    destructiveCategories: map of string to Decision        // default empty; overrides destructive per kind and action
    destructiveObjects: map of ObjectId to Decision         // default empty; overrides destructive per object
    approvedChanges: set of string                          // default empty; approval codes of single DESTRUCTIVE changes
}
```

`ReconcilePolicy.defaults()` returns the defaults above. `ReconcilePolicy.reportOnly()` returns `REPORT` for every class with `prune = false`. A policy is immutable; each `with...` operation returns a modified copy. Construction must reject `unsupported = APPLY` and every `unsupportedCategories` value of `APPLY` as invalid arguments. A decision that is missing or is none of the three must be rejected too, and must never act as `APPLY` or `REPORT`. In a binding whose language can create a policy without construction, builder completion must reject a policy that lacks a decision (3.1). The safety classes are defined in section 5.6.

`unsupportedCategories` overrides `unsupported` per *difference category*. The category of an `UNSUPPORTED` difference is, for an `ObjectKind.OTHER` object, the dialect's documented name prefix before `:` (for example `privileges`, `comment`, `constraint`, `cast`, `inherited`; an `OTHER` name without a prefix is `relation`), and for any other kind the lowercased `ObjectKind` name (for example `table`, `routine`). A policy can therefore tolerate objects it deliberately leaves to other tooling — grants or comments, for example — while still failing on unsupported constructs that carry reconciliation risk, such as inheritance children or uncreatable types. Categories are stable identifiers, never free-text matching: a category not present in the map falls back to `unsupported`, which defaults to `FAIL` — unknown or unclassified objects fail closed. The decision for a difference is the category override when present, otherwise `unsupported`. The PostgreSQL prefix list is in A.5.

`destructiveCategories` and `destructiveObjects` narrow `destructive`, so that a caller can approve one kind of data risk without approving all of them. A category is `<kind>` or `<kind>:<action>`, where `<kind>` is a lowercased `ObjectKind` name other than `other` and `<action>` is `create`, `alter`, `drop` or `recreate`: for example `column:alter` permits `SET NOT NULL` but not `DROP COLUMN`. Construction must reject any other category as an invalid argument, because a misspelt one would silently leave its changes to the fallback. The decision for a `DESTRUCTIVE` change is the first of these that is present: the entry of its object, `<kind>:<action>`, `<kind>`, `destructive`. Its action is `recreate` for both halves of a recreate (4.4), `alter` for a pair that keeps its object (`Dialect.keepsObject`, 6.1), and otherwise the change's own action. When `Dialect.approvalTarget` (6.1) names another object, that object is looked up instead and the action is `alter`. These overrides never apply to `ADDITIVE` or `REBUILD` changes, and never make a manual change executable.

The entries above are *standing* approvals: each stays valid for every later change that it describes, in every namespace the policy is used for. `approvedChanges` approves one change of one object instead, from its old definition to its new one, in every namespace the policy is used for. `withApprovedChange(code)` adds the `approvalCode` of a `PlannedChange` (4.4, 5.7). Construction must reject anything but 32 lowercase hexadecimal digits as an invalid argument. A `DESTRUCTIVE` change whose code is in the set maps to `APPLY`, before any other entry is looked at, and that also covers the columns that a compound change removes. A code that matches no change has no effect. An approved code does not enable `prune`, does not make a manual change executable, and does not exempt a change from the prerequisite closure below.

`additive`, `rebuild` and `destructive` govern *changes* by their `ChangeSafety`. `unsupported` governs *differences*: an `UNSUPPORTED` difference (5.4) never produces a `PlannedChange`, so it is evaluated against `plan.differences`, not `plan.changes`. Semantics of each decision:

- `APPLY`: the change is executed.
- `REPORT`: the change is not executed. It appears in `ReconcileReport.reported` and is logged as a warning. For `unsupported`, each `UNSUPPORTED` difference appears in `ReconcileReport.unsupported` and is logged as a warning.
- `FAIL`: if the plan contains at least one change of this class — or, for `unsupported`, at least one `UNSUPPORTED` difference — `reconcile` and `apply(plan)` must fail with `PolicyViolationError` **before executing any change**.

Unexpected objects (section 5.5) never produce changes when `prune` is `false` (the default), except for targeted retirements and the table-shape conflict defined there. When `prune` is `true`, `UNEXPECTED` managed objects accepted by `pruneFilter` produce standalone `DROP` changes classified by data risk (`REBUILD` for indexes, views, routines, constraints, etc.; `DESTRUCTIVE` for tables, columns, materialized views, partitions, sequences) and governed by `rebuild` / `destructive` like any other change.

A change whose `statements` list is empty is a *manual change*: the dialect can describe it but not perform it safely. A manual change mapped to `APPLY` must be treated as `FAIL`.

**Evaluation** (step 7 of 5.1) proceeds in this order:

1. *Fail check.* Map every change to its decision (its class's, or the override of a `DESTRUCTIVE` change), treating a manual change mapped to `APPLY` as `FAIL`. If any change maps to `FAIL`, or any `UNSUPPORTED` difference resolves to `FAIL` under `unsupported` and `unsupportedCategories`, raise `PolicyViolationError` carrying the plan. A compound change (`coveredByCompoundChange`, 6.1) that also removes columns takes the strictest of its own decision and the decision for the `DROP` of each such column, unless its own code is in `approvedChanges`.
2. *Recreate pairing.* The `DROP` and `CREATE` halves of one recreate (4.4) always receive the same decision.
3. *Prerequisite closure.* A change mapped to `APPLY` must be demoted to `REPORT` when its target depends — through `dependsOn` in the desired snapshot, transitively, or through `ObjectId.parent` — on a *blocked* object. An object is blocked when either:
   - it has a change in the plan that is not applied (mapped to `REPORT`, or demoted), or
   - it is the subject of an `UNSUPPORTED` difference and the actual snapshot has no object with an equal `ObjectId` and canonical definition.

   Two further rules look at the actual snapshot. A `DROP`, except one that keeps its object, must be demoted when a direct dependent of its target is blocked, because that dependent still uses the target. A change must be demoted when a direct dependent that has to be rebuilt around it (`mustRebuildAround`, 5.8.2) is blocked. A standalone `DROP` is subject only to the first of these two rules, not to the check in the desired snapshot, which does not contain its target.

   Demotion repeats until no further change is demoted. The `DROP` half of a demoted recreate is demoted with it. A demoted change appears in `reported` and its warning log entry must name the blocking object. This keeps the applied part of a plan executable: the core never runs a change against a prerequisite it has not created or brought up to date.

### 3.4 Dialect resolution

A language binding must provide a deterministic way to register or discover dialect candidates, and the builder always permits an explicit dialect. When the dialect is not set explicitly, the core must select the single registered or discoverable candidate whose `supports` operation returns `true` for metadata obtained from a connection from the configured data source; zero or several matches must raise `ConfigurationError`, naming the product and the candidate dialects. Because `supports` needs connection metadata and builder completion opens no connection, this selection happens on the first `plan`, `reconcile`, `apply`, `applyJson` or `dump` call, which is where `ConfigurationError` for an unresolvable dialect is surfaced. Database/driver failures from `supports` or metadata lookup are wrapped in `ConfigurationError`.

When the dialect is set explicitly, the core must still verify `supports` on first use and raise `ConfigurationError` on a mismatch, so that wiring errors surface early.

### 3.5 Results

```text
enumeration ReconcileOutcome { UP_TO_DATE, RECONCILED, REPORTED_ONLY }

structure ReconcileReport {
    outcome: ReconcileOutcome
    plan: ReconcilePlan
    applied: list of PlannedChange
    reported: list of PlannedChange
    unexpected: list of Difference
    unsupported: list of Difference   // UNSUPPORTED differences reported under policy REPORT (3.3)
    elapsed: duration
    timings: RunTimings
}

structure RunTimings {
    lockWait: duration      // time spent acquiring the namespace lock — contention shows here
    readActual: duration    // catalog read of the target namespace
    loadDesired: duration   // scratch namespace + script + snapshot + cleanup
    plan: duration          // diff, render and plan assembly
    apply: duration         // the window in which applied DDL holds its locks
    verify: duration        // post-apply snapshot re-read and comparison
}

structure TimedPlan {
    plan: ReconcilePlan
    timings: RunTimings
}

structure ProofOptions {
    seed: optional string            // SQL that inserts rows; without it only the schema is proven
    hooksInSeed: set of string       // default empty; ids of hooks whose effect the seeded rows show
}

structure ProofReport {
    result: ReconcileReport          // how the plan ran on the copy
    seeded: boolean                  // whether rows were checked, or only the schema
    tables: list of { table: ObjectId, rowsBefore: integer, rowsAfter: optional integer }
    losses: list of RowLoss
    hooksNotRun: list of string      // every registered hook
    elapsed: duration
}

structure RowLoss {
    object: ObjectId                 // a TABLE or COLUMN, under its name after the plan
    effect: LOST | CHANGED | ADDED
    count: integer                   // rows of a table, or values of a column
    planned: boolean                 // a destructive change of the plan explains it
    approved: boolean                // the policy approves that change by name
    approvalCode: optional string
}
```

`timings` measures the run so adopters can size its locking impact on a realistic database (OI-6). `SchemaReconciler.planTimed` (3.1) returns the same measurements for a planning run as a `TimedPlan`; its `apply` and `verify` phases are zero. DDL locks release only at commit, so the lock-holding window is `apply` + `verify`. All phases are monotonic elapsed times measured with a monotonic clock, never wall-clock differences. On failure the run still surfaces its timings: the error's `timings` value returns the completed phases plus the partial duration of the phase that failed (section 7). `statementTimeout` bounds each *statement*, not the run — a run of many short statements can exceed it.

- `UP_TO_DATE`: the plan had no changes. Unexpected objects and `UNSUPPORTED` differences reported under `REPORT` do not prevent `UP_TO_DATE`. They are listed in `unexpected` and `unsupported` respectively and never produce changes (5.4, 5.5).
- `RECONCILED`: at least one change was applied and verified.
- `REPORTED_ONLY`: changes exist, but the policy reported all of them and applied none.

### 3.6 `ReconcileListener`

A listener may implement any subset of these callbacks; an omitted callback is a no-op:

| Callback | Input | When invoked |
|---|---|---|
| `planned` | `plan: ReconcilePlan` | After the plan is computed. |
| `applying` | `change: PlannedChange` | Before a change's statements execute. |
| `applied` | `change: PlannedChange`, `elapsed: duration` | After a change executes. |
| `reported` | `change: PlannedChange` | For each change the policy maps or demotes to `REPORT`. |

Listeners are called on the reconcile run's execution context, in plan and phase order. A failure thrown or returned by a listener must abort the run as `ApplyError`, carrying the changes applied so far (possibly none) and, when raised from `applying` or `applied`, the change being processed. This holds even when the failure comes from `planned`, before anything is applied. `plan` applies nothing, so there a listener failure aborts as `PlanningError`. In transactional dialects the abort rolls everything back. An asynchronous binding must complete each listener callback before continuing.

### 3.7 `MultiNamespaceReconciler`

`MultiNamespaceReconciler` coordinates independent single-namespace reconcilers. It preserves configured namespace order.

| Operation | Output | Contract |
|---|---|---|
| `plan` | ordered map of namespace `string` to `ReconcilePlan` | One `plan` per namespace, in configured order. |
| `reconcile` | `MultiReconcileReport` | One `reconcile` per namespace in configured order; fails fast on the first error. |
| `dump` | ordered map of namespace `string` to UTF-8 script `string` | One `dump` per namespace, in configured order. |

```text
structure MultiReconcileReport {
    outcome: ReconcileOutcome
    reports: ordered map of string to ReconcileReport   // ordered by configured namespace order
    elapsed: duration
}
```

The multi-namespace builder accepts the shared defaults `dataSource`, `scratchDataSource`, `dialect`, `policy`, `lockTimeout`, `statementTimeout`, `concurrentIndexes`, `listener`, `filter`, `externalPartitions`, `pruneFilter` and `hookStore`, with the same defaults and validation as the single-namespace builder. Each namespace registration carries a non-empty unique namespace name, an optional `DesiredState` (required except for dump-only use), and an optional per-namespace customization operation. Shared defaults are applied first, then the customization operation.

Builder completion must fail with `ConfigurationError` when `dataSource` is missing, when no namespace is registered, or when a namespace name is empty or a duplicate (compared case-sensitively); it also builds every registered `SchemaReconciler` up front so a per-namespace configuration error fails at builder completion without opening a connection (3.1). `reconcile` runs the namespaces sequentially in configured order, each under its own namespace lock, so a later namespace's desired script may reference an earlier namespace's objects — a cross-schema `REFERENCES`, an external dependency (5.8.3) — and aborts the whole run on the first error. `MultiReconcileReport.outcome` aggregates the per-namespace outcomes: `RECONCILED` when any namespace reconciled, else `REPORTED_ONLY` when any reported, else `UP_TO_DATE`; `elapsed` is the call's total monotonic run time.

### 3.8 Lifecycle hooks

```text
enumeration HookPhase { PRE_APPLY, POST_APPLY, POST_COMMIT }

structure HookContext {
    namespace: string
    dialectId: string
    phase: HookPhase
    plan: ReconcilePlan
    applied: list of PlannedChange
    connection: database session or executor
}

structure SchemaHook {
    id: string
    phase: HookPhase
    order: integer       // default 0
    runOnce: boolean     // default false
    checksum: string     // default empty
    run: HookContext -> completion or failure
}

interface HookStore {
    recordedChecksum(session, namespace: string, hookId: string) -> string or absent
    record(session, namespace: string, hookId: string, phase: HookPhase, checksum: string) -> completion or failure
    managedTable(targetNamespace: string) -> ObjectId or absent   // optional; absent by default
}
```

Bindings must provide convenient construction of a hook from `(id, phase, action)`, optionally with `order`, and of a checksum-protected run-once hook from `(id, phase, checksum, action)`, optionally with `order`.

Hooks are repeatable and execute in deterministic `(phase, order, id)` order. Builder completion rejects a blank or duplicate hook id, a missing phase or action, and `runOnce` without a `hookStore`. Hooks never execute for `plan`, `planTimed`, `dump`, a policy violation, or a wholly reported plan. They do execute during `reconcile`, `apply(plan)` and `applyJson(...)` when policy evaluation enters apply — including an empty, up-to-date plan.

`PRE_APPLY` hooks run after namespace binding and before transactional DDL, except changes that commit first (5.1 step 8); `POST_APPLY` hooks run after transactional DDL and before verification, in the same transaction. On transactional dialects, a hook failure therefore rolls back prior DDL, hook mutations and run-once records. Verification then runs and the transaction commits. Deferred non-transactional changes run in auto-commit mode; `POST_COMMIT` hooks run after them, still under the namespace lock, with the full applied list. Hook and hook-store failures are `ApplyError`s carrying the changes applied so far.

For a `runOnce` hook the engine reads the recorded checksum first. An equal checksum skips execution; a different checksum fails with `ApplyError`; otherwise the hook runs and the checksum is recorded. The PostgreSQL profile includes a hook-store implementation configured with a schema and optional table (`schema_reconciler_hooks` by default); binding documents define its constructor names. It lazily creates a table with columns `(namespace, hook_id, phase, checksum, applied_at)` and primary key `(namespace, hook_id)`, using parameterized lookups and `ON CONFLICT DO NOTHING` recording. When that table is inside the target namespace, `managedTable` makes the engine filter it from both snapshots so it is neither unexpected nor pruned; a dedicated schema such as `_reconciler_internal` is also supported.

## 4. Model

The model is language-neutral and value-based. Bindings may represent structures as records, classes, structs or immutable data types according to their idioms.

### 4.1 Object identity

```text
enumeration ObjectKind {
    TABLE, COLUMN, PRIMARY_KEY, UNIQUE, FOREIGN_KEY, CHECK,
    INDEX, VIEW, SEQUENCE, ROUTINE, TRIGGER, OTHER, EXCLUSION,
    MATERIALIZED_VIEW, TYPE, DOMAIN, POLICY, EXTENSION, COMMENT,
    STATISTICS, RULE, COLLATION, CONVERSION, SECURITY_LABEL,
    PARTITION, FOREIGN_TABLE, PUBLICATION, OWNERSHIP, PRIVILEGES,
    CAST, TRANSFORM, AGGREGATE, DEFAULT_PRIVILEGES,
    TEXT_SEARCH_TEMPLATE, TEXT_SEARCH_PARSER, TEXT_SEARCH_DICTIONARY,
    TEXT_SEARCH_CONFIGURATION, OPERATOR, OPERATOR_CLASS, OPERATOR_FAMILY
}

structure ObjectId {            // namespace-neutral identity
    kind: ObjectKind
    name: string
    parent: string or absent
}
```

- `name` is the identifier as stored by the engine (case as the catalog reports it).
- `parent` is required for `COLUMN`, all constraint kinds, `INDEX`, `TRIGGER`, `POLICY`, `RULE`, `EXCLUSION` and `PARTITION` (the owning table or view). For the mirrored kinds — `COMMENT`, `SECURITY_LABEL`, `PUBLICATION`, `OWNERSHIP` and `PRIVILEGES` — it mirrors the target's `parent`: one on a column, index, constraint, trigger, policy or partition carries the parent's name, one on a top-level object carries none. It must be absent for other kinds. A present `parent` and `name` must be non-empty strings. Construction enforces these rules as invalid-argument failures.
- For `ROUTINE`, `name` must include the identity signature, because routines can be overloaded. The signature is the routine name followed by the parenthesised list of its input argument types (`IN`, `INOUT` and `VARIADIC` arguments; never `OUT`), separated by `, `, for example `extract_ts(text)` or `merge_plan(bigint, jsonb)`. Each type is written by the engine's canonical type formatter. Argument names are omitted, because they belong to the canonical definition: renaming a parameter makes the routine `DRIFTED`, not a missing routine plus an unexpected one. A type of the snapshot's own namespace is written unqualified when the dialect binds the search path to that namespace (A.5), as the PostgreSQL profile does; any qualifier that remains is replaced by the `${namespace}.` token of 5.3.
- `ObjectId` never contains a namespace. Two snapshots of different namespaces are directly comparable.
- **Cluster-reference boundary.** Every `ObjectId` names a namespace-anchored catalog object. A namespace object may *reference* a cluster-level object — a role (ownership, `GRANT` grantee), a foreign server or user mapping (`FOREIGN TABLE`), a publication (`FOR TABLE` binding) or a tablespace — but the referenced object is never itself in a snapshot: the reference lives inside the referencing object's canonical definition (for example a foreign table's `SERVER` name), so drift on the reference reconciles the *namespace* object. Existence of the referenced cluster object is a preflight concern: the dialect renders statements that name it and the engine reports a failure if it does not exist — it is never diffed and never created or dropped by a plan.

### 4.2 Schema objects and snapshots

```text
structure Definition {
    canonical: string   // see 5.3
}

structure SchemaObject {
    id: ObjectId
    definition: Definition
    dependsOn: set of ObjectId                  // objects this one requires
    attributes: ordered map of string to string // informational only, never compared
}

structure SchemaSnapshot {
    objects: map of ObjectId to SchemaObject
    fingerprint: string                         // see 5.7
}
```

`attributes` carry dialect-specific details such as a column's type or nullability, for display and diagnostics. Comparison must use `definition` only, so that the core stays vendor-neutral. The only attributes the core reads are the markers `Dialect.EXTERNAL_DEPENDENT_ATTRIBUTE` (5.8.3), `Dialect.CONTENT_COMPARED_ATTRIBUTE` (5.4) and `Dialect.IMPLICIT_ATTRIBUTE` (5.5); none takes part in equality.

### 4.3 Differences

```text
enumeration DifferenceType { MISSING, DRIFTED, UNEXPECTED, UNSUPPORTED }

structure Difference {
    id: ObjectId
    type: DifferenceType
    expected: Definition or absent
    actual: Definition or absent
}
```

### 4.4 Plan

```text
enumeration ChangeAction { CREATE, ALTER, DROP }
enumeration ChangeSafety { ADDITIVE, REBUILD, DESTRUCTIVE }
enumeration LockLevel { NONE, SHARE_UPDATE_EXCLUSIVE, SHARE, SHARE_ROW_EXCLUSIVE, ACCESS_EXCLUSIVE }

structure ChangeHazard {
    lockLevel: LockLevel
    rewritesTable: boolean
    validatesRows: boolean
    notes: list of string
}
```

`ChangeHazard.NONE` is the value `(lockLevel = NONE, rewritesTable = false, validatesRows = false, notes = empty)`.

```text
structure PlannedChange {
    order: positive integer        // 1-based execution order
    target: ObjectId
    action: ChangeAction
    safety: ChangeSafety
    statements: list of string     // final SQL, already bound to the target namespace
    expected: Definition or absent // definition the target must have after apply; absent for DROP changes and changes against unexpected objects
    reason: string                 // human-readable cause, e.g. "definition drift", "dependency of <id>"
    nonTransactional: boolean      // true when change must run post-commit in auto-commit mode (e.g. CONCURRENTLY)
    hazard: ChangeHazard           // estimated lock/rewrite/validation hazard metadata
    approvalCode: string or absent // identifies the change of one definition into another (5.7); present exactly on executable DESTRUCTIVE changes
}

structure ReconcilePlan {
    targetNamespace: string
    dialectId: string
    actualFingerprint: string
    desiredFingerprint: string
    differences: list of Difference
    changes: list of PlannedChange
}
```

Plan operations:

| Operation | Input | Output | Contract |
|---|---|---|---|
| `isEmpty` | none | `boolean` | True exactly when `changes` is empty. |
| `toSql` | none | UTF-8 `string` | All statements in order, each preceded by a comment with its order, target, action, safety, hazard and reason, and by the line `-- approval code: <code>` when it has one; manual changes are marked `MANUAL`. |
| `toJson` | none | UTF-8 JSON `string` | Deterministic JSON representation (`schemaVersion: 1`) for machine review and cross-process apply. The key `approvalCode` follows `hazard` in each change and is `null` when absent. |
| `fromJson` | `json: string` | `ReconcilePlan` | Parses and validates a JSON plan produced by `toJson`; malformed or schema-incompatible input is an invalid-argument failure. A missing `approvalCode` reads as absent. |

Each `PlannedChange` is one unit of execution, placed by its own `order`. Actions:

- `CREATE`: creates an object that does not exist, including creating it again after its `DROP` half (below), and adding a column or constraint to an existing table.
- `ALTER`: modifies an existing object in place, for example `CREATE OR REPLACE` of a routine, and every manual change.
- `DROP`: removes an object. A `DROP` is either the first half of a *recreate* — whenever an object must be dropped and created again, rendering returns a `DROP` change and a `CREATE` change carrying `expected` with the same safety class and reason — or a standalone drop of an `UNEXPECTED` object when `ReconcilePolicy.prune` is `true`. A `DROP` for a `DRIFTED` object without a matching `CREATE` for the same target is invalid, and the core must reject it with `PlanningError`. The core ties the two halves of a recreate together: they are always both applied or both reported (3.3).

Splitting a recreate into two changes lets the drop and create halves be ordered separately (5.8.5): dependents are dropped before their prerequisites and created after them.

A plan must be serialisable as plain text for review via `toSql`. The output must begin with a deterministic header comment naming `targetNamespace`, `dialectId` and both fingerprints plus the session context the statements assume (see `bindSessionNamespace`, 6.1), and must not contain timestamps, so that two runs of the same input produce byte-identical output (5.2).

## 5. Reconciliation semantics

### 5.1 Algorithm

`reconcile()` must behave as the following steps. `plan()` performs steps 1 to 6 and then releases the lock without changing the target; before releasing it must roll back (transactional dialects) or clean up (non-transactional dialects) so the returned connection carries no session state (C-21). `apply(plan)` performs steps 1 to 3, checks the fingerprint (5.7), then performs steps 7 to 10 with the given plan; for a plan this reconciler did not issue it also performs steps 4 to 6 and compares the result with the given plan (5.7) before step 7. `reconcile()` holds one lock throughout and may skip the fingerprint recheck.

1. **Connect.** Obtain one dedicated session from the configured data source. Call `Dialect.checkAccess` to verify the session's privileges on the target namespace — a missing namespace or insufficient privileges must fail the run before any lock is taken. If `capabilities.transactionalDdl` is true, disable auto-commit. The core must restore the connection's original auto-commit setting on every exit path, before closing the session and returning it to its pool (C-21).
2. **Lock.** Acquire the namespace lock (6.2) within `lockTimeout`, or fail with `LockTimeoutError`. If `statementTimeout` is configured, the dialect applies it now (for example `SET LOCAL statement_timeout`), so it bounds applied statements and catalog reads but never the lock wait itself.
3. **Read actual.** Read the snapshot of the target namespace.
4. **Load desired.** Create a scratch namespace (6.3), bind the session namespace to it (`bindSessionNamespace`, 6.1), execute the desired script in it, read its snapshot, then remove the scratch namespace. Removal must happen even if loading fails. When `scratchDataSource` supplies a separate connection and `statementTimeout` is configured, the dialect applies the bound on that connection as well before the script runs.
5. **Diff.** Compute differences (5.4, 5.5) against the effective actual snapshot: when `externalPartitions` rules are configured, rule-matching externally managed partitions and their contained objects are suppressed before diffing and before the actual fingerprint is taken.
6. **Plan.** Ask the dialect to render changes for each difference, add dependent rebuilds (5.8), assign execution order and safety classes, and build the `ReconcilePlan`.
7. **Evaluate policy.** Evaluate the plan as defined in 3.3: fail check, recreate pairing, then prerequisite closure. On a `FAIL`, fail with `PolicyViolationError` carrying the plan. Nothing is executed.
8. **Apply.** Bind the session namespace to the target namespace (6.1) and, if `ddlLockTimeout` is configured, bound the lock waits (`Dialect.ddlLockTimeout`). On transactional dialects, if `Dialect.commitsFirst` (6.1) selects any transactional change mapped to `APPLY`, execute the selected changes in plan order, commit, open a new transaction, and re-apply the statement bound, the namespace binding and the lock-wait bound; the namespace lock stays held, and the changes are not executed again. Run `PRE_APPLY` hooks in deterministic order, execute the transactional changes (those with `nonTransactional = false`) that remain mapped to `APPLY` in plan order, call `Dialect.validateApplied` (6.1) when at least one was executed, then run `POST_APPLY` hooks in deterministic order with the transactional applied list. Collect the changes mapped to or demoted to `REPORT`, and the `UNSUPPORTED` differences reported under `REPORT`.
9. **Verify.** Re-read the actual snapshot in the same transaction. The target of every applied transactional change whose `expected` is present must now have a definition equal to it (4.4); for an applied standalone `DROP` (from `prune` or `retire`), the target must now be absent. Otherwise fail with `VerificationError`, listing each object that did not converge. `DROP` changes that are part of a recreate are verified through the `CREATE` half.
10. **Finish, non-transactional phase, and post-commit hooks.** Commit (transactional dialects). If any applied-policy changes have `nonTransactional = true` (for example `CREATE INDEX CONCURRENTLY` when `concurrentIndexes` is enabled), switch the session to auto-commit mode, bind the namespace for this phase (`bindDeferredNamespace`, 6.1), execute them in plan order, undo that binding on every exit path, and re-verify their targets (catching invalid indexes) in a transaction of its own, because a dialect may read its snapshot under transaction-scoped settings. Then run `POST_COMMIT` hooks in deterministic order in auto-commit mode with the full applied list. If `statementTimeout` is configured, it bounds all statements of this step after the commit: the core calls `bindDeferredStatementTimeout` (6.1) before the first one and `unbindDeferredStatementTimeout` on every exit path, after rolling back a transaction that is still open. A statement that exceeds the bound fails the run as an `ApplyError` or, during the verification, as the error of the snapshot read. The transactional changes stay committed, and a later run completes the rest. Restore the connection's original auto-commit setting before releasing the lock. Release the lock and return the report.

On any error in steps 3 to 9, transactional dialects must roll back the whole run, except changes already committed through `commitsFirst` in step 8. Those are complete on their own and `ApplyError` lists them as applied; the next run converges from there. For non-transactional dialects see 6.4.

**Lock-wait retries.** A statement that waits for a lock on a busy table makes every later query on that table queue behind it. `ddlLockTimeout` bounds that wait. When step 8 or 9 fails, the error or one of its causes is a lock timeout (`Dialect.isLockTimeout`), and the run has committed nothing, the core must roll back, release the lock and the session, log a warning, wait, and start again from step 1, up to `ddlLockRetries` times. The wait before retry *n* (from 0) is the smaller of 200 · 2ⁿ milliseconds and 5 seconds. `apply(plan)` retries with the same plan, so a target that changed in between fails with `StalePlanError`. Hooks and listener callbacks run again in each attempt. Once the retries are used up, or if anything was committed, the original error is raised. The bound does not cover the non-transactional phase. A dialect that does not support it must be refused with `ConfigurationError` before the lock is taken.

### 5.2 Determinism

Given the same desired script and the same actual state, two runs must produce plans with identical changes in identical order. Ordering must not depend on hash iteration order or catalog row order. `differences` must be sorted by `ObjectId` (kind order, then parent, then name, lexicographically) and `changes` by their final `order`.

### 5.3 Canonical definitions

A canonical definition is produced by the dialect from its catalog, never from the script text. Normalisation must:

1. replace every qualified reference to the snapshot's own namespace (quoted or unquoted, followed by `.`) with the token `${namespace}.`. A reference matches only at an identifier boundary: the namespace identifier must not be immediately preceded by an identifier character (letter, digit, `_`, `$`) or by `.`, so that namespace `app` never matches inside `myapp.` or `other.app.`,
2. collapse runs of whitespace outside string literals and quoted identifiers into a single space and trim the result,
3. leave everything else unchanged. In particular, case must not be folded globally, because that would change string literals and quoted identifiers.

Dialects may apply further rules that are documented in their profile and proven not to hide real differences (for example, removing the default `ASC` from index columns).

Two objects are equal if and only if their `ObjectId`s and canonical definitions are equal.

### 5.4 Missing, drifted and unsupported objects

- `MISSING`: present in desired, absent in actual.
- `DRIFTED`: present in both with different canonical definitions.
- `UNSUPPORTED`: present in desired with a kind the dialect does not support (`ObjectKind.OTHER`, or a kind absent from `capabilities.supportedKinds`). It takes precedence over `MISSING` and `DRIFTED` for such an object, and the dialect is never asked to render it. One exception: a dialect may mark an unsupported-kind object whose canonical definition is a faithful rendering of its content (`Dialect.CONTENT_COMPARED_ATTRIBUTE`, 4.2); when the actual snapshot holds an object with the same `ObjectId` and an equal definition, no difference is reported for it. When the object is absent from the actual snapshot or its definition differs, the `UNSUPPORTED` difference stands, with the actual definition attached when there is one. Policy `unsupported` governs these as differences (3.3); `APPLY` is not permitted.

A dialect must detect every object in the scratch namespace, including kinds it does not manage, so that nothing created by the script is silently ignored.

### 5.5 Unexpected objects

`UNEXPECTED`: present in actual, absent in desired. Unexpected objects must be listed in the report, as the plan found them. Those that are still there after the run must be logged as warnings, under their current names: an object the run removed, on its own or with another object, must not be. A dialect may mark an object that only spells out the database's defaults (`Dialect.IMPLICIT_ATTRIBUTE`, 4.2). Nothing of it can be removed, so it is no difference when the desired state lacks it; when the desired state has it, it compares like any other object. When `ReconcilePolicy.prune` is `false` (the default), they do not produce changes, except for targeted retirements and the table-shape conflict below; removing them otherwise is an operator decision outside this library. When `ReconcilePolicy.prune` is `true`, `UNEXPECTED` managed objects accepted by `pruneFilter` produce standalone `DROP` changes classified by data risk (`REBUILD` for indexes, views, routines, constraints, triggers, etc.; `DESTRUCTIVE` for tables, columns, materialized views, partitions, sequences), ordered in reverse dependency order of `actual`. When the dialect renders no change for such an object, another drop removes it and it needs none of its own. An object contained in an unsupported object that the script does not declare (a column of an `OTHER` table, for example) must not be dropped: its container has no drop. `pruneFilter` controls dropping, never visibility: protected objects still appear as `UNEXPECTED`.

A retirement target is supplied by `retire` builder configuration or by a whole-line script directive `-- @reconciler retire <KIND> [<parent>.]<name>`, using the same SQL identifier-path syntax as rename directives. `OTHER` targets, malformed paths, a target present in desired, and a target used as either endpoint of a rename are rejected (`DesiredStateError` for a malformed directive, otherwise an invalid-argument failure or `PlanningError`). A target present in actual and absent from desired is dropped even when `prune` is false, with its normal safety class and a reason containing `retired`; an already absent target is an idempotent no-op. Containment suppression and the no-CASCADE dependent rules are the same as for pruning.

Externally managed partitions matching `externalPartitions` are removed from the effective actual snapshot before diffing and before its fingerprint is taken. `apply(plan)` loads desired before this suppression when rules are configured, so a runtime partition created between `plan()` and `apply(plan)` does not by itself stale the plan.

Special case: an unexpected `COLUMN` whose parent table is expected is a table-shape conflict when it is neither approved for pruning nor retired. The core must add a `DESTRUCTIVE` change for the owning table with the reason `unexpected column <name>`, so that the default policy fails loudly instead of running against a foreign table shape. When the column itself is approved under `prune` or explicitly retired, it instead renders `ALTER TABLE ... DROP COLUMN` (`DESTRUCTIVE`).

**Explicit rename hints.** A caller may supply rename hints via `rename` builder configuration or SQL comment directives (`-- @reconciler rename <KIND> [<parent>.]<old_name> -> <new_name>`). When `from` is present in `actual` (and absent from `desired`) and `to` is present in `desired` (and absent from `actual`), the core suppresses `UNEXPECTED(from)` and `MISSING(to)` and asks the dialect to render a `REBUILD` `ALTER ... RENAME` change (followed by a `DRIFTED` change if the definition also changed). Renames run before every other change, those of objects without a parent first, because a child is renamed through its parent's new name. The other renders still receive the actual snapshot with the old names, plus the active hints in `RenderOptions.renames`. If the rename has already occurred, the hint is an idempotent no-op.

A renamed object is altered, not created: the children its create would cover (5.8.4) keep their own differences, so columns, constraints and indexes may change in the script that renames their table. The planner compares, orders and rebuilds under the new names. A child that a table rename carries along is `DRIFTED` only when its definitions still differ after the renamed tables are given their new names in both; a definition that merely names its table is no change. The same holds for an index, whose definition contains its own name: renaming it must not build it again. Texts the database does not keep up to date, such as comments and routine bodies, are compared as they are. Comments, labels, grants and owners of a moved object move with it, and prune drops them under the new name. In a directive, a name that holds spaces is written in double quotes.

A column rename also changes what uses the column: indexes, constraints (foreign keys of other tables among them), generated columns and partition keys. The database rewrites these by itself, so they must not be built again. Only the dialect knows how its database rewrites them. For a `MISSING` or `DRIFTED` object that the active renames alone bring to its desired definition, it renders no change. The core then leaves the difference out of the plan, together with an `UNEXPECTED` object that is the old side of such a missing one, and verifies the desired definition after the renames ran, like that of an object covered by a compound change (5.8.4). A dialect must not render nothing for a `DRIFTED` difference whose two definitions are equal: the core uses those to rebuild dependents. Renaming a column of a partitioned table renames it in all of its partitions.

The same goes for views, triggers, rules, policies and statistics where the dialect can tell how the database will print them (A.6). Where it cannot, it renders the recreate as before: predicting too little costs a rebuild, while a wrong prediction fails the verification and rolls the run back.

A database may derive names from the old one: on PostgreSQL a table `a` has the primary key `a_pkey` and, for a `serial` column `id`, the sequence `a_id_seq`. A rename leaves them, so the core renames them too, without a hint, when all of this holds: the active renames change the table or a column that the name `<table>_<column>_…` is made of, the desired state has the same kind of object under the name that follows from them and not under the old one, no hint or retire target mentions either name, no other object leads to the same new name, and after the renames the definitions agree. This covers `PRIMARY_KEY`, `UNIQUE`, `FOREIGN_KEY`, `CHECK`, `EXCLUSION`, `INDEX`, `SEQUENCE` and `STATISTICS`. Such a rename is a change of its own in the plan, like one from a hint. A column name may contain another one: `t_user_id_idx` can be about `user` and `id` or about `user_id`, and the core accepts either reading that leads to an object of the desired state.

When the definitions of such a primary key or sequence differ, planning must fail with a `PlanningError` that names the missing rename hint. Creating the new one instead would fail for a primary key, and for a sequence would start its ids again at 1. This holds for every sequence that a renamed column, or a column of a renamed table, takes its default from, whether the column owns it or not and whatever its name: if the old one is not in the desired state and the new one is not in the database, they need a hint. A primary key that prune or retire drops needs no hint, and neither does a sequence that the script retires: that says that the ids may start again.

The asymmetry applies to comments too: a `COMMENT` object exists only where a script's `COMMENT ON` produced one in the scratch snapshot, so removing the statement from the desired script never drops the comment — the actual comment is reported `UNEXPECTED` instead. Version 1 has no desired-state spelling of "no comment"; deleting one is an operator decision.

### 5.6 Safety classes

| Class | Definition | Examples |
|---|---|---|
| `ADDITIVE` | Creates something new. Existing objects and data are untouched. | Create missing table, sequence, index, view, routine, trigger; add missing constraint; add nullable column. |
| `REBUILD` | Drops and recreates an object that holds no data of its own, or rewrites pure metadata in place. | Recreate drifted index, view, constraint, routine or trigger; drop+create a policy; set or change a comment via `COMMENT ON`; domain alterations that cannot touch stored values (`SET`/`DROP DEFAULT`, `DROP NOT NULL`, `DROP CONSTRAINT`). |
| `DESTRUCTIVE` | Can remove or rewrite stored data, or can fail on existing data. | Drop or retype a column, change a table's column set, alter a sequence's options (this changes future values and can fail against the current value), drop+create a materialized view (its stored result rows are rewritten), a domain `SET NOT NULL` or `ADD CHECK` (validates existing values); manual changes for enum label removal or reorder and domain base-type changes. |

A `MISSING` table and the children its create covers (5.8.4) are created as one `ADDITIVE` change, whatever the nullability of its columns, because no stored data exists yet. So C-01 reconciles under the default policy. Rules 1 and 2 below govern tables present in the actual snapshot:

1. Any change to an existing `TABLE` must be classified `DESTRUCTIVE`. A change to an existing `COLUMN` must be classified `DESTRUCTIVE` unless the dialect renders it as in-place alterations that cannot lose data and cannot fail on any existing value — a default change, `DROP NOT NULL`, `SET STORAGE` or `SET COMPRESSION` (they re-point only future writes), or a widening from the dialect's explicit allowlist (A.6) — which it may classify `REBUILD`. A dialect that can only change a column by copying its table may do the same where its profile proves that every row, with its stored values and row id, stays as it is (D.6). `SET NOT NULL` always checks existing rows and can fail on them, so it is `DESTRUCTIVE`; the dialect must not bundle it with `REBUILD` operations on the same column. Widening safety is defined by the allowlist, never inferred from PostgreSQL accepting the cast; note that a lossless widening may still physically rewrite the table under the DDL lock (A.6). Adding a missing column to an existing table is a `CREATE` of that column, not a change to an existing one: it is `ADDITIVE` when the column is nullable, and is classified by rule 2 otherwise.
2. Adding a `NOT NULL` column without a default to an existing table must be classified `DESTRUCTIVE`, because it fails on a non-empty table. It should be an executable change, not a manual one, when the engine itself refuses a table that has rows: once approved, it succeeds on an empty table and otherwise fails with the stored data intact. Adding a `NOT NULL` column with a default may be `ADDITIVE` where the engine fills it without rewriting existing rows (constant and transaction-time defaults on PostgreSQL 11+); the dialect must classify it by its engine's behaviour.
3. A dialect may raise a change to a stricter class, never to a looser one.
4. Adding a constraint that existing rows violate fails at apply time. This is an `ApplyError`, not a misclassification.

### 5.7 Fingerprints and stale plans

A snapshot fingerprint is the lowercase hex SHA-256 of the following byte sequence. For each object, in the deterministic `ObjectId` order of 5.2, four fields are written: the `ObjectKind` constant name, the parent (the empty string when absent), the name, and the canonical definition. Each field is encoded as its UTF-8 byte length in ASCII decimal, a colon (`:`), and then its UTF-8 bytes. Nothing separates objects. Because every field carries its length, no two different snapshots serialise to the same bytes.

With this format, a fingerprint depends only on the snapshot's content. A state can therefore be compared across processes and library versions, as long as the dialect's normalisation rules have not changed (10.4).

`apply(plan)` must first reject the plan as an invalid-argument failure if its target namespace or dialect id does not match this reconciler's configuration — the statements are already bound to a namespace, so a foreign plan would execute against the wrong namespace. It must then re-read the actual snapshot after acquiring the lock and throw `StalePlanError` if its fingerprint differs from the plan's actual fingerprint. With `externalPartitions` configured, both fingerprints are fingerprints of the effective actual snapshot after external-partition suppression.

A plan is also bound to the desired state it was issued for. When a reconciler applies a plan it did not issue, for example through `applyJson`, it must load its own desired state and throw `StalePlanError`, before executing any change, if that snapshot's fingerprint differs from the plan's desired fingerprint.

The fingerprints bind a plan to two states, not to its own content: statements, safety classes or whole changes could be edited in a serialised plan while both fingerprints still match. For a plan it did not issue, the reconciler must therefore also compute the plan for the two snapshots itself (steps 5 and 6 of 5.1) and throw `StalePlanError` unless the given plan is identical, that is, unless `toJson` returns the same bytes for both. This happens before listeners, policy evaluation, hooks and any change. The error must name the first change that differs and must not quote its statements. A plan object that a caller can modify after it was issued counts as not issued once modified.

It follows that both sides must use the same settings wherever a setting shapes the plan: the desired script, `prune`, `pruneFilter`, rename hints, retirements, `filter`, `externalPartitions`, `concurrentIndexes` and `stagedConstraints`. Policy decisions do not shape the plan, so the applying side may, for example, approve destructive changes that the planning side did not. A library version that plans differently refuses the plan as well; the remedy is to plan again.

All implementations must compute the same fingerprint for the same database state. `java/fixtures/fingerprint` holds a script and its expected desired fingerprint for PostgreSQL (`schema.sql`, `expected.txt`) and for SQLite (`sqlite-schema.sql`, `sqlite-expected.txt`); every test suite of a dialect must check its own. A definition must therefore not depend on the session it is read in (A.5).

**Approval codes.** The core, not the dialect, gives every executable `DESTRUCTIVE` change an `approvalCode`, so that a policy can approve one change of one object (3.3), not a kind of change or everything that happens to an object. Both halves of a recreate have the same code. No change of a target has one if any change of that target is manual. The code is the first 32 characters of the lowercase hex SHA-256 of these fields, each encoded as above:

1. the dialect id;
2. the action the policy looks up (3.3): `create`, `alter`, `drop` or `recreate`;
3. the kind, parent and name of the change's target;
4. for each *affected object*, in `ObjectId` order: its kind, parent and name, then its canonical definition in the actual and in the desired snapshot. An absent definition is written as the single character `-`, without a length.

The affected objects are:

- the target;
- for `drop` and `recreate` of a table, partition, foreign table, view or materialized view: every object in either snapshot whose parent it is, also under its former name when a rename is active;
- the objects that a compound change covers (6.1) and whose definitions differ;
- only if none of these differ, the objects that the target depends on in either snapshot, directly or transitively, and whose definitions differ. They are the reason why an unchanged object is recreated.

Partitions are not among them: each one that a run drops is a target with a code of its own, and the drop of its parent is not approved without it (3.3). Comments, labels, owners and privileges count only as the target, so the code of a table does not tell which of them go with it. Objects have the ids and definitions they have after active renames.

A code therefore changes with the old definition, the new definition and the action, but not with the statements, the namespace or unrelated changes. It says nothing about rows, and an exact repetition of a change has the same code again. All implementations must compute the same code for the same change.

### 5.8 Dependencies and ordering

1. Dialects must populate `dependsOn` from catalog dependency information, for example view-on-table, view-on-routine, trigger-on-routine, foreign-key-on-referenced-key, and index-on-routine for expression indexes. Where the catalog names the column that is used, the edge should lead to the `COLUMN` as well as to its table. Self-dependencies (a recursive routine, a self-referencing foreign key) must be recorded but must be ignored by ordering and cycle detection. Two tables with mutually referencing foreign keys do not form a cycle: the foreign keys depend on the tables, never the reverse.
2. When an object is recreated, every object that depends on it, directly or transitively, must also be recreated if the engine would otherwise drop it or reject the drop. The core obtains these changes by calling `Dialect.render` with a synthetic `DRIFTED` difference whose expected definition is the desired one; the synthetic difference drives rendering only and must not be added to `plan.differences` unless the object is itself `MISSING` or `DRIFTED`. Such changes carry the reason `dependency of <id>`. Their `CREATE` or `ALTER` change carries the object's desired definition as `expected`, so verification (step 9) can check them.
   - *Row holders.* A `TABLE`, `PARTITION`, `FOREIGN_TABLE` or `COLUMN` is never recreated in place of an alteration of its own. Any other dependent of a recreated object that already has a change in place is recreated instead, when the dialect renders a recreate for it.
   - *Alterations.* An engine may refuse an alteration in place while a dependent refers to its target, for example a column type change under a view. For every dependent for which `Dialect.mustRebuildAround` (6.1) is true, the core must plan a recreate around the alteration in the same way, and fail with `PlanningError` when that dependent is not part of the desired state.
   - *Kept objects.* A `DROP` for which `Dialect.keepsObject` (6.1) is true only takes its object out of service: its dependents are not recreated. Such pairs run back to back, their `DROP`s after all others and their `CREATE`s before all others.
   - *Annotations.* `COMMENT`, `SECURITY_LABEL`, `OWNERSHIP` and `PRIVILEGES` objects vanish with a recreated object or column, but have no `DROP` of their own. The core must re-issue each one in full after the `CREATE`, by rendering a synthetic `MISSING` difference: with its desired definition and the reason `dependency of <id>`, or, when the script does not mention it, with its actual definition and the reason `preserved on recreated <id>`. This replaces any other change planned for that annotation. An annotation approved for pruning or retired is not restored. One that the script does not mention is rendered against the desired snapshot with that annotation added, and the dialect may render no change for it: a column that the recreated object no longer has takes its annotations with it. When a rename moves the object, its annotations move along, those on its columns included, also where the columns are not objects of their own.
3. If an object slated for drop or recreation has dependents that are not themselves in the desired or actual snapshot — objects in other namespaces, or `UNEXPECTED` objects inside the target namespace — the dialect must detect them from catalog dependency data and the core must fail with `PlanningError` naming each such dependent, before anything is applied. Discovering the conflict as a mid-apply error would violate P4.
   A standalone `DROP` does not fail for a table, column or other row holder that stays and is altered so that it no longer uses the target: the drop then waits for the alteration (rule 5).
4. When a `MISSING` parent is created by a change, differences on the children its create already covers must not produce separate changes. The dialect decides what its creates cover by implementing `Dialect.coveredChildren` (6.1). For each `MISSING` difference the core is about to render, it must call `coveredChildren` with that difference and the desired snapshot, drop every difference whose `ObjectId` is returned (and any change rendered for it), and still order and verify the covered objects as part of the parent's create: after apply, each covered object must be present in the actual snapshot with its desired definition (5.1 step 9). A dialect must not return an `ObjectId` that its `render` output for the parent does not create. The PostgreSQL profile folds columns and serial-owned sequences into the table's create, and renders constraints and indexes as separate changes (A.5, A.6). A compound change covers further objects through `Dialect.coveredByCompoundChange` (6.1): their separate changes are dropped, those in the desired snapshot are verified against their definitions, and the others must be absent.
5. Execution order is: all `DROP` changes in reverse dependency order of the *actual* snapshot, then all `CREATE` and `ALTER` changes in dependency order of the *desired* snapshot. A recreate contributes its `DROP` change to the first phase and its `CREATE` change to the second (4.4). Ties are broken by `ObjectKind` order, then by `ObjectId` as in 5.2, then transactional before non-transactional changes, then by action (`ALTER` before `CREATE`), then by the order in which the dialect rendered them. Two refinements apply to standalone `DROP`s:
   - *Late drops.* An object that a surviving object uses until its own alteration has run (an enum type a column stops using, for example) is dropped after all `CREATE` and `ALTER` changes, together with the dropped objects only it needs. A `DROP` that frees a name for a `CREATE` cannot wait and stays in the first phase.
   - *Contained uses.* What a dropped table contains uses other objects until the table is gone, so the table is dropped before them, unless that would form a cycle. A contained object that ties two dropped tables together, such as a foreign key, gets a `DROP` of its own, before both.

   For example, recreating view `v` and its dependent view `w` executes `DROP w`, `DROP v`, `CREATE v`, `CREATE w`.
6. Dependency cycles must be reported as `PlanningError`.
7. **Name collisions.** For every `CREATE` change, the core must compare `Dialect.nameScopes` of its target with the scopes of every object in the actual snapshot that has a different `ObjectId` and no `DROP` change in the plan. A shared key means the create would fail on an existing name, typically held by an `UNEXPECTED` object. The core must then fail with `PlanningError` naming both objects, before anything is applied, rather than plan the create as `ADDITIVE` and fail mid-apply (P4).

### 5.9 Proving a plan

The verification of 5.1 finds a bad plan on the target itself: the run rolls back, but its locks were taken there, and rows are never compared. `prove` finds it before. It is opt-in, for a build pipeline or before a risky deployment.

**The run.**

1. Before anything else, a hook id in `hooksInSeed` that is not registered fails with `ConfigurationError`, and a foreign plan as in 5.7.
2. On the target, under the namespace lock: read the actual snapshot and check that the plan is one that `apply` would accept now. The plan must always be computed again (5.7), also when this reconciler issued it. Evaluate the policy; a plan that it refuses fails as in 3.3. Check the hooks (below). Render the actual snapshot as `dump` does.
3. In the scratch database: create the namespace, empty and with the *same name*, so that the very same statements run (`createProofNamespace`, 6.1). The target session then ends, so its lock is not held while the plan runs.
4. Load the dump. The copy's snapshot must equal the actual one; otherwise the proof fails and names what differs.
5. Run the seed, if there is one, with `${namespace}` bound as in 3.2 and under the dialect's script check. It must leave the schema unchanged and at least one row in some table.
6. Apply the plan as `apply` would, with the same policy and settings, including what runs after the commit, but without hooks and without a listener.
7. Plan again on the copy. A change that the policy maps to `APPLY` fails the proof; one that it only reports may remain.
8. Compare the rows (below).
9. Remove the copy, on every exit path. A copy that cannot be removed fails the proof if nothing else did.

`prove` must not change the target. It must use one scratch connection from step 3 to 9, so that a database that lives in its connection works.

**Rows.** The rows of every `TABLE` are compared before and after the plan, under their names after active renames. Rows have no identity, so a table is a collection in which equal rows count separately:

- a different number of rows is `LOST` or `ADDED` on the table;
- for a table that has rows on both sides, a column that is gone is `LOST`, with the number of its values that were not `NULL`; a column whose values are not the same collection is `CHANGED`;
- the remaining columns together must form the same rows, otherwise the table is `CHANGED`: its values moved to other rows.

Added columns are not compared. Two values are the same when a type change that loses nothing leads from one to the other, for example `numeric(6,2)` to `numeric(12,5)`; the dialect decides (`readRows`, 6.1).

A loss is *planned* when an applied `DESTRUCTIVE` change explains it: the drop of the table or of one of its partitions, or a change of this column's own definition. A rebuild of the table explains only the columns whose definitions it changes. `ADDED` is never planned. A planned loss is *approved by name* when the policy approves that change by its approval code or by an object rule (3.3). Approval as a whole or per category does not count, because it says nothing about this object. Every loss that is not approved by name fails the proof. All are listed in the report, approved ones too.

**Hooks.** Hooks may call other systems, so a proof never runs them. That must not go unnoticed:

- The proof fails with `ProofError`, before anything is created, when a `PRE_APPLY` or `POST_APPLY` hook is registered and the plan applies a `DESTRUCTIVE` change, or creates a constraint or an index on a table that exists before the run. Such changes may rely on what a hook does to the rows. The message names the hooks and the objects.
- `hooksInSeed` names hooks whose effect the seeded rows already show; they no longer count.
- A proof that passes with hooks registered must log a warning, and the report lists every one of them.

**Errors.** A failure of steps 4 to 8 is a `ProofError`. It carries the report when the plan ran to its end. Messages give objects, counts and approval codes, never values; an engine's own error message is quoted as it is.

**Limits.** A proof finds only what its seeded rows contain. It says nothing about the duration or the locks of the plan on a large database, and nothing about what hooks do.

## 6. Service Provider Interface

### 6.1 `Dialect`

A dialect is the database-product-specific provider implementation. Operations that access the database receive a dedicated session. "Optional" in the table means the core must use the specified fallback when the dialect does not provide the operation; the mechanism — default methods, optional interfaces, composition or another idiom — is binding-specific.

| Operation | Input | Output | Requirement |
|---|---|---|---|
| `id` | none | `string` | Stable identifier, for example `postgresql`. Required. |
| `supports` | database product metadata | `boolean` | Whether the dialect supports the connected product and version. Required. |
| `coreMajorVersion` | none | `integer` | Major version of the core API the dialect was built against (10.3). Optional; default `1`. |
| `capabilities` | none | `DialectCapabilities` | Required. |
| `acquireLock` | session, `namespace`, `timeout` | completion or failure | Acquires the namespace lock. Required. |
| `releaseLock` | session, `namespace` | completion or failure | Releases the namespace lock. Required. |
| `bindSessionNamespace` | session, `namespace` | completion or failure | Binds unqualified names on this session to the namespace for the rest of the run (for example `SET LOCAL search_path`). Called before executing the desired script and before applying changes. Optional no-op for dialects that fully qualify every rendered statement. The binding must not outlive the run: transactional dialects should use a transaction-scoped setting; others must restore the previous value on every exit path. |
| `bindDeferredNamespace`, `unbindDeferredNamespace` | session, `namespace` / session | completion or failure | Bind unqualified names for the non-transactional phase (5.1 step 10), where a transaction-scoped setting has no effect, and restore the session's own setting afterwards. The core calls the second on every exit path of that phase. Optional, but only together; without them rendered non-transactional statements must not rely on unqualified names. |
| `statementTimeout` | session, `timeout` | completion or failure | Bounds how long any single statement may run during this run. Called after the namespace lock is acquired, so it never bounds the lock wait itself, and again in every later transaction before the final commit. Optional no-op for dialects that cannot express the bound. |
| `bindDeferredStatementTimeout`, `unbindDeferredStatementTimeout` | session, `timeout` / session | completion or failure | Apply the same bound to what runs after the final commit (5.1 step 10), where a transaction-scoped setting has no effect, and restore the session's own setting afterwards. The core calls the second outside a transaction, on every exit path. Optional, but only together; without them that step is unbounded. |
| `checkAccess` | session, `namespace or absent`, `createNamespace: boolean` | completion or failure | Verifies that this session's user holds the privileges a reconcile run needs. Called once per run, before the lock, on the target connection — with `createNamespace` telling it whether that connection must also create the scratch namespace — and again on the scratch connection when a separate `scratchDataSource` is configured, then with an absent namespace and `createNamespace = true`. A missing namespace or insufficient privilege fails the run. Optional no-op for dialects that cannot express the check. |
| `createScratchNamespace` | session, `targetNamespace` | scratch namespace `string` | Creates a unique scratch namespace. Required. |
| `dropScratchNamespace` | session, `scratchNamespace` | completion or failure | Removes the scratch namespace. Required. |
| `createProofNamespace` | scratch session, `namespace`, target session | completion or failure | Creates `namespace`, empty, in the scratch database for a proof (5.9), in the current transaction. Must fail with `ConfigurationError`, having changed nothing, when both sessions are connected to the same database, and when the namespace exists or holds anything. The message says how many objects it holds and names the first three; it suggests a command that drops something only for an empty namespace. Of two proofs at the same time, only one may succeed. Copies what the namespace itself has on the target and a script cannot declare. Optional, together with the next two and `dumpStatements`; without them `prove` fails with `ConfigurationError`. |
| `dropProofNamespace` | scratch session, `namespace` | completion or failure | Removes what `createProofNamespace` created, with everything in it. Optional, see above. |
| `readRows` | scratch session, `namespace`, `table: ObjectId` | list of rows | Every row of a table: its stored columns by name, without generated ones, and their values as text or absent for `NULL`. Two values must have the same text exactly when a type change that loses nothing leads from one to the other. Must fail rather than return only some of the rows. Optional, see above. |
| `executeScript` | session, `script`, `scratchNamespace` | completion or failure | Executes a complete script in the scratch namespace; the dialect decides whether to batch or split it. `scratchNamespace` is the name `createScratchNamespace` returned — qualified object references in the script must resolve to it (3.2). In a proof it is the name of the copy, whose dump and seed are run the same way; the dialect must then accept statements that change rows. Required. |
| `readSnapshot` | session, `namespace` | `SchemaSnapshot` | Reads every object in the namespace, normalised per 5.3. Required. |
| `render` | `difference`, `snapshot`, `targetNamespace`, `options: RenderOptions` | `list of PlannedChange` | Renders the statements and safety class for one difference, bound to the target namespace. For `UNEXPECTED` differences (prune), the snapshot argument is the actual snapshot. Required; options may be ignored only when the dialect declares no behaviour controlled by them. The list may be empty only for an `UNEXPECTED` difference with nothing to remove, or for a `MISSING` or `DRIFTED` one that active renames settle (5.5). |
| `renderWithActual` | `difference`, `desired`, `actual`, `targetNamespace`, `options: RenderOptions` | `list of PlannedChange` | Richer optional form of `render` for dialects whose DDL needs both snapshots (for example a table rebuild copying columns common to actual and desired). The core prefers it when present. |
| `coveredByCompoundChange` | `change`, `desired`, `actual` | `set of ObjectId` | Objects whose desired definitions are recreated as an atomic side effect of a compound change, such as dependents inside one table rebuild, and objects outside the desired state that it removes. Optional; default empty. The core suppresses their separate changes and verifies them through the compound change (5.8.4). `actual` carries the names that active rename hints leave behind. |
| `validateApplied` | session, `applied`, `targetNamespace` | completion or failure | Validates the run once, after its last transactional change and before `POST_APPLY` hooks, for rules that several changes satisfy only together, such as SQLite `foreign_key_check`. Optional. Throwing fails the run as `ApplyError`. |
| `validateChange` | session, `change`, `targetNamespace` | completion or failure | Validates one change after its statements and before commit. Optional; used for validation that produces a result. Throwing fails the change as `ApplyError`. |
| `commitsFirst` | `change`, `applying` | boolean | Whether this change must commit before the other changes of the run can use its result (5.1 step 8), for example an enum label on PostgreSQL. `applying` holds the transactional changes this run applies. Only a dialect whose namespace lock survives a commit may return true. Optional; the fallback is false. |
| `ddlLockTimeout` | session, `timeout` | completion or failure | Bounds how long a statement of the current transaction may wait for a lock (5.1). Called before the first change and again in every later transaction of the run. Optional together with `isLockTimeout`; whether a dialect supports them must be detectable, and one that does not cannot be used with `ddlLockTimeout`. |
| `isLockTimeout` | driver error | `boolean` | Whether the error means that `ddlLockTimeout` expired. Optional, see above. |
| `keepsObject` | `change` | `boolean` | Whether this `DROP` only takes its object out of service, so that the paired `CREATE` puts the same object back with its data (5.8.2), for example detaching a PostgreSQL partition. Optional; the fallback is false. |
| `mustRebuildAround` | `change`, `dependent: ObjectId` | `boolean` | Whether the engine refuses this alteration in place while the existing dependent refers to its target (5.8.2). Optional; the fallback is false. |
| `approvalTarget` | `change` | `ObjectId` | The object whose approval governs a `DESTRUCTIVE` change (3.3) when the change affects more than its target, for example the table a SQLite column change rebuilds. Optional; the fallback is the change's target. |
| `renderRename` | `from`, `to`, `actual`, `desired`, `targetNamespace` | `list of PlannedChange` | Renders an explicit rename as a `REBUILD` `ALTER` change. Optional; the fallback fails with `PlanningError` stating that the dialect does not support rename hints. |
| `dumpStatements` | `object: SchemaObject` | `list of string` | Create-fragment statements for one snapshot object, written with the `${namespace}` token (3.2) so the emitted script is namespace-neutral — the building block of `dump` (3.1). An object that cannot be represented as a create fragment returns an empty list; the core emits it as a comment line instead of dropping it silently (P4). Optional; default empty. |
| `quoteIdentifier` | `identifier: string` | quoted `string` | Quotes an identifier for safe inclusion in SQL. Fails as an invalid argument if the identifier is not legal in the engine (for example empty, longer than the engine's limit, or containing characters the engine cannot represent); the core relies on this to validate the configured namespace (8.3). Required. |
| `coveredChildren` | `created: Difference`, `desired: SchemaSnapshot` | `set of ObjectId` | The objects, other than the difference's own object, that this dialect's render output for a `MISSING` difference creates as a side effect (for example the columns of a new table). The core suppresses their own differences and changes (5.8.4). Optional; default empty. A dialect must not return an `ObjectId` that its render output does not create. |
| `nameScopes` | `id: ObjectId` | `set of string` | The scopes in which the engine requires this object's name to be unique, as opaque keys (for example `relation:plans_pk`). Two objects with different `ObjectId`s that share a key cannot coexist in one namespace (5.8.7). Optional; default empty, meaning the name is unique only within its `ObjectId`. |

The dialect also defines three reserved `SchemaObject.attributes` marker keys: `EXTERNAL_DEPENDENT_ATTRIBUTE` (`externalDependent`, 5.8.3), `CONTENT_COMPARED_ATTRIBUTE` (`contentCompared`, 5.4) and `IMPLICIT_ATTRIBUTE` (`implicit`, 5.5). They are marker metadata only and never participate in equality (4.2).

```text
structure DialectCapabilities {
    transactionalDdl: boolean
    sessionDefaultNamespace: boolean
    supportedKinds: set of ObjectKind
    lexicalNamespaceAnchoring: boolean                  // default false
}

structure RenderOptions {
    concurrentIndexes: boolean                         // default false
    renamedParents: ordered map of string to string    // default empty; old parent name to new, set on UNEXPECTED renders only
    stagedConstraints: boolean                         // default false; set only for constraints on tables that exist before the run
    approvedDrops: set of ObjectId                     // default empty; unexpected objects approved for prune/retire drops
    renames: list of RenameHint                        // default empty; the active rename hints, which run before every other change
}
```

`RenderOptions.renamedParents` rewrites parent names under an active rename hint. A pruned child of a renamed parent (a `COLUMN`, `TRIGGER` and the like) must drop through the new parent name: the old one no longer exists once the rename ran. `RenderOptions.approvedDrops` lets a compound render distinguish those intentional drops from unexpected dependents that must block planning under 5.8.3. The actual snapshot still carries the old names. A render that copies rows or inspects a renamed object must therefore apply `RenderOptions.renames` to it first; otherwise it would take a renamed column for a new one and lose its data.

The core owns diffing, dependency expansion, ordering, policy, verification and transaction control. A dialect owns only vendor-specific SQL. `render` returns changes with `order` set to zero or otherwise unassigned; the core assigns the final order. If `capabilities.sessionDefaultNamespace` is false, rendered statements must qualify every reference so they execute correctly without `bindSessionNamespace`.

### 6.2 Locking

`acquireLock` must give mutual exclusion between all processes reconciling the same target namespace in the same database, and must honour the timeout. Locks must be released on every exit path, and must not leak onto a pooled session. Suitable mechanisms are advisory locks (PostgreSQL), `GET_LOCK` (MySQL) and `DBMS_LOCK` (Oracle). A dialect should translate the engine's lock-timeout error (for example SQLSTATE `55P03` on PostgreSQL) into `LockTimeoutError`; the core wraps any other database/driver failure.

### 6.3 Scratch namespaces

1. A scratch namespace name must be unique per run and must not collide with an existing namespace. The RECOMMENDED form is `<target>__rcl_<12 hex chars>`, truncated to the engine's identifier limit.
2. If `scratchDataSource` is configured, the scratch namespace must be created there instead of in the target database. `createScratchNamespace`, `executeScript` for the desired script, the scratch `readSnapshot` and `dropScratchNamespace` then run on sessions from `scratchDataSource`; the actual snapshot and all applied changes run on the target data-source session. A scratch database need not contain other namespaces: a desired script that references objects outside its own namespace (cross-schema foreign keys, external routines) will fail to load there with `DesiredStateError`; dialect profiles must document this limitation. This option is required for engines where creating a namespace needs privileges the application should not hold (for example `CREATE USER` in Oracle). Canonical definitions are rendered by the engine and can differ between versions. So on first use the core must check that the scratch database reports the same product name and the same major version as the target, and that the dialect's `supports` accepts it. Otherwise it must fail with `ConfigurationError`.
3. The scratch namespace must be removed on every exit path. In transactional dialects, rolling back to a savepoint that precedes its creation satisfies this. On non-transactional dialects the dialect must drop it with cascade semantics, because the script may have created interdependent objects.
4. Loading the desired state must not modify the target namespace.

### 6.4 Non-transactional DDL

If `transactionalDdl` is false (for example MySQL and Oracle, where DDL commits implicitly):

1. Each `PlannedChange` must be idempotent with respect to its own target, so that re-running after a partial failure converges.
2. On failure, `ApplyError` must report the changes already applied and the change that failed.
3. Verification (step 9) still applies to the changes that completed.

**Staged constraints.** Adding a constraint to a filled table checks every row under a lock that blocks writes. With `stagedConstraints`, a dialect that can separate the two renders such a constraint as a transactional `CREATE` that skips the check, whose `expected` is the unvalidated definition, and a non-transactional `ALTER` that validates it under a weaker lock (step 10 of 5.1). The core must set the option only when the constraint's table exists in the actual snapshot, under its own name or the name it is renamed from. New rows are checked from the commit on. If existing rows violate the constraint, the validation fails, the constraint stays unvalidated, and the next run finds it `DRIFTED` and only validates it. A dialect without such a form ignores the option.

## 7. Errors

The language-neutral domain error hierarchy is:

```text
ReconcileError (abstract)
├── ConfigurationError       invalid builder input, no or ambiguous dialect, illegal namespace
├── LockTimeoutError         lock not acquired within lockTimeout
├── DesiredStateError        script could not be read, substituted or executed in scratch
├── PlanningError            dependency cycle, external or unexpected dependent, name collision, or unrenderable difference
├── UnsafePlanError (abstract)  a plan must not execute
│   ├── PolicyViolationError    plan contains changes or unsupported differences mapped to FAIL; carries the plan
│   └── StalePlanError          target or desired state changed between plan and apply, or the plan is not the one this reconciler computes
├── ApplyError               a statement, listener, hook or hook store failed; carries applied changes and the failed one when known
├── VerificationError        applied objects did not converge; carries remaining differences
└── ProofError               a plan was not proven on a copy (5.9); carries the proof report if the plan ran to its end
```

`UnsafePlanError` is an abstract classification, not a replacement for either terminal error: a binding may expose it as a common interface, base type, error-code grouping or pattern-matching category. A conforming binding must make it possible to distinguish the two terminal meanings (`policy-violation` and `stale-plan`).

The canonical terminal error codes are the stable lowercase names `configuration`, `lock-timeout`, `desired-state`, `planning`, `policy-violation`, `stale-plan`, `apply`, `verification` and `proof`. `unsafe-plan` is the canonical category code for `UnsafePlanError`. A binding may expose a code through type identity rather than a separate field. Stable reason tokens used across the contract include `dependency-cycle`, `external-dependent`, `unexpected-dependent`, `name-collision`, `unrenderable-difference`, `manual-change`, `unsupported-construct`, `statement-failed`, `listener-failed`, `hook-failed` and `hook-checksum-changed`.

Two additional abstract categories complete the taxonomy:

- **`UnsupportedConstructError`** is not normally a terminal error type. Unsupported constructs are first-class `UNSUPPORTED` differences (5.4). When policy resolves such a difference to `FAIL`, the terminal failure is `PolicyViolationError` with reason `unsupported-construct`; when the dialect/model contract itself is broken, the terminal failure is `PlanningError`. A binding may expose `UnsupportedConstructError` as a reason/category marker, but introducing a separate terminal type must not bypass the difference/report semantics.
- **`DialectError`** denotes a database or driver failure. It is causal information, not an unwrapped public failure: the core must wrap it in the phase-appropriate terminal error (`ConfigurationError`, `DesiredStateError`, `PlanningError`, `ApplyError`, `VerificationError` or `LockTimeoutError`) while preserving the engine's diagnostic message, position, SQLSTATE or vendor code when available. A binding may expose `DialectError` as the wrapped cause's classification.

Every message raised during a run must name the target namespace and, where applicable, the object id; a component that does not know the namespace (a dialect, the dialect resolver) may omit it, and the core then prefixes it. The message of a `PolicyViolationError` raised by the fail check (3.3) must name what was refused, after `mapped to FAIL: `, joined by `, `: each change as `<action> <object id>`, with `RECREATE` for both halves of a recreate together, followed by ` (approval code <code>)`, or by ` (manual: <reason>)` for a manual change; then each unsupported object as `unsupported <object id>`. It names at most ten, then ` and <n> more`, and never quotes statements. Messages from the builder and the `DesiredState` factories, which run before any namespace is in play, name the offending property or resource. `DesiredStateError` must include the engine's error message and position when the driver provides them. `ReconcileError` itself carries `timings` — the `RunTimings` snapshot taken when the run failed, with the phases that completed and the partial duration of the phase that failed (zero where nothing ran yet, and the unmeasured `RunTimings` value for errors raised outside a run).

## 8. Security

1. Object names read from the catalog must be quoted with `Dialect.quoteIdentifier` whenever they are placed into SQL.
2. The library must not build SQL from data supplied at run time other than the configured namespace and the trusted desired script.
3. The configured namespace must be validated as a legal identifier for the dialect before use: the core passes it to `Dialect.quoteIdentifier` and reports an invalid-argument failure from it as `ConfigurationError`. Because a dialect is selected on first use (3.4), this validation happens then, before any SQL is sent.
4. Documentation should recommend running reconciliation with a role limited to the target namespace. The run verifies that role's privileges before locking (`Dialect.checkAccess`), so a misconfigured role fails fast rather than mid-apply. When no `scratchDataSource` is configured, that role additionally needs namespace-creation privilege on the target database (for example `CREATE ON DATABASE` in PostgreSQL); `scratchDataSource` exists for environments that cannot grant it.
5. **Frozen best-effort lexical guard.** The script checks of 3.2, A.4 (the PostgreSQL lexical script check) and D.5 (the SQLite lexical script check) are **frozen as a best-effort lexical guard**, not a security sandbox or full SQL parser. They scan top-level statements (plus PostgreSQL `DO` bodies for common leaks) to catch accidental mistakes; function/procedure bodies and dynamic SQL (`EXECUTE`, `format()`) are opaque and run with the connection's privileges. For untrusted or complex scripts, treat desired scripts as trusted build artifacts and pair `scratchDataSource` with a least-privilege role (rule 4) rather than relying on lexical checks.

## 9. Conformance

### 9.1 The conformance suite

Every language binding of this project must provide a conformance suite executable with that language's standard test runner. The suite implements the scenario identifiers and expected behaviour of section 9.2 and supplies hooks through which a dialect implementation provides a disposable database, namespace lifecycle, dialect instance and optional capabilities. A dialect passes when the suite runs against its disposable database with no failures. Dialects may skip tests only for object kinds absent from `supportedKinds` or for capabilities they do not declare; skips must be reported.

### 9.2 Required scenarios

| ID | Scenario | Expected |
|---|---|---|
| C-01 | Empty target, valid script including `NOT NULL` columns without defaults | `RECONCILED` under the default policy; then a second run is `UP_TO_DATE` |
| C-02 | Target already matches | `UP_TO_DATE`; no statements executed against the target namespace |
| C-03 | Index dropped | `MISSING` index, `ADDITIVE`, restored |
| C-04 | Index with same name, different definition | `DRIFTED`, `REBUILD`, recreated to canonical form |
| C-05 | Partial or expression index drifted (where supported) | as C-04 |
| C-06 | Unique constraint dropped | restored — `ADDITIVE` where in-place constraint DDL exists, otherwise a `DESTRUCTIVE` atomic table rebuild under `destructive=APPLY` |
| C-07 | Constraint with same name, different columns | `REBUILD`, recreated |
| C-08 | Foreign key dropped | restored — `ADDITIVE` where in-place constraint DDL exists, otherwise a `DESTRUCTIVE` atomic table rebuild under `destructive=APPLY` |
| C-09 | View recreated with fewer columns | `REBUILD`; dependent views also recreated |
| C-10 | Routine body changed | `REBUILD`; dependent triggers and indexes handled per 5.8 |
| C-11 | Trigger dropped | `ADDITIVE`, restored |
| C-12 | Table with foreign column shape under expected name | `DESTRUCTIVE`; default policy fails with `PolicyViolationError`; table and rows untouched |
| C-13 | Extra table in target | `UNEXPECTED` reported; table untouched |
| C-14 | Script creates an unsupported object kind | `UNSUPPORTED`; default policy fails |
| C-15 | Script has a syntax error | `DesiredStateError`; target untouched; no scratch namespace left behind |
| C-16 | Two concurrent `reconcile()` calls | serialised; both succeed; one is `UP_TO_DATE` |
| C-17 | `apply(plan)` after the target changed | `StalePlanError` |
| C-18 | `reportOnly()` policy with drift | `REPORTED_ONLY`; nothing executed |
| C-19 | Same input twice | identical plans (5.2) |
| C-20 | Lock not available within timeout | `LockTimeoutError` |
| C-21 | Pooled connection after any run | no lock and no session state left behind |
| C-22 | `plan()` with drift | target unchanged; no scratch namespace or session state left behind |
| C-23 | Self-referencing foreign key; mutually referencing foreign keys | reconciles; no `PlanningError` |
| C-24 | `apply(plan)` built for a different namespace or dialect | invalid-argument failure; nothing executed |
| C-25 | An object outside the namespace, or an `UNEXPECTED` view inside it, depends on an object to be recreated | `PlanningError` naming the dependent; nothing executed; the unexpected view still exists |
| C-26 | `scratchDataSource` configured | scratch activity confined to that database; target sees only applied changes |
| C-27 | Policy `additive = APPLY`, `rebuild = REPORT`; a drifted view `v` and a missing view `w` that depends on `v` | both reported, `w` demoted with `v` named as the blocking object; nothing executed against either |
| C-28 | Script qualifies an object with the literal target namespace name | `DesiredStateError` with the position; target untouched |
| C-29 | Policy `unsupported = REPORT`; script creates an unsupported object and a supported object that depends on it | `UNSUPPORTED` difference in `report.unsupported`; the dependent change demoted to `REPORT`; independent changes applied |
| C-30 | Drifted view `v` with dependent view `w` | plan order is `DROP w`, `DROP v`, `CREATE v`, `CREATE w`; both verified |
| C-31 | Missing index `i` on table `a`, while the target holds an unexpected index `i` on table `b` (where the dialect declares relation-scoped names) | `PlanningError` naming both; nothing executed |
| C-32 | Missing table with a serial-style or identity column | `RECONCILED`; no dependency cycle; the second run is `UP_TO_DATE` |
| C-33 | Drifted column on a table holding a `NULL` row: default change and `DROP NOT NULL`, then `SET NOT NULL` | where in-place DDL exists, default and `DROP NOT NULL` apply as `REBUILD` `ALTER COLUMN` changes; where the default change requires a generalized table rebuild it is `DESTRUCTIVE` and requires `destructive=APPLY`; `SET NOT NULL` renders `DESTRUCTIVE` and fails with `PolicyViolationError` under the default policy |
| C-34 | Drifted column: unsafe type change | manual `DESTRUCTIVE` change; default policy fails with `PolicyViolationError`; data untouched |
| C-35 | `unsupportedCategories` reports one category while `unsupported` stays `FAIL` | the tolerated `UNSUPPORTED` difference lands in `report.unsupported`; a `FAIL`-category one still fails the plan |
| C-36 | `ReconcileReport.timings` | every `RunTimings` phase is non-negative; `elapsed` covers their sum |
| C-37 | Materialized view missing | `MISSING` `MATERIALIZED_VIEW`, `ADDITIVE`, created with data; then `UP_TO_DATE` |
| C-38 | Materialized view drifted (viewdef changed) | `DESTRUCTIVE` `DROP`+`CREATE`+`REFRESH` under a `destructive=APPLY` policy; recreated to canonical form with data |
| C-39 | Enum type missing; label added | `MISSING` `TYPE`, `ADDITIVE`; then appending one label renders an `ADDITIVE` `ALTER TYPE ... ADD VALUE` |
| C-40 | Enum with a removed or reordered label | manual `DESTRUCTIVE`; default policy fails with `PolicyViolationError`; type untouched |
| C-41 | Domain missing | `MISSING` `DOMAIN`, `ADDITIVE`, created; then `UP_TO_DATE` |
| C-42 | Domain drift limited to safe alterations (default, drop not-null, drop check) | `REBUILD` in-place `ALTER DOMAIN`; converges |
| C-43 | Domain base-type change | manual `DESTRUCTIVE`; default policy fails with `PolicyViolationError` |
| C-44 | Policy missing; policy drifted | `MISSING` `POLICY`, `ADDITIVE` created; a changed `USING` renders `REBUILD` `DROP`+`CREATE` |
| C-45 | Extension missing | `MISSING` `EXTENSION`, `ADDITIVE`, created in the target namespace; removed by the scratch rollback |
| C-46 | Comment missing; comment drifted | `COMMENT` `ALTER` changes (`REBUILD`) converge to the desired text |
| C-47 | Comment absent from desired, present in target | `UNEXPECTED` `COMMENT`, never dropped |
| C-48 | Desired script with interlocked new kinds (domain-typed column, materialized-view index, policy and comments on the table) | reconciles in dependency order; second run `UP_TO_DATE` |
| C-49 | Exclusion constraint missing; exclusion drifted | `MISSING` `EXCLUSION` is `ADDITIVE`; the backing index is not a separate `INDEX` change; `DRIFTED` is `DROP`+`CREATE` `REBUILD` |
| C-50 | Statistics missing; statistics drifted | `MISSING` `STATISTICS` is `ADDITIVE`; `DRIFTED` is `DROP`+`CREATE` `REBUILD` |
| C-51 | Rule missing; rule drifted | `MISSING` `RULE` is `ADDITIVE`; `DRIFTED` is `DROP`+`CREATE` `REBUILD` |
| C-52 | Collation missing; collation drifted | `MISSING` `COLLATION` is `ADDITIVE`; `DRIFTED` is `DROP`+`CREATE` `REBUILD` |
| C-53 | Conversion missing; conversion drifted | `MISSING` `CONVERSION` is `ADDITIVE`; `DRIFTED` is `DROP`+`CREATE` `REBUILD` |
| C-54 | Partitioned parent and children create; partition bound drifted | `MISSING` `TABLE`/`PARTITION` are `ADDITIVE`; `DRIFTED` partition is a `DROP`+`CREATE` pair, `DESTRUCTIVE`, that detaches and reattaches the partition with its rows |
| C-55 | Foreign table create; foreign table options drifted | `MISSING` `FOREIGN_TABLE` is `ADDITIVE`; `DRIFTED` is `DROP`+`CREATE` `REBUILD` |
| C-56 | Publication binding added; binding row filter drifted | `MISSING` `PUBLICATION` binding is `ADDITIVE`; `DRIFTED` is drop+add `REBUILD` |
| C-57 | Ownership assigned to a cluster role; desired role changed | `MISSING`/`DRIFTED` `OWNERSHIP` is an in-place `ALTER ... OWNER TO` `REBUILD` |
| C-58 | Privilege granted on a table; held grants differ from desired | `MISSING`/`DRIFTED` `PRIVILEGES` is an in-place `GRANT`/`REVOKE` `REBUILD`; a grant-option-only difference revokes the option, not the privilege |
| C-59 | Cast missing; cast context drifted | `MISSING` `CAST` is `ADDITIVE`; `DRIFTED` is `DROP`+`CREATE` `REBUILD`. `TRANSFORM` has no scenario of its own; the copied schema of C-71 contains one |
| C-60 | Composite type missing; attribute drifted | `MISSING` `TYPE` is `ADDITIVE` `CREATE TYPE ... AS (<attrs>)`; `DRIFTED` attributes are `DROP TYPE`+`CREATE` `REBUILD` — a composite still referenced by a column blocks the drop like every other recreate |
| C-61 | Range type missing; `pg_range` option drifted | `MISSING` `TYPE` is `ADDITIVE` `CREATE TYPE ... AS RANGE (…)`; the generated family (multirange, constructors, the range→multirange cast) is folded, never an object; `DRIFTED` options are `DROP TYPE`+`CREATE` `REBUILD` |
| C-62 | Aggregate missing; option drifted | `MISSING` `AGGREGATE` is `ADDITIVE` `CREATE AGGREGATE`; `DRIFTED` options are `DROP AGGREGATE`+`CREATE` `REBUILD` (no `CREATE OR REPLACE` for aggregates) |
| C-63 | Column privilege granted; held column grants differ | `MISSING`/`DRIFTED` column `PRIVILEGES` (`<col>` parented on the relation) is an in-place `GRANT <priv> (<col>)`/`REVOKE` `REBUILD` |
| C-64 | Default privilege granted in schema; held default grants differ | `MISSING`/`DRIFTED` `DEFAULT_PRIVILEGES` (`<CLASS> for <role>`) is an in-place `ALTER DEFAULT PRIVILEGES FOR ROLE … IN SCHEMA … GRANT`/`REVOKE` `REBUILD` |
| C-65 | Window function missing; body drifted | `MISSING` `ROUTINE` (`prokind` `w`) is `ADDITIVE` `CREATE FUNCTION … WINDOW`; a `DRIFTED` body with an unchanged return type is an in-place `CREATE OR REPLACE` `REBUILD` |
| C-66 | Text-search dictionary/configuration with a token mapping missing; dictionary option drifted | `MISSING` `TEXT_SEARCH_DICTIONARY`/`TEXT_SEARCH_CONFIGURATION` is `ADDITIVE` (`CREATE TEXT SEARCH …`, the mapping as `ALTER … ADD MAPPING` in `POST_SQL`); a `DRIFTED` dictionary option is a `DROP`+`CREATE` `REBUILD` |
| C-67 | Operator, operator family and operator class missing; class member drift | `MISSING` `OPERATOR`/`OPERATOR_FAMILY`/`OPERATOR_CLASS` is `ADDITIVE` (`CREATE OPERATOR …`, member specs inside `CREATE OPERATOR CLASS`); a `DRIFTED` class member list is a `DROP`+`CREATE` `REBUILD` |
| C-68 | `applyJson` or `apply(plan)` with an edited plan: a statement added, a change removed, every change removed, or a safety class changed | `StalePlanError`; target untouched; the unedited plan still applies |
| C-69 | Table renamed by a hint while the same script changes a column default, adds a column, a constraint and an index, and drops a constraint under prune | All applied after the rename; rows kept; then `UP_TO_DATE` |
| C-70 | Column dropped under prune with the default policy, then with its approval code; then a second column of the same table dropped with the same policy | The refusal names the code; the approved drop runs and the row is kept; the second drop is a `PolicyViolationError` |
| C-71 | Every clone fixture of the dialect is loaded and proven with an empty plan | The copy is identical. Every kind in `supportedKinds` occurs in a fixture, or on a list of exceptions that gives the reason |
| C-72 | A plan that adds a column and a view, proven twice with rows and once without | Passes with the same number of rows; target unchanged; the plan then still applies |
| C-73 | Column renamed in the script without a hint, under prune and `destructive=APPLY` | `ProofError` with the number of lost values and the approval code; passes with that code, and with the hint without any loss |
| C-74 | New unique index; seeded rows with and without duplicates | `ProofError` naming the change; passes without duplicates; target unchanged |
| C-75 | An edited plan; a plan for a target that has changed since; a seed that creates a table, fails, or inserts nothing | `StalePlanError` for the first two, `ProofError` for the seeds |
| C-76 | A `PRE_APPLY` hook with a plan that creates a unique index on an existing table | `ProofError` naming the hook and the index; passes when `hooksInSeed` names the hook; an unknown id is a `ConfigurationError`; a plan that only creates a view passes and lists the hook; the hook never runs |
| C-77 | `scratchDataSource` leads to the target, or the namespace there holds a table | `ConfigurationError`; nothing changed there; passes once the namespace is free |

### 9.3 Implementation conformance

This specification defines two conformance targets:

1. A **conforming core** implements every requirement of sections 2–8 and 10 for its language binding, and passes the core test suite shipped with that binding's implementation.
2. A **conforming dialect** implements the `Dialect` SPI for one database product, honours the declarations of its `DialectCapabilities`, and passes the conformance suite (9.1) with only declared skips.

A product may be described as implementing this specification only when a core and at least one dialect pass their respective conformance suites. Implementations must not claim compatibility on the basis of a partial pass; skipped scenarios (9.1) are the only permitted deviations, and only for declared-unsupported kinds or capabilities. `OTHER` detection (5.4) is exempt from skipping: every conforming dialect must detect it.

### 9.4 Deliverables

A release of this project must ship, for each supported language binding:

1. the language-neutral specification (this document) and the binding document,
2. a packaged core implementation,
3. at least one packaged dialect implementation — the PostgreSQL dialect for the reference implementations,
4. a packaged or source-distributed conformance suite implementing every scenario of 9.2, and
5. the shared SQL, fixture and documentation resources needed to reproduce the conformance run.

Package layout, artifact coordinates and publication mechanics are binding-specific and are documented in the implementation folders, not in this specification.

## 10. Versioning and compatibility

1. Releases follow Semantic Versioning 2.0.0.
2. Within a major version, the API and model must stay compatible according to the binding's normal source and binary/package compatibility rules. New SPI operations must be optional or otherwise non-breaking for existing dialect implementations. Before 1.0 the SPI may still change signatures, so dialect implementations must be recompiled or otherwise revalidated against each release.
   - The specification has the version of the release it belongs to, and every release sets both. While the major version is 0, the change to the specification decides which part goes up: a small spec change — an editorial fix, a clarification, a narrow rule — bumps the patch version (`0.9.1`, `0.9.2`); a bigger spec change — new API surface, newly modeled catalog state, a new feature — bumps the minor version (`0.10.0`).
3. A dialect declares the core major version it was built against via `Dialect.coreMajorVersion` (6.1). The core must refuse, with `ConfigurationError`, a dialect reporting a different major version than its own.
4. Changing a dialect's normalisation rules is a breaking change for that dialect, because it can turn equal objects into drifted ones.
5. Every binding must document its minimum runtime/platform version. Implementations must use only stable standard-library facilities available on that baseline and must not rely on preview, experimental, incubator or deprecated-for-removal platform APIs.

## 11. Open issues

| ID | Issue | Resolution/status |
|---|---|---|
| OI-1 | One script per dialect, or one portable script? | One script per dialect. Translation is a non-goal (1.5). |
| OI-2 | Should version 1 ever drop unexpected objects? | Resolved: never by default. Version 0.10 added explicit opt-in `prune`, targeted `retire` and `pruneFilter` controls (3.3, 5.5). |
| OI-3 | Online index builds (`CREATE INDEX CONCURRENTLY` cannot run in a transaction) | Partially resolved: desired scripts still reject non-transactional DDL inside the scratch transaction (3.2 rule 3), while the explicit `concurrentIndexes` apply option permits supported post-commit concurrent index changes (6.4). |
| OI-4 | Namespace-token replacement (5.3 rule 1) could also match text inside string literals or routine bodies | Matches require an identifier boundary and scripts may not name the target literally (3.2). Matches inside literals remain possible and are symmetric between desired and actual, so they do not cause drift. |
| OI-5 | Sequence current values differ between scratch and target | Compare sequence options only, never the current value. |
| OI-6 | DDL applied in one transaction holds its locks (for example `ACCESS EXCLUSIVE` for recreated constraints and indexes) until commit | Locks release at commit (3.5). Applications should reconcile at startup, before taking traffic; timings and hazard metadata make the locking window observable. |

## Appendix A. PostgreSQL profile — reference implementation

### A.1 Capabilities

| Capability | Value |
|---|---|
| `id` | `postgresql` |
| `supports` | the database product metadata product name equals `PostgreSQL` and the major version is 14 or later |
| `transactionalDdl` | `true` |
| `sessionDefaultNamespace` | `true` (`search_path`) |
| `supportedKinds` | all kinds except `OTHER` |

### A.2 Locking

**Access preflight (`checkAccess`).** Before the lock, the dialect resolves the target namespace with `to_regnamespace` — a null result fails the run with `ConfigurationError`, because PostgreSQL silently ignores a `search_path` entry that names a missing schema and applied DDL would land in the wrong namespace — and checks `has_schema_privilege(current_user, <namespace>, 'USAGE')` and, separately, `'CREATE'` (a comma-separated list means *any of*, so the two privileges must not share one call), failing with `ConfigurationError` when the connecting role lacks either. The namespace is passed to `to_regnamespace` as a quoted identifier so mixed-case names resolve exactly. When no `scratchDataSource` is configured it also checks `has_database_privilege(current_user, 'CREATE')`, the privilege scratch-schema creation needs, and fails with `ConfigurationError` naming the missing privilege (5.1 step 1).

`SELECT pg_advisory_lock(hashtextextended(<key>, 0))` with `<key> = 'studio.epicquest.schema.reconciler:' || <database> || ':' || <namespace>`, under `SET LOCAL lock_timeout` set to the reconciler's `lockTimeout`. The namespace lock is session-scoped: it must survive the intermediate commits of `commitsFirst` changes (5.1 step 8) and before `nonTransactional` (`CONCURRENTLY`) work, and the engine must release it — with the matching `pg_advisory_unlock` — when the session is closed on every exit path, plan, reconcile, apply, dump, successful or failed. Once the lock is held, the dialect must run `SET LOCAL lock_timeout = DEFAULT`, so that the reconciler's timeout does not also govern lock waits of the applied DDL; those follow the session's own setting, or `SET LOCAL lock_timeout = <ddlLockTimeout>` when that option is configured (5.1). An expired bound is SQLSTATE `55P03`. Session-level advisory locks are not undone by a rollback, so a lock taken by the script — directly, or inside a function it invoked — would outlive the scratch run. Immediately after the scratch rollback, and again before returning the scratch connection, the dialect must release every advisory lock held on that connection except the run's own namespace lock when scratch shares the target connection; `pg_advisory_unlock_all()` is permitted only when the scratch work runs on a separate `scratchDataSource` connection that cannot hold the namespace lock. The final `releaseLock` then removes exactly the namespace lock.

When `statementTimeout` is configured, the dialect applies it immediately after the lock as `SET LOCAL statement_timeout = <millis>`; being transaction-scoped it needs no explicit restore and never bounds the lock wait itself. For the statements after the final commit, `bindDeferredStatementTimeout` remembers the session's `statement_timeout` and sets the bound with `set_config(…, false)`; `unbindDeferredStatementTimeout` sets the remembered value again. With a separate `scratchDataSource` the engine applies the same bound on the scratch connection too — one `SET LOCAL` cannot cross connections, so without this the desired script and scratch snapshot read would run unbounded. It bounds *every* statement of the run — catalog reads included — not the total run duration. Note that inspection itself can stall: catalog getters such as `pg_get_expr` open the relation they deparse with `AccessShareLock`, so reading a schema that holds an `ACCESS EXCLUSIVE`-locked table can block until `statement_timeout` cancels the query.

### A.3 Scratch namespace

Inside the run's transaction: `SAVEPOINT rcl_scratch`, `CREATE SCHEMA <scratch>`, execute the script, read the snapshot, then `ROLLBACK TO SAVEPOINT rcl_scratch`. The scratch schema never becomes visible to other sessions.

After the script, the dialect must confirm that the transaction is still open and that the savepoint exists (3.2 rule 3), for example by checking that `ROLLBACK TO SAVEPOINT rcl_scratch` succeeds. If the script committed, the dialect must run `DROP SCHEMA <scratch> CASCADE` and raise `DesiredStateError`.

With `scratchDataSource` (6.3.2), the same sequence runs on the scratch connection in its own transaction: `BEGIN`, `SAVEPOINT rcl_scratch`, `CREATE SCHEMA <scratch>`, execute the script, read the snapshot, `ROLLBACK TO SAVEPOINT rcl_scratch`, after which the engine rolls the scratch transaction back. The namespace lock is taken only on the target connection.

### A.4 Script execution

The whole script is sent in one multi-statement execution request. The server parses it, so dollar-quoted bodies need no client-side splitting.

**Function bodies.** PostgreSQL validates a string-body SQL function when it is created but records no dependency on the functions its body calls, so a plan cannot order such functions by their calls. The scratch load must keep the session's `check_function_bodies` setting, so an invalid body fails there with `DesiredStateError`. When binding the target namespace the dialect must run `SET LOCAL check_function_bodies = off`, so that the validated functions apply in any order. A tool that replays `toSql()` output by hand needs the same setting.

**Least-privilege role.** The connecting role for `plan()`/`reconcile()`/`apply()` needs exactly `USAGE` and `CREATE` on the target schema plus `CREATE` on the database that hosts the scratch namespace:

```sql
GRANT USAGE, CREATE ON SCHEMA svc TO app_reconciler;
GRANT CREATE ON DATABASE appdb TO app_reconciler;
```

Where `CREATE ON DATABASE` cannot be granted, a separate `scratchDataSource` (6.3.2) pointing at a scratch database replaces it; the target role then needs only the schema grants and the scratch role owns the scratch database. `dump()` creates no scratch namespace, so its session runs `checkAccess` with `createNamespace` `false`: a role holding only `USAGE` and `CREATE` on the schema can dump (catalog reads need no extra grants — the `pg_catalog` views used are world-readable).

### A.5 Catalog sources

| Kind | Source | Canonical definition |
|---|---|---|
| `TABLE` | `pg_class` (`relkind` `r` and `p` — `r` excluding inheritance children; `p` is a partitioned table) | `relkind`, `relpersistence`, `reloptions`, `relreplident`, and for replica identity `USING INDEX` the index name, plus `pg_get_partkeydef` for `p`; columns are separate objects |
| `PARTITION` | `pg_class` (`relkind` `r` under a `p` parent — a partition child) | `pg_get_expr(relpartbound)` — the `FOR VALUES` bound; the parent is the `ObjectId` parent |
| `FOREIGN_TABLE` | `pg_class` (`relkind` `f`) + `pg_foreign_table` + `pg_foreign_server` | `srvname` (a cluster-object reference, 4.1) plus sorted `ftoptions` plus `reloptions`; columns are separate objects |
| `PUBLICATION` (binding) | `pg_publication_rel`/`pg_publication_namespace`/`pg_publication_sequences` — the namespace-visible edge to a cluster publication (4.1); `puballsequences` rows are flag expansions, not bindings | binding shape (`table`/`schema`/`sequence`) plus `pg_get_expr(prqual)` and the `prattrs` column list (PG15+) |
| `OWNERSHIP` | `relowner`/`proowner`/`typowner` on managed rel/proc/type targets — the owning role is a cluster-object reference (4.1) — plus `nspowner` on the target namespace itself, mirrored onto the neutral `ObjectId` name `<namespace>` so the schema name never enters a canonical. Loaded only when the owner differs from the connecting role, so a script that assigns no owner is "don't care", never a claim to itself | `owner=<role>` |
| `PRIVILEGES` | `relacl`/`proacl`/`typacl` on managed rel/proc/type targets, plus column-level `attacl` on managed relations — a column grant mirrors the column: `PRIVILEGES <col>` parented on the relation — plus `nspacl` on the target namespace itself, mirrored onto the neutral `ObjectId` name `<namespace>`. The grantee roles are cluster-object references (4.1). Loaded only while the acl column is set, so a script that grants nothing is "don't care", never a claim to itself. An acl equal to `acldefault` (PostgreSQL keeps it once every grant was taken back) is marked implicit (5.5): a script that revokes still enforces it, and one that says nothing gets no unexpected object | sorted `grantee:PRIVILEGE[*]` tokens — `PUBLIC` for grantee 0, `<owner>` for the object's owner, `*` a grant option; the grantor is dropped, so the same grant recorded under another grantor compares equal (5.4) |
| `DEFAULT_PRIVILEGES` | `pg_default_acl` rows with `defaclnamespace` = the target namespace — one object per (`defaclobjtype`, `defaclrole`) pair, named `<CLASS> for <role>` (`TABLES`/`SEQUENCES`/`FUNCTIONS`/`TYPES`). The `FOR ROLE` role and grantees are cluster-object references (4.1); a global default ACL (`defaclnamespace` = 0) belongs to no namespace and is not an object | sorted `grantee:PRIVILEGE[*]` tokens in the same `privileges=` canonical form `PRIVILEGES` uses — the `FOR ROLE` role takes the `<owner>` slot |
| `CAST` | `pg_cast` rows anchored to a managed object — a namespace source/target type or the cast function; unanchored or only-unmanaged-anchored rows stay `OTHER` | `castcontext` + `castmethod` + the cast function (`castfunc::regprocedure`, `none` when 0); the `ObjectId` name is `format_type(source)->format_type(target)` |
| `TRANSFORM` | `pg_transform` rows whose `trftype` is a managed type — the only anchor a script can express (3.2); the language is a cluster-object reference (4.1) | `trffromsql`/`trftosql` as `regprocedure` text (`none` when 0); the `ObjectId` name is `format_type(trftype)/lanname` |
| `COLUMN` | `pg_attribute`, `pg_attrdef`, `pg_collation` | `format_type(atttypid, atttypmod)`, nullability, `pg_get_expr(adbin, adrelid)` as the default or, when `attgenerated` is set, as the generation expression; collation when it is not the type's default; identity kind and identity sequence options; `attstorage` storage strategy and `attcompression` compression method |
| `PRIMARY_KEY`, `UNIQUE`, `FOREIGN_KEY`, `CHECK`, `EXCLUSION` | `pg_constraint` (`contype` `p`, `u`, `f`, `c`, `x`), excluding inherited copies (`conislocal` `false` — partition-child and classic-inheritance constraints, which only the parent's object owns) | `pg_get_constraintdef(oid)` |
| `INDEX` | `pg_index` (`relkind` `i` or `I`), excluding constraint-backing indexes (`pg_constraint.conindid` on `p`, `u`, `x` constraints) and partition-child indexes | `pg_get_indexdef(indexrelid)`, with `;valid=false` appended when `indisvalid` is false |
| `VIEW` | `pg_class` (`relkind` `v`) | `pg_get_viewdef(oid, true)` plus column names and types, plus `reloptions` (`check_option`, `security_barrier`, `security_invoker`) in sorted order |
| `SEQUENCE` | `pg_sequence`, `pg_class.relpersistence` | type, start, increment, min, max, cache, cycle, persistence (`LOGGED`/`UNLOGGED`); never the current value |
| `ROUTINE` | `pg_proc` (`prokind` `f`, `p`, `w`) | `pg_get_functiondef(oid)`; the identity signature (4.1) is `proname` plus `format_type` over each element of `proargtypes` |
| `AGGREGATE` | `pg_proc` (`prokind` `a`) joined to `pg_aggregate` | `aggkind` plus the option list composed from `pg_aggregate` — `SFUNC`, `STYPE`, `SSPACE`, `FINALFUNC`, `FINALFUNC_EXTRA`, `FINALFUNC_MODIFY`, `COMBINEFUNC`, `SERIALFUNC`, `DESERIALFUNC`, `INITCOND`, the moving-aggregate (`M…`) fields, `MINITCOND` and `SORTOP`, omitting unset values and defaults; `pg_get_functiondef` refuses aggregates, so the canonical is composed rather than deparsed. The identity signature is `proname` plus `pg_get_function_identity_arguments` (ordered-set `ORDER BY` forms included) |
| `TRIGGER` | `pg_trigger` (`NOT tgisinternal` and `tgparentid` `0` — partition clones are not standalone objects) | `pg_get_triggerdef(oid, true)` plus the enabled state (`tgenabled`) |
| `MATERIALIZED_VIEW` | `pg_class` (`relkind` `m`) | `pg_get_viewdef(oid, true)` plus column names and types, plus `reloptions`, `relpersistence` and `relispopulated` |
| `TYPE` | `pg_type` (`typtype` `e` — enums; `typtype` `c` where `typrelid` is a standalone `relkind` `c` relation — composites; `typtype` `r` — ranges, via `pg_range`) | enums: `typtype` plus the labels of `pg_enum` ordered by `enumsortorder`; composites: `typtype` plus the attribute list of `pg_attribute` on `typrelid` (`attname`, `format_type(atttypid, atttypmod)`, non-default collation) in `attnum` order; ranges: `typtype` plus the `pg_range` row — `format_type(rngsubtype)`, non-default collation, `rngsubopc` when it is not the subtype's default btree operator class, canonical and subtype-diff functions (`regproc`). A range's generated family — its multirange (`typtype` `m`), constructor routines and the range→multirange cast — folds into the `TYPE` object: none of them is a standalone object (the multirange has no create form of its own), so they cannot drift or report separately |
| `DOMAIN` | `pg_type` (`typtype` `d`) | `format_type(typbasetype, typtypmod)`, `typnotnull`, `pg_get_expr(typdefaultbin, 0)`, collation when it differs from the base type's, and the domain's `CHECK` constraints (`pg_constraint` on `contypid`, `contype` `c`, `pg_get_constraintdef`, in constraint-name order) |
| `POLICY` | `pg_policy` | `polcmd`, `polpermissive`, the role list as sorted, individually quoted names (`polroles` oid `0` is `PUBLIC`), `pg_get_expr(polqual, polrelid)`, `pg_get_expr(polwithcheck, polrelid)` |
| `STATISTICS` | `pg_statistic_ext` | `pg_get_statisticsobjdef(oid)` — the enabled kinds, column/expression list and source table; `stxstattarget` is a per-column planner property and stays outside the canonical |
| `RULE` | `pg_rewrite` (`rulename` not `_RETURN`, which is part of its view) | `pg_get_ruledef(oid, true)` plus the enabled state (`ev_enabled`) |
| `COLLATION` | `pg_collation` (provider `libc`/`icu`, encoding `-1` or this database's) | provider plus the provider-specific fields (`collcollate`/`collctype`, `collencoding`, `colllocale`, `collicurules`, `collisdeterministic`); `collversion` is environment metadata and excluded |
| `CONVERSION` | `pg_conversion` (`condefault` false — `DEFAULT` is database-wide state a script cannot express) | source/target encoding names plus the conversion function (`regproc`) |
| `TEXT_SEARCH_TEMPLATE` | `pg_ts_template` | `tmplinit` and `tmpllexize` as `regproc` text (`INIT` omitted when unset); composed — no `pg_get_*def` exists |
| `TEXT_SEARCH_PARSER` | `pg_ts_parser` | `prsstart`, `prstoken`, `prsend`, `prsheadline` (omitted when unset), `prslextype` as `regproc` text; composed |
| `TEXT_SEARCH_DICTIONARY` | `pg_ts_dict` | the `dicttemplate` reference plus `dictinitoption` verbatim; composed |
| `TEXT_SEARCH_CONFIGURATION` | `pg_ts_config` + `pg_ts_config_map` | `cfgparser` reference plus the map chain folded in — token alias resolved through `ts_token_type(cfgparser)`, map sequence and dictionary reference, ordered by token type and `mapseqno`; map rows are never standalone objects — one `ALTER ... ADD MAPPING` per token, with all its dictionaries, renders in `POST_SQL` |
| `OPERATOR` | `pg_operator` | the option list composed from the row — `format_type` over `oprleft`/`oprright`/`oprresult`, `oprcode`/`oprrest`/`oprjoin` as `regproc` text, `oprcom`/`oprnegate` as qualified names, `oprcanhash`/`oprcanmerge`; the `ObjectId` name is `oprname` plus the `(leftarg,rightarg)` identity signature (`NONE` for an absent operand) — composed, no `pg_get_*def` |
| `OPERATOR_FAMILY` | `pg_opfamily` joined to `pg_am` | the access method name; the `ObjectId` name is `opfname USING amname`. Standalone family members (`pg_amop`/`pg_amproc` rows not owned through a class) are not modeled |
| `OPERATOR_CLASS` | `pg_opclass` + `pg_amop`/`pg_amproc` | the access method, `format_type(opcintype)`, the family reference, `opcdefault`, `format_type(opckeytype)` when set, and the member list folded in — `OPERATOR` members (`amopstrategy`, the `regoperator` reference, `FOR ORDER BY` family when `amoppurpose` is `o`) then `FUNCTION` members (`amprocnum`, the type pair, the `regprocedure` reference) in member order. The `ObjectId` name is `opcname USING amname` |
| `SECURITY_LABEL` | `pg_seclabel` on a managed target | the label text; the id mirrors the target (provider `:` target name), so `SECURITY_LABEL selinux:t` is the label provider `selinux` places on table `t` |
| `EXTENSION` | `pg_extension` | presence only — the literal `extension`; the version is never compared (`ALTER EXTENSION UPDATE` is out of scope), and `ObjectId.name` keeps the `extension:<name>` form so the id is stable across the promotion |
| `COMMENT` | `pg_description` joined to the managed object (`objoid`, `objsubid` `0` for objects, `> 0` for columns) | the comment text; a target with no row has no `COMMENT` object |
| dependencies | `pg_depend`, `pg_rewrite`, `pg_inherits`, `pg_trigger`, restricted to objects of the namespace being read | populate `dependsOn` |
| `OTHER` | see below | detected so that unsupported constructs are reported (5.4) |

`OTHER` detection covers every namespace-scoped catalog object the managed
kinds do not claim: non-managed relations (`relkind` `t`
and `r` tables with an inheritance parent — `relkind` `c` is the
backing relation of a managed composite `TYPE`), base types
(`pg_type` `typtype` `b` with no array element), collations the
dialect cannot recreate (database-default provider or
bound encoding — `pg_collation`),
`DEFAULT CONVERSION` rows (`pg_conversion`), constraint rows in contypes the
dialect does not model (`pg_constraint` — a safety net so an unclaimed
`conislocal` row cannot disappear silently; `contype` `t` backs a managed
`TRIGGER` and `n` folds into its `COLUMN`),
security labels on unmanaged
targets (`pg_seclabel`), comments on unmanaged or
otherwise unrepresentable targets (`pg_description`), granted privileges on unmanaged targets (non-null `relacl`, `proacl`, `typacl`, `attacl`; compared by content: the ACL entries as the same sorted `grantee:PRIVILEGE[*]` token form `PRIVILEGES` uses — on a managed target the same rows become `PRIVILEGES`) and ownership of unmanaged targets
(`relowner`, `proowner`, `typowner` — on a managed target the same rows become `OWNERSHIP`). Three catalog object kinds have no namespace of their
own but are detected through a namespace anchor instead: `pg_cast` rows
whose only anchors are unmanaged objects (a managed anchor turns the row
into `CAST`), `pg_transform` rows anchored by unmanaged types or only by
SQL functions (a managed `trftype` turns the row into `TRANSFORM`), and
`pg_language` rows whose handler functions are in the namespace — a
language is a cluster-level object (4.1), so it is always `OTHER`.

`OTHER` object ids carry a documented category prefix — the substring
before the first `:` of the `ObjectId` name, used by
`unsupportedCategories` (3.3):
`toast`, `inherited` and `relation` (any other
non-managed `relkind`), `type` (base types),
`collation`, `conversion`, `constraint` (unmodelled contype),
`comment` (unmanaged target), `seclabel`, `privileges`
(unmanaged target),
`ownership` (unmanaged target), `cast` and `transform` (unmanaged anchor),
and `language`. Extension *member* objects (`pg_depend`
`deptype = 'e'`) are excluded from the model entirely: they cannot be
created or dropped standalone, so a member function or type must never
surface as a managed object or an `UNEXPECTED` one — only the
`pg_extension` row itself is reported, as an `EXTENSION` object named
`extension:<name>`.

A `COMMENT` object's `ObjectId` mirrors its target — same `name`, same
`parent` — so a comment on table `t` is `COMMENT t`, a comment on column
`t.c` is `COMMENT c` with parent `t`, and a comment on index `i` on `t`
is `COMMENT i` with parent `t`. When two commented targets share name and
parent (a function and its aggregate use the same signature name, a
constraint and its backing index share a name), the second id gains a
`(<target kind>)` suffix in name order so both comments surface. `COMMENT`
objects `dependsOn` their target. A `POLICY` object's `ObjectId` is the
policy name with `parent` the table, and it carries both the parent edge
and an explicit `dependsOn` entry for the table. A table's
`relrowsecurity` flag is part of the `TABLE` canonical definition, so
enabling row-level security with no policies still reconciles — a `TABLE`
drift limited to that flag renders an in-place `ALTER TABLE ... ENABLE/DISABLE
ROW LEVEL SECURITY` (`REBUILD`); any other `TABLE` definition change stays
manual `DESTRUCTIVE` as before.

Objects that have no namespace anchor at all — databases, tablespaces,
roles, event triggers, servers, foreign data wrappers, user mappings,
publications, subscriptions, access methods, default privileges and large
objects — are outside the snapshot model. The script constraints of 3.2
reject the non-transactional ones outright, and the PostgreSQL script
check additionally rejects DDL for every database-wide object it cannot
represent (`SERVER`, `FOREIGN DATA WRAPPER`, `USER MAPPING`,
`EVENT TRIGGER`, `ACCESS METHOD`, `LANGUAGE`, `ROLE`/`GROUP`/`USER`,
`OWNED`, `REASSIGN OWNED`, role-membership
`GRANT`/`REVOKE`, `ALTER ... SET SCHEMA`, global `ALTER DEFAULT PRIVILEGES`,
and `PUBLICATION` statements —
except the `ALTER PUBLICATION` binding forms, which mutate the
namespace-visible binding, and the `ALTER DEFAULT PRIVILEGES ... IN SCHEMA`
GRANT/REVOKE forms, which mutate the namespace-visible `pg_default_acl`
row), so a script cannot silently
create an undetectable object. It also rejects any object name in
`CREATE`/`DROP`/`ALTER` position — including the `ON`-anchored names of
`CREATE INDEX`, `CREATE TRIGGER` and `CREATE POLICY`, and the object
targets of `GRANT`/`REVOKE`, `COMMENT` and `SECURITY LABEL` — that is
qualified by a schema other than the scratch namespace (`pg_temp`
excepted), because such a statement creates or changes an object outside
the sandbox (3.2 rule 1). The reconcile unit itself is the one schema a
statement may name: `GRANT`/`REVOKE ... ON SCHEMA <namespace>` mutates
the namespace's own acl and `ALTER SCHEMA <namespace> OWNER TO` its
owner — both snapshot objects (A.5) — while `COMMENT ON SCHEMA`,
`SECURITY LABEL ... ON SCHEMA` and every other `... SCHEMA` form are
rejected outright, because a description or label on the namespace is
outside the snapshot. References to foreign schemas elsewhere in a
statement remain legal: a cross-schema `REFERENCES` clause is a declared
external dependency, not an escaping creation. Finally it rejects
session-state changes — `SET` without `LOCAL` or `TRANSACTION`,
`RESET`, `LOAD`, and any `set_config` call whose third argument is not the
literal `true` (its arguments are parsed, string literals included) — and
scans the bodies of `DO` blocks for `set_config` and session advisory
locks (3.2 rule 2). Lexically it follows PostgreSQL: backslash escapes
inside `E'...'` strings, and a `$` that continues an identifier does not
open a dollar-quoted body. Casts and transforms anchored only to
foreign objects — a `CAST (text AS int)` with a `pg_catalog` function —
remain outside the model. Appendix C tabulates coverage against the
PostgreSQL 14–19 SQL command sets.

The snapshot must be read with `search_path` set to the namespace being read, using `SET LOCAL` so that the setting ends with the transaction, or with the savepoint for the scratch snapshot. `pg_get_viewdef`, `pg_get_functiondef` and the expression getters then omit the qualifier for that namespace; getters that always qualify, such as `pg_get_indexdef` (`... ON <ns>.<table> ...`), are handled by normalisation rule 5.3(1).

How the server writes a constant also depends on session settings: a `timestamptz` default is written in the session's time zone, which some drivers take from the machine they run on. For the duration of the read, and only then, the dialect must set `TimeZone` to `UTC`, `DateStyle` to `ISO, MDY`, `IntervalStyle` to `postgres`, `extra_float_digits` to `1`, `bytea_output` to `hex` and `quote_all_identifiers` to `off`, all transaction-scoped, and then restore the session's values. The desired script itself runs under the session's own settings, so a literal without a time zone keeps the meaning it has for the application.

Column uses are read from `pg_depend.refobjsubid` for views, materialized views, rules, policies, triggers, routines, constraints, indexes, statistics and generated columns (5.8.1). PostgreSQL 14 records what a generated column uses on the column itself (`pg_class` with `objsubid`) as an automatic dependency, so dropping the used object silently drops the column; later versions record it on the column's `pg_attrdef` row. Both forms count as uses, inside the namespace and for external dependents (5.8.3). A sequence owned by a column is left out, for the reason given below. A column that a classic-inheritance child only inherits belongs to its parent and is not an object. `STATISTICS` definitions list their columns by name, because the server's order is by position and so depends on when each column was added.

Everything that uses a member of an extension of the namespace depends on its `EXTENSION` object: a column of its type, for example, a view that calls its function, or an index with its operator class. Without this edge, a script that installs an extension and uses it could be rendered in the wrong order.

Sequences that back columns are handled by how they are owned:

- **Identity columns.** The internal sequence (`pg_depend.deptype` `i`) is not reported as an object. Identity generation (`ALWAYS` or `BY DEFAULT`) and its sequence options are part of the `COLUMN` canonical definition.
- **Serial-style owned sequences** (`deptype` `a`, `OWNED BY`). These are reported as `SEQUENCE` objects under their catalog names, for example `plans_id_seq`. Their canonical definition includes `OWNED BY <table>.<column>`. Their `dependsOn` records the owning *table*, never the column. The column's `nextval(...)` default already depends on the sequence, so recording the ownership edge against the column would form a cycle (5.8.6). When the owning table is `MISSING`, its create covers its owned sequences (5.8.4) and runs `CREATE SEQUENCE`, `CREATE TABLE`, `ALTER SEQUENCE ... OWNED BY` as one change.

Name scopes (`nameScopes`, 5.8.7). Tables, views, materialized views, sequences and indexes share one relation namespace per schema; types and domains share the same type namespace, which collides with the relation namespace through composite-type rowtypes. Primary-key and unique constraints also create an index under their own name. Constraint names are unique per table:

| Kind | Keys |
|---|---|
| `TABLE`, `VIEW`, `MATERIALIZED_VIEW`, `SEQUENCE`, `INDEX`, `PARTITION`, `FOREIGN_TABLE`, `OTHER` relations | `relation:<name>` |
| `TYPE`, `DOMAIN`, `OTHER` types (`type:`) | `relation:<name>` (the shared type/relation namespace) |
| `ROUTINE`, `AGGREGATE` | `routine:<name>(<signature>)` |
| `PRIMARY_KEY`, `UNIQUE`, `EXCLUSION` | `relation:<name>`, `constraint:<parent>.<name>` |
| `FOREIGN_KEY`, `CHECK` | `constraint:<parent>.<name>` |
| `COLUMN`, `TRIGGER`, `POLICY`, `EXTENSION`, `COMMENT`, `STATISTICS`, `RULE`, `COLLATION`, `CONVERSION`, `SECURITY_LABEL`, `PUBLICATION`, `OWNERSHIP`, `PRIVILEGES`, `DEFAULT_PRIVILEGES`, `CAST`, `TRANSFORM` | none (the `ObjectId` is already the engine's uniqueness key) |

Partitioned parent indexes (`pg_class.relkind = 'I'`) are managed `INDEX` objects since 0.11 rather than `OTHER partindex:*` shadows. Constraint-backing indexes still fold into their constraints and child-partition clones remain hidden. A valid partitioned index carries the dialect-private `partitionedIndex` attribute; its create fragment removes the catalog's `ON ONLY` token so apply and `dump()` recreate child indexes recursively. An invalid index intentionally created `ON ONLY` keeps that spelling in its create fragment as faithful desired state. Concurrent create/drop rendering is forbidden for these indexes and for indexes on sub-partitioned partitions.

### A.6 Rendering

| Difference | Statements | Safety |
|---|---|---|
| `MISSING` table | `CREATE TABLE` assembled from all desired columns, including `NOT NULL` columns without defaults (no separate column changes, 5.8.4), with `UNLOGGED`, `PARTITION BY` and `WITH (<reloptions>)` as desired, followed by `ALTER TABLE ... ALTER COLUMN ... SET STORAGE` for each column whose storage is not its type's default (`STORAGE` inside a column definition needs PostgreSQL 16) and `ALTER TABLE ... REPLICA IDENTITY FULL|NOTHING` when set; `dump()` renders the same statements; constraints and indexes follow as separate changes | `ADDITIVE` |
| `MISSING` nullable column on an existing table | `ALTER TABLE ... ADD COLUMN`, followed by its `SET STORAGE` as for a missing table | `ADDITIVE` |
| `MISSING` `NOT NULL` column with a constant default (see below) | `ALTER TABLE ... ADD COLUMN ... NOT NULL DEFAULT` | `ADDITIVE` (metadata-only since PostgreSQL 11) |
| `MISSING` `NOT NULL` column with a transaction-time default (see below) | `ALTER TABLE ... ADD COLUMN ... NOT NULL DEFAULT` | `ADDITIVE` (evaluated once; metadata-only since PostgreSQL 11) |
| any other `MISSING` `NOT NULL` column on an existing table: another default, identity, generated, or no default | `ALTER TABLE ... ADD COLUMN`, which fills the existing rows or, without a value to fill them with, fails when there are any | `DESTRUCTIVE` |
| `MISSING` column that owns a missing sequence | the column's statement above, preceded by `CREATE SEQUENCE` and followed by `ALTER SEQUENCE ... OWNED BY` | as above |
| `MISSING` constraint | `ALTER TABLE ... ADD CONSTRAINT <name> <pg_get_constraintdef>`, followed by `ALTER TABLE ... REPLICA IDENTITY USING INDEX <name>` when its index is the table's replica identity | `ADDITIVE` |
| `DRIFTED` constraint | a `DROP` change `ALTER TABLE ... DROP CONSTRAINT`, then a `CREATE` change `ADD CONSTRAINT` | `REBUILD` |
| `DRIFTED` constraint that only lacks validation (actual is the desired definition plus ` NOT VALID`) | `ALTER`: `ALTER TABLE ... VALIDATE CONSTRAINT`; non-transactional under `stagedConstraints` | `REBUILD` |
| `MISSING` / `DRIFTED` `CHECK` or `FOREIGN KEY` under `stagedConstraints` | `CREATE`: `ADD CONSTRAINT ... NOT VALID`, preceded by the `DROP` change when drifted, then a non-transactional `ALTER`: `VALIDATE CONSTRAINT`. Not for a foreign key on a partitioned table, nor for a constraint desired as `NOT VALID` or `NOT ENFORCED` | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` index | `CREATE`: the desired `pg_get_indexdef`, followed by `ALTER TABLE ... REPLICA IDENTITY USING INDEX` when it is the table's replica identity; when drifted, preceded by a `DROP` change `DROP INDEX` | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` view | `CREATE`: `CREATE VIEW ... AS <pg_get_viewdef>`; when drifted, preceded by a `DROP` change `DROP VIEW` | `ADDITIVE` / `REBUILD` |
| `MISSING` sequence not covered by a table create | `CREATE`: `CREATE [UNLOGGED] SEQUENCE` with the desired options, followed by `ALTER SEQUENCE ... OWNED BY` when it is owned | `ADDITIVE` |
| `DRIFTED` sequence | `ALTER`: `ALTER SEQUENCE` setting the desired options and `ALTER SEQUENCE ... SET LOGGED`/`SET UNLOGGED` when persistence differs; the current value is never changed (OI-5) | `DESTRUCTIVE` |
| `MISSING` routine | `CREATE`: `pg_get_functiondef` | `ADDITIVE` |
| `DRIFTED` routine | `ALTER`: `CREATE OR REPLACE` from `pg_get_functiondef`; if the return type changed, or the parameters changed in more than naming an unnamed one or adding or changing defaults, a `DROP` change `DROP FUNCTION`/`DROP PROCEDURE` plus a `CREATE` change instead | `REBUILD` |
| `MISSING` / `DRIFTED` trigger | `CREATE`: `pg_get_triggerdef`, followed by `ALTER TABLE ... ENABLE|DISABLE TRIGGER` for a non-default enabled state; when drifted, preceded by a `DROP` change `DROP TRIGGER` | `ADDITIVE` / `REBUILD` |
| `MISSING` materialized view | `CREATE MATERIALIZED VIEW` with the desired viewdef, `reloptions` and `relpersistence`, `WITH NO DATA` when the desired object is unpopulated | `ADDITIVE` |
| `DRIFTED` materialized view | `DROP MATERIALIZED VIEW` + `CREATE MATERIALIZED VIEW` + `REFRESH MATERIALIZED VIEW` (skipped when the desired object is unpopulated); dependent indexes follow via the dependency graph | `DESTRUCTIVE` — the stored result rows are rewritten (5.6) |
| `DRIFTED` view or materialized view that uses renamed columns or tables and nothing else (5.5) | nothing when its output columns keep their names, else `ALTER [MATERIALIZED] VIEW ... RENAME COLUMN` for each one that changes. PostgreSQL prints the new names in a stored query by itself, but a selected column keeps its output name (`SELECT w AS v`). The rows of a materialized view stay. Recreated as above: a query that selects the column inside a subquery or `WITH`, which PostgreSQL then prints with `AS`; a join `USING` the column; and a view with a grant on such an output column that prune drops or the script changes | `REBUILD` |
| `MISSING` enum type | `CREATE TYPE <name> AS ENUM (<labels>)` | `ADDITIVE` |
| `DRIFTED` enum that keeps its actual labels in order | one `ALTER TYPE ... ADD VALUE` per new label, with `BEFORE <next label>` unless it comes last | `ADDITIVE` — pure growth; commits first (below) when another change uses a new label |
| `DRIFTED` enum with a removed or reordered label | manual change (no statements) | `DESTRUCTIVE` |
| `MISSING` / `DRIFTED` composite type | `CREATE`: `CREATE TYPE <name> AS (<attrs>)` with the desired attribute list; when drifted, preceded by a `DROP` change `DROP TYPE` — a composite referenced by a column or routine blocks the drop through the dependency graph | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` range type | `CREATE`: `CREATE TYPE <name> AS RANGE (SUBTYPE = …)` with collation, non-default `SUBTYPE_OPCLASS`, `CANONICAL` and `SUBTYPE_DIFF` as desired; when drifted, preceded by a `DROP` change `DROP TYPE` — `ALTER TYPE` cannot change `pg_range` fields, so every drift recreates | `ADDITIVE` / `REBUILD` |
| `MISSING` domain | `CREATE DOMAIN` with base type, collation, `DEFAULT`, `NOT NULL` and `CHECK` constraints | `ADDITIVE` |
| `DRIFTED` domain | in-place `ALTER DOMAIN` statements decomposed from the canonical difference — `SET`/`DROP DEFAULT`, `DROP NOT NULL`, `DROP CONSTRAINT` go in one `ALTER` change; `SET NOT NULL` and `ADD CONSTRAINT` validate existing values, so each renders as a separate `ALTER` change; a base-type or collation change is a manual change (no statements) | `REBUILD` / `DESTRUCTIVE` |
| `MISSING` policy | `CREATE POLICY ... ON <table> FOR <cmd> TO <roles>` with `USING` / `WITH CHECK` as desired | `ADDITIVE` |
| `DRIFTED` policy | `DROP POLICY` + `CREATE POLICY` | `REBUILD` |
| `MISSING` / `DRIFTED` statistics | `CREATE`: the desired `pg_get_statisticsobjdef`; when drifted, preceded by a `DROP` change `DROP STATISTICS` | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` rule | `CREATE`: the desired `pg_get_ruledef`, followed by `ALTER TABLE ... ENABLE|DISABLE RULE` for a non-default enabled state; when drifted, preceded by a `DROP` change `DROP RULE ... ON` | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` collation | `CREATE`: the desired `CREATE COLLATION` composed from the provider fields; when drifted, preceded by a `DROP` change `DROP COLLATION` | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` conversion | `CREATE`: the desired `CREATE CONVERSION` composed from encodings and function; when drifted, preceded by a `DROP` change `DROP CONVERSION` | `ADDITIVE` / `REBUILD` |
| `MISSING` partition | `CREATE`: `CREATE TABLE <child> PARTITION OF <parent> <bound>` | `ADDITIVE` |
| `DRIFTED` partition whose bound alone changed | a `DROP` change `ALTER TABLE <parent> DETACH PARTITION <child>`, for which `keepsObject` is true, then a `CREATE` change `ALTER TABLE <parent> ATTACH PARTITION <child> <bound>`: rows, indexes and grants stay, and rows outside the new bound fail the run | `DESTRUCTIVE` |
| `DRIFTED` partition with a changed partition key | a `DROP` change `DROP TABLE <child>`, then a `CREATE` change as for a missing partition | `DESTRUCTIVE` |
| `MISSING` / `DRIFTED` foreign table | `CREATE`: `CREATE FOREIGN TABLE <name> (<columns>) SERVER <srv> OPTIONS (…)`; when drifted, preceded by a `DROP` change `DROP FOREIGN TABLE <name>` — a foreign table holds no local data | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` publication binding | `ALTER PUBLICATION <pub> ADD TABLE|TABLES IN SCHEMA|SEQUENCE <target>`; when drifted (row filter or column list changed), preceded by the `DROP` form | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` aggregate | `CREATE`: `CREATE AGGREGATE <name>(<args>) (<options>)` composed from `pg_aggregate`; when drifted, preceded by a `DROP` change `DROP AGGREGATE` — aggregates have no `CREATE OR REPLACE` form | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` cast | `CREATE`: `CREATE CAST (<src> AS <tgt>) WITH FUNCTION <f(args)>|WITH INOUT [AS ASSIGNMENT|AS IMPLICIT]`; when drifted, preceded by a `DROP` change `DROP CAST (<src> AS <tgt>)` — the cast is cluster-visible, but its identity is anchored to namespace objects (4.1) | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` transform | `CREATE`: `CREATE TRANSFORM FOR <type> LANGUAGE <lang> (FROM|TO SQL WITH FUNCTION …)`; when drifted, preceded by a `DROP` change `DROP TRANSFORM FOR <type> LANGUAGE <lang>` | `ADDITIVE` / `REBUILD` |
| `MISSING` / `DRIFTED` ownership | `ALTER <kind> <target> OWNER TO <role>` — an in-place reassignment; fails at apply when the connecting role may not become the named role (a cluster-reference preflight, 4.1) | `REBUILD` |
| `MISSING` / `DRIFTED` privileges | `ALTER`: one `GRANT <priv> ON <target> TO <role> [WITH GRANT OPTION]` per desired token not held, one `REVOKE` per held token not desired — `REVOKE GRANT OPTION FOR` when the privilege itself stays; implicit `<owner>` rights are never granted or revoked. A column-level grant parenthesizes the column after the privilege word; a `DEFAULT_PRIVILEGES` object prefixes every statement with `ALTER DEFAULT PRIVILEGES FOR ROLE <role> IN SCHEMA <ns>`. Fails at apply when a grantee role does not exist (a cluster-reference preflight, 4.1). `MISSING` routine and type privileges start from the engine's built-in grant to `PUBLIC` (`EXECUTE`, `USAGE`), which is revoked when not desired; if nothing differs, any statement that leaves the rights unchanged records them, for example the owner's `REVOKE ALL PRIVILEGES ... FROM PUBLIC` when `PUBLIC` holds none. Revoking a table privilege also revokes it on every column, so the column grants the script declares are granted again; a column grant it does not mention is lost. A column grant that the script does not mention, on a column that the desired view or materialized view does not have, renders nothing, neither when the recreated view gets its grants back (5.8.2) nor when it is pruned. `dump` writes the same statements for each privilege object, including one `REVOKE` for a built-in grant to `PUBLIC` that is no longer held | `REBUILD` |
| `MISSING` / `DRIFTED` security label | `ALTER`: `SECURITY LABEL FOR <provider> ON <target> IS '<text>'` — the same statement re-issues the label in place | `REBUILD` |
| `DRIFTED` table limited to `relrowsecurity` | `ALTER`: `ALTER TABLE ... ENABLE|DISABLE ROW LEVEL SECURITY` | `REBUILD` |
| `MISSING` extension | `CREATE EXTENSION IF NOT EXISTS <name> WITH SCHEMA <target>` | `ADDITIVE` |
| `DRIFTED` extension | unreachable — the canonical definition is presence-only (asserted manual change as a safeguard) | `DESTRUCTIVE` |
| `MISSING` / `DRIFTED` comment | `ALTER`: `COMMENT ON <kind> <target> IS '<literal>'` (`COMMENT ON MATERIALIZED VIEW` for a materialized-view target) | `REBUILD` — metadata only, no data risk |
| `DRIFTED` column | in-place `ALTER TABLE ... ALTER COLUMN` statements decomposed from the canonical difference — `SET`/`DROP DEFAULT`, `DROP NOT NULL`, `SET STORAGE`, `SET COMPRESSION`, and `TYPE` only for a widening (below); one `ALTER` change | `REBUILD` |
| `DRIFTED` column that also needs `SET NOT NULL` | the `REBUILD` change above carries only the safe statements; the `SET NOT NULL` renders as a second `ALTER` change on the same column | `DESTRUCTIVE` |
| `DRIFTED` column with a generated, identity or collation change, or a type change outside the widening list | manual change (no statements) | `DESTRUCTIVE` |
| any other `DRIFTED` table, table-shape conflict | manual change (no statements) | `DESTRUCTIVE` |

**New enum labels.** PostgreSQL rejects any use of a label until the transaction that added it has committed. `commitsFirst` must therefore select an `ADD VALUE` change when a statement of another applied change contains one of its labels as a string literal, unless another applied change has the same target (a rename must run before it). This lexical test may commit a label early without need, which is harmless; a label no other change mentions stays in the run's transaction. Hooks are not inspected: a hook that writes a new label should be a `POST_COMMIT` hook.

**Concurrent indexes.** Under `concurrentIndexes` a drifted index is dropped with `DROP INDEX CONCURRENTLY IF EXISTS`, so that a run that failed between the drop and the create can be repeated. The statements run in auto-commit mode with `search_path` bound to the namespace (`bindDeferredNamespace`), because an expression index may call the schema's own functions.

**Rebuilding around a column.** PostgreSQL refuses `ALTER COLUMN ... TYPE` while a view, materialized view, rule, policy, trigger or generated column uses the column, so `mustRebuildAround` selects those for a change that contains one. A generated column cannot be recreated, which makes the type change a manual one.

**Pruned partition columns.** A partition's columns go with the parent's, so their `UNEXPECTED` render is empty.

**Column type widenings.** A `DRIFTED` column's `TYPE` alteration is rendered only for conversions on this allowlist — conversions that preserve every stored value and cannot fail: the integer chain (`smallint` → `integer` → `bigint`), `character varying(n)` growing, becoming unbounded `character varying`, or becoming `text`, `character(n)` growing, and `numeric(p,s)` to `numeric(p′,s′)` with `s′ ≥ s` and `p′ − s′ ≥ p − s` (the integer digits never shrink), or to unbounded `numeric`. Everything else — `text` to `varchar(n)`, `bigint` to `integer`, `varchar` to `integer`, `char` to `varchar`/`text` (trailing spaces are stripped), type-family changes — stays a manual change (5.6 rule 1). The allowlist defines safety, not the planner: several entries (`integer` chain, `character`/`numeric` growth) still rewrite the table physically under the `ALTER` lock — safe for data, not free at runtime.

**Rewrites by a new column.** The change that adds a column to an existing table must carry `rewritesTable = true` whenever PostgreSQL rewrites the table for it, also when the change is `ADDITIVE`: a `STORED` generated column, an identity column, a default that calls a volatile function (the column's own or its domain's), and a type that is a domain with a `NOT NULL` or `CHECK` constraint, its own or of a domain below it. Otherwise an `ADDITIVE` change to an ordinary or partitioned table must not carry it. The catalog decides this from the parsed default (`pg_attrdef.adbin`, `pg_type.typdefaultbin`) and `pg_proc.provolatile`, not from the text.

**Constant defaults.** Deciding whether an arbitrary default expression is volatile would require parsing SQL (P1), so the profile uses a conservative lexical rule, which 5.6 rule 3 permits. A default counts as *constant* only if its canonical text is a numeric literal, a boolean literal, `NULL`, or a quoted string literal, in each case optionally followed by one `::type` cast. Anything else, for example `gen_random_uuid()`, an arithmetic expression or any function call, is treated as not constant. A dialect must classify by this rule and must not loosen it.

**Transaction-time defaults.** PostgreSQL evaluates a non-volatile default once when it adds the column. A default counts as *transaction-time* only if its canonical text is exactly `now()`, `transaction_timestamp()`, `statement_timestamp()`, `CURRENT_DATE`, `CURRENT_TIME`, `CURRENT_TIMESTAMP`, `LOCALTIME` or `LOCALTIMESTAMP`, the keyword forms optionally with a one-digit precision such as `CURRENT_TIMESTAMP(3)`. A cast, arithmetic around it, a qualified function name or the volatile `clock_timestamp()` does not count.

**Covered children (`coveredChildren`).** For a `MISSING` table: every `COLUMN` whose parent is that table, and every `SEQUENCE` that is serial-owned by one of those columns (A.5). For a `MISSING` column: every `SEQUENCE` owned by it. For every other difference the dialect returns an empty set.

### A.7 Migration path for an existing deployment script

1. Replace the literal namespace qualifier (for example `svc.`) in the deployment script `db/schema.sql` with `${namespace}.`.
2. Remove the deployment-only statements that violate the script constraints of 3.2 — `CREATE SCHEMA IF NOT EXISTS svc;` and `SELECT pg_advisory_lock(...)` — because the library owns namespace binding and locking. (`pg_advisory_lock` would otherwise leak a session-level lock onto the pooled connection: it is not released by rollback.)
3. Replace the hand-written reconcile routine with a `SchemaReconciler` configured for the target namespace, and delete the duplicated expected-state maps (of tables, constraints, indexes and views).
4. Keep the application's existing reconcile tests as a regression suite until the TCK covers the same scenarios.

### A.8 Proving a plan

- **Same database.** Two sessions belong to the same database when the server's start time and the database's OID are the same.
- **`public`.** A new database has an empty schema `public`. The error then names the schema, says where it comes from and gives the command that removes it there once: `DROP SCHEMA "public";`. A schema with content gets no such advice. Installed extensions count as content.
- **Creation.** `CREATE SCHEMA` stays uncommitted until the schema has been loaded, so a second proof waits for it and then fails. The comment of the schema is copied; its owner is the scratch role.
- **Scripts.** The check of A.4 applies, except that a literal equal to the namespace name is ordinary text: the copy has its real name. An extension that is already installed in another schema of the scratch database is not moved, so the copy is not identical and the proof fails.
- **Rows** are read with `row_security` off, so a policy that would hide some raises an error. Values are compared as the server prints them, `numeric` without trailing zeros. Rows of a partition belong to its partitioned table.
- **Requirements.** The scratch server must have the same major version, and the roles, extensions, foreign servers and publications that the schema refers to. What the schema uses from other schemas must exist there. The scratch role needs `CREATE` on the scratch database.
- **Limits.** Uses *by* other schemas are not part of the copy. A right that an owner has revoked from itself cannot be reproduced; the proof fails and names the object.


## Appendix D. SQLite profile

### D.1 Capabilities

| Capability | Value |
|---|---|
| `id` | `sqlite` |
| `supports` | the database product metadata product name equals `SQLite` and the engine version is 3.37.0 or later; version-dependent rendering is runtime-gated as described below |
| `transactionalDdl` | `true` |
| `sessionDefaultNamespace` | `false` |
| `lexicalNamespaceAnchoring` | `true` |
| `supportedKinds` | `TABLE`, `COLUMN`, `PRIMARY_KEY`, `UNIQUE`, `FOREIGN_KEY`, `CHECK`, `INDEX`, `VIEW`, `TRIGGER` |

Virtual tables and their shadow tables are detected as `OTHER` objects named `virtual:<name>` and `shadow:<name>` respectively. SQLite's internal `sqlite_schema`/`sqlite_temp_schema` tables and `sqlite_sequence` are engine bookkeeping and are not snapshot objects; constraint-backing `sqlite_autoindex_*` indexes fold into their constraint and are not `INDEX` objects.

### D.2 Namespaces and scratch namespaces

The ordinary target namespace is `main`. An attached database's schema name may also be a target namespace; the application is responsible for attaching the same database under the same name on every connection its data source issues. SQLite has no session default schema: object-creating DDL in a desired script therefore must use `${namespace}` or be lexically anchored by the dialect as documented in D.5. Rendered statements always qualify the object being created, altered or dropped with the target schema where SQLite grammar permits it.

`createScratchNamespace` generates `<target>__rcl_<12 hex chars>`, attaches an empty in-memory database with `ATTACH DATABASE ':memory:' AS "<scratch>"`, and then establishes `SAVEPOINT rcl_scratch`. When a separate `scratchDataSource` is configured the same sequence runs on that connection. `dropScratchNamespace` runs `ROLLBACK TO SAVEPOINT rcl_scratch` and `RELEASE SAVEPOINT rcl_scratch`, then detaches the scratch schema. Because SQLite refuses `DETACH` while the surrounding transaction holds a lock on that schema, when auto-commit is disabled the detach is deferred until the transaction ends; the dialect must perform it before the connection is reused. The only retryable detach failure is SQLite's locked/inside-transaction result; every other detach or deferred-cleanup failure must be surfaced rather than swallowed. A script that leaves the transaction or savepoint is a `DesiredStateError`.

### D.3 Locking

The namespace lock is SQLite's database write transaction. Conceptually `acquireLock` sets `PRAGMA busy_timeout = <lock timeout milliseconds>`, executes `BEGIN IMMEDIATE`, and translates `SQLITE_BUSY` and `SQLITE_LOCKED` failures to `LockTimeoutError`. In rollback-journal mode `COMMIT` in turn waits for other connections' readers, so the timeout must also cover the commit: `releaseLock` restores the previous busy timeout, on every exit path. A commit that is still blocked after the timeout fails and rolls the run back. The TypeScript `node:sqlite` binding uses a documented asynchronous variant: because SQLite's busy handler would block the event loop that may have to commit the competing in-process transaction, it temporarily sets `busy_timeout = 0`, polls `BEGIN IMMEDIATE` with asynchronous sleeps until the same lock-timeout deadline, translates expiry to `LockTimeoutError`, and restores the previous busy timeout in a `finally` path. Its connection adapter polls `COMMIT` in the same way for up to the lock timeout, which the dialect passes through the optional connection operation `waitOnCommit(millis)`; without that operation a blocked commit fails at once. Go and other synchronous bindings use the direct busy-handler form. `releaseLock` has no lock of its own to release because SQLite write locks are transaction-scoped and are released by the engine's commit or rollback. This mechanism serialises reconcilers for one SQLite database file, including reconcilers in other processes; it cannot distinguish two attached databases that share one file-independent in-memory connection.

**Foreign-key enforcement.** With `PRAGMA foreign_keys = ON`, the `DROP TABLE` of a table rebuild (D.6) deletes the old table's rows first and so fires `ON DELETE CASCADE`, `SET NULL` and `SET DEFAULT` on its children; `defer_foreign_keys` does not prevent this. The pragma has no effect inside a transaction, so `acquireLock` must switch enforcement off before `BEGIN IMMEDIATE`, and the previous setting must be restored when the transaction ends, on every exit path and before `POST_COMMIT` hooks. In its place, a run that changed rows or dropped a table must query `PRAGMA "<ns>".foreign_key_check` before committing and fail, rolling back, when it returns any row. `PRE_APPLY` and `POST_APPLY` hooks consequently run without `ON DELETE` actions: a hook that relies on a cascade fails this check and should be a `POST_COMMIT` hook.

The supplied adapters do this through an optional connection operation, `suspendForeignKeys(namespace)`. For a connection without it, such as an application's own wrapper, the dialect switches enforcement off itself and restores it in `releaseLock`; rebuilds are equally safe, but `POST_COMMIT` hooks then run without enforcement and hook changes are not checked.

**Legacy `ALTER TABLE`.** `PRAGMA legacy_alter_table` decides whether a rename also rewrites the views, triggers and foreign keys that name the table. A rename hint needs that; the rename at the end of a rebuild must not have it (D.6). `acquireLock` therefore switches the pragma off, and the previous setting is restored on every exit path, also after a rollback, which does not undo pragmas.

`statementTimeout` has no SQLite equivalent and is a no-op.

### D.4 Catalog inspection and canonicalisation

Catalog reads use, in the schema being read:

- `"<ns>".sqlite_schema` for table, index, view and trigger rows;
- `PRAGMA "<ns>".table_list` for ordinary, virtual, shadow, `WITHOUT ROWID` and `STRICT` classification;
- `PRAGMA "<ns>".table_xinfo` for columns, defaults, primary-key membership and generated/hidden-column classification;
- `PRAGMA "<ns>".index_list` and `PRAGMA "<ns>".index_xinfo` for index origin, uniqueness, partiality, key columns, collations and ordering;
- `PRAGMA "<ns>".foreign_key_list` for foreign-key column edges and referential actions.

SQLite stores the originating `CREATE` text in `sqlite_schema.sql` after the normalisation documented by SQLite: the initial `CREATE`, `TABLE`, `VIEW`, `TRIGGER` and `INDEX` keywords are upper-cased, `TEMP`/`TEMPORARY` is removed, the database qualifier of the created object is removed, leading spaces are removed, spaces after the first two keywords are collapsed, and subsequent `ALTER TABLE` statements edit the stored text. Constraint-backing automatic indexes have `sql NULL`. The SQLite profile treats this stored text as catalog data, never as proof by itself: it additionally applies section 5.3 and these documented normalisations — comments outside literals are removed, whitespace outside literals is collapsed, ASCII letters outside string literals are upper-cased because SQLite keywords and identifiers use ASCII case-insensitive comparison, and references to the snapshot schema become `${namespace}.`. String literals are never case-folded.

Canonical forms are:

| Kind | Canonical definition |
|---|---|
| `TABLE` | `wr`, `strict` and ordinary/virtual/shadow classification; columns and constraints are separate objects |
| `COLUMN` | declared type without spaces next to its parentheses and commas (`decimal(10, 2)` is `DECIMAL(10,2)`), nullability, default expression, collation, generated-column kind and expression, and `AUTOINCREMENT` |
| `PRIMARY_KEY`, `UNIQUE`, `CHECK` | the normalised constraint clause extracted from the table definition |
| `FOREIGN_KEY` | the grouped `foreign_key_list` edge, matched to the declarations in reverse, because the pragma numbers them from the last to the first (referenced table, ordered column pairs, `ON UPDATE`, `ON DELETE`, `MATCH`) plus deferrability text extracted from the table definition, where a quoted referenced table equals the unquoted one if it needs no quotes (`"q"` is `q`) |
| `INDEX`, `VIEW`, `TRIGGER` | the normalised `sqlite_schema.sql` text; for an index also its `index_xinfo` keys, each column by name rather than by position, and its table's name spelled as for `FOREIGN_KEY` |
| `OTHER` | the normalised `sqlite_schema.sql` text for virtual and shadow tables |

Table and column constraints are part of `CREATE TABLE`; a missing table's create therefore covers its columns and constraint objects under 5.8.4. Explicit indexes, triggers and views are separate objects. Constraint names declared in the script are object names. Unnamed constraints receive deterministic synthesised names derived from kind, ordinal and column list, but not from the table, so that renaming the table keeps them; those names are an implementation detail of the snapshot and never rely on `sqlite_autoindex_*` numbering.

`dependsOn` records the implicit parent edge plus catalog-visible references: indexes, triggers and constraints to their table; foreign keys to the referenced table when it is in the same snapshot; triggers and views to tables or views they reference when the reference can be determined lexically. SQLite does not expose a dependency catalog, so the lexical references are best-effort; failure to prove a dependency must never be treated as permission to use `CASCADE` (none is ever rendered).

### D.5 Script execution

In the TypeScript binding, `node:sqlite` can execute a complete script as one multi-statement string; the dialect uses that form whenever no scratch constraint rewrite is required, so SQLite itself performs ordinary statement parsing. Before execution `SqliteScriptCheck`, a frozen best-effort lexical guard rather than a security sandbox, rejects:

- `ATTACH` and `DETACH`;
- `VACUUM` and `REINDEX` (connection/database-wide maintenance or non-representable placement state);
- transaction control: `BEGIN`, `COMMIT`, `END`, `ROLLBACK`, `SAVEPOINT` and `RELEASE`;
- connection- or database-wide `PRAGMA` statements (schema-local introspection pragmas are unnecessary in desired scripts);
- `CREATE`, `ALTER` or `DROP` object DDL whose object name is qualified by a schema other than the scratch namespace;
- `TEMP`/`TEMPORARY` objects (including TEMP triggers, whose 3.53.0-expanded ability to reference the main schema does not make them namespace catalog objects);
- writable-schema editing and every other construct the snapshot cannot represent.

Unqualified `CREATE TABLE`/`CREATE INDEX`/`CREATE VIEW`/`CREATE TRIGGER` object names and unqualified `ALTER TABLE` targets are lexically anchored to the scratch schema for execution. As a compatibility aid for the language-neutral TCK, non-native `ALTER TABLE ... ADD/DROP CONSTRAINT` forms for constraint kinds SQLite cannot edit in place may be emulated in scratch by a table rewrite; that rewrite must preserve and recreate dependent indexes and triggers. Native SQLite 3.53+ `CHECK` constraint DDL is preferred wherever applicable. This emulation is confined to scratch loading; it does not make `sessionDefaultNamespace` true, and rendered target DDL is always explicitly qualified. Trusted scripts that need exact control should write `${namespace}` explicitly. Untrusted scripts must use a least-privilege connection and a separate scratch data source; the lexical guard is not a security boundary.

### D.6 Rendering and table rebuilds

Missing tables render their complete catalog `CREATE TABLE` (columns and table constraints included) as `ADDITIVE`. Missing nullable columns, and missing `NOT NULL` columns with a constant non-NULL default, render `ALTER TABLE ... ADD COLUMN` as `ADDITIVE` only when the column definition satisfies SQLite's documented `ADD COLUMN` restrictions: no `PRIMARY KEY` or `UNIQUE` constraint, no `CURRENT_TIME`/`CURRENT_DATE`/`CURRENT_TIMESTAMP` or parenthesized-expression default, and no `STORED` generated column. A `CHECK` or `REFERENCES` in the added column's own definition comes with it; the constraint is not a separate change. `ADD COLUMN` carries `validatesRows = true` when SQLite checks the existing rows, that is for a `CHECK` and for `NOT NULL` without a constant default. Outside that directly valid shape the change uses the generalized table rebuild when copying can be described safely; a `NOT NULL` column without a usable default renders the same `ADD COLUMN` as `DESTRUCTIVE`, which SQLite accepts on an empty table and refuses on any other. Missing indexes, views and triggers render their catalog create fragments as `ADDITIVE`; drifted ones render a `DROP`+`CREATE` pair as `REBUILD`.

On SQLite 3.53.0 and later, `ALTER TABLE ... ALTER COLUMN ... DROP NOT NULL` renders in place as `REBUILD`; `SET NOT NULL` validates existing rows and is `DESTRUCTIVE`. Because SQLite only guarantees that one of redundant duplicate `NOT NULL` constraints is removed, a column lexically carrying more than one uses the generalized rebuild instead. On SQLite 3.53.1 and later, *declared-named* `CHECK` constraints can be added or dropped with `ALTER TABLE ... ADD CONSTRAINT ... CHECK` / `DROP CONSTRAINT`; their recreate is `REBUILD`. Unnamed `CHECK` constraints have no catalog name accepted by `DROP CONSTRAINT` and use the generalized rebuild. SQLite 3.53.0 does not recognise a quoted name in `DROP CONSTRAINT`, so every `CHECK` change uses the generalized rebuild there. On older engines, and for every primary-key, unique, foreign-key, generated-column, type, collation, default, `STRICT` or `WITHOUT ROWID` change, the change requires the generalized table rebuild and is `DESTRUCTIVE` (a manual change when data copying cannot be described safely), with the one exception below.

On SQLite 3.54.0 and later, `ALTER TABLE` raises an error for `ADD COLUMN`, `DROP COLUMN` or `RENAME COLUMN` involving the ASCII-case-insensitive special names `ROWID`, `_ROWID_` or `OID`, even when the column is quoted and was legally created in `CREATE TABLE`. Addition and removal of such columns therefore use the generalized table rebuild rather than the direct column forms. A rename hint involving such a column is a manual `DESTRUCTIVE` change rather than invalid direct DDL. `ALTER COLUMN ... SET/DROP NOT NULL` is not one of the prohibited forms and remains native on 3.53.0 and later.

**Column renames.** `RENAME COLUMN` edits the stored SQL of everything that uses the column. A new name written with quotes is quoted at every use; one written without quotes leaves unquoted uses unquoted. The rename therefore writes the new name the way the desired script does, so that indexes, constraints and generated columns come out as the script has them and need no rebuild (5.5). `RENAME TO` always quotes the new name in the foreign keys and indexes that name the table, which D.4 evens out, so that they need no rebuild either. Views and triggers that name a renamed table or column are recreated; they hold no rows. The name of an unnamed constraint contains its columns and follows them. A definition that still differs, for example because the script stops quoting a name, is rendered as usual.

One rebuild settles everything that differs in its table: as soon as one difference needs it, no direct form is rendered for that table, because the direct form would run against a table that lacks what it alters or already has it. The rebuild is subject to the approval of every column it drops (3.3), and its reason names them. A column that is dropped but still named by an index, constraint, trigger, view or generated column also needs the rebuild.

SQLite rewrites the rows of a table only for the table rebuild and for `DROP COLUMN` of a column that is not `VIRTUAL`. Only these changes carry `rewritesTable = true`; every other statement edits the stored schema, an index or the free list. Direct `SET NOT NULL` and `ADD CONSTRAINT ... CHECK` carry `validatesRows = true`.

The table rebuild follows SQLite's documented safe ordering, never the incorrect rename-first ordering:

1. `PRAGMA defer_foreign_keys = ON` inside the transaction, with foreign-key enforcement already off (D.3);
2. create `__rcl_new_<table>` in the target schema with the desired definition;
3. copy the intersection of actual and desired columns by name and in name order from `<table>` into `__rcl_new_<table>`; a column renamed by a hint is in both, because the rename has already run. The statement must be `INSERT OR ABORT`, which overrides any `ON CONFLICT IGNORE` or `REPLACE` clause of the new table; without it such a clause would silently discard rows. Row ids are copied too (below). When there is neither a column in common nor a row id to copy, copy one default value per row so that the number of rows stays the same. When both definitions are `AUTOINCREMENT`, also carry over the table's `sqlite_sequence` value, so that ids of deleted rows are never reused;
4. drop the old `<table>`;
5. rename `__rcl_new_<table>` to `<table>` with `PRAGMA legacy_alter_table = ON`, switched off again afterwards, so that the views, triggers and foreign keys of other objects, which already name `<table>`, stay as they are;
6. recreate the table's own indexes and triggers. Dependent views are only text and stay, unless they differ themselves. Before rendering, enumerate actual constraints, indexes, triggers and lexically dependent views; any such dependent absent from desired and not approved for prune/retire is an `unexpected-dependent` `PlanningError`, never a silent drop;
7. once, after the last transactional change of the run (`validateApplied`, 6.1), query schema-wide `PRAGMA "<ns>".foreign_key_check` and fail the run with `ApplyError` when it returns any row or raises a foreign-key mismatch. The table-argument form is insufficient here: it checks only outgoing `REFERENCES` clauses declared by that table, whereas rebuilding a parent can invalidate incoming foreign keys declared by other tables. Checking after each rebuild would be too early: a parent key and the foreign keys onto it may change in separate rebuilds. Executing the pragma without inspecting its rows is non-conforming.

`PRAGMA defer_foreign_keys` automatically resets at commit or rollback. The rebuild is one `ALTER` change because the data-copying steps are atomic as a unit; it is not split into a bare object `DROP`/`CREATE` pair. It never uses `CASCADE`, never edits `sqlite_schema` with `writable_schema`, and never renames the old table before creating the replacement. Because a rebuild applies everything that differs in its table, `approvalTarget` (6.1) names the table for it, whatever object the change targets. Its hazard notes must say that replaying the statements by hand requires `PRAGMA foreign_keys = OFF` before `BEGIN`.

**Row ids.** Full-text and other external-content tables refer to rows by row id, so a rebuild must not renumber them. When neither definition is `WITHOUT ROWID`, the copy also writes the old row id, unless one of the copied columns is the new table's row id. That column is the primary key of a rowid table without an index of origin `pk`, which excludes `INTEGER PRIMARY KEY DESC`. So a dropped `INTEGER PRIMARY KEY` leaves its values as row ids, and an added one takes its values from them. The row id is written and read as the first of `rowid`, `_rowid_` and `oid` that is not a real column, chosen separately for each table. When a table has columns of all three names, its row ids cannot be reached; the copy renumbers them and a hazard note says so.

**Conversions.** Copying into a column of another affinity converts stored values: `'007'` becomes `7` in an `INTEGER` column. The reason and the hazard notes of the change must name each such column with both affinities, and for a `STRICT` table say that the run fails on a value that does not fit. Affinity follows SQLite's rules for declared types; `ANY` in a `STRICT` table, like `BLOB` or no type, converts nothing. `INTEGER` and `NUMERIC` store the same values, so a change between them converts nothing either.

**Safety.** A rebuild is `REBUILD` instead of `DESTRUCTIVE` only when no stored value can change and no row can be refused: the columns and constraints of both tables differ in nothing but the type names of columns, each with the same affinity (`VARCHAR(50)` to `VARCHAR(100)`, `INT` to `BIGINT`); the table is not `STRICT`; the same column, or none, is the row id; and the row ids are kept. The table is still copied, which takes time in proportion to its size.

### D.7 Proving a plan

- The scratch database must hold no object at all; what is in it is listed in the error. An attached or in-memory database is possible. A namespace that the scratch connection does not have is attached as an in-memory database.
- Two sessions belong to the same database when the namespace has the same file. `BEGIN IMMEDIATE` keeps a second proof out of the same file; it waits one second.
- Removing the copy drops its objects. The file remains.
- `dump` writes the internal tables of a virtual table, such as those of FTS5 and R-Tree, as `-- unsupported:` comment lines: SQLite creates them with the virtual table.
- Rows of virtual tables are not compared: they are not `TABLE` objects.
- Values are compared as text; a blob is written in hexadecimal and so differs from text with the same bytes. `7` and `'7'` are the same value, so a conversion counts only if it changes what is stored, as `'007'` to `7` does.
- The script check of D.5 accepts `INSERT`, `REPLACE`, `UPDATE`, `DELETE`, `WITH` and `SELECT` in the seed.


## Appendix B. Example

The exact construction syntax differs by language binding; the logical configuration is the same:

```text
reconciler = SchemaReconciler configured with {
    data source: the application data source,
    namespace: "svc",
    desired state: UTF-8 script loaded from "db/schema.sql"
}

report = execute reconcile(reconciler)
log("schema svc", count(report.applied), "applied",
    count(report.reported), "reported",
    count(report.unexpected), "unexpected")
```

Dry run for review:

```text
plan = execute plan(reconciler)
write UTF-8 file "schema-plan.sql" containing toSql(plan)
```

See the [Java](java/BINDING.md), [TypeScript](typescript/BINDING.md) and [Go](go/BINDING.md) bindings for executable examples in each implementation language.

## Appendix C. PostgreSQL 14–19 feature coverage and test corpus

Coverage of the PostgreSQL SQL command set by the reference dialect, measured against what a desired script can express (PostgreSQL documentation, part VI reference). PostgreSQL 14 lacks `MERGE`, a data statement the script check passes through like other DML (on 14 it fails at execution, as any version-specific user syntax does). The catalog queries use no columns that are missing on 14. PostgreSQL 19 adds `REPACK` and `WAIT FOR LSN`, both rejected as session/utility statements below, and `pg_publication_sequences`, which exposes sequence publication bindings. It was released with `FOR ALL SEQUENCES` but without publications of single sequences, so that binding does not occur yet. It also stores the tables that `FOR ALL TABLES EXCEPT` leaves out in `pg_publication_rel`; these are not bindings, so rows of a publication of all tables must be ignored there. The conformance suite runs on every major version from 14 to 19.

### Reconciled constructs (managed kinds)

| SQL construct | Handling |
|---|---|
| `CREATE TABLE` / `ALTER TABLE` | `TABLE` objects incl. partitioned parents (`relkind` `r`/`p`; columns, generated columns, identity columns, `NOT NULL`, defaults, collations, `relpersistence`, `reloptions`, `relreplident`, `pg_get_partkeydef`); classic-inheritance children are `OTHER` instead |
| `CREATE TABLE ... PARTITION OF` | `PARTITION` objects (`relkind` `r` under a `p` parent); the bound `pg_get_expr(relpartbound)` is the canonical definition |
| `CREATE FOREIGN TABLE` | `FOREIGN_TABLE` objects (`relkind` `f`); `SERVER`/`OPTIONS` are in the canonical — the server is a cluster-object reference (4.1), never managed |
| `PRIMARY KEY`, `UNIQUE`, `FOREIGN KEY`, `CHECK`, `EXCLUDE` | constraint kinds via `pg_constraint`; an exclusion's backing index is covered, not a separate `INDEX` |
| `CREATE INDEX` | `INDEX` objects (partial, expression, unique — including indexes that back `FOREIGN KEY` references); `CONCURRENTLY` is non-transactional and rejected (3.2) |
| `CREATE [OR REPLACE] VIEW` | `VIEW` objects incl. `reloptions` (`check_option`, `security_barrier`, `security_invoker`) |
| `CREATE MATERIALIZED VIEW` / `REFRESH MATERIALIZED VIEW` | `MATERIALIZED_VIEW` objects incl. `reloptions`, `relpersistence`, populated state; its indexes are managed `INDEX` objects |
| `CREATE TYPE ... AS ENUM` / `ALTER TYPE ... ADD VALUE` / `CREATE TYPE ... AS (<attrs>)` / `CREATE TYPE ... AS RANGE` | `TYPE` objects; base types stay `OTHER`, and a range's generated multirange, constructor routines and casts fold into the range |
| `CREATE DOMAIN` / `ALTER DOMAIN` | `DOMAIN` objects incl. base type, `NOT NULL`, `DEFAULT`, `CHECK` constraints |
| `CREATE POLICY` / `ALTER POLICY` / `DROP POLICY`, `ALTER TABLE ... ENABLE|DISABLE ROW LEVEL SECURITY` | `POLICY` objects; `relrowsecurity` is part of the `TABLE` canonical definition |
| `CREATE EXTENSION` | `EXTENSION` objects, presence-only; member objects stay excluded; `ALTER EXTENSION` is rejected (version upgrades out of scope) |
| `COMMENT ON` | `COMMENT` objects on managed targets (`TABLE`, `COLUMN`, `VIEW`, `MATERIALIZED_VIEW`, `SEQUENCE`, `INDEX`, constraint kinds, `ROUTINE`, `TRIGGER`, `TYPE`, `DOMAIN`, `POLICY`, `STATISTICS`, `RULE`, `COLLATION`, `CONVERSION`, `SECURITY_LABEL`); on any other target it is detected as `OTHER` — see below. `COMMENT ON EXTENSION` stays rejected: an extension's shipped description is database-wide metadata anchored to the extension row, which already reports |
| `CREATE SEQUENCE` / `ALTER SEQUENCE` | `SEQUENCE` objects; serial-owned and identity sequences folded per A.5 |
| `CREATE FUNCTION` / `CREATE PROCEDURE` | `ROUTINE` objects (`prokind` `f`, `p`) |
| `CREATE TRIGGER` | `TRIGGER` objects incl. `tgenabled` state; constraint triggers load with their `CREATE CONSTRAINT TRIGGER` definition (the backing `pg_constraint` row is a follower), system-generated triggers are excluded by `tgisinternal` |
| `CREATE STATISTICS` | `STATISTICS` objects (`pg_statistic_ext`), incl. expression statistics |
| `CREATE RULE` | `RULE` objects (`pg_rewrite`, excluding `_RETURN` — part of its view), incl. `ev_enabled` state |
| `CREATE COLLATION` | `COLLATION` objects (`pg_collation` provider `libc`/`icu`, encoding `-1` or the database's; `collversion` excluded) |
| `CREATE CONVERSION` | `CONVERSION` objects (`pg_conversion`, `condefault` false) |
| `SECURITY LABEL` | `SECURITY_LABEL` objects (`pg_seclabel`) on managed targets; labels on unmanaged targets stay `OTHER`. No TCK scenario exists: a `SECURITY LABEL` statement fails unless the named provider module is loaded, and none ships with a stock server — coverage is the catalog-fixture test in `AppendixCoverageTest` |
| `GRANT`/`REVOKE` on a managed target (`TABLE`, `VIEW`, `MATERIALIZED_VIEW`, `SEQUENCE`, `FOREIGN TABLE`, `ROUTINE`, `TYPE`, `DOMAIN`), including a column list (`GRANT SELECT (c) ON t`) | `PRIVILEGES` objects mirroring the target — a column grant mirrors the column; the acl token diff renders `GRANT`/`REVOKE` (the column name parenthesized after the privilege word for column grants), a grant-option-only difference `REVOKE GRANT OPTION FOR`. `GRANT ... ON ALL ... IN SCHEMA` expands to per-target acls and stays legal; `GRANT ... ON SCHEMA ${namespace}` mutates the namespace's own acl — the `PRIVILEGES` object named `<namespace>` — while every `ON SCHEMA <other>` list member is rejected, and grants on unmanaged targets stay `OTHER` |
| `ALTER DEFAULT PRIVILEGES [FOR ROLE r] IN SCHEMA s GRANT`/`REVOKE` | `DEFAULT_PRIVILEGES` objects per (`defaclobjtype`, `defaclrole`); the acl token diff renders `ALTER DEFAULT PRIVILEGES FOR ROLE "r" IN SCHEMA <ns> GRANT`/`REVOKE` on the class word (`TABLES`/`SEQUENCES`/`FUNCTIONS`/`TYPES`). A global default privilege (no `IN SCHEMA`) is database-wide and rejected |
| `ALTER ... OWNER TO` | `OWNERSHIP` objects on managed targets; ownership of unmanaged targets stays `OTHER` — see below |
| `CREATE CAST` | `CAST` objects when a namespace source/target type or the cast function is managed; a cast anchored only to unmanaged objects stays `OTHER`, and one with no namespace anchor is invisible to the model |
| `CREATE TRANSFORM` | `TRANSFORM` objects when the `FOR` type is managed; the language is a cluster-object reference (4.1). Anchored to an unmanaged type it stays `OTHER`; `CREATE LANGUAGE` itself is rejected — a language is cluster-level |
| `CREATE SCHEMA` | rejected: the core owns the namespace (3.2) |

### Detected but unsupported (`OTHER` → `UNSUPPORTED` per 5.4)

`CREATE TYPE` for base types (a multirange cannot be created standalone — it arrives with its range), classic-inheritance children, `CREATE DEFAULT CONVERSION`, unrecreatable collations (the default provider or an encoding bound to a different database encoding), constraints in contypes the dialect does not model (`pg_constraint` — `contype` `t` is managed via its `TRIGGER`, `n` folds into its `COLUMN`), `CREATE CAST`/`CREATE TRANSFORM` anchored only to unmanaged objects, `COMMENT ON` an unmanaged target, `SECURITY LABEL` on an unmanaged target, granted privileges on an unmanaged target, ownership reassignment on an unmanaged target and `CREATE PUBLICATION` (the publication itself is a cluster-level object, 4.1 — only its `ALTER PUBLICATION` binding forms are namespace-anchored).

### Out of scope (cluster-level or statement-only, per 1.5/3.2)

Objects with no namespace anchor — `CREATE DATABASE`*, `CREATE TABLESPACE`*, `CREATE SUBSCRIPTION`*, `CREATE PUBLICATION`, `CREATE EVENT TRIGGER`, `CREATE SERVER`, `CREATE FOREIGN DATA WRAPPER`, `CREATE USER MAPPING`, `CREATE ACCESS METHOD`, `CREATE LANGUAGE`, `CREATE ROLE|GROUP|USER`, default privileges, `REASSIGN OWNED`, `DROP OWNED`, `ALTER SYSTEM`*, `ALTER ... SET SCHEMA`, role-membership `GRANT`/`REVOKE` — and session/utility statements — transaction control*, `VACUUM`*, `CHECKPOINT`*, bare `CLUSTER`* (no table), `DISCARD`* (`DISCARD ALL` cannot run in a transaction; the other forms are session state), session-level advisory locks, `LOAD`*, bare and `CONCURRENTLY` `REPACK`*, `WAIT FOR LSN`. Large objects are created by function call, not by a statement, so the script check does not see them. Items marked `*` are rejected by the script check because they cannot run inside a transaction; the rest are rejected because their catalog rows have no namespace anchor and could never be detected (5.4), or — `WAIT FOR LSN` — because the statement manipulates session or replication state only.

A second rejected group is everything whose catalog effect the snapshot cannot represent (3.2 rule 4, fail closed): `COMMENT`/`SECURITY LABEL ... ON SCHEMA` (the reconcile unit's annotations — its acl and owner are modeled), `TABLESPACE` clauses including `REINDEX ... TABLESPACE`, typed tables (`CREATE|ALTER TABLE ... OF`, `NOT OF`), `CREATE TABLE ... USING` access methods, `CLUSTER ... USING` and `ALTER ... CLUSTER ON`/`SET WITHOUT CLUSTER` (index membership), `SET STATISTICS`, sequence and identity `RESTART`, `ALTER ... OWNER TO` on targets whose owner column is not modeled (`INDEX`, `COLLATION`, `CONVERSION`, `TEXT SEARCH`, `OPERATOR`, `STATISTICS` — an index's owner follows its table silently), `ALTER INDEX ... ATTACH PARTITION`, `ALTER TEXT SEARCH` and `ALTER OPERATOR` member mutations, `DEPENDS ON EXTENSION`, collation `REFRESH VERSION`, and `ALTER VIEW ... SET|DROP DEFAULT` (view column defaults are not loaded). `LISTEN`/`NOTIFY`/`UNLISTEN`, `CLUSTER t`, `REPACK t`, `TRUNCATE`, `LOCK`, `ANALYZE`, `REFRESH MATERIALIZED VIEW` and foreign-table DML are transactional effects confined to the scratch connection and stay legal (3.2 rule 4). Casts and transforms anchored only to foreign objects have no anchor either and stay invisible; `DO`-block bodies are scanned only for `set_config` and session advisory locks (3.2 rule 2), so dynamic DDL issued from them is not scanned.

### Test corpus

| Fixture | Contents | Coverage |
|---|---|---|
| `java/fixtures/deployment/schema.sql` | a real-world deployment script: 23 tables, 23 views, 46 index declarations, 7 functions, 6 triggers (with 6 preceding `DROP TRIGGER`), 1 sequence, 12 dollar-quoted bodies, partial and expression indexes, JSONB operators, 1 `CREATE SCHEMA` + 1 advisory-lock line for the A.7 transform to strip | `DeploymentFixtureTest` — end-to-end reconcile + idempotency |
| `java/fixtures/corpus/corpus-01.sql` … `corpus-09.sql` | nine anonymized production schemas (all identifiers obfuscated, comments stripped, schema name normalised to `fixture`). corpus-01 exercises extensions (`vector`, `pg_trgm`), generated columns, composite foreign keys over bare unique indexes, triggers and routines; corpus-07 exercises RLS policies, `GRANT`s, `security_invoker` views and a `DO` block reading `pg_catalog`; all exercise `CREATE OR REPLACE` views, expression/partial indexes and dollar-quoted bodies | `CorpusFixtureTest` — auto-discovers every `corpus-*.sql`, reconciles + idempotent re-run; policy-bearing files run under `unsupported=REPORT` |

Dollar-quoted PL/pgSQL bodies in the corpus contain semicolons, so client-side statement splitting is invalid — reinforcing P1. The corpus files are a compatibility corpus, not a migration source of truth.
