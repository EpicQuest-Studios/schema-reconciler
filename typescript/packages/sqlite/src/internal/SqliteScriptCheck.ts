import { DesiredStateException } from "@epicquest-studios/schema-reconciler-core";
import * as Sql from "./SqliteSql.ts";

const FORBIDDEN = new Set([
    "ATTACH", "DETACH", "VACUUM", "REINDEX", "BEGIN", "COMMIT", "END",
    "ROLLBACK", "SAVEPOINT", "RELEASE", "PRAGMA", "ANALYZE"]);

/** Frozen best-effort lexical guard for desired scripts (SPEC Appendix D.5). */
export function check(script: string, scratchNamespace: string): void {
    for (const statement of Sql.splitStatements(script)) {
        const ts = statement.tokens;
        const first = ts[0]?.upper ?? "";
        if (FORBIDDEN.has(first)) {
            throw new DesiredStateException("the desired script contains forbidden SQLite statement "
                    + first + " at offset " + statement.offset);
        }
        if (first === "CREATE" && (ts[1]?.upper === "TEMP" || ts[1]?.upper === "TEMPORARY")) {
            throw new DesiredStateException("the desired script creates a temporary SQLite object"
                    + " at offset " + statement.offset);
        }
        if (first === "CREATE" || first === "ALTER" || first === "DROP") {
            checkQualification(statement.text, ts, scratchNamespace, statement.offset);
        }
    }
}

function checkQualification(sql: string, ts: readonly Sql.SqlToken[],
        scratch: string, offset: number): void {
    const idx = objectWordIndex(ts);
    if (idx < 0) return;
    const object = Sql.objectNameToken(ts, idx);
    if (object === undefined) return;
    const objectIdx = ts.indexOf(object);
    if (objectIdx >= 2 && ts[objectIdx - 1]?.text === ".") {
        const schema = Sql.unquoteIdentifier(ts[objectIdx - 2]!.text);
        if (schema.toUpperCase() !== scratch.toUpperCase()) {
            throw new DesiredStateException("the desired script targets schema '" + schema
                    + "' instead of the scratch namespace at offset " + offset);
        }
    }
    // ANALYZE/comment-like objectless forms are left to SQLite; CREATE/DROP/ALTER
    // shapes this guard cannot classify are therefore still validated by the engine.
    void sql;
}

function objectWordIndex(ts: readonly Sql.SqlToken[]): number {
    if (ts[0]?.upper === "ALTER") return ts[1]?.upper === "TABLE" ? 1 : -1;
    if (ts[0]?.upper === "DROP") {
        return ["TABLE", "INDEX", "VIEW", "TRIGGER"].includes(ts[1]?.upper ?? "") ? 1 : -1;
    }
    if (ts[0]?.upper !== "CREATE") return -1;
    let i = 1;
    if (ts[i]?.upper === "UNIQUE") i++;
    if (ts[i]?.upper === "VIRTUAL") i++;
    return ["TABLE", "INDEX", "VIEW", "TRIGGER"].includes(ts[i]?.upper ?? "") ? i : -1;
}

/**
 * Anchors unqualified object-creating/altering DDL to the scratch schema.
 * References inside the created object remain schema-local under SQLite's rules.
 */
export function anchorScript(script: string, scratchNamespace: string): string {
    const edits: { position: number; text: string }[] = [];
    for (const st of Sql.splitStatements(script)) {
        const idx = objectWordIndex(st.tokens);
        if (idx < 0) continue;
        const name = Sql.objectNameToken(st.tokens, idx);
        if (name !== undefined && !Sql.objectNameQualified(st.tokens, name)) {
            edits.push({ position: name.start,
                text: Sql.quoteIdentifier(scratchNamespace) + "." });
        }
    }
    let out = script;
    for (const edit of edits.sort((a, b) => b.position - a.position)) {
        out = out.substring(0, edit.position) + edit.text + out.substring(edit.position);
    }
    return out;
}
