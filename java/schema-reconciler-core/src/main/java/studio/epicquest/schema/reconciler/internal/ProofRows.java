package studio.epicquest.schema.reconciler.internal;

import java.util.ArrayList;
import java.util.EnumSet;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Optional;
import java.util.OptionalInt;
import java.util.Set;
import studio.epicquest.schema.reconciler.Decision;
import studio.epicquest.schema.reconciler.ProofReport.ProvenTable;
import studio.epicquest.schema.reconciler.ProofReport.RowEffect;
import studio.epicquest.schema.reconciler.ProofReport.RowLoss;
import studio.epicquest.schema.reconciler.ReconcilePolicy;
import studio.epicquest.schema.reconciler.model.ChangeAction;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.RenameHint;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.spi.Dialect;

/**
 * Compares the seeded rows before and after a plan, and says which change
 * explains each loss (spec 5.9). Rows have no identity here: a table is a bag
 * of rows, so a loss is a count and never an accusation of one row.
 */
final class ProofRows {

    private static final Set<ObjectKind> CHECKED_ON_ROWS = EnumSet.of(
            ObjectKind.PRIMARY_KEY, ObjectKind.UNIQUE, ObjectKind.FOREIGN_KEY, ObjectKind.CHECK,
            ObjectKind.EXCLUSION, ObjectKind.INDEX);

    private record Found(ObjectId object, RowEffect effect, int count) { }

    /** The tables that held rows and what the plan did not keep. */
    record Compared(List<ProvenTable> tables, List<RowLoss> losses) { }

    private final Dialect dialect;
    private final ReconcilePolicy policy;
    private final PlanBuilder.Built built;
    private final List<PlannedChange> applied;
    private final SchemaSnapshot actual;
    private final SchemaSnapshot desired;

    ProofRows(Dialect dialect, ReconcilePolicy policy, PlanBuilder.Built built,
              List<PlannedChange> applied, SchemaSnapshot actual, SchemaSnapshot desired) {
        this.dialect = dialect;
        this.policy = policy;
        this.built = built;
        this.applied = applied.stream().filter(c -> c.safety() == ChangeSafety.DESTRUCTIVE).toList();
        this.actual = actual;
        this.desired = desired;
    }

    /** Rows are the stored values by column name, as text; null is SQL NULL. */
    Compared compare(Map<String, List<Map<String, String>>> before,
                     Map<String, List<Map<String, String>>> after) {
        final var tables = new ArrayList<ProvenTable>();
        final var losses = new ArrayList<RowLoss>();
        before.forEach((old, rows) -> {
            final var table = new ObjectId(ObjectKind.TABLE,
                    renamed(new ObjectId(ObjectKind.TABLE, old)).name());
            final var left = after.get(table.name());
            tables.add(new ProvenTable(table, rows.size(),
                    left == null ? OptionalInt.empty() : OptionalInt.of(left.size())));
            for (final var found : compareTable(old, table, rows, left == null ? List.of() : left)) {
                losses.add(explained(old, found));
            }
        });
        return new Compared(tables, losses);
    }

    private List<Found> compareTable(String old, ObjectId table, List<Map<String, String>> before,
                                     List<Map<String, String>> after) {
        final var found = new ArrayList<Found>();
        final var difference = before.size() - after.size();
        if (difference != 0) {
            found.add(new Found(table, difference > 0 ? RowEffect.LOST : RowEffect.ADDED,
                    Math.abs(difference)));
        }
        if (before.isEmpty() || after.isEmpty()) {
            return found;
        }
        final var kept = new ArrayList<String>();
        final var keptAs = new ArrayList<String>();
        for (final var column : before.getFirst().keySet()) {
            final var now = renamed(new ObjectId(ObjectKind.COLUMN, column, old)).name();
            final var object = new ObjectId(ObjectKind.COLUMN, now, table.name());
            if (!after.getFirst().containsKey(now)) {
                final var values = (int) before.stream().filter(row -> row.get(column) != null).count();
                if (values > 0) {
                    found.add(new Found(object, RowEffect.LOST, values));
                }
                continue;
            }
            final var count = changed(before, List.of(column), after, List.of(now));
            if (count > 0) {
                found.add(new Found(object, RowEffect.CHANGED, count));
            } else {
                kept.add(column);
                keptAs.add(now);
            }
        }
        // values that all survived may still have moved to another row
        final var count = changed(before, kept, after, keptAs);
        if (count > 0) {
            found.add(new Found(table, RowEffect.CHANGED, count));
        }
        return found;
    }

    /** The id an object of the actual snapshot has once the renames ran. */
    private ObjectId renamed(ObjectId id) {
        final var table = id.parent().map(p -> renamed(new ObjectId(ObjectKind.TABLE, p)).name());
        for (final var hint : built.renames()) {
            final var from = hint.from();
            if (from.kind() == id.kind() && from.name().equals(id.name())
                    && (from.parent().equals(id.parent()) || from.parent().equals(table))) {
                return hint.to();
            }
        }
        return new ObjectId(id.kind(), id.name(), table);
    }

    private RowLoss explained(String oldTable, Found found) {
        final var change = cause(oldTable, found);
        return new RowLoss(found.object(), found.effect(), found.count(), change.isPresent(),
                change.isPresent() && approvedByName(change.get(), found.object()),
                change.flatMap(PlannedChange::approvalCode));
    }

    /** The destructive change that accounts for a loss, if there is one. */
    private Optional<PlannedChange> cause(String oldTable, Found found) {
        if (found.effect() == RowEffect.ADDED) {
            return Optional.empty();
        }
        final var object = found.object();
        final var table = new ObjectId(ObjectKind.TABLE, object.parent().orElse(object.name()));
        final var drop = applied.stream()
                .filter(c -> c.action() == ChangeAction.DROP && c.target().equals(table)).findFirst();
        if (drop.isPresent() || object.kind() == ObjectKind.TABLE) {
            return drop.isPresent() || found.effect() != RowEffect.LOST ? drop : partitionDrop(oldTable);
        }
        // a rebuild copies every column, so it explains only those it converts or drops
        final var was = actual.objects().values().stream()
                .filter(o -> o.id().kind() == ObjectKind.COLUMN
                        && o.id().parent().equals(Optional.of(oldTable))
                        && renamed(o.id()).equals(object))
                .findFirst();
        final var wanted = desired.object(object);
        if (was.isEmpty() || wanted.isPresent()
                && wanted.get().definition().equals(was.get().definition())) {
            return Optional.empty();
        }
        return applied.stream().filter(c -> c.target().equals(object)
                || built.coveredByParent().getOrDefault(c.target(), Map.of()).containsKey(object))
                .findFirst();
    }

    /** A dropped partition takes its rows out of the partitioned table. */
    private Optional<PlannedChange> partitionDrop(String table) {
        final var parents = new HashMap<String, String>();
        for (final var id : actual.objects().keySet()) {
            if (id.kind() == ObjectKind.PARTITION) {
                parents.put(id.name(), id.parent().orElseThrow());
            }
        }
        return applied.stream().filter(c -> {
            var name = c.action() == ChangeAction.DROP && c.target().kind() == ObjectKind.PARTITION
                    ? c.target().name() : null;
            while (parents.containsKey(name)) {
                name = parents.get(name);
            }
            return table.equals(name);
        }).findFirst();
    }

    /** Approval of the kind, or of everything, does not count. */
    private boolean approvedByName(PlannedChange change, ObjectId object) {
        return change.approvalCode().filter(policy.approvedChanges()::contains).isPresent()
                || policy.destructiveObjects().get(dialect.approvalTarget(change)) == Decision.APPLY
                || policy.destructiveObjects().get(object) == Decision.APPLY;
    }

    /**
     * The changes a hook may have to prepare: those that can lose data, and new
     * constraints and indexes on an existing table, which can fail on its rows.
     */
    static List<PlannedChange> changesHooksMayServe(List<PlannedChange> applying, SchemaSnapshot actual,
                                                    SchemaSnapshot desired, List<RenameHint> renames) {
        final var existing = new HashSet<String>();
        for (final var id : actual.objects().keySet()) {
            if (id.kind() == ObjectKind.TABLE || id.kind() == ObjectKind.PARTITION) {
                existing.add(renames.stream().filter(hint -> hint.from().equals(id))
                        .map(hint -> hint.to().name()).findFirst().orElse(id.name()));
            }
        }
        return applying.stream().filter(c -> c.safety() == ChangeSafety.DESTRUCTIVE
                || c.action() == ChangeAction.CREATE && CHECKED_ON_ROWS.contains(c.target().kind())
                && c.target().parent().map(existing::contains)
                        .orElseGet(() -> desired.object(c.target()).stream()
                                .flatMap(o -> o.dependsOn().stream())
                                .anyMatch(on -> existing.contains(on.name()))))
                .toList();
    }

    /** One line for the error message: what happened, how often, and what would allow it. */
    static String describe(RowLoss loss) {
        final var unit = loss.object().kind() == ObjectKind.COLUMN ? "value" : "row";
        final var what = loss.object() + ": " + loss.count() + " " + unit + (loss.count() == 1 ? "" : "s")
                + " " + loss.effect().name().toLowerCase(java.util.Locale.ROOT);
        if (!loss.planned()) {
            return what + ", and no approved change explains it";
        }
        return what + " as planned, but not approved by name"
                + loss.approvalCode().map(code -> " (approval code " + code + ")").orElse("")
                + (loss.effect() == RowEffect.LOST ? "; if it was renamed, add a rename hint" : "");
    }

    /** How many entries of one bag have no counterpart in the other, not counting a difference in size. */
    private static int changed(List<Map<String, String>> before, List<String> columns,
                               List<Map<String, String>> after, List<String> now) {
        final var counts = new HashMap<List<String>, Integer>();
        for (final var row : before) {
            counts.merge(values(row, columns), 1, Integer::sum);
        }
        var common = 0;
        for (final var row : after) {
            final var values = values(row, now);
            final var left = Objects.requireNonNullElse(counts.get(values), 0);
            if (left > 0) {
                counts.put(values, left - 1);
                common++;
            }
        }
        return Math.min(before.size(), after.size()) - common;
    }

    private static List<String> values(Map<String, String> row, List<String> columns) {
        final var values = new ArrayList<String>(columns.size());
        for (final var column : columns) {
            values.add(row.get(column));
        }
        return values;
    }
}
