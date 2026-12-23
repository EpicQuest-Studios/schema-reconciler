package studio.epicquest.schema.reconciler.postgresql.internal;

import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Statement;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.stream.Collectors;
import studio.epicquest.schema.reconciler.ConfigurationException;
import studio.epicquest.schema.reconciler.model.ObjectId;

/** The copy that {@code prove()} runs a plan on (spec 5.9, A.8). */
public final class PgProof {

    /** Two connections with the same id are connected to the same database. */
    private static final String IDENTITY = "SELECT extract(epoch FROM pg_postmaster_start_time())::text"
            + " || '/' || oid, datname FROM pg_database WHERE datname = current_database()";

    /** What a namespace holds, without what belongs to an extension or to another object. */
    private static final String CONTENT = "SELECT pg_describe_object(d.classid, d.objid, 0) AS name"
            + " FROM pg_depend d"
            + " WHERE d.refclassid = 'pg_namespace'::regclass AND d.refobjid = ?::text::oid"
            + " AND d.deptype = 'n'"
            + " AND NOT EXISTS (SELECT 1 FROM pg_depend e WHERE e.classid = d.classid"
            + " AND e.objid = d.objid AND e.deptype = 'e')"
            + " ORDER BY d.classid <> 'pg_extension'::regclass, 1";

    private static final String COLUMNS = "WITH RECURSIVE types AS ("
            + " SELECT a.attname, a.attnum, a.atttypid AS type FROM pg_attribute a"
            + " JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace"
            + " WHERE n.nspname = ? AND c.relname = ? AND a.attnum > 0"
            + " AND NOT a.attisdropped AND a.attgenerated = ''"
            + " UNION ALL SELECT s.attname, s.attnum, t.typbasetype FROM types s"
            + " JOIN pg_type t ON t.oid = s.type WHERE t.typtype = 'd')"
            + " SELECT attname AS name, bool_or(type = 'numeric'::regtype) AS is_numeric"
            + " FROM types GROUP BY attname, attnum ORDER BY attnum";

    private PgProof() {
    }

    public static void create(Connection connection, String namespace, Connection target)
            throws SQLException {
        final var here = rows(connection, IDENTITY).getFirst();
        if (here.getFirst().equals(rows(target, IDENTITY).getFirst().getFirst())) {
            throw new ConfigurationException("the scratchDataSource points to the same database as the"
                    + " target; prove() needs a separate one");
        }
        final var database = "scratch database '" + here.get(1) + "' already has ";
        final var quoted = PgIdentifiers.quote(namespace);
        final var existing = rows(connection,
                "SELECT oid::text FROM pg_namespace WHERE nspname = ?", namespace);
        if (!existing.isEmpty()) {
            final var content = rows(connection, CONTENT, existing.getFirst().getFirst());
            if (content.isEmpty()) {
                throw new ConfigurationException(database + "an empty schema " + quoted
                        + (namespace.equals("public") ? ", which PostgreSQL creates in every new database" : "")
                        + ". prove() creates the schema itself; remove it there once with DROP SCHEMA "
                        + quoted + ";");
            }
            throw new ConfigurationException(database + "a schema " + quoted + " with "
                    + content.size() + (content.size() == 1 ? " object (" : " objects (")
                    + content.stream().limit(3).map(List::getFirst).collect(Collectors.joining(", "))
                    + (content.size() > 3 ? ", ..." : "")
                    + "); prove() only works in a schema it created itself");
        }
        try {
            execute(connection, "CREATE SCHEMA " + quoted);
        } catch (SQLException e) {
            if ("42P06".equals(e.getSQLState()) || "23505".equals(e.getSQLState())) {
                throw new ConfigurationException("another proof is using the schema " + quoted
                        + " of scratch database '" + here.get(1) + "'", e);
            }
            throw e;
        }
        // a script cannot declare it, so the dump leaves it out; every public schema has one
        final var comment = rows(target, "SELECT obj_description(oid, 'pg_namespace')"
                + " FROM pg_namespace WHERE nspname = ?", namespace);
        if (!comment.isEmpty() && comment.getFirst().getFirst() != null) {
            execute(connection, rows(connection, "SELECT format('COMMENT ON SCHEMA %I IS %L',"
                    + " ?::text, ?::text)", namespace, comment.getFirst().getFirst())
                    .getFirst().getFirst());
        }
    }

    public static void drop(Connection connection, String namespace) throws SQLException {
        execute(connection, "DROP SCHEMA " + PgIdentifiers.quote(namespace) + " CASCADE");
    }

    public static List<Map<String, String>> readRows(Connection connection, String namespace,
                                                     ObjectId table) throws SQLException {
        final var columns = rows(connection, COLUMNS, namespace, table.name());
        // a policy must hide no row without saying so
        execute(connection, "SET LOCAL row_security = off");
        // one array: a table may have more columns than a result, and none at all
        final var sql = "SELECT ARRAY[" + columns.stream().map(column -> {
            final var name = PgIdentifiers.quote(column.getFirst());
            return column.get(1).equals("t") ? "trim_scale(" + name + ")::text" : name + "::text";
        }).collect(Collectors.joining(", ")) + "]::text[] FROM "
                + PgIdentifiers.quote(namespace) + "." + PgIdentifiers.quote(table.name());
        final var rows = new ArrayList<Map<String, String>>();
        try (Statement s = connection.createStatement(); ResultSet rs = s.executeQuery(sql)) {
            while (rs.next()) {
                final var values = (String[]) rs.getArray(1).getArray();
                final var row = new LinkedHashMap<String, String>();
                for (var i = 0; i < columns.size(); i++) {
                    row.put(columns.get(i).getFirst(), values[i]);
                }
                rows.add(row);
            }
        }
        return rows;
    }

    private static void execute(Connection connection, String sql) throws SQLException {
        try (Statement s = connection.createStatement()) {
            s.execute(sql);
        }
    }

    private static List<List<String>> rows(Connection connection, String sql, String... parameters)
            throws SQLException {
        try (PreparedStatement ps = connection.prepareStatement(sql)) {
            for (var i = 0; i < parameters.length; i++) {
                ps.setString(i + 1, parameters[i]);
            }
            final var rows = new ArrayList<List<String>>();
            try (ResultSet rs = ps.executeQuery()) {
                while (rs.next()) {
                    final var row = new ArrayList<String>();
                    for (var i = 1; i <= rs.getMetaData().getColumnCount(); i++) {
                        row.add(rs.getString(i));
                    }
                    rows.add(row);
                }
            }
            return rows;
        }
    }
}
