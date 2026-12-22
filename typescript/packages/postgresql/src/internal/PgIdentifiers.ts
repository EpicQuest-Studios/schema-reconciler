import { IllegalArgumentError } from "@epicquest-studios/schema-reconciler-core";

/** Identifier quoting and the constant-default classification of spec A.6. */

const NUMERIC = /^[+-]?\d+(\.\d+)?([eE][+-]?\d+)?$/;

/**
 * A single `::type` cast: an optionally schema-qualified type name
 * (quoted or unquoted identifier parts), optional precision and optional
 * array markers — and nothing else. Anything past the type name, for
 * example an operator, a call, a comment or a second statement, makes the
 * whole expression not a plain cast (A.6).
 */
const TYPE_CAST = new RegExp(
        "^::\\s*(?:\"(?:[^\"]|\"\")+\"|[A-Za-z_][A-Za-z0-9_$]*)"
        + "(?:\\s*\\.\\s*(?:\"(?:[^\"]|\"\")+\"|[A-Za-z_][A-Za-z0-9_$]*))?"
        + "(?:\\s*\\(\\s*\\d+(?:\\s*,\\s*\\d+)*\\s*\\))?"
        + "(?:\\s*\\[\\s*\\])*\\s*$");

const utf8 = new TextEncoder();
const utf8Decoder = new TextDecoder();

/**
 * `"<identifier>"` with embedded quotes doubled (6.1, 8.3). Rejects
 * identifiers that are empty, contain NUL, or exceed 63 UTF-8 bytes.
 */
export function quote(identifier: string): string {
    if (identifier == null || identifier.length === 0
            || utf8.encode(identifier).length > 63
            || identifier.indexOf("\u0000") >= 0) {
        throw new IllegalArgumentError("illegal PostgreSQL identifier: " + identifier);
    }
    return '"' + identifier.replaceAll('"', '""') + '"';
}

/**
 * A default PostgreSQL evaluates once per statement and that cannot fail
 * (A.6): one of the transaction-time functions, with nothing around it.
 */
export function isTransactionTimeDefault(expression: string): boolean {
    return /^((now|transaction_timestamp|statement_timestamp)\(\)|(CURRENT_(DATE|TIME|TIMESTAMP)|LOCALTIME(STAMP)?)(\(\d\))?)$/
            .test(expression.trim());
}

/**
 * The conservative lexical rule of spec A.6: a default is constant only if
 * it is a numeric literal, a boolean literal, `NULL`, or a quoted
 * string literal, each optionally followed by one `::type` cast.
 * Anything else (functions, arithmetic, `nextval`) is not constant.
 */
export function isConstantDefault(expression: string | null | undefined): boolean {
    if (expression == null) {
        return false;
    }
    let s = expression.trim();
    const idx = s.indexOf("::");
    if (idx > 0) {
        const cast = s.substring(idx);
        if (!TYPE_CAST.test(cast)) {
            return false;
        }
        s = s.substring(0, idx).trim();
        if (s.indexOf("::") >= 0) {
            return false;
        }
    }
    if (s.length === 0) {
        return false;
    }
    const upper = s.toUpperCase();
    if (upper === "NULL" || upper === "TRUE" || upper === "FALSE") {
        return true;
    }
    if (NUMERIC.test(s)) {
        return true;
    }
    if (s.startsWith("'") && s.endsWith("'") && s.length >= 2) {
        // a single-quoted literal with '' escapes only — no unescaped quotes inside
        const inner = s.substring(1, s.length - 1);
        return inner.replaceAll("''", "").indexOf("'") < 0;
    }
    return false;
}


/** Removes the leading ONLY table qualifier pg_get_indexdef emits for a valid partitioned index. */
export function stripIndexOnOnly(definition: string): string {
    let pos = skipSpace(definition, 0);
    pos = consumeWord(definition, pos, "CREATE");
    if (pos < 0) return definition;
    pos = skipSpace(definition, pos);
    const afterUnique = consumeWord(definition, pos, "UNIQUE");
    if (afterUnique >= 0) pos = skipSpace(definition, afterUnique);
    pos = consumeWord(definition, pos, "INDEX");
    if (pos < 0) return definition;
    pos = skipSpace(definition, pos);
    if (pos >= definition.length) return definition;
    if (definition.charAt(pos) === '"') {
        pos++;
        while (pos < definition.length) {
            if (definition.charAt(pos) === '"') {
                if (definition.charAt(pos + 1) === '"') pos += 2;
                else { pos++; break; }
            } else pos++;
        }
    } else {
        while (pos < definition.length && !/\s/.test(definition.charAt(pos))) pos++;
    }
    pos = skipSpace(definition, pos);
    pos = consumeWord(definition, pos, "ON");
    if (pos < 0) return definition;
    pos = skipSpace(definition, pos);
    const onlyEnd = consumeWord(definition, pos, "ONLY");
    if (onlyEnd < 0 || onlyEnd >= definition.length || !/\s/.test(definition.charAt(onlyEnd))) {
        return definition;
    }
    return definition.substring(0, pos) + definition.substring(skipSpace(definition, onlyEnd));
}
function skipSpace(text: string, pos: number): number {
    while (pos < text.length && /\s/.test(text.charAt(pos))) pos++;
    return pos;
}
function consumeWord(text: string, pos: number, word: string): number {
    if (text.substring(pos, pos + word.length).toUpperCase() !== word) return -1;
    const end = pos + word.length;
    return end === text.length || /\s/.test(text.charAt(end)) ? end : -1;
}

/**
 * A scratch namespace name (6.3.1): `<target>__rcl_<12 hex>`,
 * truncated to 63 bytes. The prefix is lower-cased: unquoted references
 * fold to lowercase, so only a fold-safe scratch name makes the script
 * check's case-insensitive qualifier comparison sound.
 */
export function scratchName(targetNamespace: string, seed: bigint | number): string {
    const suffix = "__rcl_" + seed.toString(16).padStart(12, "0");
    let prefix = targetNamespace.toLowerCase();
    const max = 63 - suffix.length;
    if (utf8.encode(prefix).length > max) {
        // truncate on a UTF-8 boundary
        const bytes = utf8.encode(prefix);
        let len = max;
        while (len > 0 && (bytes[len]! & 0xC0) === 0x80) {
            len--;
        }
        prefix = utf8Decoder.decode(bytes.subarray(0, len));
    }
    return prefix + suffix;
}

/** Whether `namespace` has the form {@link scratchName} renders. */
export function isScratchName(namespace: string): boolean {
    return /__rcl_[0-9a-f]{12}$/.test(namespace);
}
