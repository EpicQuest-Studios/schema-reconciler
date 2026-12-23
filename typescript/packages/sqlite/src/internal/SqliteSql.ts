import { IllegalArgumentError } from "@epicquest-studios/schema-reconciler-core";

/** SQLite-aware lexical helpers. This is a lexer for catalog/script bookkeeping, not a SQL parser. */

export interface SqlToken {
    readonly text: string;
    readonly start: number;
    readonly end: number;
    readonly upper: string;
    readonly kind: "word" | "quoted" | "string" | "punct";
}

const ASCII = /[a-z]/g;

export function upperAscii(s: string): string {
    return s.replace(ASCII, c => c.toUpperCase());
}

/** Rule 5.3(1) for SQLite identifiers, which compare ASCII-case-insensitively even when quoted. */
export function replaceNamespaceRefs(text: string, namespace: string): string {
    const ts = tokens(text);
    const edits: { start: number; end: number }[] = [];
    const wanted = upperAscii(namespace);
    for (let i = 0; i < ts.length - 1; i++) {
        const token = ts[i]!;
        if ((token.kind !== "word" && token.kind !== "quoted")
                || upperAscii(unquoteIdentifier(token.text)) !== wanted
                || ts[i + 1]!.text !== ".") {
            continue;
        }
        edits.push({ start: token.start, end: ts[i + 1]!.end });
        i++;
    }
    let out = text;
    for (const edit of edits.reverse()) {
        out = out.substring(0, edit.start) + "${namespace}." + out.substring(edit.end);
    }
    return out;
}

/**
 * SQLite catalog normalisation: namespace token replacement, comment removal,
 * whitespace collapse, and ASCII-uppercasing outside string literals. Quoted
 * identifier contents are upper-cased in ASCII only; string literals are verbatim.
 */
export function normalize(text: string, namespace: string): string {
    return canonicalizeWhitespace(replaceNamespaceRefs(text, namespace));
}


/** Whitespace/comment normalisation that preserves catalog case for object identity. */
export function normalizePreserveCase(text: string, namespace: string): string {
    return collapsePreserveCase(replaceNamespaceRefs(text, namespace));
}

function collapsePreserveCase(text: string): string {
    let out = "";
    let pending = false;
    for (let i = 0; i < text.length;) {
        const span = spanAt(text, i);
        if (span !== null) {
            if (span.kind === "comment") {
                pending = out.length > 0;
            } else {
                if (pending && out.length > 0) out += " ";
                pending = false;
                out += text.substring(span.start, span.end);
            }
            i = span.end;
            continue;
        }
        const c = text.charAt(i);
        if (isWhitespace(c)) {
            pending = out.length > 0;
            i++;
        } else {
            if (pending && out.length > 0) out += " ";
            pending = false;
            out += c;
            i++;
        }
    }
    return out.trim();
}

export function canonicalizeWhitespace(text: string): string {
    let out = "";
    let pending = false;
    for (let i = 0; i < text.length;) {
        const span = spanAt(text, i);
        if (span !== null) {
            if (span.kind === "comment") {
                pending = out.length > 0;
            } else {
                if (pending && out.length > 0) out += " ";
                pending = false;
                const raw = text.substring(span.start, span.end);
                out += span.kind === "string" ? raw : upperAscii(raw);
            }
            i = span.end;
            continue;
        }
        const c = text.charAt(i);
        if (isWhitespace(c)) {
            pending = out.length > 0;
            i++;
        } else {
            if (pending && out.length > 0) out += " ";
            pending = false;
            out += upperAscii(c);
            i++;
        }
    }
    return out.trim();
}

/**
 * Canonical SQL with the table named after `keyword` in one spelling: a table
 * rename leaves `REFERENCES "Q"` where the script has `REFERENCES Q`.
 */
export function withTableAfter(keyword: "ON" | "REFERENCES", sql: string,
        rename: (table: string) => string = table => table): string {
    const ts = tokens(sql);
    const table = ts[ts.findIndex(t => t.upper === keyword) + 1];
    if (table === undefined || table === ts[0]) {
        return sql;
    }
    const name = upperAscii(rename(unquoteIdentifier(table.text)));
    return replaceToken(sql, table, /^[A-Z_][A-Z0-9_]*$/.test(name) ? name : quoteIdentifier(name));
}

/** A declared type in one spelling: `decimal(10, 2)` is `DECIMAL(10,2)`. */
export function canonicalType(type: string): string {
    return canonicalizeWhitespace(type).replace(/ ?([(),]) ?/g, "$1");
}

export type Affinity = "INTEGER" | "TEXT" | "BLOB" | "REAL" | "NUMERIC";

/** What a column does to the values stored in it (datatype3.html, 3.1). */
export function affinity(canonicalType: string, strict: boolean): Affinity {
    const has = (...names: string[]) => names.some(n => canonicalType.includes(n));
    if (strict && canonicalType === "ANY") return "BLOB";
    return has("INT") ? "INTEGER"
            : has("CHAR", "CLOB", "TEXT") ? "TEXT"
            : has("BLOB") || canonicalType === "" ? "BLOB"
            : has("REAL", "FLOA", "DOUB") ? "REAL" : "NUMERIC";
}

function isWhitespace(c: string): boolean {
    return c === " " || (c >= "\t" && c <= "\r") || (c >= "\u001c" && c <= "\u001f");
}

interface Span {
    readonly start: number;
    readonly end: number;
    readonly kind: "string" | "quoted" | "comment";
}

/** A string/quoted-identifier/comment span beginning at pos, or null. */
function spanAt(text: string, pos: number): Span | null {
    const n = text.length;
    const c = text.charAt(pos);
    if (c === "'") {
        let i = pos + 1;
        while (i < n) {
            if (text.charAt(i) === "'") {
                if (text.charAt(i + 1) === "'") { i += 2; continue; }
                return { start: pos, end: i + 1, kind: "string" };
            }
            i++;
        }
        return { start: pos, end: n, kind: "string" };
    }
    if (c === '"' || c === "`") {
        const q = c;
        let i = pos + 1;
        while (i < n) {
            if (text.charAt(i) === q) {
                if (text.charAt(i + 1) === q) { i += 2; continue; }
                return { start: pos, end: i + 1, kind: "quoted" };
            }
            i++;
        }
        return { start: pos, end: n, kind: "quoted" };
    }
    if (c === "[") {
        const end = text.indexOf("]", pos + 1);
        return { start: pos, end: end < 0 ? n : end + 1, kind: "quoted" };
    }
    if (c === "-" && text.charAt(pos + 1) === "-") {
        const end = text.indexOf("\n", pos);
        return { start: pos, end: end < 0 ? n : end, kind: "comment" };
    }
    if (c === "/" && text.charAt(pos + 1) === "*") {
        const end = text.indexOf("*/", pos + 2);
        return { start: pos, end: end < 0 ? n : end + 2, kind: "comment" };
    }
    return null;
}

/** Tokenises SQL outside comments. Tokens retain positions in the original text. */
export function tokens(text: string): SqlToken[] {
    const out: SqlToken[] = [];
    for (let i = 0; i < text.length;) {
        const span = spanAt(text, i);
        if (span !== null) {
            if (span.kind !== "comment") {
                const raw = text.substring(span.start, span.end);
                out.push({ text: raw, start: span.start, end: span.end,
                    upper: span.kind === "string" ? raw : upperAscii(raw),
                    kind: span.kind === "string" ? "string" : "quoted" });
            }
            i = span.end;
            continue;
        }
        const c = text.charAt(i);
        if (isWhitespace(c)) { i++; continue; }
        if (isWordPart(c)) {
            const start = i;
            i++;
            while (i < text.length && isWordPart(text.charAt(i))) i++;
            const raw = text.substring(start, i);
            out.push({ text: raw, start, end: i, upper: upperAscii(raw), kind: "word" });
            continue;
        }
        out.push({ text: c, start: i, end: i + 1, upper: c, kind: "punct" });
        i++;
    }
    return out;
}

function isWordPart(c: string): boolean {
    return c === "_" || c === "$" || /[\p{L}\p{Nd}]/u.test(c);
}

export function unquoteIdentifier(token: string): string {
    const t = token.trim();
    if (t.startsWith("\"") && t.endsWith("\"") && t.length >= 2) {
        return t.substring(1, t.length - 1).replaceAll("\"\"", "\"");
    }
    if (t.startsWith("`") && t.endsWith("`") && t.length >= 2) {
        return t.substring(1, t.length - 1).replaceAll("``", "`");
    }
    if (t.startsWith("[") && t.endsWith("]") && t.length >= 2) {
        return t.substring(1, t.length - 1);
    }
    return t;
}

export function quoteIdentifier(identifier: string): string {
    if (identifier == null || identifier.length === 0 || identifier.includes("\u0000")) {
        throw new IllegalArgumentError("illegal SQLite identifier: " + identifier);
    }
    return '"' + identifier.replaceAll('"', '""') + '"';
}

export interface StatementScan {
    readonly text: string;
    readonly tokens: readonly SqlToken[];
    readonly offset: number;
}

/**
 * Splits a script at top-level semicolons. CREATE TRIGGER bodies are opaque:
 * their inner semicolons belong to the trigger and not to the script.
 */
export function splitStatements(script: string): StatementScan[] {
    const ts = tokens(script);
    const out: StatementScan[] = [];
    let start = 0;
    let stmtTokens: SqlToken[] = [];
    let trigger = false;
    let triggerDepth = 0;
    let triggerComplete = false;
    const flush = (end: number) => {
        const text = script.substring(start, end).trim();
        if (stmtTokens.length > 0 && text !== "") {
            out.push({ text, tokens: stmtTokens, offset: start });
        }
        stmtTokens = [];
        trigger = false;
        triggerDepth = 0;
        triggerComplete = false;
    };
    for (const t of ts) {
        if (t.text === ";" && (!trigger || triggerComplete)) {
            flush(t.start);
            start = t.end;
            continue;
        }
        if (stmtTokens.length === 0) {
            start = t.start;
        }
        stmtTokens.push(t);
        if (stmtTokens.length >= 2 && stmtTokens[0]!.upper === "CREATE"
                && stmtTokens.some(x => x.upper === "TRIGGER")) {
            trigger = true;
        }
        if (trigger && !triggerComplete) {
            if (t.upper === "BEGIN" || t.upper === "CASE") {
                triggerDepth++;
            } else if (t.upper === "END" && triggerDepth > 0) {
                triggerDepth--;
                if (triggerDepth === 0) triggerComplete = true;
            }
        }
    }
    flush(script.length);
    return out;
}

/** Splits a comma list at parenthesis depth zero. */
export function splitTopLevelCommas(text: string): string[] {
    const ts = tokens(text);
    const parts: string[] = [];
    let start = 0;
    let depth = 0;
    for (const t of ts) {
        if (t.text === "(") depth++;
        else if (t.text === ")") depth--;
        else if (t.text === "," && depth === 0) {
            parts.push(text.substring(start, t.start).trim());
            start = t.end;
        }
    }
    parts.push(text.substring(start).trim());
    return parts.filter(p => p !== "");
}

/** Byte slicing helper replacing the token at `token` with replacement. */
export function replaceToken(text: string, token: SqlToken, replacement: string): string {
    return text.substring(0, token.start) + replacement + text.substring(token.end);
}

/** The object-name token of a CREATE/ALTER/DROP statement, using a simple keyword shape. */
export function objectNameToken(ts: readonly SqlToken[], objectWordIndex: number): SqlToken | undefined {
    let i = objectWordIndex + 1;
    if (ts[i]?.upper === "IF" && ts[i + 1]?.upper === "NOT" && ts[i + 2]?.upper === "EXISTS") i += 3;
    else if (ts[i]?.upper === "IF" && ts[i + 1]?.upper === "EXISTS") i += 2;
    if (ts[i]?.upper === "VIRTUAL") i++;
    const first = ts[i];
    if (first === undefined) return undefined;
    // In a schema-qualified name a.b, the object token is the one after the dot.
    if (ts[i + 1]?.text === "." && ts[i + 2] !== undefined) return ts[i + 2];
    return first;
}

/** Whether an object-name token is schema-qualified in the source. */
export function objectNameQualified(ts: readonly SqlToken[], token: SqlToken): boolean {
    const idx = ts.indexOf(token);
    return idx >= 2 && ts[idx - 1]?.text === ".";
}

/** Inserts `<schema>.` before an unqualified object name token. */
export function qualifyObjectName(sql: string, ts: readonly SqlToken[], token: SqlToken,
        schema: string): string {
    if (objectNameQualified(ts, token)) return sql;
    return sql.substring(0, token.start) + quoteIdentifier(schema) + "." + sql.substring(token.start);
}

/** True when a default expression is a SQLite literal constant safe for ADD COLUMN. */
export function isConstantDefault(expression: string | null | undefined): boolean {
    if (expression == null) return false;
    const s = expression.trim();
    if (/^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:E[+-]?\d+)?$/i.test(s)) return true;
    if (/^(NULL|TRUE|FALSE)$/i.test(s)) return true;
    if (/^X'(?:[0-9A-Fa-f]{2})*'$/.test(s)) return true;
    if (s.startsWith("'") && s.endsWith("'") && s.length >= 2) {
        return s.substring(1, s.length - 1).replaceAll("''", "").indexOf("'") < 0;
    }
    return false;
}

/** Single-quote literal used in PRAGMA table arguments. */
export function stringLiteral(value: string): string {
    return "'" + value.replaceAll("'", "''") + "'";
}
