package sl

// slproof.go — the copy that Prove runs a plan on (spec 5.9, D.7).

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// CreateProof takes the empty namespace of a proof. busy recognises the error
// of a database that another connection writes to.
func CreateProof(ctx context.Context, conn spi.Conn, namespace string, target spi.Conn,
	busy func(error) bool) error {
	file, attached, err := fileOf(ctx, conn, namespace)
	if err != nil {
		return err
	}
	if file != "" {
		targetFile, _, err := fileOf(ctx, target, namespace)
		if err != nil {
			return err
		}
		if file == targetFile {
			return core.NewConfigurationError("the scratchDataSource points to the same database as the" +
				" target; prove() needs a separate one")
		}
	}
	// two proofs in one file: the second waits here and then finds the first one's tables
	if err := beginWithin(ctx, conn, 1000); err != nil {
		if !busy(err) {
			return err
		}
		return core.NewConfigurationError("the scratch database is in use by another connection").WithCause(err)
	}
	if !attached {
		_, err := conn.ExecContext(ctx, "ATTACH DATABASE ':memory:' AS "+QuoteIdentifier(namespace))
		return err
	}
	content, err := entries(ctx, conn, namespace)
	if err != nil || len(content) == 0 {
		return err
	}
	var names []string
	for _, e := range content[:min(3, len(content))] {
		names = append(names, e.kind+" "+e.name)
	}
	objects, more := " objects (", ""
	if len(content) == 1 {
		objects = " object ("
	}
	if len(content) > 3 {
		more = ", ..."
	}
	return core.NewConfigurationError("the scratch database already holds " + strconv.Itoa(len(content)) +
		objects + strings.Join(names, ", ") + more + "); prove() needs an empty one")
}

func beginWithin(ctx context.Context, conn spi.Conn, millis int) (err error) {
	previous := 0
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&previous); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = "+strconv.Itoa(millis)); err != nil {
		return err
	}
	// restoring the timeout must not mask the result
	defer conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA busy_timeout = "+strconv.Itoa(previous))
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	return err
}

// DropProof empties the namespace: the database itself belongs to the caller.
func DropProof(ctx context.Context, conn spi.Conn, namespace string) error {
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	// a virtual table takes its internal tables along, and a table its triggers
	for _, kind := range []string{"view", "trigger", "virtual", "table"} {
		content, err := entries(ctx, conn, namespace)
		if err != nil {
			return err
		}
		for _, e := range content {
			if e.kind != kind {
				continue
			}
			object := strings.ToUpper(kind)
			if kind == "virtual" {
				object = "TABLE"
			}
			if _, err := conn.ExecContext(ctx, "DROP "+object+" "+QuoteIdentifier(namespace)+"."+
				QuoteIdentifier(e.name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// ReadRows reads the stored columns of a table as text.
func ReadRows(ctx context.Context, conn spi.Conn, namespace string, table model.ObjectId) (spi.TableRows, error) {
	ns := QuoteIdentifier(namespace)
	columns, err := storedColumns(ctx, conn, "PRAGMA "+ns+".table_xinfo("+StringLiteral(table.Name)+")")
	if err != nil {
		return spi.TableRows{}, err
	}
	selected := make([]string, len(columns))
	for i, name := range columns {
		column := QuoteIdentifier(name)
		selected[i] = "CASE typeof(" + column + ") WHEN 'blob' THEN 'x''' || hex(" + column +
			") || '''' ELSE CAST(" + column + " AS TEXT) END"
	}
	rows, err := conn.QueryContext(ctx, "SELECT "+strings.Join(selected, ", ")+" FROM "+ns+"."+
		QuoteIdentifier(table.Name))
	if err != nil {
		return spi.TableRows{}, err
	}
	defer rows.Close()
	out := spi.TableRows{Columns: columns}
	for rows.Next() {
		values := make([]*string, len(columns))
		into := make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			return spi.TableRows{}, err
		}
		out.Rows = append(out.Rows, values)
	}
	return out, rows.Err()
}

func storedColumns(ctx context.Context, conn spi.Conn, pragma string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, pragma)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var cid, notNull, pk, hidden int
		var name string
		var declared, fallback any
		if err := rows.Scan(&cid, &name, &declared, &notNull, &fallback, &pk, &hidden); err != nil {
			return nil, err
		}
		if hidden == 0 {
			columns = append(columns, name)
		}
	}
	return columns, rows.Err()
}

// fileOf is the file of an attached database: empty when it is in memory.
func fileOf(ctx context.Context, conn spi.Conn, namespace string) (file string, attached bool, err error) {
	rows, err := conn.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var name string
		var path sql.NullString
		if err := rows.Scan(&seq, &name, &path); err != nil {
			return "", false, err
		}
		if lowerASCII(name) == lowerASCII(namespace) {
			file, attached = path.String, true
		}
	}
	return file, attached, rows.Err()
}

type entry struct{ kind, name string }

func entries(ctx context.Context, conn spi.Conn, namespace string) ([]entry, error) {
	rows, err := conn.QueryContext(ctx, "SELECT CASE WHEN sql LIKE 'CREATE VIRTUAL%' THEN 'virtual'"+
		" ELSE type END, name FROM "+QuoteIdentifier(namespace)+".sqlite_schema"+
		" WHERE substr(name, 1, 7) <> 'sqlite_' ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.kind, &e.name); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
