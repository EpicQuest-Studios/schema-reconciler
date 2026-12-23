package studio.epicquest.schema.reconciler.postgresql.internal;

import java.util.ArrayList;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import java.util.regex.Pattern;

/** What renames do to the text of a query that PostgreSQL prints from its catalogs. */
final class PgQueryRenames {

    /** What the renames mean for the text of a query. Relations have their new names here. */
    interface Names {
        /** The new name of a relation. */
        String relation(String old);

        /** The new names of a relation's columns, by their old ones. */
        Map<String, String> columns(String relation);

        /** A name as the definition spells it. */
        String spelled(String name);
    }

    /** A query with the names it has after the renames, and its former output columns. */
    record Renamed(String text, List<String> outputs) { }

    /** {@code own}: whether the relation is known by its own name rather than an alias. */
    record Source(String relation, boolean own) { }

    /**
     * {@code depth} counts the parentheses around the token; a parenthesis
     * counts as outside. {@code nested}: a query in parentheses holds the
     * token. {@code outer}: the token is in the query itself or a part of its
     * UNION, not in a query within.
     */
    private record Token(String text, int start, int end, int depth, boolean nested, boolean outer) { }

    private static final Pattern TOKENS = Pattern.compile("\"(?:[^\"]|\"\")*\"|'(?:[^']|'')*'|\\$\\{namespace\\}"
            + "|[\\p{L}_][\\p{L}\\p{N}_$]*|[0-9][0-9A-Za-z_.]*|::|=>|\\S");
    private static final Pattern NAME = Pattern.compile("(?![A-Z])[\"\\p{L}_].*", Pattern.DOTALL);
    private static final Set<String> AFTER_SOURCES = Set.of("", ";", "WHERE", "GROUP", "HAVING", "WINDOW",
            "UNION", "INTERSECT", "EXCEPT", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR");
    /** What a name after these names is not a column. */
    private static final Set<String> BEFORE_OTHER_NAME = Set.of("AS", "::", "COLLATE", "OVER", "WINDOW");
    private static final Set<String> QUERY_STARTS = Set.of("SELECT", "WITH", "VALUES");
    private static final Set<String> BEFORE_PART = Set.of("", "(", "UNION", "INTERSECT", "EXCEPT");

    private PgQueryRenames() { }

    /**
     * PostgreSQL stores a query by relation and column numbers and prints their
     * current names. A selected column keeps the name it had: {@code SELECT v}
     * becomes {@code SELECT w AS v}. {@code sources} are the names that
     * relations have besides those in FROM, {@code onlySource} is the relation
     * whose columns need no qualifier, or null, and {@code newOutputs} are the
     * names of the output columns when they change, or null.
     *
     * <p>Empty when the text is one this cannot tell for: a join USING a
     * renamed column.
     */
    static Optional<Renamed> renamedQuery(String text, Names names, Map<String, Source> sources,
                                          String onlySource, List<String> newOutputs) {
        final var ts = tokenize(text);
        final var out = new ArrayList<>(ts.stream().map(Token::text).toList());
        final var known = new HashMap<String, Optional<Source>>();
        sources.forEach((name, source) -> declare(known, name, source));

        var only = onlySource;
        final var aliases = new HashSet<Integer>();
        final var selects = new ArrayList<Integer>();
        final var withNames = new HashSet<String>();
        for (int i = 0; i < ts.size(); i++) {
            if (at(ts, i).equals("SELECT")) {
                selects.add(i);
            }
            if (at(ts, i + 1).equals("AS") && Set.of("(", "MATERIALIZED", "NOT").contains(at(ts, i + 2))) {
                withNames.add(unquoted(at(ts, i)));
            }
        }
        final var outer = selects.stream().filter(i -> ts.get(i).outer()).toList();
        final var isSource = sourcePositions(ts);
        for (int i = 0; i < ts.size(); i++) {
            final var qualified = at(ts, i).equals("${namespace}");
            final var place = qualified ? i + 2 : i;
            if (!isName(at(ts, place)) || at(ts, place + 1).equals("(") || !qualified
                    && (!isSource[i] || at(ts, i + 1).equals(".") || withNames.contains(unquoted(at(ts, i))))) {
                continue;
            }
            final var old = unquoted(at(ts, place));
            final var relation = names.relation(old);
            if (!relation.equals(old)) {
                out.set(place, names.spelled(relation));
            }
            aliases.add(place);
            if (!isSource[i]) {
                continue;
            }
            var next = place + 1;
            if (!isName(at(ts, next))) {
                declare(known, old, new Source(relation, true));
            } else {
                aliases.add(next);
                if (!at(ts, next + 1).equals("(")) {
                    declare(known, unquoted(at(ts, next)), new Source(relation, false));
                }
                next++;
            }
            // the columns of a query's only relation are printed without a qualifier
            if (outer.size() == 1 && !ts.get(i).nested() && ts.get(i).depth() == 0
                    && AFTER_SOURCES.contains(at(ts, next)) && (at(ts, i - 1).equals("FROM")
                            || at(ts, i - 1).equals("ONLY") && at(ts, i - 2).equals("FROM"))) {
                only = relation;
            }
        }

        final var renamed = new HashSet<String>();
        known.values().stream().flatMap(Optional::stream).map(s -> names.columns(s.relation()))
                .forEach(columns -> columns.forEach((from, to) -> renamed.addAll(List.of(from, to))));
        for (int i = 0; i < ts.size(); i++) {
            if (at(ts, i).equals("USING") && at(ts, i + 1).equals("(")) {
                for (int j = i + 2; j < ts.size() && !at(ts, j).equals(")"); j++) {
                    if (renamed.contains(unquoted(at(ts, j)))) {
                        return Optional.empty();
                    }
                }
            }
            if (!isName(at(ts, i)) || aliases.contains(i)) {
                continue;
            }
            final var name = unquoted(at(ts, i));
            String column = null;
            if (at(ts, i - 1).equals(".")) {
                if (isName(at(ts, i - 2)) && !at(ts, i - 3).equals(".") && !at(ts, i + 1).equals("(")) {
                    column = known.getOrDefault(unquoted(at(ts, i - 2)), Optional.empty())
                            .map(source -> names.columns(source.relation()).get(name)).orElse(null);
                }
            } else if (at(ts, i + 1).equals(".")) {
                column = known.getOrDefault(name, Optional.empty()).filter(Source::own)
                        .map(Source::relation).filter(r -> !r.equals(name)).orElse(null);
            } else if (only != null && !ts.get(i).nested() && !at(ts, i + 1).equals("(")
                    && !at(ts, i + 1).equals("=>") && !BEFORE_OTHER_NAME.contains(at(ts, i - 1))) {
                column = names.columns(only).get(name);
            }
            if (column != null) {
                out.set(i, names.spelled(column));
            }
        }

        final var dropped = new HashSet<Integer>();
        final var former = new ArrayList<String>();
        for (final var select : selects) {
            final var isOuter = ts.get(select).outer();
            final var items = selected(ts, select);
            for (int k = 0; k < items.size(); k++) {
                final var start = items.get(k)[0];
                final var end = items.get(k)[1];
                final var named = at(ts, end - 2).equals("AS");
                final var last = named ? end - 3 : end - 1; // of the expression
                final var plain = isName(at(ts, last)) && (last == start || last == start + 2
                        && at(ts, start + 1).equals(".") && isName(at(ts, start)));
                final var old = named ? unquoted(at(ts, end - 1)) : plain ? unquoted(at(ts, last)) : "";
                if (isOuter && select.equals(outer.getFirst())) {
                    former.add(old);
                }
                if (old.isEmpty()) {
                    continue; // a whole row, or a name nobody can see
                }
                final var next = isOuter && newOutputs != null && k < newOutputs.size() ? newOutputs.get(k) : old;
                if (plain && unquoted(out.get(last)).equals(next)) {
                    if (named) {
                        dropped.addAll(List.of(end - 2, end - 1));
                    }
                } else if (named) {
                    out.set(end - 1, names.spelled(next));
                } else {
                    out.set(last, out.get(last) + " AS " + names.spelled(next));
                }
            }
        }

        final var result = new StringBuilder();
        var end = 0;
        for (int i = 0; i < ts.size(); i++) {
            if (!dropped.contains(i)) {
                result.append(text, end, ts.get(i).start()).append(out.get(i));
            }
            end = ts.get(i).end();
        }
        return Optional.of(new Renamed(result.append(text.substring(end)).toString(), former));
    }

    /** A name that stands for two sources stands for none. */
    private static void declare(Map<String, Optional<Source>> known, String name, Source source) {
        known.merge(name, Optional.of(source), (a, b) -> a.equals(b) ? a : Optional.empty());
    }

    private static String at(List<Token> ts, int i) {
        return i < 0 || i >= ts.size() ? "" : ts.get(i).text();
    }

    private static final class Group {
        private boolean select;
        private boolean from;
    }

    /** Whether a relation, function or query in FROM begins at each token. */
    private static boolean[] sourcePositions(List<Token> ts) {
        final var is = new boolean[ts.size()];
        final var groups = new ArrayList<Group>(List.of(new Group()));
        for (int i = 0; i < is.length; i++) {
            final var before = at(ts, i - 1);
            final var group = groups.getLast();
            is[i] = switch (before) {
                case "JOIN" -> true;
                case "FROM", "," -> group.from;
                case "ONLY", "LATERAL", "(" -> is[i - 1];
                default -> false;
            };
            final var text = at(ts, i);
            if (text.equals("(")) {
                groups.add(new Group());
            } else if (text.equals(")")) {
                if (groups.size() > 1) {
                    groups.removeLast();
                }
            } else if (text.equals("SELECT")) {
                group.select = true;
                group.from = false;
            } else if (text.equals("FROM")) {
                group.from = group.select && !before.equals("DISTINCT");
            } else if (AFTER_SOURCES.contains(text)) {
                group.from = false;
            }
        }
        return is;
    }

    /** The items of a comma-separated list. */
    static List<String> listItems(String text) {
        final var items = new ArrayList<String>();
        var start = 0;
        for (final var t : tokenize(text)) {
            if (t.text().equals(",") && t.depth() == 0) {
                items.add(text.substring(start, t.start()).strip());
                start = t.end();
            }
        }
        items.add(text.substring(start).strip());
        return items;
    }

    /** The items of a select list, each as its first token and the one after its last. */
    private static List<int[]> selected(List<Token> ts, int select) {
        final var depth = ts.get(select).depth();
        var start = select + 1;
        if (at(ts, start).equals("DISTINCT")) {
            start++;
            if (at(ts, start).equals("ON")) {
                start += 2;
                while (start < ts.size() && ts.get(start).depth() > depth) {
                    start++;
                }
                start++;
            }
        }
        final var items = new ArrayList<int[]>();
        var i = start;
        for (; i < ts.size() && ts.get(i).depth() >= depth; i++) {
            final var text = at(ts, i);
            if (ts.get(i).depth() > depth) {
                continue;
            }
            if (text.equals("FROM") ? !at(ts, i - 1).equals("DISTINCT") : AFTER_SOURCES.contains(text)) {
                break;
            }
            if (text.equals(",")) {
                items.add(new int[] {start, i});
                start = i + 1;
            }
        }
        if (i > start) {
            items.add(new int[] {start, i});
        }
        return items;
    }

    private record Level(boolean nested, boolean outer) { }

    private static List<Token> tokenize(String text) {
        final var found = TOKENS.matcher(text).results().toList();
        final var nesting = new ArrayList<>(List.of(new Level(false, true)));
        final var ts = new ArrayList<Token>();
        for (int i = 0; i < found.size(); i++) {
            final var token = found.get(i).group();
            if (token.equals(")") && nesting.size() > 1) {
                nesting.removeLast();
            }
            final var level = nesting.getLast();
            ts.add(new Token(token, found.get(i).start(), found.get(i).end(), nesting.size() - 1,
                    level.nested(), level.outer()));
            if (token.equals("(")) {
                final var before = at(ts, i - 1).equals("ALL") ? at(ts, i - 2) : at(ts, i - 1);
                final var next = i + 1 < found.size() ? found.get(i + 1).group() : "";
                nesting.add(new Level(level.nested() || QUERY_STARTS.contains(next), level.outer()
                        && BEFORE_PART.contains(before) && (next.equals("(") || next.equals("SELECT"))));
            }
        }
        return ts;
    }

    /** A quoted or lower-case word: PostgreSQL prints its keywords in capitals. */
    private static boolean isName(String token) {
        return NAME.matcher(token).matches();
    }

    static String unquoted(String token) {
        return token.startsWith("\"")
                ? token.substring(1, token.length() - 1).replace("\"\"", "\"") : token;
    }
}
