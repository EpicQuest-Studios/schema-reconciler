package studio.epicquest.schema.reconciler.postgresql.internal;

import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.function.UnaryOperator;
import java.util.regex.MatchResult;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import java.util.stream.Collectors;
import java.util.stream.Stream;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.RenameHint;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.postgresql.internal.PgQueryRenames.Source;
import studio.epicquest.schema.reconciler.spi.RenderOptions;

import static studio.epicquest.schema.reconciler.postgresql.internal.PgQueryRenames.renamedQuery;
import static studio.epicquest.schema.reconciler.postgresql.internal.PgQueryRenames.unquoted;

/**
 * What the renames make of the objects that use the renamed ones: PostgreSQL
 * stores columns and tables by number and prints their current names.
 * {@code actual} is empty for a caller that has one snapshot; views then stay
 * unknown.
 */
final class PgRenames {

    private static final Pattern TOKENS = Pattern.compile(
            "\"(?:[^\"]|\"\")*\"|'(?:[^']|'')*'|\\$\\{namespace\\}|[\\p{L}_][\\p{L}\\p{N}_$]*|[()]");
    private static final String NAME = "(?:\"(?:[^\"]|\"\")*\"|[^\\s\"]+)";
    private static final Pattern INDEX_HEADER = Pattern.compile("^(CREATE (?:UNIQUE )?INDEX )" + NAME
            + "( ON (?:ONLY )?\\$\\{namespace\\}\\.)" + NAME + "( USING \\S+ )");
    private static final Pattern REFERENCE =
            Pattern.compile("(\\$\\{namespace\\}\\.)?(\"(?:[^\"]|\"\")*\"|[^\\s\".]+)");
    private static final Pattern OTHER_NAME_FOLLOWS = Pattern.compile("(?:::|\\.|COLLATE )$");
    private static final Pattern QUOTED = Pattern.compile("\"(?:[^\"]|\"\")*\"");
    private static final Pattern PLAIN_COLUMN = Pattern.compile("\"(?:[^\"]|\"\")*\"|[^\\s\"()]+");
    private static final Pattern POLICY_CLAUSE = Pattern.compile(";(?:using|check)=");
    private static final String ANY = "(?:\"(?:[^\"]|\"\")*\"|[^\\s\".()']+)";
    private static final String ONE = "(\"(?:[^\"]|\"\")*\"|[^\\s\".()']+)";
    private static final String NAMESPACE = "\\$\\{namespace\\}\\.";
    private static final Pattern OWNER =
            Pattern.compile(";owned_by=" + NAMESPACE + ONE + "\\." + ONE + "$");
    private static final Pattern REGCLASS =
            Pattern.compile("('(?:" + NAMESPACE + ")?)" + ONE + "('::regclass)");
    private static final Pattern STATISTICS = Pattern.compile("(CREATE STATISTICS " + NAMESPACE + ")" + ANY
            + "((?: \\([a-z_, ]*\\))? ON )(.*)( FROM (?:" + NAMESPACE + ")?)" + ONE, Pattern.DOTALL);
    private static final Pattern TRIGGER = Pattern.compile("(CREATE (?:CONSTRAINT )?TRIGGER " + ANY
            + " (?:BEFORE|AFTER|INSTEAD OF) )(.*?)( ON (?:" + NAMESPACE + ")?)" + ONE + "( .*)", Pattern.DOTALL);
    private static final Pattern RULE = Pattern.compile("(CREATE RULE " + ANY + " AS ON [A-Z]+ TO (?:"
            + NAMESPACE + ")?)" + ONE + "(.*)", Pattern.DOTALL);
    private static final Set<ObjectKind> RELATIONS = Set.of(ObjectKind.TABLE, ObjectKind.PARTITION,
            ObjectKind.FOREIGN_TABLE, ObjectKind.VIEW, ObjectKind.MATERIALIZED_VIEW, ObjectKind.SEQUENCE);

    /**
     * An object's definition after the renames, with the output columns of a
     * view to rename as well for that definition to come true.
     */
    record Renamed(String canonical, Map<String, String> outputs) { }

    private final Map<String, Map<String, String>> views = new HashMap<>();
    private final List<RenameHint> renames;
    private final Set<ObjectId> approvedDrops;
    private final SchemaSnapshot desired;
    private final Optional<SchemaSnapshot> actual;

    PgRenames(RenderOptions options, SchemaSnapshot desired, Optional<SchemaSnapshot> actual) {
        this.renames = options.renames();
        this.approvedDrops = options.approvedDrops();
        this.desired = desired;
        this.actual = actual;
    }

    /** {@code have} is the canonical definition; {@code want} shows how a new name is quoted. */
    Renamed definition(ObjectId id, String have, String want) {
        return id.kind() == ObjectKind.VIEW || id.kind() == ObjectKind.MATERIALIZED_VIEW
                ? view(id, have, want) : new Renamed(other(id, have, spelling(want)), Map.of());
    }

    private String other(ObjectId id, String text, UnaryOperator<String> spelled) {
        final var parent = id.parent().orElse(null);
        return switch (id.kind()) {
            case TABLE, PARTITION -> {
                final var at = text.lastIndexOf(";partkey=");
                yield at < 0 ? text : within(text, at + ";partkey=".length(), text.length(), id.name(), spelled);
            }
            case COLUMN -> {
                final var at = text.indexOf(";generated=");
                yield at < 0 ? REGCLASS.matcher(text).replaceAll(m -> Matcher.quoteReplacement(
                                m.group(1) + spelled.apply(relation(unquoted(m.group(2)))) + m.group(3)))
                        : within(text, at + ";generated=s:".length(), // the expression follows "s:" or "v:"
                                text.lastIndexOf(";storage="), parent, spelled);
            }
            case INDEX -> {
                final var header = INDEX_HEADER.matcher(text);
                yield !header.find() ? text : header.group(1) + spelled.apply(id.name())
                        + header.group(2) + spelled.apply(parent) + header.group(3)
                        + withColumns(text.substring(header.end()), columns(parent), spelled);
            }
            case PRIMARY_KEY, UNIQUE, CHECK, EXCLUSION -> within(text, 0, text.length(), parent, spelled);
            case FOREIGN_KEY -> {
                final var at = text.indexOf(") REFERENCES ") + ") REFERENCES ".length();
                final var open = text.indexOf('(', at);
                final var close = text.indexOf(')', open);
                final var reference = REFERENCE.matcher(text.substring(at, open));
                if (!reference.matches()) {
                    yield within(text, 0, at, parent, spelled); // a table of another schema
                }
                final var table = relation(unquoted(reference.group(2)));
                yield withColumns(text.substring(0, at), columns(parent), spelled)
                        + (reference.group(1) == null ? "" : reference.group(1)) + spelled.apply(table)
                        + withColumns(text.substring(open, close), columns(table), spelled)
                        + withColumns(text.substring(close), columns(parent), spelled);
            }
            case SEQUENCE -> {
                final var owner = OWNER.matcher(text);
                if (!owner.find()) {
                    yield text;
                }
                final var table = relation(unquoted(owner.group(1)));
                final var column = unquoted(owner.group(2));
                yield text.substring(0, owner.start()) + ";owned_by=${namespace}." + PgIdentifiers.quote(table)
                        + "." + PgIdentifiers.quote(columns(table).getOrDefault(column, column));
            }
            case TRIGGER -> {
                final var m = TRIGGER.matcher(text);
                yield !m.matches() ? text : m.group(1) + withColumns(m.group(2), columns(parent), spelled)
                        + m.group(3) + spelled.apply(relation(unquoted(m.group(4))))
                        + query(m.group(5), oldAndNew(parent), null, spelled);
            }
            case RULE -> {
                final var m = RULE.matcher(text);
                yield !m.matches() ? text : m.group(1) + spelled.apply(relation(unquoted(m.group(2))))
                        + query(m.group(3), oldAndNew(parent), null, spelled);
            }
            case POLICY -> {
                final var clause = POLICY_CLAUSE.matcher(text);
                final var at = clause.find() ? clause.start() : text.length();
                final var old = renames.stream().filter(h -> h.to().parent().isEmpty()
                        && h.to().name().equals(parent)).map(h -> h.from().name()).findFirst().orElse(parent);
                yield text.substring(0, at) + query(text.substring(at), Map.of(old, new Source(parent, true)),
                        parent, spelled);
            }
            case STATISTICS -> statistics(id.name(), text, spelled);
            default -> text;
        };
    }

    private static Map<String, Source> oldAndNew(String table) {
        return Map.of("old", new Source(table, false), "new", new Source(table, false));
    }

    private String query(String text, Map<String, Source> sources, String only, UnaryOperator<String> spelled) {
        return renamedQuery(text, names(spelled), sources, only, null)
                .map(PgQueryRenames.Renamed::text).orElse(text);
    }

    private String within(String text, int start, int end, String table, UnaryOperator<String> spelled) {
        return text.substring(0, start) + withColumns(text.substring(start, end), columns(table), spelled)
                + text.substring(end);
    }

    /** The columns come first, by name, and then the expressions. */
    private String statistics(String name, String text, UnaryOperator<String> spelled) {
        final var m = STATISTICS.matcher(text);
        if (!m.matches()) {
            return text;
        }
        final var table = relation(unquoted(m.group(5)));
        final var items = PgQueryRenames.listItems(m.group(3)).stream()
                .map(item -> withColumns(item, columns(table), spelled))
                .collect(Collectors.partitioningBy(item -> PLAIN_COLUMN.matcher(item).matches()));
        return m.group(1) + spelled.apply(name) + m.group(2) + Stream.concat(
                items.get(true).stream().sorted(Comparator.comparing(PgQueryRenames::unquoted)),
                items.get(false).stream()).collect(Collectors.joining(", ")) + m.group(4) + spelled.apply(table);
    }

    /**
     * The view keeps the names of its output columns, so that they need a
     * rename of their own to match the desired ones.
     */
    private Renamed view(ObjectId id, String have, String want) {
        final var unknown = new Renamed(have, Map.of());
        final var now = ViewParts.of(have);
        final var then = ViewParts.of(want);
        if (now.isEmpty() || then.isEmpty() || actual.isEmpty()) {
            return unknown;
        }
        final var names = names(spelling(want));
        final var before = renamedQuery(now.get().query(), names, Map.of(), null, null)
                .map(PgQueryRenames.Renamed::outputs).orElse(null);
        final var after = renamedQuery(then.get().query(), UNCHANGED, Map.of(), null, null)
                .map(PgQueryRenames.Renamed::outputs).orElse(null);
        if (before == null || after == null || before.size() != after.size()) {
            return unknown;
        }
        final var outputs = new LinkedHashMap<String, String>();
        for (int i = 0; i < before.size(); i++) {
            if (!before.get(i).equals(after.get(i))) {
                outputs.put(before.get(i), after.get(i));
            }
        }
        if (outputs.entrySet().stream().anyMatch(e -> before.contains(e.getValue())
                || !grantFollows(actual.get(), id, e.getKey(), e.getValue()))) {
            return unknown;
        }
        final var columns = renamedColumnList(now.get().columns(), before, after);
        final var query = renamedQuery(now.get().query(), names, Map.of(), null, after);
        return columns.isEmpty() || query.isEmpty() ? unknown : new Renamed("viewdef=" + query.get().text()
                + ";cols=" + columns.get() + now.get().rest(), outputs);
    }

    /** A column's own grant follows its rename, unless it must go or change. */
    private boolean grantFollows(SchemaSnapshot actual, ObjectId view, String from, String to) {
        final var old = oldId(view).name();
        final var have = actual.objects().get(new ObjectId(ObjectKind.PRIVILEGES, from, old));
        final var want = desired.objects().get(new ObjectId(ObjectKind.PRIVILEGES, to, view.name()));
        return have == null || (want == null || want.definition().equals(have.definition()))
                && Stream.of(old, view.name()).noneMatch(name ->
                        approvedDrops.contains(new ObjectId(ObjectKind.PRIVILEGES, from, name)));
    }

    private static final PgQueryRenames.Names UNCHANGED = new PgQueryRenames.Names() {
        @Override
        public String relation(String old) {
            return old;
        }

        @Override
        public Map<String, String> columns(String relation) {
            return Map.of();
        }

        @Override
        public String spelled(String name) {
            return name;
        }
    };

    private PgQueryRenames.Names names(UnaryOperator<String> spelled) {
        return new PgQueryRenames.Names() {
            @Override
            public String relation(String old) {
                return PgRenames.this.relation(old);
            }

            @Override
            public Map<String, String> columns(String relation) {
                return PgRenames.this.columns(relation);
            }

            @Override
            public String spelled(String name) {
                return spelled.apply(name);
            }
        };
    }

    private static UnaryOperator<String> spelling(String want) {
        final var quoted = QUOTED.matcher(want).results().map(MatchResult::group).collect(Collectors.toSet());
        return name -> quoted.contains(PgIdentifiers.quote(name)) ? PgIdentifiers.quote(name) : name;
    }

    /** A relation's new name; all kinds of relations share one set of names. */
    private String relation(String old) {
        return renames.stream().filter(h -> RELATIONS.contains(h.from().kind()) && h.from().name().equals(old))
                .map(h -> h.to().name()).findFirst().orElse(old);
    }

    private ObjectId oldId(ObjectId id) {
        return renames.stream().filter(h -> h.to().equals(id)).map(RenameHint::from).findFirst().orElse(id);
    }

    /** The new names of a relation's columns; a partition has those of its parent. */
    private Map<String, String> columns(String relation) {
        final var out = new HashMap<String, String>();
        for (var at = relation; at != null;) {
            final var current = at;
            for (final var hint : renames) {
                if (hint.to().kind() == ObjectKind.COLUMN
                        && hint.to().parent().orElse("").equals(current)) {
                    out.put(hint.from().name(), hint.to().name());
                }
            }
            at = desired.objects().keySet().stream()
                    .filter(id -> id.kind() == ObjectKind.PARTITION && id.name().equals(current))
                    .findFirst().flatMap(ObjectId::parent).orElse(null);
        }
        return relation == null || !out.isEmpty() ? out : viewColumns(relation);
    }

    /** The output columns that a view's own change renames. */
    private Map<String, String> viewColumns(String name) {
        final var known = views.get(name);
        if (known != null) {
            return known;
        }
        views.put(name, Map.of());
        for (final var kind : List.of(ObjectKind.VIEW, ObjectKind.MATERIALIZED_VIEW)) {
            final var id = new ObjectId(kind, name);
            final var want = desired.objects().get(id);
            final var have = actual.map(a -> a.objects().get(oldId(id))).orElse(null);
            if (want != null && have != null && !have.definition().equals(want.definition())) {
                final var renamed = view(id, have.definition().canonical(), want.definition().canonical());
                if (renamed.canonical().equals(want.definition().canonical())) {
                    views.put(name, renamed.outputs());
                }
            }
        }
        return views.get(name);
    }

    /** {@code viewdef=<query>;cols=<name type, ...>;options=...} */
    private record ViewParts(String query, String columns, String rest) {
        static Optional<ViewParts> of(String canonical) {
            final var rest = canonical.lastIndexOf(";options=");
            final var columns = rest < 0 ? -1 : canonical.lastIndexOf(";cols=", rest);
            return columns < 0 ? Optional.empty() : Optional.of(new ViewParts(
                    canonical.substring("viewdef=".length(), columns),
                    canonical.substring(columns + ";cols=".length(), rest), canonical.substring(rest)));
        }
    }

    /** {@code name type, name type}, where a name is not quoted. */
    private static Optional<String> renamedColumnList(String columns, List<String> before, List<String> after) {
        final var out = new ArrayList<String>();
        var at = 0;
        for (int i = 0; i < before.size(); i++) {
            if (!columns.startsWith(before.get(i) + " ", at)) {
                return Optional.empty();
            }
            at += before.get(i).length();
            final var next = i + 1 == before.size() ? columns.length()
                    : columns.indexOf(", " + before.get(i + 1) + " ", at);
            if (next < 0) {
                return Optional.empty();
            }
            out.add(after.get(i) + columns.substring(at, next));
            at = next + ", ".length();
        }
        return Optional.of(String.join(", ", out));
    }

    private static String withColumns(String sql, Map<String, String> columns,
                                      UnaryOperator<String> spelled) {
        return TOKENS.matcher(sql).replaceAll(match -> {
            final var token = match.group();
            final var name = token.startsWith("'") ? null : columns.get(unquoted(token));
            // the name of a function, type or collation
            return Matcher.quoteReplacement(name == null || sql.startsWith("(", match.end())
                    || OTHER_NAME_FOLLOWS.matcher(sql.substring(0, match.start())).find()
                    ? token : spelled.apply(name));
        });
    }
}
