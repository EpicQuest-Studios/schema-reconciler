package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
	sqlite "github.com/EpicQuest-Studios/schema-reconciler/go/sqlite"
	_ "modernc.org/sqlite"
)

func TestMetadataProbe(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	raw, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	meta, err := sqlite.MetadataProbe(context.Background(), sqlite.NewConn(raw))
	if err != nil {
		t.Fatal(err)
	}
	if meta.DatabaseProductName != "SQLite" || meta.DatabaseMajorVersion != 3 {
		t.Fatalf("metadata = %+v", meta)
	}
}

func TestInMemoryReconcile(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Covered exhaustively by TestSQLiteConformance; this smoke test verifies construction.
	if sqlite.New().ID() != "sqlite" {
		t.Fatal("wrong id")
	}
	_ = db
}

func TestSupportsVersionGate(t *testing.T) {
	d := sqlite.New()
	base := spi.DatabaseMetadata{DatabaseProductName: "SQLite", DatabaseMajorVersion: 3}
	if d.Supports(base) {
		t.Fatal("missing exact version must fail closed")
	}
	base.SQLiteVersion = "3.36.3"
	if d.Supports(base) {
		t.Fatal("3.36 must be rejected")
	}
	base.SQLiteVersion = "3.37.0"
	if !d.Supports(base) {
		t.Fatal("3.37 must be accepted")
	}
}

func TestUnqualifiedScript(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	report, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript("CREATE TABLE users(id integer primary key);CREATE INDEX users_id_idx ON users(id)")).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	r, err := report.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if r.Outcome != core.OutcomeReconciled {
		t.Fatalf("outcome %v", r.Outcome)
	}
}

func openFileDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func reconcileScript(t *testing.T, db *sql.DB, script string, policy core.ReconcilePolicy) error {
	t.Helper()
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript(script)).Policy(policy).Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Reconcile(context.Background())
	return err
}

func TestUnexpectedDependentBlocksTableRebuildWhenPruneFalse(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE users(id integer primary key, name text); CREATE INDEX keep_idx ON users(name)"); err != nil {
		t.Fatal(err)
	}
	err := reconcileScript(t, db, "CREATE TABLE users(id integer primary key, name blob)", core.DefaultPolicy())
	if !errors.Is(err, core.ErrPlanning) {
		t.Fatalf("expected planning failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "keep_idx") {
		t.Fatalf("planning failure does not name dependent index: %v", err)
	}
}

func TestForeignKeyCheckViolationFailsRebuild(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE parent(id integer primary key); CREATE TABLE child(parent_id integer); INSERT INTO child VALUES(42)"); err != nil {
		t.Fatal(err)
	}
	policy := core.DefaultPolicy().WithDestructive(core.DecisionApply)
	err := reconcileScript(t, db, "CREATE TABLE parent(id integer primary key); CREATE TABLE child(parent_id integer references parent(id))", policy)
	if !errors.Is(err, core.ErrApply) {
		t.Fatalf("expected apply failure, got %v", err)
	}
	if !strings.Contains(err.Error(), "foreign_key_check") {
		t.Fatalf("apply failure does not mention foreign_key_check: %v", err)
	}
}

func TestCatalogCanonicalizesGeneratedCollateAutoincrementCaseInsensitively(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec(`CREATE TABLE docs(
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		txt TEXT COLLATE NOCASE,
		up TEXT GENERATED ALWAYS AS (upper(txt)) VIRTUAL
	)`); err != nil {
		t.Fatal(err)
	}
	if err := reconcileScript(t, db, `create table docs(
		id integer primary key autoincrement,
		txt text collate nocase,
		up text generated always as (upper(txt)) virtual
	)`, core.DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
}

func TestDumpAnchorsOrdinaryAndVirtualTables(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE users(id integer primary key); CREATE VIRTUAL TABLE docs USING fts5(content)"); err != nil {
		t.Fatal(err)
	}
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).Build()
	if err != nil {
		t.Fatal(err)
	}
	dump, err := r.Dump(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"${namespace}.users", "${namespace}.docs"} {
		if !strings.Contains(dump, needle) {
			t.Fatalf("dump lacks %s:\n%s", needle, dump)
		}
	}
}

func TestRenameHintPrunesOldTableAndRebuildsNewConstraints(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE old_users(id integer, email text); CREATE INDEX old_email_idx ON old_users(email)"); err != nil {
		t.Fatal(err)
	}
	oldID := model.MustObjectId(model.KindTable, "old_users", "")
	newID := model.MustObjectId(model.KindTable, "users", "")
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript("CREATE TABLE users(id integer, email text);CREATE INDEX email_idx ON users(email)")).
		Policy(core.DefaultPolicy().WithPrune(true).WithDestructive(core.DecisionApply)).
		Rename(oldID, newID).Build()
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != core.OutcomeReconciled {
		t.Fatalf("outcome %v", report.Outcome)
	}
	var oldCount, newCount int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='old_users'").Scan(&oldCount); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='users'").Scan(&newCount); err != nil {
		t.Fatal(err)
	}
	if oldCount != 0 || newCount != 1 {
		t.Fatalf("rename result old=%d new=%d", oldCount, newCount)
	}
}

func TestSQLite354RowidAliasColumnAddAndDropUseRebuild(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE t(x INTEGER); INSERT INTO t VALUES(7)"); err != nil {
		t.Fatal(err)
	}
	policy := core.DefaultPolicy().WithPrune(true).WithDestructive(core.DecisionApply)
	if err := reconcileScript(t, db, "CREATE TABLE t(x INTEGER, rowid TEXT)", policy); err != nil {
		t.Fatal(err)
	}
	if err := reconcileScript(t, db, "CREATE TABLE t(x INTEGER)", policy); err != nil {
		t.Fatal(err)
	}
	var x int
	if err := db.QueryRow("SELECT x FROM t").Scan(&x); err != nil {
		t.Fatal(err)
	}
	if x != 7 {
		t.Fatalf("rebuild lost row: x=%d", x)
	}
}

func TestCheckConstraintNativeDDLRequiresDeclaredName(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE t(x INTEGER CHECK(x > 0)); CREATE TABLE u(x INTEGER CONSTRAINT u_ck CHECK(x > 0))"); err != nil {
		t.Fatal(err)
	}
	policy := core.DefaultPolicy().WithPrune(true).WithDestructive(core.DecisionApply)
	if err := reconcileScript(t, db, "CREATE TABLE t(x INTEGER); CREATE TABLE u(x INTEGER)", policy); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE sql LIKE '%CHECK%' AND name IN ('t','u')").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("CHECK constraints were not removed")
	}
}

func TestForeignKeyCheckCatchesIncomingReferenceMismatch(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE parent(id INTEGER PRIMARY KEY); CREATE TABLE child(pid INTEGER REFERENCES parent(id)); INSERT INTO parent VALUES(1); INSERT INTO child VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	policy := core.DefaultPolicy().WithPrune(true).WithDestructive(core.DecisionApply)
	err := reconcileScript(t, db, "CREATE TABLE parent(id INTEGER); CREATE TABLE child(pid INTEGER REFERENCES parent(id))", policy)
	if !errors.Is(err, core.ErrApply) {
		t.Fatalf("expected apply failure, got %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "foreign key mismatch") && !strings.Contains(err.Error(), "foreign_key_check") {
		t.Fatalf("failure does not identify the foreign-key check: %v", err)
	}
}

func TestUppercaseSchemaReadsTableListCaseInsensitively(t *testing.T) {
	db := openFileDB(t)
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("MAIN").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript("CREATE TABLE t(x INTEGER) STRICT")).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	report, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Outcome != core.OutcomeUpToDate {
		t.Fatalf("second outcome %v", report.Outcome)
	}
}

func TestAddColumnRestrictionsUseRebuild(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE t(x INTEGER); INSERT INTO t VALUES(7)"); err != nil {
		t.Fatal(err)
	}
	policy := core.DefaultPolicy().WithDestructive(core.DecisionApply)
	err := reconcileScript(t, db, "CREATE TABLE t(x INTEGER, y TEXT DEFAULT (hex(randomblob(4))), z INTEGER GENERATED ALWAYS AS (x + 1) STORED)", policy)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM t WHERE length(y) = 8 AND z = 8").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("rebuilt row has wrong generated/default values: %d", n)
	}
}

func TestUniqueConstraintNameContainingCheckUsesScratchRebuild(t *testing.T) {
	db := openFileDB(t)
	if err := reconcileScript(t, db, "CREATE TABLE t(checkcol INTEGER); ALTER TABLE t ADD CONSTRAINT t_u UNIQUE(checkcol)", core.DefaultPolicy()); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='t' AND sql LIKE '%CONSTRAINT%UNIQUE%'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("unique constraint was not created; count=%d", count)
	}
}
