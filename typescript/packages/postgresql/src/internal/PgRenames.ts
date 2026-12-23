import { ObjectId, ObjectKind, ObjectSet } from "@epicquest-studios/schema-reconciler-core";
import type { RenameHint, RenderOptions, SchemaSnapshot } from "@epicquest-studios/schema-reconciler-core";
import * as PgIdentifiers from "./PgIdentifiers.ts";
import { listItems, renamedQuery, unquoted } from "./PgQueryRenames.ts";
import type { QueryNames } from "./PgQueryRenames.ts";

const TOKENS = /"(?:[^"]|"")*"|'(?:[^']|'')*'|\$\{namespace\}|[\p{L}_][\p{L}\p{N}_$]*|[()]/gu;
const INDEX_HEADER =
        /^(CREATE (?:UNIQUE )?INDEX )(?:"(?:[^"]|"")*"|[^\s"]+)( ON (?:ONLY )?\$\{namespace\}\.)(?:"(?:[^"]|"")*"|[^\s"]+)( USING \S+ )/;

/** An object's definition after the renames. */
export interface Renamed {
    readonly canonical: string;
    /** Output columns of a view to rename as well, for that definition to come true. */
    readonly outputs: ReadonlyMap<string, string>;
}

/**
 * What the renames make of the objects that use the renamed ones: PostgreSQL
 * stores columns and tables by number and prints their current names. `actual`
 * is missing for a caller that has one snapshot; views then stay unknown.
 */
export class PgRenames {
    private readonly views = new Map<string, ReadonlyMap<string, string>>();
    private readonly renames: readonly RenameHint[];
    private readonly approvedDrops: ObjectSet;
    private readonly desired: SchemaSnapshot;
    private readonly actual: SchemaSnapshot | undefined;

    constructor(options: RenderOptions, desired: SchemaSnapshot, actual?: SchemaSnapshot) {
        this.renames = options.renames ?? [];
        this.approvedDrops = new ObjectSet(options.approvedDrops ?? []);
        this.desired = desired;
        this.actual = actual;
    }

    /** `have` is the canonical definition; `want` shows how a new name is quoted. */
    definition(id: ObjectId, have: string, want: string): Renamed {
        if (id.kind === ObjectKind.VIEW || id.kind === ObjectKind.MATERIALIZED_VIEW) {
            return this.view(id, have, want);
        }
        return { canonical: this.other(id, have, spelling(want)), outputs: new Map() };
    }

    private other(id: ObjectId, text: string, spelled: (name: string) => string): string {
        const within = (start: number, end: number, table: string | undefined) => text.substring(0, start)
                + withColumns(text.substring(start, end), this.columns(table), spelled) + text.substring(end);
        const names = this.names(spelled);
        const own = id.parent === undefined ? undefined : { relation: id.parent, own: false };
        switch (id.kind) {
            case ObjectKind.TABLE:
            case ObjectKind.PARTITION: {
                const at = text.lastIndexOf(";partkey=");
                return at < 0 ? text : within(at + ";partkey=".length, text.length, id.name);
            }
            case ObjectKind.COLUMN: {
                const at = text.indexOf(";generated=");
                return at < 0 ? text.replace(REGCLASS, (_, before: string, name: string, after: string) =>
                                before + spelled(this.relation(unquoted(name))) + after)
                        : within(at + ";generated=s:".length, // the expression follows "s:" or "v:"
                                text.lastIndexOf(";storage="), id.parent);
            }
            case ObjectKind.INDEX: {
                const header = INDEX_HEADER.exec(text);
                return header === null ? text : header[1] + spelled(id.name) + header[2] + spelled(id.parent!)
                        + header[3] + withColumns(text.substring(header[0].length), this.columns(id.parent), spelled);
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
                const table = this.relation(unquoted(reference[2]!));
                return withColumns(text.substring(0, at), this.columns(id.parent), spelled)
                        + (reference[1] ?? "") + spelled(table)
                        + withColumns(text.substring(open, close), this.columns(table), spelled)
                        + withColumns(text.substring(close), this.columns(id.parent), spelled);
            }
            case ObjectKind.SEQUENCE: {
                const owner = OWNER.exec(text);
                if (owner === null) {
                    return text;
                }
                const table = this.relation(unquoted(owner[1]!));
                const column = unquoted(owner[2]!);
                return text.substring(0, owner.index) + ";owned_by=${namespace}." + PgIdentifiers.quote(table)
                        + "." + PgIdentifiers.quote(this.columns(table).get(column) ?? column);
            }
            case ObjectKind.TRIGGER: {
                const header = TRIGGER.exec(text);
                return header === null ? text : header[1] + withColumns(header[2]!, this.columns(id.parent), spelled)
                        + header[3] + spelled(this.relation(unquoted(header[4]!)))
                        + (renamedQuery(header[5]!, names, [["old", own!], ["new", own!]])?.text ?? header[5]);
            }
            case ObjectKind.RULE: {
                const header = RULE.exec(text);
                return header === null ? text : header[1] + spelled(this.relation(unquoted(header[2]!)))
                        + (renamedQuery(header[3]!, names, [["old", own!], ["new", own!]])?.text ?? header[3]);
            }
            case ObjectKind.POLICY: {
                const at = /;(?:using|check)=/.exec(text)?.index ?? text.length;
                const old = this.renames.find(({ to }) => to.parent === undefined && to.name === id.parent)?.from.name
                        ?? id.parent!;
                return text.substring(0, at) + (renamedQuery(text.substring(at), names,
                        [[old, { relation: id.parent!, own: true }]], id.parent)?.text ?? text.substring(at));
            }
            case ObjectKind.STATISTICS:
                return this.statistics(id.name, text, spelled);
            default:
                return text;
        }
    }

    /** The columns come first, by name, and then the expressions. */
    private statistics(name: string, text: string, spelled: (name: string) => string): string {
        const m = STATISTICS.exec(text);
        if (m === null) {
            return text;
        }
        const table = this.relation(unquoted(m[5]!));
        const items = listItems(m[3]!).map(item => withColumns(item, this.columns(table), spelled));
        const isColumn = (item: string) => /^(?:"(?:[^"]|"")*"|[^\s"()]+)$/.test(item);
        return m[1] + spelled(name) + m[2] + [...items.filter(isColumn).sort((a, b) => unquoted(a) < unquoted(b) ? -1 : 1),
            ...items.filter(item => !isColumn(item))].join(", ") + m[4] + spelled(table);
    }

    /**
     * The view keeps the names of its output columns, so that they need a
     * rename of their own to match the desired ones.
     */
    private view(id: ObjectId, have: string, want: string): Renamed {
        const now = viewParts(have);
        const then = viewParts(want);
        const names = this.names(spelling(want));
        const before = now && renamedQuery(now.query, names)?.outputs;
        const after = then && renamedQuery(then.query, { ...names, relation: r => r, columns: () => new Map() })?.outputs;
        if (now === undefined || before === undefined || after === undefined || before.length !== after.length) {
            return { canonical: have, outputs: new Map() };
        }
        const outputs = new Map(before.flatMap((name, i) => name === after[i] ? [] : [[name, after[i]!]]));
        const taken = this.actual === undefined || [...outputs].some(([from, to]) =>
                before.includes(to) || !this.grantFollows(id, from, to));
        const columns = renamedColumnList(now.columns, before, after);
        const query = renamedQuery(now.query, names, [], undefined, after);
        if (taken || columns === undefined || query === undefined) {
            return { canonical: have, outputs: new Map() };
        }
        return { canonical: "viewdef=" + query.text + ";cols=" + columns + now.rest, outputs };
    }

    /** A column's own grant follows its rename, unless it must go or change. */
    private grantFollows(view: ObjectId, from: string, to: string): boolean {
        const old = this.oldId(view).name;
        const have = this.actual?.objects.get(new ObjectId(ObjectKind.PRIVILEGES, from, old));
        const want = this.desired.objects.get(new ObjectId(ObjectKind.PRIVILEGES, to, view.name));
        return have === undefined || (want === undefined || want.definition.equals(have.definition))
                && ![old, view.name].some(name =>
                        this.approvedDrops.has(new ObjectId(ObjectKind.PRIVILEGES, from, name)));
    }

    private names(spelled: (name: string) => string): QueryNames {
        return { relation: old => this.relation(old), columns: relation => this.columns(relation), spelled };
    }

    /** A relation's new name; all kinds of relations share one set of names. */
    private relation(old: string): string {
        return this.renames.find(({ from }) => RELATIONS.has(from.kind) && from.name === old)?.to.name ?? old;
    }

    private oldId(id: ObjectId): ObjectId {
        return this.renames.find(({ to }) => to.equals(id))?.from ?? id;
    }

    /** The new names of a relation's columns; a partition has those of its parent. */
    private columns(relation: string | undefined): ReadonlyMap<string, string> {
        const out = new Map<string, string>();
        for (let at = relation; at !== undefined;
                at = [...this.desired.objects.keys()].find(id =>
                        id.kind === ObjectKind.PARTITION && id.name === at)?.parent) {
            for (const { from, to } of this.renames) {
                if (to.kind === ObjectKind.COLUMN && to.parent === at) {
                    out.set(from.name, to.name);
                }
            }
        }
        return relation === undefined || out.size > 0 ? out : this.viewColumns(relation);
    }

    /** The output columns that a view's own change renames. */
    private viewColumns(name: string): ReadonlyMap<string, string> {
        const known = this.views.get(name);
        if (known !== undefined) {
            return known;
        }
        this.views.set(name, new Map());
        for (const kind of [ObjectKind.VIEW, ObjectKind.MATERIALIZED_VIEW]) {
            const id = new ObjectId(kind, name);
            const want = this.desired.objects.get(id)?.definition;
            const have = this.actual?.objects.get(this.oldId(id))?.definition;
            if (want !== undefined && have !== undefined && !have.equals(want)) {
                const { canonical, outputs } = this.view(id, have.canonical, want.canonical);
                if (canonical === want.canonical) {
                    this.views.set(name, outputs);
                }
            }
        }
        return this.views.get(name)!;
    }
}

const RELATIONS: ReadonlySet<ObjectKind> = new Set([ObjectKind.TABLE, ObjectKind.PARTITION,
    ObjectKind.FOREIGN_TABLE, ObjectKind.VIEW, ObjectKind.MATERIALIZED_VIEW, ObjectKind.SEQUENCE]);
const NAME = '("(?:[^"]|"")*"|[^\\s".()\']+)';
const ANY = NAME.replace("(", "(?:");
const NAMESPACE = "\\$\\{namespace\\}\\.";
const OWNER = new RegExp(`;owned_by=${NAMESPACE}${NAME}\\.${NAME}$`);
const REGCLASS = new RegExp(`('(?:${NAMESPACE})?)${NAME}('::regclass)`, "g");
const STATISTICS = new RegExp(`^(CREATE STATISTICS ${NAMESPACE})${ANY}((?: \\([a-z_, ]*\\))? ON )(.*)`
        + `( FROM (?:${NAMESPACE})?)${NAME}$`, "s");
const TRIGGER = new RegExp(`^(CREATE (?:CONSTRAINT )?TRIGGER ${ANY} (?:BEFORE|AFTER|INSTEAD OF) )(.*?)`
        + `( ON (?:${NAMESPACE})?)${NAME}( .*)$`, "s");
const RULE = new RegExp(`^(CREATE RULE ${ANY} AS ON [A-Z]+ TO (?:${NAMESPACE})?)${NAME}(.*)$`, "s");

function spelling(want: string): (name: string) => string {
    const quoted = new Set((want.match(/"(?:[^"]|"")*"/g) ?? []));
    return name => quoted.has(PgIdentifiers.quote(name)) ? PgIdentifiers.quote(name) : name;
}

/** "viewdef=<query>;cols=<name type, ...>;options=..." */
function viewParts(canonical: string): { query: string; columns: string; rest: string } | undefined {
    const rest = canonical.lastIndexOf(";options=");
    const columns = canonical.lastIndexOf(";cols=", rest);
    return rest < 0 || columns < 0 ? undefined : {
        query: canonical.substring("viewdef=".length, columns),
        columns: canonical.substring(columns + ";cols=".length, rest),
        rest: canonical.substring(rest),
    };
}

/** "name type, name type", where a name is not quoted. */
function renamedColumnList(columns: string, before: readonly string[],
        after: readonly string[]): string | undefined {
    let out = "";
    let at = 0;
    for (let i = 0; i < before.length; i++) {
        if (!columns.startsWith(before[i] + " ", at)) {
            return undefined;
        }
        at += before[i]!.length;
        const next = i + 1 === before.length ? columns.length : columns.indexOf(", " + before[i + 1] + " ", at);
        if (next < 0) {
            return undefined;
        }
        out += (i === 0 ? "" : ", ") + after[i] + columns.substring(at, next);
        at = next + ", ".length;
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
