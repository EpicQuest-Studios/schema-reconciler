import { ObjectId, ObjectKind, renamedId } from "@epicquest-studios/schema-reconciler-core";
import type { RenameHint, SchemaSnapshot } from "@epicquest-studios/schema-reconciler-core";
import * as PgIdentifiers from "./PgIdentifiers.ts";

const TOKENS = /"(?:[^"]|"")*"|'(?:[^']|'')*'|\$\{namespace\}|[\p{L}_][\p{L}\p{N}_$]*|[()]/gu;
const INDEX_HEADER =
        /^(CREATE (?:UNIQUE )?INDEX )(?:"(?:[^"]|"")*"|[^\s"]+)( ON (?:ONLY )?\$\{namespace\}\.)(?:"(?:[^"]|"")*"|[^\s"]+)( USING \S+ )/;

/**
 * What the renames make of an object's canonical definition `text`: PostgreSQL
 * stores columns and tables by number and prints their current names. `want` is
 * the desired definition; it shows how a new name is quoted.
 */
export function renamedDefinition(id: ObjectId, text: string, want: string,
        renames: readonly RenameHint[], desired: SchemaSnapshot): string {
    const spelled = (name: string) => {
        const quoted = PgIdentifiers.quote(name);
        return want.includes(quoted) ? quoted : name;
    };
    const columns = (table: string | undefined) => columnRenames(table, renames, desired);
    const within = (start: number, end: number, table: string | undefined) => text.substring(0, start)
            + withColumns(text.substring(start, end), columns(table), spelled) + text.substring(end);
    switch (id.kind) {
        case ObjectKind.TABLE:
        case ObjectKind.PARTITION: {
            const at = text.lastIndexOf(";partkey=");
            return at < 0 ? text : within(at + ";partkey=".length, text.length, id.name);
        }
        case ObjectKind.COLUMN: {
            const at = text.indexOf(";generated=");
            return at < 0 ? text // the expression follows "s:" or "v:"
                    : within(at + ";generated=s:".length, text.lastIndexOf(";storage="), id.parent);
        }
        case ObjectKind.INDEX: {
            const header = INDEX_HEADER.exec(text);
            return header === null ? text : header[1] + spelled(id.name) + header[2] + spelled(id.parent!) + header[3]
                    + withColumns(text.substring(header[0].length), columns(id.parent), spelled);
        }
        case ObjectKind.PRIMARY_KEY:
        case ObjectKind.UNIQUE:
        case ObjectKind.CHECK:
        case ObjectKind.EXCLUSION:
            return within(0, text.length, id.parent);
        case ObjectKind.FOREIGN_KEY: {
            const at = text.indexOf(") REFERENCES ") + ") REFERENCES ".length;
            const open = text.indexOf("(", at);
            const close = text.indexOf(")", open);
            const reference = /^(\$\{namespace\}\.)?("(?:[^"]|"")*"|[^\s".]+)$/.exec(text.substring(at, open));
            if (reference === null) {
                return within(0, at, id.parent); // a table of another schema
            }
            const table = renamedId(new ObjectId(ObjectKind.TABLE, unquoted(reference[2]!)), renames).name;
            return withColumns(text.substring(0, at), columns(id.parent), spelled)
                    + (reference[1] ?? "") + spelled(table)
                    + withColumns(text.substring(open, close), columns(table), spelled)
                    + withColumns(text.substring(close), columns(id.parent), spelled);
        }
        default:
            return text;
    }
}

/** The new names of a table's columns; a partition has those of its parent. */
function columnRenames(table: string | undefined, renames: readonly RenameHint[],
        desired: SchemaSnapshot): Map<string, string> {
    const out = new Map<string, string>();
    for (let at = table; at !== undefined;
            at = [...desired.objects.keys()].find(id =>
                    id.kind === ObjectKind.PARTITION && id.name === at)?.parent) {
        for (const { from, to } of renames) {
            if (to.kind === ObjectKind.COLUMN && to.parent === at) {
                out.set(from.name, to.name);
            }
        }
    }
    return out;
}

function withColumns(sql: string, columns: ReadonlyMap<string, string>,
        spelled: (name: string) => string): string {
    return sql.replace(TOKENS, (token: string, at: number) => {
        const name = token.startsWith("'") ? undefined : columns.get(unquoted(token));
        const before = sql.substring(0, at);
        // the name of a function, type or collation
        return name === undefined || sql.charAt(at + token.length) === "("
                || /(?:::|\.|COLLATE )$/.test(before) ? token : spelled(name);
    });
}

function unquoted(token: string): string {
    return token.startsWith('"') ? token.slice(1, -1).replaceAll('""', '"') : token;
}
