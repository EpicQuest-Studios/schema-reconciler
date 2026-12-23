package pg

// pgproof.go — the copy that Prove runs a plan on (spec 5.9, A.8).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	core "github.com/EpicQuest-Studios/schema-reconciler/go/core"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// identityQuery: two connections with the same answer are connected to the same
// database.
const identityQuery = "SELECT extract(epoch FROM pg_postmaster_start_time())::text || '/' || oid," +
	" datname::text FROM pg_database WHERE datname = current_database()"

// contentQuery lists what a namespace holds, without what belongs to an
// extension or to another object.
const contentQuery = "SELECT pg_describe_object(d.classid, d.objid, 0)" +
	" FROM pg_depend d JOIN pg_namespace n ON n.oid = d.refobjid AND n.nspname = $1" +
	" WHERE d.refclassid = 'pg_namespace'::regclass" +
	" AND d.deptype = 'n'" +
	" AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = d.classid" +
	" AND e.objid = d.objid AND e.deptype = 'e')" +
	" ORDER BY d.classid <> 'pg_extension'::regclass, 1"

const storedColumnsQuery = "WITH RECURSIVE types AS (" +
	" SELECT a.attname, a.attnum, a.atttypid AS type FROM pg_attribute a" +
	" JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace" +
	" WHERE n.nspname = $1 AND c.relname = $2 AND a.attnum > 0" +
	" AND NOT a.attisdropped AND a.attgenerated = ''" +
	" UNION ALL SELECT s.attname, s.attnum, t.typbasetype FROM types s" +
	" JOIN pg_type t ON t.oid = s.type WHERE t.typtype = 'd')" +
	" SELECT attname::text, bool_or(type = 'numeric'::regtype)" +
	" FROM types GROUP BY attname, attnum ORDER BY attnum"

// CreateProof creates the empty namespace of a proof. duplicate recognises the
// error of a namespace that somebody else created in the meantime.
func CreateProof(ctx context.Context, conn spi.Conn, namespace string, target spi.Conn,
	duplicate func(error) bool) error {
	var here, database, there, ignored string
	if err := conn.QueryRowContext(ctx, identityQuery).Scan(&here, &database); err != nil {
		return err
	}
	if err := target.QueryRowContext(ctx, identityQuery).Scan(&there, &ignored); err != nil {
		return err
	}
	if here == there {
		return core.NewConfigurationError("the scratchDataSource points to the same database as the" +
			" target; prove() needs a separate one")
	}
	quoted, err := Quote(namespace)
	if err != nil {
		return err
	}
	if err := refuseExisting(ctx, conn, database, namespace, quoted); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CREATE SCHEMA "+quoted); err != nil {
		if duplicate(err) {
			return core.NewConfigurationErrorf("another proof is using the schema %s of scratch database '%s'",
				quoted, database).WithCause(err)
		}
		return err
	}
	// a script cannot declare it, so the dump leaves it out; every public schema has one
	var comment sql.NullString
	if err := target.QueryRowContext(ctx, "SELECT obj_description(oid, 'pg_namespace')"+
		" FROM pg_namespace WHERE nspname = $1", namespace).Scan(&comment); err != nil || !comment.Valid {
		return err
	}
	var statement string
	if err := conn.QueryRowContext(ctx, "SELECT format('COMMENT ON SCHEMA %I IS %L', $1::text, $2::text)",
		namespace, comment.String).Scan(&statement); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, statement)
	return err
}

func refuseExisting(ctx context.Context, conn spi.Conn, database, namespace, quoted string) error {
	var exists bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)",
		namespace).Scan(&exists); err != nil || !exists {
		return err
	}
	rows, err := conn.QueryContext(ctx, contentQuery, namespace)
	if err != nil {
		return err
	}
	defer rows.Close()
	var content []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		content = append(content, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	has := "scratch database '" + database + "' already has "
	if len(content) == 0 {
		why := ""
		if namespace == "public" {
			why = ", which PostgreSQL creates in every new database"
		}
		return core.NewConfigurationError(has + "an empty schema " + quoted + why +
			". prove() creates the schema itself; remove it there once with DROP SCHEMA " + quoted + ";")
	}
	objects, more := "objects", ""
	if len(content) == 1 {
		objects = "object"
	}
	if len(content) > 3 {
		more = ", ..."
	}
	return core.NewConfigurationErrorf("%sa schema %s with %d %s (%s%s); prove() only works in a schema it created itself",
		has, quoted, len(content), objects, strings.Join(content[:min(3, len(content))], ", "), more)
}

// DropProof removes the namespace of a proof with everything in it.
func DropProof(ctx context.Context, conn spi.Conn, namespace string) error {
	quoted, err := Quote(namespace)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "DROP SCHEMA "+quoted+" CASCADE")
	return err
}

// ReadRows reads the stored columns of a table as text.
func ReadRows(ctx context.Context, conn spi.Conn, namespace string, table model.ObjectId) (spi.TableRows, error) {
	columns, selected, err := storedColumns(ctx, conn, namespace, table)
	if err != nil {
		return spi.TableRows{}, err
	}
	quotedNamespace, err := Quote(namespace)
	if err != nil {
		return spi.TableRows{}, err
	}
	quotedTable, err := Quote(table.Name)
	if err != nil {
		return spi.TableRows{}, err
	}
	// a policy must hide no row without saying so
	if _, err := conn.ExecContext(ctx, "SET LOCAL row_security = off"); err != nil {
		return spi.TableRows{}, err
	}
	rows, err := conn.QueryContext(ctx, "SELECT "+strings.Join(selected, ", ")+
		" FROM "+quotedNamespace+"."+quotedTable)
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

func storedColumns(ctx context.Context, conn spi.Conn, namespace string,
	table model.ObjectId) (names, selected []string, err error) {
	rows, err := conn.QueryContext(ctx, storedColumnsQuery, namespace, table.Name)
	if err != nil {
		return nil, nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var name string
		var numeric bool
		if err := rows.Scan(&name, &numeric); err != nil {
			return nil, nil, err
		}
		quoted, err := Quote(name)
		if err != nil {
			return nil, nil, err
		}
		text := "%s::text"
		if numeric {
			text = "trim_scale(%s)::text"
		}
		names = append(names, name)
		selected = append(selected, fmt.Sprintf(text, quoted))
	}
	return names, selected, rows.Err()
}
