package sqlite_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestAnIgnoredPolicyErrorApprovesNothing(t *testing.T) {
	db := openFileDB(t)
	if _, err := db.Exec("CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t VALUES(1, '007')"); err != nil {
		t.Fatal(err)
	}
	policy, _ := core.DefaultPolicy().WithApprovedChange("3F9A")
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript("CREATE TABLE t(id INTEGER PRIMARY KEY, v INTEGER)")).
		Policy(policy).Build()
	if err == nil {
		_, err = r.Reconcile(context.Background())
	}
	if !errors.Is(err, core.ErrConfiguration) {
		t.Errorf("err = %v, want ErrConfiguration", err)
	}
	var v any
	if err := db.QueryRow("SELECT v FROM t").Scan(&v); err != nil || v != "007" {
		t.Errorf("v = %#v, %v, want the text 007", v, err)
	}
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

func TestEngineIsTheVersionCIAskedFor(t *testing.T) {
	want := os.Getenv("RECONCILER_SQLITE_VERSION")
	if want == "" {
		t.Skip("RECONCILER_SQLITE_VERSION is not set")
	}
	var have string
	if err := openFileDB(t).QueryRow("SELECT sqlite_version()").Scan(&have); err != nil {
		t.Fatal(err)
	}
	if have != want {
		t.Fatalf("SQLite %s, want %s", have, want)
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

const (
	fkParent        = "CREATE TABLE p(id INTEGER PRIMARY KEY, v TEXT);"
	fkParentRebuilt = "CREATE TABLE p(id INTEGER PRIMARY KEY, v INTEGER);"
)

func fkChild(onDelete string) string {
	return "CREATE TABLE c(id INTEGER PRIMARY KEY, p_id INTEGER REFERENCES p(id) " + onDelete + ");"
}

// openPooledDB pins the pool to one connection, so a setting a run leaves
// behind is visible to the next statement.
func openPooledDB(t *testing.T, setup string) *sql.DB {
	t.Helper()
	db := openFileDB(t)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(setup); err != nil {
		t.Fatal(err)
	}
	return db
}

func queryInt(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func applyAll() core.ReconcilePolicy {
	return core.DefaultPolicy().WithDestructive(core.DecisionApply)
}

func reconcileWithHook(t *testing.T, db *sql.DB, script string, phase core.HookPhase,
	run func(context.Context, core.HookContext) error) error {
	t.Helper()
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript(script)).Policy(applyAll()).
		Hook(core.SchemaHook{ID: "hook", Phase: phase, Run: run}).Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Reconcile(context.Background())
	return err
}

func TestRebuildingAParentKeepsChildRows(t *testing.T) {
	for _, action := range []string{"ON DELETE CASCADE", "ON DELETE SET NULL", "ON DELETE SET DEFAULT", ""} {
		t.Run("action "+action, func(t *testing.T) {
			db := openPooledDB(t, "PRAGMA foreign_keys = ON;"+fkParent+fkChild(action)+
				"INSERT INTO p VALUES(1, '5'); INSERT INTO c VALUES(10, 1);")
			if err := reconcileScript(t, db, fkParentRebuilt+fkChild(action), applyAll()); err != nil {
				t.Fatal(err)
			}
			if n := queryInt(t, db, "SELECT count(*) FROM c WHERE id = 10 AND p_id = 1"); n != 1 {
				t.Fatal("the child row was changed or deleted")
			}
			if queryInt(t, db, "PRAGMA foreign_keys") != 1 {
				t.Fatal("enforcement must be restored")
			}
		})
	}
}

func TestForeignKeyEnforcementIsRestoredAfterAFailedRun(t *testing.T) {
	db := openPooledDB(t, "PRAGMA foreign_keys = ON;"+fkParent)
	if err := reconcileScript(t, db, "CREATE TABLE broken(", applyAll()); err == nil {
		t.Fatal("a broken script must fail")
	}
	if queryInt(t, db, "PRAGMA foreign_keys") != 1 {
		t.Fatal("enforcement must be restored")
	}
}

func TestDisabledForeignKeysStayDisabled(t *testing.T) {
	db := openPooledDB(t, "PRAGMA foreign_keys = OFF;"+fkParent)
	if err := reconcileScript(t, db, fkParentRebuilt, applyAll()); err != nil {
		t.Fatal(err)
	}
	if queryInt(t, db, "PRAGMA foreign_keys") != 0 {
		t.Fatal("the caller's setting must not change")
	}
}

func TestPostCommitHooksRunWithForeignKeysEnforcedAgain(t *testing.T) {
	db := openPooledDB(t, "PRAGMA foreign_keys = ON;"+fkParent)
	enforced := -1
	if err := reconcileWithHook(t, db, fkParentRebuilt, core.HookPostCommit,
		func(ctx context.Context, hc core.HookContext) error {
			return hc.Conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enforced)
		}); err != nil {
		t.Fatal(err)
	}
	if enforced != 1 {
		t.Fatalf("foreign_keys = %d, want 1", enforced)
	}
}

func TestHookThatOrphansChildRowsFailsAndRollsBack(t *testing.T) {
	script := fkParent + fkChild("ON DELETE CASCADE")
	db := openPooledDB(t, "PRAGMA foreign_keys = ON;"+script+
		"INSERT INTO p VALUES(1, '5'); INSERT INTO c VALUES(10, 1);")
	err := reconcileWithHook(t, db, script, core.HookPreApply,
		func(ctx context.Context, hc core.HookContext) error {
			_, err := hc.Conn.ExecContext(ctx, "DELETE FROM p")
			return err
		})
	if err == nil || !strings.Contains(strings.ToLower(errors.Unwrap(err).Error()), "foreign key") {
		t.Fatalf("err = %v, want a foreign key failure", err)
	}
	if queryInt(t, db, "SELECT count(*) FROM p") != 1 {
		t.Fatal("the hook's delete must be rolled back")
	}
	if queryInt(t, db, "PRAGMA foreign_keys") != 1 {
		t.Fatal("enforcement must be restored")
	}
}

func TestRebuildKeepsTheAutoincrementHighWaterMark(t *testing.T) {
	db := openPooledDB(t, "CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT);"+
		"INSERT INTO t(v) VALUES('1'), ('2'); DELETE FROM t;")
	if err := reconcileScript(t, db,
		"CREATE TABLE t(id INTEGER PRIMARY KEY AUTOINCREMENT, v INTEGER);", applyAll()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO t(v) VALUES(3)"); err != nil {
		t.Fatal(err)
	}
	if id := queryInt(t, db, "SELECT id FROM t"); id != 3 {
		t.Fatalf("id = %d, want 3: a deleted id was reused", id)
	}
}

func TestPruningAReferencedParentFailsAndRollsBack(t *testing.T) {
	db := openPooledDB(t, "PRAGMA foreign_keys = ON;"+fkParent+fkChild("ON DELETE CASCADE")+
		"INSERT INTO p VALUES(1, '5'); INSERT INTO c VALUES(10, 1);")
	if err := reconcileScript(t, db, fkChild("ON DELETE CASCADE"), applyAll().WithPrune(true)); err == nil {
		t.Fatal("pruning a parent with child rows must fail")
	}
	if queryInt(t, db, "SELECT count(*) FROM c JOIN p ON p.id = c.p_id") != 1 {
		t.Fatal("the run must be rolled back")
	}
	if queryInt(t, db, "PRAGMA foreign_keys") != 1 {
		t.Fatal("enforcement must be restored")
	}
}

// plainConn hides the adapter's optional methods, like a caller's own wrapper.
type plainConn struct{ spi.Conn }

type plainDB struct{ spi.DB }

func (d plainDB) Conn(ctx context.Context) (spi.Conn, error) {
	c, err := d.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return plainConn{c}, nil
}

func TestWrapperWithoutSuspendForeignKeysStillKeepsChildRows(t *testing.T) {
	db := openPooledDB(t, "PRAGMA foreign_keys = ON;"+fkParent+fkChild("ON DELETE CASCADE")+
		"INSERT INTO p VALUES(1, '5'); INSERT INTO c VALUES(10, 1);")
	scratch := openFileDB(t)
	r, err := core.NewBuilder().DataSource(plainDB{sqlite.NewDB(db)}).
		ScratchDataSource(sqlite.NewDB(scratch)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript(fkParentRebuilt + fkChild("ON DELETE CASCADE"))).
		Policy(applyAll()).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if queryInt(t, db, "SELECT count(*) FROM c") != 1 {
		t.Fatal("the child row was deleted")
	}
	if queryInt(t, db, "PRAGMA foreign_keys") != 1 {
		t.Fatal("enforcement must be restored")
	}
}

// holdReader opens a read transaction on the database file from another
// connection; COMMIT must wait for it in rollback-journal mode.
func holdReader(t *testing.T, path string) (release func()) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("BEGIN; SELECT count(*) FROM sqlite_schema"); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { db.Close() }) }
	t.Cleanup(release)
	return release
}

func openBusyDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "busy.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("CREATE TABLE seed(id integer); PRAGMA busy_timeout = 7"); err != nil {
		t.Fatal(err)
	}
	return db, path
}

func reconcileWithin(t *testing.T, db *sql.DB, timeout time.Duration) error {
	t.Helper()
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript("CREATE TABLE seed(id integer); CREATE TABLE t(id integer)")).
		LockTimeout(timeout).Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.Reconcile(context.Background())
	return err
}

func TestCommitWaitsForAnotherConnectionsReader(t *testing.T) {
	db, path := openBusyDB(t)
	release := holdReader(t, path)
	time.AfterFunc(300*time.Millisecond, release)
	if err := reconcileWithin(t, db, 10*time.Second); err != nil {
		t.Fatalf("%v (cause %v)", err, errors.Unwrap(err))
	}
	if queryInt(t, db, "SELECT count(*) FROM sqlite_schema WHERE name = 't'") != 1 {
		t.Fatal("t was not created")
	}
	if n := queryInt(t, db, "PRAGMA busy_timeout"); n != 7 {
		t.Fatalf("busy_timeout = %d, want the caller's 7", n)
	}
}

func TestCommitGivesUpAfterTheLockTimeout(t *testing.T) {
	db, path := openBusyDB(t)
	release := holdReader(t, path)
	start := time.Now()
	err := reconcileWithin(t, db, 300*time.Millisecond)
	if err == nil || !strings.Contains(errors.Unwrap(err).Error(), "locked") {
		t.Fatalf("err = %v, want a locked database", err)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("gave up after %s, before the lock timeout", waited)
	}
	release()
	if queryInt(t, db, "SELECT count(*) FROM sqlite_schema WHERE name = 't'") != 0 {
		t.Fatal("the run must be rolled back")
	}
	if n := queryInt(t, db, "PRAGMA busy_timeout"); n != 7 {
		t.Fatalf("busy_timeout = %d, want the caller's 7", n)
	}
}

// ---- 0.12: approvals ----------------------------------------------------

func mustExec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, s := range statements {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func approvingRun(t *testing.T, db *sql.DB, script string, policy core.ReconcilePolicy) (core.ReconcileReport, error) {
	t.Helper()
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		Policy(policy).DesiredState(core.DesiredStateOfScript(script)).Build()
	if err != nil {
		t.Fatal(err)
	}
	return r.Reconcile(context.Background())
}

func category(t *testing.T, p core.ReconcilePolicy, name string) core.ReconcilePolicy {
	t.Helper()
	out, err := p.WithDestructiveCategory(name, core.DecisionApply)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func object(t *testing.T, p core.ReconcilePolicy, id model.ObjectId) core.ReconcilePolicy {
	t.Helper()
	out, err := p.WithDestructiveObject(id, core.DecisionApply)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNotNullColumnWithoutDefaultIsAddedToAnEmptyTableOnceApproved(t *testing.T) {
	db := openFileDB(t)
	script := "CREATE TABLE t(a INTEGER, must TEXT NOT NULL)"
	mustExec(t, db, "CREATE TABLE t(a INTEGER)", "INSERT INTO t VALUES (1)")
	approved := category(t, core.DefaultPolicy(), "column:create")
	if _, err := approvingRun(t, db, script, core.DefaultPolicy()); !errors.Is(err, core.ErrPolicyViolation) {
		t.Fatalf("err = %v, want ErrPolicyViolation", err)
	}
	if _, err := approvingRun(t, db, script, approved); !errors.Is(err, core.ErrApply) {
		t.Fatalf("err = %v, want ErrApply", err)
	}
	mustExec(t, db, "DELETE FROM t")
	for _, want := range []core.ReconcileOutcome{core.OutcomeReconciled, core.OutcomeUpToDate} {
		if report, err := approvingRun(t, db, script, approved); err != nil || report.Outcome != want {
			t.Fatalf("outcome = %s, want %s, err = %v", report.Outcome, want, err)
		}
	}
}

func TestTableRebuildIsApprovedThroughItsTable(t *testing.T) {
	db := openFileDB(t)
	script := "CREATE TABLE t(a TEXT, b INTEGER)"
	mustExec(t, db, "CREATE TABLE t(a INTEGER, b INTEGER)")
	column := object(t, category(t, core.DefaultPolicy(), "column"),
		model.MustObjectId(model.KindColumn, "a", "t"))
	if _, err := approvingRun(t, db, script, column); !errors.Is(err, core.ErrPolicyViolation) {
		t.Fatalf("err = %v, want ErrPolicyViolation", err)
	}
	table := object(t, core.DefaultPolicy(), model.MustObjectId(model.KindTable, "t", ""))
	if report, err := approvingRun(t, db, script, table); err != nil || report.Outcome != core.OutcomeReconciled {
		t.Fatalf("outcome = %s, err = %v", report.Outcome, err)
	}
}

// approvalCodeOf returns the one approval code of the plan.
func approvalCodeOf(t *testing.T, db *sql.DB, script string, policy core.ReconcilePolicy) string {
	t.Helper()
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		Policy(policy).DesiredState(core.DesiredStateOfScript(script)).Build()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, c := range plan.Changes {
		if c.ApprovalCode != "" {
			codes = append(codes, c.ApprovalCode)
		}
	}
	if len(codes) != 1 {
		t.Fatalf("codes = %v, want one", codes)
	}
	return codes[0]
}

func TestAnApprovalCodeAllowsOneRebuildAndNoLaterOneOfTheSameTable(t *testing.T) {
	db := openFileDB(t)
	mustExec(t, db, "CREATE TABLE t(v TEXT, w TEXT, x TEXT)", "INSERT INTO t VALUES ('007', 'a', 'b')")
	first := "CREATE TABLE t(v INTEGER, w TEXT)"
	prune := core.DefaultPolicy().WithPrune(true)
	approved, err := prune.WithApprovedChange(approvalCodeOf(t, db, first, prune))
	if err != nil {
		t.Fatal(err)
	}
	// the same new table, but it would convert or drop something else as well
	for _, other := range []string{"CREATE TABLE t(v INTEGER, w INTEGER)", "CREATE TABLE t(v INTEGER)",
		"CREATE TABLE t(v INTEGER, w TEXT NOT NULL)", "CREATE TABLE t(v INTEGER, w TEXT) STRICT"} {
		if _, err := approvingRun(t, db, other, approved); !errors.Is(err, core.ErrPolicyViolation) {
			t.Errorf("%s: err = %v, want ErrPolicyViolation", other, err)
		}
	}
	// the code covers the column that the rebuild drops
	report, err := approvingRun(t, db, first, approved)
	if err != nil || !strings.Contains(report.Applied[0].Reason, "drops column x") {
		t.Fatalf("applied = %v, err = %v", report.Applied, err)
	}
	if _, err := approvingRun(t, db, "CREATE TABLE t(v INTEGER, w INTEGER)", approved); !errors.Is(err, core.ErrPolicyViolation) {
		t.Fatalf("err = %v, want ErrPolicyViolation", err)
	}
}

func TestAnApprovalCodeOfARebuildDependsOnTheOldDefinitionOfWhatItChanges(t *testing.T) {
	seen := map[string]string{}
	for _, old := range []string{"v TEXT, w TEXT", "v TEXT, w REAL", "v TEXT, w INTEGER", "v TEXT, w TEXT, UNIQUE (w)"} {
		db := openFileDB(t)
		mustExec(t, db, "CREATE TABLE t("+old+")")
		code := approvalCodeOf(t, db, "CREATE TABLE t(v INTEGER, w INTEGER)", core.DefaultPolicy().WithPrune(true))
		if other, ok := seen[code]; ok {
			t.Errorf("%q and %q share the code %s", old, other, code)
		}
		seen[code] = old
	}
}

func TestConstraintDroppedByARebuildIsApprovedThroughItsTable(t *testing.T) {
	db := openFileDB(t)
	script := "CREATE TABLE t(a INTEGER, b INTEGER)"
	mustExec(t, db, "CREATE TABLE t(a INTEGER, b INTEGER, UNIQUE (a))")
	prune := core.DefaultPolicy().WithPrune(true)
	if _, err := approvingRun(t, db, script, category(t, prune, "unique")); !errors.Is(err, core.ErrPolicyViolation) {
		t.Fatalf("err = %v, want ErrPolicyViolation", err)
	}
	if report, err := approvingRun(t, db, script, category(t, prune, "table:alter")); err != nil ||
		report.Outcome != core.OutcomeReconciled {
		t.Fatalf("outcome = %s, err = %v", report.Outcome, err)
	}
}

func TestConflictClauseOfANewConstraintNeverDiscardsRows(t *testing.T) {
	for _, clause := range []string{"IGNORE", "REPLACE"} {
		t.Run(clause, func(t *testing.T) {
			db := openFileDB(t)
			mustExec(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT)",
				"INSERT INTO t VALUES (1,'x'),(2,'x')")
			_, err := approvingRun(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, UNIQUE(a) ON CONFLICT "+
				clause+")", applyAll())
			if !errors.Is(err, core.ErrApply) {
				t.Errorf("err = %v, want an apply error", err)
			}
			if n := queryInt(t, db, "SELECT count(*) FROM t WHERE a = 'x'"); n != 2 {
				t.Fatalf("%d rows left, want 2", n)
			}
		})
	}
}

func TestTableRenameAloneNeedsNoRebuild(t *testing.T) {
	db := openFileDB(t)
	mustExec(t, db, "CREATE TABLE a(id INTEGER PRIMARY KEY, x TEXT UNIQUE)")
	r, err := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
		DesiredState(core.DesiredStateOfScript("CREATE TABLE b(id INTEGER PRIMARY KEY, x TEXT UNIQUE)")).
		Rename(model.ObjectId{Kind: model.KindTable, Name: "a"}, model.ObjectId{Kind: model.KindTable, Name: "b"}).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Changes) != 1 || strings.Join(plan.Changes[0].Statements, ";") != `ALTER TABLE "main"."a" RENAME TO "b"` {
		t.Fatalf("changes = %v", plan.Changes)
	}
}

func TestRebuildThatDropsAColumnNeedsApprovalForThatDropToo(t *testing.T) {
	db := openFileDB(t)
	mustExec(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b TEXT UNIQUE)")
	want := "CREATE TABLE t(id INTEGER PRIMARY KEY, a INTEGER)"
	alterOnly := category(t, core.DefaultPolicy().WithPrune(true), "table:alter")
	if _, err := approvingRun(t, db, want, alterOnly); !errors.Is(err, core.ErrPolicyViolation) {
		t.Fatalf("err = %v, want a policy violation", err)
	}
	report, err := approvingRun(t, db, want, category(t, alterOnly, "column:drop"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.Applied[0].Reason, "drops column b") {
		t.Fatalf("reason = %s", report.Applied[0].Reason)
	}
}

func TestNullableColumnWithAReferenceIsAdditive(t *testing.T) {
	db := openFileDB(t)
	mustExec(t, db, "CREATE TABLE u(id INTEGER PRIMARY KEY)", "CREATE TABLE t(id INTEGER PRIMARY KEY)")
	report, err := approvingRun(t, db, "CREATE TABLE u(id INTEGER PRIMARY KEY);"+
		"CREATE TABLE t(id INTEGER PRIMARY KEY, uid INTEGER REFERENCES u(id))", core.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Applied) != 1 || strings.Join(report.Applied[0].Statements, ";") !=
		`ALTER TABLE "main"."t" ADD COLUMN uid INTEGER REFERENCES u(id)` {
		t.Fatalf("applied = %v", report.Applied)
	}
}

func TestLegacyAlterTableIsRestored(t *testing.T) {
	for _, setting := range []int{0, 1} {
		for _, row := range []string{"(1, 'x')", "(1, NULL)"} {
			db := openPooledDB(t, "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT)")
			mustExec(t, db, "INSERT INTO t VALUES "+row, "PRAGMA legacy_alter_table = "+string(rune('0'+setting)))
			_, err := approvingRun(t, db, "CREATE TABLE t(id INTEGER PRIMARY KEY, a BLOB NOT NULL)", applyAll())
			if (err != nil) != strings.Contains(row, "NULL") {
				t.Errorf("row %s: err = %v", row, err)
			}
			if got := queryInt(t, db, "PRAGMA legacy_alter_table"); got != setting {
				t.Errorf("legacy_alter_table = %d, want %d", got, setting)
			}
		}
	}
}

const gaps = "CREATE TABLE t(a TEXT, b TEXT); INSERT INTO t VALUES ('x', '1'), ('y', '2'), ('z', '3');" +
	" DELETE FROM t WHERE a = 'x';"

// queryRows renders a result as "a b; c d".
func queryRows(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		values := make([]sql.NullString, len(columns))
		into := make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		cells := make([]string, len(columns))
		for i, v := range values {
			cells[i] = v.String
			if !v.Valid {
				cells[i] = "NULL"
			}
		}
		out = append(out, strings.Join(cells, " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "; ")
}

func TestRebuildAndRowIDs(t *testing.T) {
	for _, c := range []struct{ name, seed, desired, query, want string }{
		{"keeps row ids", gaps,
			"CREATE TABLE t(a TEXT, b INTEGER)",
			"SELECT rowid, a, b FROM t", "2 y 2; 3 z 3"},
		{"fills an added INTEGER PRIMARY KEY from the row ids", gaps,
			"CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT, b TEXT)",
			"SELECT id, a, b FROM t", "2 y 2; 3 z 3"},
		{"keeps the ids of a dropped INTEGER PRIMARY KEY as row ids", "CREATE TABLE t(id INTEGER PRIMARY KEY, a TEXT); INSERT INTO t VALUES (5, 'x'), (9, 'y')",
			"CREATE TABLE t(a TEXT)",
			"SELECT rowid, a FROM t", "5 x; 9 y"},
		{"keeps row ids beside an INTEGER PRIMARY KEY DESC", "CREATE TABLE t(id INTEGER PRIMARY KEY DESC, a TEXT); INSERT INTO t VALUES (7, 'x'), (8, 'y'); DELETE FROM t WHERE id = 7",
			"CREATE TABLE t(id INTEGER PRIMARY KEY DESC, a BLOB)",
			"SELECT rowid, id, a FROM t", "2 8 y"},
		{"keeps row ids when INTEGER PRIMARY KEY becomes BIGINT PRIMARY KEY", "CREATE TABLE t(id INTEGER PRIMARY KEY); INSERT INTO t VALUES (5), (9)",
			"CREATE TABLE t(id BIGINT PRIMARY KEY)",
			"SELECT rowid AS r, id FROM t ORDER BY id", "5 5; 9 9"},
		{"takes the ids of a BIGINT PRIMARY KEY that becomes INTEGER PRIMARY KEY", "CREATE TABLE t(id BIGINT PRIMARY KEY); INSERT INTO t VALUES (5), (9)",
			"CREATE TABLE t(id INTEGER PRIMARY KEY)",
			"SELECT rowid AS r, id FROM t", "5 5; 9 9"},
		{"keeps row ids beside a column named rowid", "CREATE TABLE t(rowid TEXT, b TEXT); INSERT INTO t VALUES ('x', '1'), ('y', '2'); DELETE FROM t WHERE b = '1'",
			"CREATE TABLE t(rowid TEXT, b INTEGER)",
			"SELECT _rowid_ AS r, rowid, b FROM t", "2 y 2"},
		{"picks the row id's name for each table", "CREATE TABLE t(rowid TEXT, b TEXT); INSERT INTO t VALUES ('x', '1'), ('y', '2'); DELETE FROM t WHERE b = '1'",
			"CREATE TABLE t(_RowId_ TEXT, b TEXT)",
			"SELECT rowid, _rowid_, b FROM t", "2 NULL 2"},
		{"keeps row ids when no column is kept", gaps,
			"CREATE TABLE t(z INTEGER DEFAULT 7)",
			"SELECT rowid, z FROM t", "2 7; 3 7"},
		{"converts to WITHOUT ROWID", "CREATE TABLE t(a TEXT PRIMARY KEY, b TEXT); INSERT INTO t VALUES ('x', '1')",
			"CREATE TABLE t(a TEXT PRIMARY KEY, b TEXT) WITHOUT ROWID",
			"SELECT a, b FROM t", "x 1"},
		{"converts from WITHOUT ROWID", "CREATE TABLE t(a TEXT PRIMARY KEY, b TEXT) WITHOUT ROWID; INSERT INTO t VALUES ('x', '1')",
			"CREATE TABLE t(a TEXT PRIMARY KEY, b TEXT)",
			"SELECT rowid, a, b FROM t", "1 x 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := openFileDB(t)
			mustExec(t, db, c.seed)
			if _, err := approvingRun(t, db, c.desired, applyAll().WithPrune(true)); err != nil {
				t.Fatal(err)
			}
			if got := queryRows(t, db, c.query); got != c.want {
				t.Errorf("rows = %s, want %s", got, c.want)
			}
		})
	}
}

func TestFullTextIndexStillFindsItsRowsAfterARebuild(t *testing.T) {
	fts := "CREATE VIRTUAL TABLE f USING fts5(a, content='t');"
	db := openFileDB(t)
	mustExec(t, db, gaps+fts+" INSERT INTO f(f) VALUES ('rebuild');")
	if _, err := approvingRun(t, db, "CREATE TABLE t(a TEXT, b INTEGER); "+fts, applyAll()); err != nil {
		t.Fatal(err)
	}
	if got := queryRows(t, db, "SELECT a FROM f WHERE f MATCH 'z'"); got != "z" {
		t.Errorf("found %q", got)
	}
}

func TestRebuildThatCannotReachTheRowIDsSaysSo(t *testing.T) {
	columns := "rowid TEXT, _rowid_ TEXT, oid TEXT, "
	change := fixturePlan(t, "CREATE TABLE t("+columns+"v VARCHAR(5))",
		"CREATE TABLE t("+columns+"v VARCHAR(9))").Changes[0]
	if change.Safety != model.SafetyDestructive || !slices.Contains(change.Hazard.Notes,
		"row ids are renumbered: columns are named rowid, _rowid_ and oid") {
		t.Errorf("safety %v, notes %q", change.Safety, change.Hazard.Notes)
	}
}

func TestRebuildNamesTheConversionsOfStoredValues(t *testing.T) {
	for _, c := range []struct{ from, to, options, note string }{
		{"TEXT", "INTEGER", "", "from TEXT to INTEGER ('007' becomes 7)"},
		{"TEXT", "DECIMAL(10,2)", "", "from TEXT to NUMERIC ('007' becomes 7)"},
		{"TEXT", "REAL", "", "from TEXT to REAL ('007' becomes 7.0)"},
		{"", "INTEGER", "", "from BLOB to INTEGER ('007' becomes 7)"},
		{"INTEGER", "TEXT", "", "from INTEGER to TEXT (7 becomes '7')"},
		{"REAL", "VARCHAR(9)", "", "from REAL to TEXT (7.0 becomes '7.0')"},
		{"INTEGER", "DOUBLE", "", "from INTEGER to REAL (7 becomes 7.0, and large integers lose digits)"},
		{"REAL", "INT", "", "from REAL to INTEGER (7.0 becomes 7)"},
		{"TEXT", "INTEGER", " STRICT", "from TEXT to INTEGER ('007' becomes 7; the run fails on a value that does not fit)"},
		{"TEXT", "ANY", " STRICT", ""},
		{"ANY", "TEXT", " STRICT", "from BLOB to TEXT (7 becomes '7'; the run fails on a value that does not fit)"},
		{"TEXT", "BLOB", "", ""},
		{"INTEGER", "", "", ""},
		{"INTEGER", "DECIMAL(10,2)", "", ""},
		{"VARCHAR(5)", "TEXT", "", ""},
	} {
		t.Run(c.from+" to "+c.to+c.options, func(t *testing.T) {
			table := func(typeName string) string {
				return "CREATE TABLE t(id INTEGER PRIMARY KEY, v " + typeName + ")" + c.options
			}
			change := fixturePlan(t, table(c.from), table(c.to)).Changes[0]
			want, inReason := "", ""
			if c.note != "" {
				want = "converts stored values of v " + c.note
				inReason = "; " + want
			}
			got := ""
			for _, note := range change.Hazard.Notes {
				if strings.HasPrefix(note, "converts") {
					got += note
				}
			}
			if got != want {
				t.Errorf("note = %q, want %q", got, want)
			}
			if want := "drifted COLUMN t.v (atomic table rebuild" + inReason + ")"; change.Reason != want {
				t.Errorf("reason = %q, want %q", change.Reason, want)
			}
		})
	}
}

func TestTypeChangeThatAltersNoValueNeedsNoApproval(t *testing.T) {
	for _, c := range []struct{ from, to string }{
		{"CREATE TABLE t(v VARCHAR(50))", "CREATE TABLE t(v VARCHAR(100))"},
		{"CREATE TABLE t(v INT)", "CREATE TABLE t(v BIGINT)"},
		{"CREATE TABLE t(v VARCHAR(50) PRIMARY KEY) WITHOUT ROWID", "CREATE TABLE t(v VARCHAR(100) PRIMARY KEY) WITHOUT ROWID"},
	} {
		t.Run(c.to, func(t *testing.T) {
			db := openFileDB(t)
			mustExec(t, db, c.from, "INSERT INTO t VALUES (7)")
			report, err := approvingRun(t, db, c.to, core.DefaultPolicy())
			if err != nil {
				t.Fatal(err)
			}
			if report.Applied[0].Safety != model.SafetyRebuild {
				t.Errorf("safety = %v", report.Applied[0].Safety)
			}
			if n := queryInt(t, db, "SELECT count(*) FROM t"); n != 1 {
				t.Errorf("%d rows", n)
			}
		})
	}
}

func TestRebuildForMoreThanAHarmlessTypeChangeNeedsApproval(t *testing.T) {
	for _, c := range []struct{ from, to string }{
		{"CREATE TABLE t(v VARCHAR(50))", "CREATE TABLE t(v VARCHAR(100) NOT NULL)"},
		{"CREATE TABLE t(v VARCHAR(50), w INT)", "CREATE TABLE t(v VARCHAR(100), w INT, UNIQUE (w))"},
		{"CREATE TABLE t(v VARCHAR(50))", "CREATE TABLE t(v VARCHAR(100), w INT)"},
		{"CREATE TABLE t(v VARCHAR(50), w INT)", "CREATE TABLE t(v VARCHAR(100))"},
		{"CREATE TABLE t(v INT) STRICT", "CREATE TABLE t(v INTEGER) STRICT"},
		{"CREATE TABLE t(v INTEGER PRIMARY KEY)", "CREATE TABLE t(v BIGINT PRIMARY KEY)"},
		{"CREATE TABLE t(v BIGINT PRIMARY KEY)", "CREATE TABLE t(v INTEGER PRIMARY KEY)"},
	} {
		t.Run(c.from+" to "+c.to, func(t *testing.T) {
			db := openFileDB(t)
			mustExec(t, db, c.from)
			if _, err := approvingRun(t, db, c.to, core.DefaultPolicy()); !errors.Is(err, core.ErrPolicyViolation) {
				t.Errorf("err = %v, want a policy violation", err)
			}
		})
	}
}

func TestSpacesAroundATypesLengthAreNoDifference(t *testing.T) {
	plan := fixturePlan(t, "CREATE TABLE t(a decimal(10, 2), b VARCHAR (50))",
		"CREATE TABLE t(a DECIMAL( 10,2 ), b varchar(50))")
	if len(plan.Changes) != 0 {
		t.Errorf("changes = %v", plan.Changes)
	}
}

func TestWhatUsesARenamedColumnIsNotBuiltAgain(t *testing.T) {
	for _, c := range []struct {
		before, after string
		changes       int
	}{
		{"CREATE TABLE a (v INTEGER PRIMARY KEY, k TEXT UNIQUE CHECK (k <> 'k')); CREATE TABLE b (r INT REFERENCES a (v), FOREIGN KEY (r) REFERENCES a (v))",
			"-- @reconciler rename COLUMN a.v -> w\n-- @reconciler rename COLUMN a.k -> l\nCREATE TABLE a (w INTEGER PRIMARY KEY, l TEXT UNIQUE CHECK (l <> 'k')); CREATE TABLE b (r INT REFERENCES a (w), FOREIGN KEY (r) REFERENCES a (w))", 2},
		{"CREATE TABLE a (v TEXT, key INT, PRIMARY KEY (key, v)); CREATE INDEX i ON a (v, key); CREATE UNIQUE INDEX j ON a (lower(v)) WHERE v <> 'v'",
			"-- @reconciler rename COLUMN a.v -> w\n-- @reconciler rename COLUMN a.key -> kind\nCREATE TABLE a (w TEXT, kind INT, PRIMARY KEY (kind, w)); CREATE INDEX i ON a (w, kind); CREATE UNIQUE INDEX j ON a (lower(w)) WHERE w <> 'v'", 2},
		{"CREATE TABLE a (v INT, k INT, g INT GENERATED ALWAYS AS (v * 2) STORED, CONSTRAINT u UNIQUE (k, v), CONSTRAINT c CHECK (v > 0))",
			"-- @reconciler rename COLUMN a.v -> w\nCREATE TABLE a (w INT, k INT, g INT GENERATED ALWAYS AS (w * 2) STORED, CONSTRAINT u UNIQUE (k, w), CONSTRAINT c CHECK (w > 0))", 1},
		{"CREATE TABLE a (\"v\" INT, x INT, UNIQUE (\"v\")); CREATE INDEX i ON a (\"v\")",
			"-- @reconciler rename COLUMN a.v -> \"My w\"\nCREATE TABLE a (\"My w\" INT, x INT, UNIQUE (\"My w\")); CREATE INDEX i ON a (\"My w\")", 1},
		{"CREATE TABLE a (lower TEXT, x INT, CHECK (lower(lower) <> 'x'))",
			"-- @reconciler rename COLUMN a.lower -> l\nCREATE TABLE a (l TEXT, x INT, CHECK (lower(l) <> 'x'))", 1},
		{"CREATE TABLE a (v INT); CREATE TABLE p (id INTEGER PRIMARY KEY, k INT, r INT REFERENCES p (id)); CREATE INDEX i ON p (k); CREATE TABLE c (x INT REFERENCES p, y INT, CONSTRAINT f FOREIGN KEY (y) REFERENCES p (id))",
			"-- @reconciler rename TABLE p -> q\n-- @reconciler rename COLUMN p.id -> q.key\nCREATE TABLE a (v INT); CREATE TABLE q (key INTEGER PRIMARY KEY, k INT, r INT REFERENCES q (key)); CREATE INDEX i ON q (k); CREATE TABLE c (x INT REFERENCES q, y INT, CONSTRAINT f FOREIGN KEY (y) REFERENCES q (key))", 2},
		{"CREATE TABLE a (v INT); CREATE TABLE p (id INTEGER PRIMARY KEY, k INT, r INT REFERENCES p (id)); CREATE INDEX i ON p (k); CREATE TABLE c (x INT REFERENCES p, y INT, CONSTRAINT f FOREIGN KEY (y) REFERENCES p (id))",
			"-- @reconciler rename TABLE p -> \"My q\"\nCREATE TABLE a (v INT); CREATE TABLE \"My q\" (id INTEGER PRIMARY KEY, k INT, r INT REFERENCES \"My q\" (id)); CREATE INDEX i ON \"My q\" (k); CREATE TABLE c (x INT REFERENCES \"My q\", y INT, CONSTRAINT f FOREIGN KEY (y) REFERENCES \"My q\" (id))", 1},
		{"CREATE TABLE a (Val INT); CREATE INDEX i ON a (val)",
			"-- @reconciler rename COLUMN a.Val -> Num\nCREATE TABLE a (Num INT); CREATE INDEX i ON a (num)", 1},
		{"CREATE TABLE a (v INT, k INT); CREATE INDEX i ON a (v); CREATE INDEX j ON a (k, v)",
			"-- @reconciler rename COLUMN a.v -> w\nCREATE TABLE a (w INT, k INT); CREATE INDEX i ON a (\"w\"); CREATE INDEX j ON a (k, w)", 3},
	} {
		for _, prune := range []bool{false, true} {
			t.Run(fmt.Sprintf("prune %v: %s", prune, c.after), func(t *testing.T) {
				db := openFileDB(t)
				mustExec(t, db, c.before, "INSERT INTO a DEFAULT VALUES")
				policy := core.DefaultPolicy().WithPrune(prune)
				report, err := approvingRun(t, db, c.after, policy)
				if err != nil {
					t.Fatal(err)
				}
				if len(report.Applied) != c.changes || len(report.Unexpected) != 0 {
					t.Errorf("applied = %v, unexpected = %v", report.Applied, report.Unexpected)
				}
				report, err = approvingRun(t, db, c.after, policy)
				if err != nil || report.Outcome != core.OutcomeUpToDate {
					t.Errorf("second run = %v, %v", report.Outcome, err)
				}
			})
		}
	}
}

func TestNewColumnWarnsOfATableRewriteExactlyWhenThereIsOne(t *testing.T) {
	const page = 4096
	for _, c := range []struct {
		definition          string
		rewrites, validates bool
	}{
		{"int", false, false},
		{"int DEFAULT 5", false, false},
		{"text NOT NULL DEFAULT 'x'", false, false},
		{"int REFERENCES t(id)", false, false},
		{"int GENERATED ALWAYS AS (id * 2) VIRTUAL", false, false},
		{"int CHECK (c > 0)", false, true},
		{"int NOT NULL DEFAULT 1 CHECK (c > 0)", false, true},
		{"int GENERATED ALWAYS AS (id * 2) VIRTUAL NOT NULL", false, true},
		{"int GENERATED ALWAYS AS (id * 2) STORED", true, false},
		{"text DEFAULT CURRENT_TIMESTAMP", true, false},
	} {
		t.Run(c.definition, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mustExec(t, db, fmt.Sprintf("PRAGMA page_size = %d; CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT);"+
				" WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM n WHERE x < 5000)"+
				" INSERT INTO t SELECT x, 'padding padding padding ' || x FROM n", page))
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			report, err := approvingRun(t, db,
				"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, c "+c.definition+")", applyAll())
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := 0
			for at := 0; at < len(before) && at < len(after); at += page {
				if !bytes.Equal(before[at:at+page], after[at:at+page]) {
					changed++
				}
			}
			if got := changed > len(before)/page/2 || len(after) > len(before)*3/2; got != c.rewrites {
				t.Errorf("SQLite rewrote the table: %t (%d pages changed), want %t", got, changed, c.rewrites)
			}
			rewrites, validates := false, false
			for _, change := range report.Plan.Changes {
				rewrites = rewrites || change.Hazard.RewritesTable
				validates = validates || change.Hazard.ValidatesRows
			}
			if rewrites != c.rewrites || validates != c.validates {
				t.Errorf("warns of a rewrite %t, of a validation %t, want %t, %t",
					rewrites, validates, c.rewrites, c.validates)
			}
		})
	}
}

func TestAnyOtherChangeWarnsOfATableRewriteExactlyWhenThereIsOne(t *testing.T) {
	const page = 4096
	for _, c := range []struct {
		name, desired string
		checks        bool
	}{
		{"rename a table",
			"CREATE TABLE u(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
		{"rename a column",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, q TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
		{"set NOT NULL",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT NOT NULL, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			true},
		{"drop NOT NULL",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
		{"add a check",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0), CONSTRAINT j CHECK (n > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			true},
		{"change a check",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id >= 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			true},
		{"drop a check",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
		{"change an index",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(b); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
		{"drop an index",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT);  CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
		{"change a view",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT b FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
		{"change a trigger",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 2; END;",
			false},
		{"drop a table",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0));",
			false},
		{"drop a virtual column",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
		{"drop a column",
			"CREATE TABLE t(id INTEGER PRIMARY KEY, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;",
			false},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.db")
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mustExec(t, db, fmt.Sprintf("PRAGMA page_size = %d; CREATE TABLE t(id INTEGER PRIMARY KEY, p TEXT, n INT NOT NULL, v INT AS (id * 2) VIRTUAL, CONSTRAINT k CHECK (id > 0)); CREATE TABLE z(a INT, b INT); CREATE INDEX ix ON z(a); CREATE VIEW w AS SELECT a FROM z; CREATE TRIGGER g AFTER INSERT ON z BEGIN SELECT 1; END;"+
				" WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM n WHERE x < 5000)"+
				" INSERT INTO t SELECT x, 'padding padding padding ' || x, 1 FROM n", page))
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			builder := core.NewBuilder().DataSource(sqlite.NewDB(db)).Namespace("main").Dialect(sqlite.New()).
				Policy(applyAll().WithPrune(true)).DesiredState(core.DesiredStateOfScript(c.desired))
			switch c.name {
			case "rename a table":
				builder.Rename(model.ObjectId{Kind: model.KindTable, Name: "t"},
					model.ObjectId{Kind: model.KindTable, Name: "u"})
			case "rename a column":
				builder.Rename(model.ObjectId{Kind: model.KindColumn, Name: "p", Parent: "t"},
					model.ObjectId{Kind: model.KindColumn, Name: "q", Parent: "t"})
			}
			run, err := builder.Build()
			if err != nil {
				t.Fatal(err)
			}
			report, err := run.Reconcile(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := 0
			for at := 0; at < len(before); at += page {
				if at+page > len(after) || !bytes.Equal(before[at:at+page], after[at:at+page]) {
					changed++
				}
			}
			// an older SQLite rebuilds the table for NOT NULL and CHECK
			rewrites := changed > len(before)/page/2 || len(after) > len(before)*3/2
			if want := c.name == "drop a column"; (want || strings.HasPrefix(c.name, "rename")) && rewrites != want {
				t.Errorf("SQLite rewrote the table: %t, want %t", rewrites, want)
			}
			warns, checks := false, false
			for _, change := range report.Plan.Changes {
				warns = warns || change.Hazard.RewritesTable
				checks = checks || change.Hazard.ValidatesRows
			}
			if warns != rewrites || checks != (c.checks && !rewrites) {
				t.Errorf("warns of a rewrite %t, of a validation %t; %d pages changed: %v",
					warns, checks, changed, report.Plan.Changes)
			}
		})
	}
}
