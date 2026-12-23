/** What the renames mean for the text of a query. Relations have their new names here. */
export interface QueryNames {
    /** The new name of a relation. */
    relation(old: string): string;
    /** The new names of a relation's columns, by their old ones. */
    columns(relation: string): ReadonlyMap<string, string>;
    /** A name as the definition spells it. */
    spelled(name: string): string;
}

/** A query with the names it has after the renames, and its former output columns. */
export interface RenamedQuery {
    readonly text: string;
    readonly outputs: readonly string[];
}

interface Token {
    readonly text: string;
    readonly start: number;
    readonly end: number;
    /** Parentheses around the token; a parenthesis counts as outside. */
    readonly depth: number;
    /** Whether a query in parentheses holds the token. */
    readonly nested: boolean;
    /** Whether the token is in the query itself or a part of its UNION, not in a query within. */
    readonly outer: boolean;
}

export interface Source {
    readonly relation: string;
    /** Whether the relation is known by its own name rather than an alias. */
    readonly own: boolean;
}

const TOKENS = /"(?:[^"]|"")*"|'(?:[^']|'')*'|\$\{namespace\}|[\p{L}_][\p{L}\p{N}_$]*|[0-9][0-9A-Za-z_.]*|::|=>|\S/gu;
const AFTER_SOURCES: ReadonlySet<string | undefined> = new Set([undefined, ";", "WHERE", "GROUP",
    "HAVING", "WINDOW", "UNION", "INTERSECT", "EXCEPT", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR"]);
/** What a name after these names is not a column. */
const BEFORE_OTHER_NAME: ReadonlySet<string | undefined> = new Set(["AS", "::", "COLLATE", "OVER", "WINDOW"]);

/**
 * PostgreSQL stores a query by relation and column numbers and prints their
 * current names. A selected column keeps the name it had: `SELECT v` becomes
 * `SELECT w AS v`. `sources` are the names that relations have besides those
 * in FROM, `only` is the relation whose columns need no qualifier, and
 * `outputs` are the names of the output columns when they change.
 *
 * Undefined when the text is one this cannot tell for: a join USING a renamed
 * column.
 */
export function renamedQuery(text: string, names: QueryNames, sources: readonly [string, Source][] = [],
        only?: string, outputs?: readonly string[]): RenamedQuery | undefined {
    const ts = tokenize(text);
    const out = ts.map(t => t.text);
    const at = (i: number) => ts[i]?.text;
    const known = new Map<string, Source | undefined>();
    const declare = (name: string, source: Source) => {
        const other = known.get(name);
        known.set(name, known.has(name) && (other?.relation !== source.relation || other.own !== source.own)
                ? undefined : source);
    };
    sources.forEach(([name, source]) => declare(name, source));

    const aliases = new Set<number>();
    const selects = ts.flatMap((t, i) => t.text === "SELECT" ? [i] : []);
    const outer = selects.filter(i => ts[i]!.outer);
    const isSource = sourcePositions(ts);
    const withNames = new Set(ts.flatMap((t, i) => at(i + 1) === "AS"
            && (at(i + 2) === "(" || at(i + 2) === "MATERIALIZED" || at(i + 2) === "NOT") ? [unquoted(t.text)] : []));
    for (let i = 0; i < ts.length; i++) {
        const qualified = at(i) === "${namespace}";
        const place = qualified ? i + 2 : i;
        if (!isName(at(place)) || at(place + 1) === "(" || !qualified
                && (!isSource[i] || at(i + 1) === "." || withNames.has(unquoted(at(i)!)))) {
            continue;
        }
        const old = unquoted(at(place)!);
        const relation = names.relation(old);
        if (relation !== old) {
            out[place] = names.spelled(relation);
        }
        aliases.add(place);
        if (!isSource[i]) {
            continue;
        }
        let next = place + 1;
        if (!isName(at(next))) {
            declare(old, { relation, own: true });
        } else {
            aliases.add(next);
            if (at(next + 1) !== "(") {
                declare(unquoted(at(next)!), { relation, own: false });
            }
            next++;
        }
        // the columns of a query's only relation are printed without a qualifier
        if (outer.length === 1 && !ts[i]!.nested && ts[i]!.depth === 0 && AFTER_SOURCES.has(at(next))
                && (at(i - 1) === "FROM" || at(i - 1) === "ONLY" && at(i - 2) === "FROM")) {
            only = relation;
        }
    }

    const renamed = new Set([...known.values()].flatMap(source =>
            source === undefined ? [] : [...names.columns(source.relation)].flat()));
    for (let i = 0; i < ts.length; i++) {
        if (at(i) === "USING" && at(i + 1) === "(") {
            for (let j = i + 2; j < ts.length && at(j) !== ")"; j++) {
                if (renamed.has(unquoted(at(j)!))) {
                    return undefined;
                }
            }
        }
        if (!isName(at(i)) || aliases.has(i)) {
            continue;
        }
        const name = unquoted(at(i)!);
        let column: string | undefined;
        if (at(i - 1) === ".") {
            const source = isName(at(i - 2)) && at(i - 3) !== "." && at(i + 1) !== "("
                    ? known.get(unquoted(at(i - 2)!)) : undefined;
            column = source && names.columns(source.relation).get(name);
        } else if (at(i + 1) === ".") {
            const source = known.get(name);
            column = source?.own === true && source.relation !== name ? source.relation : undefined;
        } else if (only !== undefined && !ts[i]!.nested && at(i + 1) !== "(" && at(i + 1) !== "=>"
                && !BEFORE_OTHER_NAME.has(at(i - 1))) {
            column = names.columns(only).get(name);
        }
        if (column !== undefined) {
            out[i] = names.spelled(column);
        }
    }

    const dropped = new Set<number>();
    let former: readonly string[] = [];
    for (const select of selects) {
        const isOuter = ts[select]!.outer;
        const items = selected(ts, select);
        const before = items.map(([start, end]) => {
            const named = at(end - 2) === "AS";
            const last = named ? end - 3 : end - 1; // of the expression
            const plain = isName(at(last)) && (last === start
                    || last === start + 2 && at(start + 1) === "." && isName(at(start)));
            const old = named ? unquoted(at(end - 1)!) : plain ? unquoted(at(last)!) : undefined;
            return { end, named, last, plain, old };
        });
        before.forEach(({ end, named, last, plain, old }, k) => {
            if (old === undefined) {
                return; // a whole row, or a name nobody can see
            }
            const next = isOuter ? outputs?.[k] ?? old : old;
            if (plain && unquoted(out[last]!) === next) {
                if (named) {
                    dropped.add(end - 2).add(end - 1);
                }
            } else if (named) {
                out[end - 1] = names.spelled(next);
            } else {
                out[last] += " AS " + names.spelled(next);
            }
        });
        if (isOuter && select === outer[0]) {
            former = before.map(({ old }) => old ?? "");
        }
    }

    let result = "";
    let end = 0;
    ts.forEach((t, i) => {
        if (!dropped.has(i)) {
            result += text.substring(end, t.start) + out[i];
        }
        end = t.end;
    });
    return { text: result + text.substring(end), outputs: former };
}

/** Whether a relation, function or query in FROM begins at each token. */
function sourcePositions(ts: readonly Token[]): boolean[] {
    const is: boolean[] = [];
    const groups = [{ select: false, from: false }];
    ts.forEach(({ text }, i) => {
        const before = ts[i - 1]?.text;
        const group = groups.at(-1)!;
        is.push(before === "JOIN" || before === "FROM" && group.from || before === "," && group.from
                || (before === "ONLY" || before === "LATERAL" || before === "(") && is[i - 1] === true);
        if (text === "(") {
            groups.push({ select: false, from: false });
        } else if (text === ")" && groups.length > 1) {
            groups.pop();
        } else if (text === "SELECT") {
            group.select = true;
            group.from = false;
        } else if (text === "FROM") {
            group.from = group.select && before !== "DISTINCT";
        } else if (AFTER_SOURCES.has(text)) {
            group.from = false;
        }
    });
    return is;
}

/** The items of a comma-separated list. */
export function listItems(text: string): string[] {
    const items: string[] = [];
    let start = 0;
    for (const t of tokenize(text)) {
        if (t.text === "," && t.depth === 0) {
            items.push(text.substring(start, t.start).trim());
            start = t.end;
        }
    }
    return [...items, text.substring(start).trim()];
}

/** The items of a select list, each as its first token and the one after its last. */
function selected(ts: readonly Token[], select: number): [number, number][] {
    const { depth } = ts[select]!;
    const at = (i: number) => ts[i]?.text;
    let start = select + 1;
    if (at(start) === "DISTINCT") {
        start++;
        if (at(start) === "ON") {
            start += 2;
            while (start < ts.length && ts[start]!.depth > depth) {
                start++;
            }
            start++;
        }
    }
    const items: [number, number][] = [];
    let i = start;
    for (; i < ts.length && ts[i]!.depth >= depth; i++) {
        if (ts[i]!.depth > depth) {
            continue;
        }
        if (at(i) === "FROM" ? at(i - 1) !== "DISTINCT" : AFTER_SOURCES.has(at(i))) {
            break;
        }
        if (at(i) === ",") {
            items.push([start, i]);
            start = i + 1;
        }
    }
    if (i > start) {
        items.push([start, i]);
    }
    return items;
}

function tokenize(text: string): Token[] {
    const found = [...text.matchAll(TOKENS)];
    const nesting: { nested: boolean; outer: boolean }[] = [];
    const at = (i: number) => found[i]?.[0] ?? "";
    return found.map((m, i) => {
        const token = m[0];
        if (token === ")") {
            nesting.pop();
        }
        const t = { text: token, start: m.index, end: m.index + token.length,
            depth: nesting.length, ...nesting.at(-1) ?? { nested: false, outer: true } };
        if (token === "(") {
            const before = at(i - 1) === "ALL" ? at(i - 2) : at(i - 1);
            nesting.push({ nested: t.nested || ["SELECT", "WITH", "VALUES"].includes(at(i + 1)),
                outer: t.outer && ["", "(", "UNION", "INTERSECT", "EXCEPT"].includes(before)
                        && ["(", "SELECT"].includes(at(i + 1)) });
        }
        return t;
    });
}

/** A quoted or lower-case word: PostgreSQL prints its keywords in capitals. */
function isName(token: string | undefined): boolean {
    return token !== undefined && /^["\p{L}_]/u.test(token) && !/^[A-Z]/.test(token);
}

export function unquoted(token: string): string {
    return token.startsWith('"') ? token.slice(1, -1).replaceAll('""', '"') : token;
}
