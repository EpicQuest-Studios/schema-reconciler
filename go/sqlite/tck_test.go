package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
	sqlite "github.com/EpicQuest-Studios/schema-reconciler/go/sqlite"
	"github.com/EpicQuest-Studios/schema-reconciler/go/sqlite/internal/sl"
	"github.com/EpicQuest-Studios/schema-reconciler/go/tck"
	_ "modernc.org/sqlite"
)

type nsRegistry struct {
	dir     string
	seq     atomic.Uint64
	paths   map[string]string
	current atomic.Value
}

func newRegistry(t *testing.T) *nsRegistry {
	return &nsRegistry{dir: t.TempDir(), paths: map[string]string{}}
}
func (r *nsRegistry) create() (string, error) {
	n := r.seq.Add(1)
	name := fmt.Sprintf("tck_%d", n)
	path := filepath.Join(r.dir, name+".db")
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	f.Close()
	r.paths[name] = path
	r.current.Store(name)
	return name, nil
}
func (r *nsRegistry) drop(ns string) error {
	delete(r.paths, ns)
	r.current.Store("")
	return os.Remove(filepath.Join(r.dir, ns+".db"))
}

type sqliteTestDB struct {
	base *sql.DB
	reg  *nsRegistry
}

func (d sqliteTestDB) Conn(ctx context.Context) (spi.Conn, error) {
	raw, err := d.base.Conn(ctx)
	if err != nil {
		return nil, err
	}
	attached := map[string]bool{}
	if rows, err := raw.QueryContext(ctx, "PRAGMA database_list"); err == nil {
		for rows.Next() {
			var seq int
			var name, file string
			if rows.Scan(&seq, &name, &file) == nil {
				attached[name] = true
			}
		}
		rows.Close()
	}
	current, _ := d.reg.current.Load().(string)
	for name := range attached {
		if name != "main" && name != current {
			_, _ = raw.ExecContext(ctx, "DETACH DATABASE "+sl.QuoteIdentifier(name))
		}
	}
	if current != "" && !attached[current] {
		// ATTACH reads the file, which another run may be committing
		if err := execRaw(ctx, raw, "PRAGMA busy_timeout = 5000"); err != nil {
			raw.Close()
			return nil, err
		}
		if _, err := raw.ExecContext(ctx, "ATTACH DATABASE "+sl.StringLiteral(d.reg.paths[current])+" AS "+sl.QuoteIdentifier(current)); err != nil {
			raw.Close()
			return nil, err
		}
		if err := execRaw(ctx, raw, "PRAGMA busy_timeout = 0"); err != nil {
			raw.Close()
			return nil, err
		}
	}
	return sqlite.NewConn(raw), nil
}

// proofTestDB has a second file per namespace, so that what a proof leaves
// behind would be found.
type proofTestDB struct {
	base *sql.DB
	reg  *nsRegistry
}

func (d proofTestDB) Conn(ctx context.Context) (spi.Conn, error) {
	raw, err := d.base.Conn(ctx)
	if err != nil {
		return nil, err
	}
	conn := sqlite.NewConn(raw)
	var attached []string
	rows, err := raw.QueryContext(ctx, "SELECT name FROM pragma_database_list WHERE name NOT IN ('main', 'temp')")
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, errors.Join(err, rows.Close(), conn.Close())
		}
		attached = append(attached, name)
	}
	rows.Close()
	for _, name := range attached {
		if err := execRaw(ctx, raw, "DETACH DATABASE "+sl.QuoteIdentifier(name)); err != nil {
			return nil, errors.Join(err, conn.Close())
		}
	}
	current, _ := d.reg.current.Load().(string)
	if err := execRaw(ctx, raw, "ATTACH DATABASE "+sl.StringLiteral(filepath.Join(d.reg.dir, current+".proof.db"))+
		" AS "+sl.QuoteIdentifier(current)); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return conn, nil
}

func execRaw(ctx context.Context, c *sql.Conn, statement string) error {
	_, err := c.ExecContext(ctx, statement)
	return err
}

func openBase(t *testing.T) *sql.DB {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "main.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func execAll(ctx context.Context, c spi.Conn, statements ...string) error {
	for _, q := range statements {
		if _, err := c.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

var createIndexRE = regexp.MustCompile(`(?is)^\s*CREATE\s+(UNIQUE\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?([^\s(]+)\s+ON\s+"([^"]+)"\."([^"]+)"`)
var dropTriggerRE = regexp.MustCompile(`(?is)^\s*DROP\s+TRIGGER\s+(?:IF\s+EXISTS\s+)?([^\s]+)\s+ON\s+`)
var createOrReplaceViewRE = regexp.MustCompile(`(?is)^\s*CREATE\s+OR\s+REPLACE\s+VIEW\s+`)

func executeDDL(ctx context.Context, c spi.Conn, q string) error {
	q = strings.TrimSpace(q)
	if sl.IsConstraintMutation(q) {
		mut, _ := sl.ParseConstraintMutation(q)
		nativeCheck := mut.Add && strings.Contains(strings.ToUpper(mut.Definition), "CHECK") && sl.Alter353Runtime()
		if !nativeCheck {
			ns := namespaceOfMutation(q)
			return sl.ApplyConstraintMutation(ctx, c, ns, q)
		}
	}
	if dropTriggerRE.MatchString(q) {
		name := dropTriggerRE.FindStringSubmatch(q)[1]
		// The TCK writes PostgreSQL's DROP TRIGGER name ON table form.
		parts := strings.Split(q, " ")
		_ = parts
		// Extract the namespace from the qualified table at the end.
		var ns string
		if m := regexp.MustCompile(`"([^"]+)"\."[^"]+"`).FindStringSubmatch(q); len(m) > 1 {
			ns = m[1]
		}
		if ns == "" {
			ns = "main"
		}
		_, err := c.ExecContext(ctx, "DROP TRIGGER "+sl.QuoteIdentifier(ns)+"."+sl.QuoteIdentifier(strings.Trim(name, "\"")))
		return err
	}
	if createOrReplaceViewRE.MatchString(q) {
		rest := createOrReplaceViewRE.ReplaceAllString(q, "")
		name := strings.Split(rest, " ")[0]
		if err := execAll(ctx, c, "DROP VIEW IF EXISTS "+name); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, createOrReplaceViewRE.ReplaceAllString(q, "CREATE VIEW "))
		return err
	}
	if m := createIndexRE.FindStringSubmatch(q); len(m) > 0 {
		// SQLite qualifies the index name, never the target table.
		idx := strings.Trim(m[2], "\"")
		ns, table := m[3], m[4]
		pos := strings.Index(strings.ToUpper(q), " ON ")
		tail := q[pos+4:]
		// replace qualified table with unqualified table
		tail = strings.Replace(tail, sl.QuoteIdentifier(ns)+"."+sl.QuoteIdentifier(table), sl.QuoteIdentifier(table), 1)
		uniq := ""
		if strings.TrimSpace(m[1]) != "" {
			uniq = "UNIQUE "
		}
		_, err := c.ExecContext(ctx, "CREATE "+uniq+"INDEX "+sl.QuoteIdentifier(ns)+"."+sl.QuoteIdentifier(idx)+" ON "+tail)
		return err
	}
	_, err := c.ExecContext(ctx, q)
	return err
}

func namespaceOfMutation(q string) string {
	if m := regexp.MustCompile(`(?is)ALTER\s+TABLE\s+"([^"]+)"\."`).FindStringSubmatch(q); len(m) > 1 {
		return m[1]
	}
	return "main"
}
func sqlTextPlaceholder(q string) string { return q }

func TestSQLiteConformance(t *testing.T) {
	reg := newRegistry(t)
	base := openBase(t)
	scratchBase := openBase(t)
	ds := sqliteTestDB{base: base, reg: reg}
	scratch := sqliteTestDB{base: scratchBase, reg: reg}
	proof := proofTestDB{base: openBase(t), reg: reg}
	tck.RunConformanceSuite(t, tck.Hooks{
		DataSource:        func() spi.DB { return ds },
		Dialect:           func() spi.Dialect { return sqlite.New() },
		CreateNamespace:   func(ctx context.Context) (string, error) { return reg.create() },
		DropNamespace:     func(ctx context.Context, ns string) error { return reg.drop(ns) },
		ScratchDataSource: func() spi.DB { return scratch },
		ProofDataSource:   func() spi.DB { return proof },
		CloneFixtures: func() []tck.CloneFixture {
			var fixtures []tck.CloneFixture
			for _, name := range []string{"clone/sqlite.sql", "fingerprint/sqlite-schema.sql"} {
				fixtures = append(fixtures, tck.CloneFixture{Name: name, Load: func(ctx context.Context, ns string) error {
					script, err := os.ReadFile(filepath.Join("..", "..", "java", "fixtures", name))
					if err != nil {
						return err
					}
					db, err := sql.Open("sqlite", reg.paths[ns])
					if err != nil {
						return err
					}
					defer db.Close()
					_, err = db.ExecContext(ctx, strings.ReplaceAll(string(script), "${namespace}.", ""))
					return err
				}})
			}
			return fixtures
		},
		AssertNoScratchNamespacesLeft: func(ctx context.Context) error {
			c, err := ds.Conn(ctx)
			if err != nil {
				return err
			}
			defer c.Close()
			rows, err := c.QueryContext(ctx, "PRAGMA database_list")
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var seq int
				var name, file string
				if err := rows.Scan(&seq, &name, &file); err != nil {
					return err
				}
				if strings.Contains(name, "__rcl_") {
					return fmt.Errorf("scratch namespace left: %s", name)
				}
			}
			return rows.Err()
		},
		AssertCleanSession: func(ctx context.Context) error {
			c, err := ds.Conn(ctx)
			if err != nil {
				return err
			}
			defer c.Close()
			if err := c.SetAutoCommit(ctx, false); err != nil {
				return err
			}
			if err := sqlite.New().AcquireLock(ctx, c, "main", 0); err != nil {
				return err
			}
			return c.Rollback(ctx)
		},
		IsScratchBoundary: func(sql string) bool {
			u := strings.ToUpper(sql)
			return strings.Contains(u, "SAVEPOINT RCL_SCRATCH") || strings.Contains(u, "__RCL_")
		},
		IsScratchEnd: func(sql string) bool {
			return strings.Contains(strings.ToUpper(sql), "ROLLBACK TO SAVEPOINT RCL_SCRATCH")
		},
		UnsupportedScript: func() *tck.UnsupportedScript {
			return &tck.UnsupportedScript{
				Script:        "CREATE VIRTUAL TABLE unsupported_i USING fts5(x); CREATE VIEW dependent_v AS SELECT x FROM unsupported_i",
				DependentName: "dependent_v"}
		},
		UnsupportedCategory:             func() string { return "virtual" },
		UnsupportedCategories:           func() []string { return []string{"virtual", "shadow"} },
		AtomicConstraintRebuild:         func() bool { return true },
		ColumnDefaultRebuildDestructive: func() bool { return true },
		ColumnAlterSupported:            func() bool { return true },
		SerialColumnDdl:                 func() string { return "INTEGER PRIMARY KEY AUTOINCREMENT" },
		ExecuteDdl:                      executeDDL,
		TriggerScript: func() string {
			return "CREATE TABLE users (id bigint, name text);\nCREATE TRIGGER users_bump BEFORE INSERT ON users BEGIN SELECT 1; END"
		},
	})
}
