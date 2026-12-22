package studio.epicquest.schema.reconciler.postgresql.internal;

import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.function.UnaryOperator;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.RenameHint;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;

/** What rename hints make of the definitions that PostgreSQL prints from its catalogs. */
final class PgRenames {

    private static final Pattern TOKENS = Pattern.compile(
            "\"(?:[^\"]|\"\")*\"|'(?:[^']|'')*'|\\$\\{namespace\\}|[\\p{L}_][\\p{L}\\p{N}_$]*|[()]");
    private static final String NAME = "(?:\"(?:[^\"]|\"\")*\"|[^\\s\"]+)";
    private static final Pattern INDEX_HEADER = Pattern.compile("^(CREATE (?:UNIQUE )?INDEX )" + NAME
            + "( ON (?:ONLY )?\\$\\{namespace\\}\\.)" + NAME + "( USING \\S+ )");
    private static final Pattern REFERENCE =
            Pattern.compile("(\\$\\{namespace\\}\\.)?(\"(?:[^\"]|\"\")*\"|[^\\s\".]+)");
    private static final Pattern OTHER_NAME_FOLLOWS = Pattern.compile("(?:::|\\.|COLLATE )$");

    private PgRenames() { }

    /**
     * What the renames make of an object's canonical definition {@code text}:
     * PostgreSQL stores columns and tables by number and prints their current
     * names. {@code want} is the desired definition; it shows how a new name
     * is quoted.
     */
    static String renamedDefinition(ObjectId id, String text, String want,
                                    List<RenameHint> renames, SchemaSnapshot desired) {
        final UnaryOperator<String> spelled = name -> {
            final var quoted = PgIdentifiers.quote(name);
            return want.contains(quoted) ? quoted : name;
        };
        final var own = columnRenames(id.kind() == ObjectKind.TABLE || id.kind() == ObjectKind.PARTITION
                ? id.name() : id.parent().orElse(null), renames, desired);
        return switch (id.kind()) {
            case TABLE, PARTITION -> {
                final var at = text.lastIndexOf(";partkey=");
                yield at < 0 ? text : within(text, at + ";partkey=".length(), text.length(), own, spelled);
            }
            case COLUMN -> {
                final var at = text.indexOf(";generated=");
                yield at < 0 ? text // the expression follows "s:" or "v:"
                        : within(text, at + ";generated=s:".length(), text.lastIndexOf(";storage="),
                                own, spelled);
            }
            case INDEX -> {
                final var header = INDEX_HEADER.matcher(text);
                yield !header.find() ? text : header.group(1) + spelled.apply(id.name())
                        + header.group(2) + spelled.apply(id.parent().orElseThrow()) + header.group(3)
                        + withColumns(text.substring(header.end()), own, spelled);
            }
            case PRIMARY_KEY, UNIQUE, CHECK, EXCLUSION -> withColumns(text, own, spelled);
            case FOREIGN_KEY -> {
                final var at = text.indexOf(") REFERENCES ") + ") REFERENCES ".length();
                final var open = text.indexOf('(', at);
                final var close = text.indexOf(')', open);
                final var reference = REFERENCE.matcher(text.substring(at, open));
                if (!reference.matches()) {
                    yield within(text, 0, at, own, spelled); // a table of another schema
                }
                final var old = unquoted(reference.group(2));
                final var table = renames.stream()
                        .filter(h -> h.from().equals(new ObjectId(ObjectKind.TABLE, old)))
                        .map(h -> h.to().name()).findFirst().orElse(old);
                yield withColumns(text.substring(0, at), own, spelled)
                        + (reference.group(1) == null ? "" : reference.group(1)) + spelled.apply(table)
                        + withColumns(text.substring(open, close), columnRenames(table, renames, desired), spelled)
                        + withColumns(text.substring(close), own, spelled);
            }
            default -> text;
        };
    }

    private static String within(String text, int start, int end, Map<String, String> columns,
                                 UnaryOperator<String> spelled) {
        return text.substring(0, start) + withColumns(text.substring(start, end), columns, spelled)
                + text.substring(end);
    }

    /** The new names of a table's columns; a partition has those of its parent. */
    private static Map<String, String> columnRenames(String table, List<RenameHint> renames,
                                                     SchemaSnapshot desired) {
        final var out = new HashMap<String, String>();
        for (var at = table; at != null;) {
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
        return out;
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

    private static String unquoted(String token) {
        return token.startsWith("\"")
                ? token.substring(1, token.length() - 1).replace("\"\"", "\"") : token;
    }
}
