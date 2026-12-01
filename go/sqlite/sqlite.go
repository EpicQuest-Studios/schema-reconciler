// Package sqlite implements the SQLite dialect of the schema reconciler.
package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"regexp"
	"strconv"
	"strings"
	"time"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
	"github.com/EpicQuest-Studios/schema-reconciler/go/sqlite/internal/sl"
)

// Dialect is the SQLite dialect (SPEC.md appendix D).
type Dialect struct{}

var (
	_ spi.Dialect         = Dialect{}
	_ spi.ActualRenderer  = Dialect{}
	_ spi.ChildrenCoverer = Dialect{}
	_ spi.StatementDumper = Dialect{}
	_ spi.NameScoper      = Dialect{}
)

func init() { core.RegisterDialect(Dialect{}) }

// New returns the SQLite dialect.
func New() Dialect { return Dialect{} }

func (Dialect) ID() string { return "sqlite" }

func (Dialect) Supports(meta spi.DatabaseMetadata) bool {
	return strings.EqualFold(meta.DatabaseProductName, "sqlite") && meta.DatabaseMajorVersion >= 3
}

func (Dialect) Capabilities() spi.DialectCapabilities {
	return spi.NewDialectCapabilities(true, false,
		model.KindTable, model.KindColumn, model.KindPrimaryKey, model.KindUnique,
		model.KindForeignKey, model.KindCheck, model.KindIndex, model.KindView, model.KindTrigger)
}

// MetadataProbe queries SELECT sqlite_version().
func MetadataProbe(ctx context.Context, conn spi.Executor) (spi.DatabaseMetadata, error) {
	var version string
	if err := conn.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&version); err != nil {
		return spi.DatabaseMetadata{}, err
	}
	major := 0
	parts := strings.Split(version, ".")
	if len(parts) > 0 {
		major, _ = strconv.Atoi(parts[0])
	}
	return spi.DatabaseMetadata{DatabaseProductName: "SQLite", DatabaseMajorVersion: major}, nil
}

func sqliteBusy(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToUpper(err.Error())
	return strings.Contains(s, "SQLITE_BUSY") || strings.Contains(s, "SQLITE_LOCKED") ||
		strings.Contains(s, "IS LOCKED")
}

func (Dialect) AcquireLock(ctx context.Context, conn spi.Conn, namespace string, timeout time.Duration) error {
	if timeout < 0 {
		timeout = 0
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.FormatInt(timeout.Milliseconds(), 10)); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout + 250*time.Millisecond)
	for {
		_, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE")
		if err == nil {
			return nil
		}
		if !sqliteBusy(err) || time.Now().After(deadline) {
			if sqliteBusy(err) {
				return core.NewLockTimeoutErrorf("timeout acquiring SQLite write lock on namespace %s", namespace).WithCause(err)
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (Dialect) ReleaseLock(ctx context.Context, conn spi.Conn, namespace string) error { return nil }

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
		if d, ok := conn.(deferredDetacher); ok {
			d.DeferDetach(scratchNamespace)
		}
	}
	return nil
}

func (Dialect) ExecuteScript(ctx context.Context, conn spi.Conn, script, scratchNamespace string) error {
	statements, err := sl.AnchorScript(script, scratchNamespace)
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
	return ok && (!m.Add || !strings.Contains(strings.ToUpper(m.Definition), "CHECK"))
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
	closed     bool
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

var beginImmediateRE = regexp.MustCompile(`^\s*BEGIN\s+IMMEDIATE\b`)

func (c *Conn) trackBefore(q string) {}
func (c *Conn) trackAfter(q string, err error) {
	u := strings.ToUpper(strings.TrimSpace(q))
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
		c.flushDetach(ctx)
		return nil
	}
	_, err := c.conn.ExecContext(ctx, "COMMIT")
	if err == nil || strings.Contains(strings.ToLower(err.Error()), "no transaction is active") {
		c.inTx = false
		c.flushDetach(ctx)
		return nil
	}
	return err
}
func (c *Conn) Rollback(ctx context.Context) error {
	if !c.inTx {
		c.flushDetach(ctx)
		return nil
	}
	_, err := c.conn.ExecContext(ctx, "ROLLBACK")
	if err == nil || strings.Contains(strings.ToLower(err.Error()), "no transaction is active") {
		c.inTx = false
		c.flushDetach(ctx)
		return nil
	}
	return err
}
func (c *Conn) DeferDetach(namespace string) { c.detach = append(c.detach, namespace) }
func (c *Conn) flushDetach(ctx context.Context) {
	if len(c.detach) == 0 {
		return
	}
	pending := c.detach
	c.detach = nil
	for _, ns := range pending {
		_, _ = c.conn.ExecContext(ctx, "DETACH DATABASE "+sl.QuoteIdentifier(ns))
	}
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
	c.flushDetach(context.Background())
	return c.conn.Close()
}
