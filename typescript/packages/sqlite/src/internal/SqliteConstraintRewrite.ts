import type { SqlConnection } from "@epicquest-studios/schema-reconciler-core";
import { anchoredCreateSql } from "./SqliteCatalog.ts";
import * as Sql from "./SqliteSql.ts";

/**
 * Scratch/test DDL helper for pre-SQLite constraint grammar. SQLite 3.53+
 * natively adds/drops only CHECK constraints; older constraint edits are
 * represented by rebuilding the table while copying all rows.
 */
export async function rebuildTableConstraint(connection: SqlConnection,
        namespace: string, table: string, dropConstraint: string | undefined,
        addConstraint: { name: string; clause: string } | undefined): Promise<void> {
    const qn = Sql.quoteIdentifier(namespace);
    const rows = await connection.query<{ sql: string }>(
            "SELECT sql FROM " + qn + ".sqlite_schema"
            + " WHERE type = 'table' AND name = " + Sql.stringLiteral(table));
    const original = rows[0]?.sql;
    if (original === undefined) {
        throw new Error("table " + table + " does not exist in " + namespace);
    }
    const dependents = await connection.query<{ type: string; sql: string }>(
            "SELECT type, sql FROM " + qn + ".sqlite_schema"
            + " WHERE tbl_name = " + Sql.stringLiteral(table)
            + " AND type IN ('index', 'trigger') AND sql IS NOT NULL ORDER BY rowid");
    const rewritten = mutateConstraint(original, dropConstraint, addConstraint);
    const temp = "__rcl_constraint_" + table;
    const createTemp = replaceTableName(rewritten,
            qn + "." + Sql.quoteIdentifier(temp));
    const qt = qn + "." + Sql.quoteIdentifier(table);
    await connection.execute(createTemp
            + "; INSERT INTO " + qn + "." + Sql.quoteIdentifier(temp)
            + " SELECT * FROM " + qt
            + "; DROP TABLE " + qt
            + "; ALTER TABLE " + qn + "." + Sql.quoteIdentifier(temp)
            + " RENAME TO " + Sql.quoteIdentifier(table));
    for (const dependent of dependents) {
        const anchored = anchoredCreateSql(
                Sql.normalizePreserveCase(dependent.sql, namespace));
        await connection.execute(anchored.replaceAll("${namespace}", qn));
    }
}

function mutateConstraint(createSql: string, dropName: string | undefined,
        add: { name: string; clause: string } | undefined): string {
    const ts = Sql.tokens(createSql);
    const open = ts.findIndex(t => t.text === "(");
    if (open < 0) throw new Error("unparseable CREATE TABLE: " + createSql);
    let depth = 0;
    let close = -1;
    for (let i = open; i < ts.length; i++) {
        if (ts[i]!.text === "(") depth++;
        else if (ts[i]!.text === ")") {
            depth--;
            if (depth === 0) { close = i; break; }
        }
    }
    if (close < 0) throw new Error("unparseable CREATE TABLE: " + createSql);
    const inner = createSql.substring(ts[open]!.end, ts[close]!.start);
    const items = Sql.splitTopLevelCommas(inner)
            .filter(item => !isNamedConstraint(item, dropName));
    if (add !== undefined) {
        items.push("CONSTRAINT " + Sql.quoteIdentifier(add.name) + " " + add.clause);
    }
    return createSql.substring(0, ts[open]!.end) + items.join(", ")
            + createSql.substring(ts[close]!.start);
}

function isNamedConstraint(item: string, name: string | undefined): boolean {
    if (name === undefined) return false;
    const ts = Sql.tokens(item);
    return ts[0]?.upper === "CONSTRAINT" && ts[1] !== undefined
            && Sql.unquoteIdentifier(ts[1].text).toUpperCase() === name.toUpperCase();
}

function replaceTableName(createSql: string, qualifiedName: string): string {
    const ts = Sql.tokens(createSql);
    const objectIndex = ts[1]?.upper === "TABLE" ? 1 : 2;
    const token = Sql.objectNameToken(ts, objectIndex);
    if (token === undefined) throw new Error("unparseable CREATE TABLE: " + createSql);
    return Sql.replaceToken(createSql, token, qualifiedName);
}
