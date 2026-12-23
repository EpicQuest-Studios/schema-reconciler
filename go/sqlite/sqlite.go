// Package sqlite implements the SQLite dialect of the schema reconciler.
package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
	"github.com/EpicQuest-Studios/schema-reconciler/go/sqlite/internal/sl"
)

// Dialect is the SQLite dialect (SPEC.md appendix D).
type Dialect struct{}

var (
	_ spi.Dialect          = Dialect{}
	_ spi.ActualRenderer   = Dialect{}
	_ spi.ChildrenCoverer  = Dialect{}
	_ spi.StatementDumper  = Dialect{}
	_ spi.NameScoper       = Dialect{}
	_ spi.CompoundCoverer  = Dialect{}
	_ spi.AppliedValidator = Dialect{}
	_ spi.RenameRenderer   = Dialect{}
)

func init() { core.RegisterDialect(Dialect{}) }

// New returns the SQLite dialect.
func New() Dialect { return Dialect{} }

func (Dialect) ID() string { return "sqlite" }

func (Dialect) Supports(meta spi.DatabaseMetadata) bool {
	if !strings.EqualFold(meta.DatabaseProductName, "sqlite") || meta.SQLiteVersion == "" {
		return false
	}
	parts := strings.Split(meta.SQLiteVersion, ".")
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && (major > 3 || (major == 3 && minor >= 37))
}

func (Dialect) Capabilities() spi.DialectCapabilities {
	caps := spi.NewDialectCapabilities(true, false,
		model.KindTable, model.KindColumn, model.KindPrimaryKey, model.KindUnique,
		model.KindForeignKey, model.KindCheck, model.KindIndex, model.KindView, model.KindTrigger)
	caps.LexicalNamespaceAnchoring = true
	return caps
}

// MetadataProbe queries SELECT sqlite_version().
func MetadataProbe(ctx context.Context, conn spi.Executor) (spi.DatabaseMetadata, error) {
	var version string
	if err := conn.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return spi.DatabaseMetadata{}, err
	}
	major, minor, patch := 0, 0, 0
	parts := strings.Split(version, ".")
	if len(parts) > 0 {
		major, _ = strconv.Atoi(parts[0])
	}
	if len(parts) > 1 {
		minor, _ = strconv.Atoi(parts[1])
	}
	if len(parts) > 2 {
		patch, _ = strconv.Atoi(parts[2])
	}
	sl.SetSQLiteRuntimeVersion(major, minor, patch)
	return spi.DatabaseMetadata{DatabaseProductName: "SQLite", DatabaseMajorVersion: major,
		DatabaseMinorVersion: minor, DatabasePatchVersion: patch, SQLiteVersion: version}, nil
}

func sqliteBusy(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToUpper(err.Error())
	return strings.Contains(s, "SQLITE_BUSY") || strings.Contains(s, "SQLITE_LOCKED") ||
		strings.Contains(s, "IS LOCKED")
}

type foreignKeySuspender interface {
	SuspendForeignKeys(ctx context.Context, namespace string) error
}

// lockState is what AcquireLock changed on a connection and ReleaseLock
// restores.
type lockState struct {
	busyTimeout int
	// foreignKeys is set for a connection whose adapter cannot restore
	// foreign-key enforcement itself.
	foreignKeys bool
	// legacyAlter is set for a connection that had legacy_alter_table on.
	legacyAlter bool
}

var lockStates sync.Map // spi.Conn -> lockState

// suspendForeignKeys switches enforcement off for the run. A table rebuild
// drops the old table, which would fire ON DELETE actions on its children.
// The pragma is a no-op inside a transaction, so this must happen before
// BEGIN, when it is not yet known whether the plan rebuilds.
func suspendForeignKeys(ctx context.Context, conn spi.Conn, namespace string) (restore bool, err error) {
	if s, ok := conn.(foreignKeySuspender); ok {
		return false, s.SuspendForeignKeys(ctx, namespace)
	}
	enforced := 0
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enforced); err != nil {
		return false, err
	}
	if enforced != 1 {
		return false, nil
	}
	_, err = conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
	return err == nil, err
}

// suspendLegacyAlter switches legacy_alter_table off: rename hints must rewrite
// views and triggers. Rebuilds switch it on for their own rename.
func suspendLegacyAlter(ctx context.Context, conn spi.Conn) (restore bool, err error) {
	legacy := 0
	if err := conn.QueryRowContext(ctx, "PRAGMA legacy_alter_table").Scan(&legacy); err != nil {
		return false, err
	}
	if legacy != 1 {
		return false, nil
	}
	_, err = conn.ExecContext(ctx, "PRAGMA legacy_alter_table = OFF")
	return err == nil, err
}

func (d Dialect) AcquireLock(ctx context.Context, conn spi.Conn, namespace string, timeout time.Duration) error {
	foreignKeys, err := suspendForeignKeys(ctx, conn, namespace)
	if err != nil {
		return err
	}
	previous := 0
	_ = conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&previous)
	// the timeout stays raised until ReleaseLock: COMMIT waits for other
	// connections' readers as BEGIN IMMEDIATE waits for their writers
	state := lockState{busyTimeout: previous, foreignKeys: foreignKeys}
	state.legacyAlter, err = suspendLegacyAlter(ctx, conn)
	lockStates.Store(conn, state)
	if err != nil {
		_ = d.ReleaseLock(ctx, conn, namespace)
		return err
	}
	millis := min(max(timeout.Milliseconds(), 0), 2147483647)
	if _, err = conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.FormatInt(millis, 10)); err == nil {
		_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	}
	if err == nil {
		return nil
	}
	_ = d.ReleaseLock(ctx, conn, namespace)
	if sqliteBusy(err) {
		return core.NewLockTimeoutErrorf("timeout acquiring SQLite write lock on namespace %s", namespace).WithCause(err)
	}
	return err
}

// ReleaseLock restores the settings AcquireLock changed. There is no lock to
// release: SQLite's are transaction-scoped.
func (Dialect) ReleaseLock(ctx context.Context, conn spi.Conn, namespace string) error {
	value, ok := lockStates.LoadAndDelete(conn)
	if !ok {
		return nil
	}
	state := value.(lockState)
	// the caller's context may be cancelled; settings must not leak into a
	// pooled connection
	ctx = context.WithoutCancel(ctx)
	_, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.Itoa(state.busyTimeout))
	// pragmas survive a rollback, so a rebuild that failed midway is undone too
	legacy := "OFF"
	if state.legacyAlter {
		legacy = "ON"
	}
	_, legacyErr := conn.ExecContext(ctx, "PRAGMA legacy_alter_table = "+legacy)
	err = errors.Join(err, legacyErr)
	if state.foreignKeys {
		_, fkErr := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON")
		err = errors.Join(err, fkErr)
	}
	return err
}

func (Dialect) CreateScratchNamespace(ctx context.Context, conn spi.Conn, targetNamespace string) (string, error) {
	var seed [8]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return "", err
	}
	scratch := sl.ScratchName(targetNamespace, binary.LittleEndian.Uint64(seed[:]))
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ':memory:' AS "+sl.QuoteIdentifier(scratch)); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, "SAVEPOINT rcl_scratch"); err != nil {
		_, _ = conn.ExecContext(ctx, "DETACH DATABASE "+sl.QuoteIdentifier(scratch))
		return "", err
	}
	return scratch, nil
}

type deferredDetacher interface{ DeferDetach(string) }

func (Dialect) DropScratchNamespace(ctx context.Context, conn spi.Conn, scratchNamespace string) error {
	q := sl.QuoteIdentifier(scratchNamespace)
	_, _ = conn.ExecContext(ctx, "ROLLBACK TO SAVEPOINT rcl_scratch")
	_, _ = conn.ExecContext(ctx, "RELEASE SAVEPOINT rcl_scratch")
	if _, err := conn.ExecContext(ctx, "DETACH DATABASE "+q); err != nil {
		if sqliteBusy(err) {
			if d, ok := conn.(deferredDetacher); ok {
				d.DeferDetach(scratchNamespace)
				return nil
			}
		}
		return err
	}
	return nil
}

// CreateProofNamespace implements spi.ProofSupporter (spec 5.9, D.7).
func (Dialect) CreateProofNamespace(ctx context.Context, conn spi.Conn, namespace string, target spi.Conn) error {
	return sl.CreateProof(ctx, conn, namespace, target, sqliteBusy)
}

// DropProofNamespace implements spi.ProofSupporter.
func (Dialect) DropProofNamespace(ctx context.Context, conn spi.Conn, namespace string) error {
	return sl.DropProof(ctx, conn, namespace)
}

// ReadRows implements spi.ProofSupporter.
func (Dialect) ReadRows(ctx context.Context, conn spi.Conn, namespace string, table model.ObjectId) (spi.TableRows, error) {
	return sl.ReadRows(ctx, conn, namespace, table)
}

func (Dialect) ExecuteScript(ctx context.Context, conn spi.Conn, script, scratchNamespace string) error {
	anchor := sl.AnchorScript
	if !sl.IsScratchName(scratchNamespace) {
		anchor = sl.AnchorProofScript
	}
	statements, err := anchor(script, scratchNamespace)
	if err != nil {
		return err
	}
	for _, stmt := range statements {
		if sl.IsConstraintMutation(stmt) && isNonCheckConstraint(stmt) {
			if err := sl.ApplyConstraintMutation(ctx, conn, scratchNamespace, stmt); err != nil {
				return err
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func isNonCheckConstraint(sqlText string) bool {
	m, ok := sl.ParseConstraintMutation(sqlText)
	if !ok || !m.Add {
		return ok
	}
	t := sl.Tokens(m.Definition)
	return len(t) == 0 || t[0].Upper != "CHECK"
}

func (Dialect) ReadSnapshot(ctx context.Context, conn spi.Conn, namespace string) (model.SchemaSnapshot, error) {
	return sl.ReadSnapshot(ctx, conn, namespace)
}

func (d Dialect) Render(difference model.Difference, snapshot model.SchemaSnapshot,
	targetNamespace string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	return sl.Render(difference, snapshot, snapshot, targetNamespace, options)
}

func (d Dialect) RenderWithActual(difference model.Difference, desired, actual model.SchemaSnapshot,
	targetNamespace string, options spi.RenderOptions) ([]model.PlannedChange, error) {
	return sl.Render(difference, desired, actual, targetNamespace, options)
}

func (Dialect) QuoteIdentifier(identifier string) (string, error) { return sl.Quote(identifier) }

func (Dialect) CoveredChildren(created model.Difference, desired model.SchemaSnapshot) []model.ObjectId {
	return sl.CoveredChildren(created, desired)
}
func (Dialect) DumpStatements(object model.SchemaObject) []string { return sl.DumpStatements(object) }
func (Dialect) NameScopes(id model.ObjectId) []string             { return sl.NameScopes(id) }

func (Dialect) ApprovalTarget(change model.PlannedChange) model.ObjectId {
	return sl.ApprovalTarget(change)
}

func (Dialect) CoveredByCompoundChange(change model.PlannedChange, desired, actual model.SchemaSnapshot) []model.ObjectId {
	return sl.CoveredByCompoundChange(change, desired, actual)
}

// ValidateApplied checks the foreign keys once: a parent key and the foreign
// keys onto it may change in separate rebuilds.
func (Dialect) ValidateApplied(ctx context.Context, conn spi.Conn, applied []model.PlannedChange, targetNamespace string) error {
	if !slices.ContainsFunc(applied, sl.IsRebuild) {
		return nil
	}
	rows, err := conn.QueryContext(ctx, "PRAGMA "+sl.QuoteIdentifier(targetNamespace)+".foreign_key_check")
	if err != nil {
		return fmt.Errorf("PRAGMA foreign_key_check in namespace %s failed: %w", targetNamespace, err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count > 0 {
		return &sqliteValidationError{table: targetNamespace, violations: count}
	}
	return nil
}

type sqliteValidationError struct {
	table      string
	violations int
}

func (e *sqliteValidationError) Error() string {
	return "foreign_key_check(" + e.table + ") returned " + strconv.Itoa(e.violations) + " violation row(s)"
}

func (Dialect) RenderRename(from, to model.ObjectId, actual, desired model.SchemaSnapshot,
	targetNamespace string) ([]model.PlannedChange, error) {
	return sl.RenderRename(from, to, actual, desired, targetNamespace)
}

// --- database/sql session adapter -----------------------------------------
// database/sql transactions always use SQLite's deferred BEGIN, which prevents
// the dialect's required BEGIN IMMEDIATE. This adapter therefore implements the
// spi.Conn transaction surface with explicit transaction statements. It is
// standard-library only; users supply any SQLite database/sql driver.

type DB struct{ db *sql.DB }

func NewDB(db *sql.DB) spi.DB { return DB{db: db} }

func (d DB) Conn(ctx context.Context) (spi.Conn, error) {
	c, err := d.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return &Conn{conn: c, autoCommit: true}, nil
}

type Conn struct {
	conn       *sql.Conn
	autoCommit bool
	inTx       bool
	detach     []string
	suspended  *suspension
	closed     bool
}

// suspension records a run with foreign-key enforcement switched off.
type suspension struct {
	namespace    string
	changes      int64
	droppedTable bool
}

func NewConn(c *sql.Conn) spi.Conn { return &Conn{conn: c, autoCommit: true} }

func (c *Conn) ExecContext(ctx context.Context, q string, args ...any) (spi.Result, error) {
	c.trackBefore(q)
	r, err := c.conn.ExecContext(ctx, q, args...)
	c.trackAfter(q, err)
	return r, err
}
func (c *Conn) QueryContext(ctx context.Context, q string, args ...any) (spi.Rows, error) {
	c.trackBefore(q)
	r, err := c.conn.QueryContext(ctx, q, args...)
	c.trackAfter(q, err)
	return r, err
}
func (c *Conn) QueryRowContext(ctx context.Context, q string, args ...any) spi.Row {
	c.trackBefore(q)
	// Row hides statement errors until Scan; transaction tracking for BEGIN is
	// performed optimistically and corrected on the next explicit lifecycle call.
	c.trackAfter(q, nil)
	return c.conn.QueryRowContext(ctx, q, args...)
}

var dropTableRE = regexp.MustCompile(`(?i)\bDROP\s+TABLE\b`)

var beginImmediateRE = regexp.MustCompile(`^\s*BEGIN\s+IMMEDIATE\b`)

func (c *Conn) trackBefore(q string) {}
func (c *Conn) trackAfter(q string, err error) {
	u := strings.ToUpper(strings.TrimSpace(q))
	if c.suspended != nil && dropTableRE.MatchString(q) {
		c.suspended.droppedTable = true
	}
	if err == nil && beginImmediateRE.MatchString(q) {
		c.inTx = true
	}
	if err == nil && strings.HasPrefix(u, "SAVEPOINT") {
		c.inTx = true
	}
	if err == nil && (strings.HasPrefix(u, "COMMIT") || strings.HasPrefix(u, "ROLLBACK")) && !strings.Contains(u, "SAVEPOINT") {
		c.inTx = false
	}
}

func (c *Conn) Metadata(ctx context.Context) (spi.DatabaseMetadata, error) {
	return MetadataProbe(ctx, c)
}
func (c *Conn) AutoCommit() bool { return c.autoCommit }
func (c *Conn) SetAutoCommit(ctx context.Context, on bool) error {
	if on && !c.autoCommit && c.inTx {
		if err := c.Commit(ctx); err != nil {
			return err
		}
	}
	c.autoCommit = on
	return nil
}
func (c *Conn) Commit(ctx context.Context) error {
	if !c.inTx {
		if err := c.afterTransaction(ctx); err != nil {
			return err
		}
		return nil
	}
	if err := c.checkForeignKeys(ctx); err != nil {
		return err
	}
	_, err := c.conn.ExecContext(ctx, "COMMIT")
	if err == nil || strings.Contains(strings.ToLower(err.Error()), "no transaction is active") {
		c.inTx = false
		if err := c.afterTransaction(ctx); err != nil {
			return err
		}
		return nil
	}
	return err
}
func (c *Conn) Rollback(ctx context.Context) error {
	if !c.inTx {
		if err := c.afterTransaction(ctx); err != nil {
			return err
		}
		return nil
	}
	_, err := c.conn.ExecContext(ctx, "ROLLBACK")
	if err == nil || strings.Contains(strings.ToLower(err.Error()), "no transaction is active") {
		c.inTx = false
		if err := c.afterTransaction(ctx); err != nil {
			return err
		}
		return nil
	}
	return err
}
func (c *Conn) DeferDetach(namespace string) { c.detach = append(c.detach, namespace) }

// SuspendForeignKeys switches foreign-key enforcement off until the
// transaction the dialect is about to begin ends (SPEC.md D.3). It is a no-op
// when enforcement is already off.
func (c *Conn) SuspendForeignKeys(ctx context.Context, namespace string) error {
	enforced := 0
	if err := c.conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enforced); err != nil {
		return err
	}
	if c.suspended != nil || enforced != 1 {
		return nil
	}
	changes, err := c.totalChanges(ctx)
	if err != nil {
		return err
	}
	if _, err := c.conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	c.suspended = &suspension{namespace: namespace, changes: changes}
	return nil
}

func (c *Conn) totalChanges(ctx context.Context) (int64, error) {
	var n int64
	err := c.conn.QueryRowContext(ctx, "SELECT total_changes()").Scan(&n)
	return n, err
}

// checkForeignKeys stands in for the suspended enforcement: nothing orphaned
// is committed.
func (c *Conn) checkForeignKeys(ctx context.Context) error {
	if c.suspended == nil {
		return nil
	}
	if !c.suspended.droppedTable {
		changes, err := c.totalChanges(ctx)
		if err != nil || changes == c.suspended.changes {
			return err
		}
	}
	rows, err := c.conn.QueryContext(ctx,
		"PRAGMA "+sl.QuoteIdentifier(c.suspended.namespace)+".foreign_key_check")
	if err != nil {
		return fmt.Errorf("foreign key check before commit: %w", err)
	}
	defer rows.Close()
	count := 0
	var table, parent string
	for rows.Next() {
		if count++; count == 1 {
			var rowid, fkid any
			if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("foreign key check before commit found %d violation row(s); first: table %s references %s",
			count, table, parent)
	}
	return nil
}

// afterTransaction undoes what the run did to the connection outside its
// transaction: suspended enforcement and attached scratch schemas.
func (c *Conn) afterTransaction(ctx context.Context) error {
	var restoreErr error
	if c.suspended != nil {
		// the caller's context may be cancelled; the setting must not leak
		// into a pooled connection
		if _, restoreErr = c.conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON"); restoreErr == nil {
			c.suspended = nil
		}
	}
	if err := c.flushDetach(ctx); err != nil {
		return err
	}
	return restoreErr
}

func (c *Conn) flushDetach(ctx context.Context) error {
	if len(c.detach) == 0 {
		return nil
	}
	pending := c.detach
	c.detach = nil
	var first error
	for _, ns := range pending {
		if _, err := c.conn.ExecContext(ctx, "DETACH DATABASE "+sl.QuoteIdentifier(ns)); err != nil && first == nil {
			first = err
		}
	}
	return first
}
func (c *Conn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	if c.inTx {
		_, _ = c.conn.ExecContext(context.Background(), "ROLLBACK")
		c.inTx = false
	}
	flushErr := c.afterTransaction(context.Background())
	closeErr := c.conn.Close()
	if flushErr != nil {
		return flushErr
	}
	return closeErr
}
