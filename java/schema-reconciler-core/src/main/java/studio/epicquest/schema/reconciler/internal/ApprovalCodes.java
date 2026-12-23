package studio.epicquest.schema.reconciler.internal;

import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.HashSet;
import java.util.HexFormat;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Optional;
import java.util.Set;
import studio.epicquest.schema.reconciler.DestructiveAction;
import studio.epicquest.schema.reconciler.model.ChangeAction;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.Definition;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectIds;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.SchemaObject;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.spi.Dialect;

/**
 * The approval codes of spec 5.7. {@code actual} holds the objects under the
 * ids the changes use, and {@code oldNames} the former name of each renamed
 * one, which the children the script does not mention still refer to.
 */
final class ApprovalCodes {

    private final Dialect dialect;
    private final SchemaSnapshot actual;
    private final SchemaSnapshot desired;
    private final Map<ObjectId, Map<ObjectId, Definition>> covered;
    private final Map<String, String> oldNames;
    private Map<String, List<ObjectId>> contents;
    private List<Map<ObjectId, Set<ObjectId>>> used;

    ApprovalCodes(Dialect dialect, SchemaSnapshot actual, SchemaSnapshot desired,
                  Map<ObjectId, Map<ObjectId, Definition>> covered, Map<String, String> oldNames) {
        this.dialect = dialect;
        this.actual = actual;
        this.desired = desired;
        this.covered = covered;
        this.oldNames = oldNames;
    }

    /** Groups changes by their target, in plan order. */
    static Map<ObjectId, List<PlannedChange>> byTarget(List<PlannedChange> changes) {
        final var out = new LinkedHashMap<ObjectId, List<PlannedChange>>();
        changes.forEach(c -> out.computeIfAbsent(c.target(), k -> new ArrayList<>()).add(c));
        return out;
    }

    /**
     * What a {@code DESTRUCTIVE} change does to the object it answers for
     * (3.3): both halves of a recreate share one action, a pair that keeps the
     * object alters it, and a compound change alters its owner.
     */
    static DestructiveAction action(Dialect dialect, PlannedChange change, List<PlannedChange> siblings) {
        final var drop = siblings.stream().filter(c -> c.action() == ChangeAction.DROP).findFirst();
        if (!dialect.approvalTarget(change).equals(change.target())
                || drop.filter(dialect::keepsObject).isPresent()) {
            return DestructiveAction.ALTER;
        }
        if (change.action() != ChangeAction.ALTER && drop.isPresent()
                && siblings.stream().anyMatch(c -> c.action() == ChangeAction.CREATE)) {
            return DestructiveAction.RECREATE;
        }
        return DestructiveAction.valueOf(change.action().name());
    }

    /** The code per target of an executable {@code DESTRUCTIVE} change. */
    Map<ObjectId, String> of(List<PlannedChange> changes) {
        final var out = new HashMap<ObjectId, String>();
        byTarget(changes).forEach((target, siblings) -> {
            final var change = siblings.stream()
                    .filter(c -> c.safety() == ChangeSafety.DESTRUCTIVE).findFirst();
            if (change.isPresent() && siblings.stream().noneMatch(PlannedChange::isManual)) {
                out.put(target, code(target, action(dialect, change.get(), siblings)));
            }
        });
        return out;
    }

    private String code(ObjectId target, DestructiveAction action) {
        final var digest = sha256();
        put(digest, dialect.id());
        put(digest, action.name().toLowerCase(Locale.ROOT));
        put(digest, target);
        for (final var id : affected(target, action).stream().sorted(ObjectIds.ORDER).toList()) {
            put(digest, id);
            for (final var snapshot : List.of(actual, desired)) {
                final var definition = definition(snapshot, id);
                if (definition.isPresent()) {
                    put(digest, definition.get().canonical());
                } else {
                    digest.update((byte) '-');
                }
            }
        }
        return HexFormat.of().formatHex(digest.digest()).substring(0, 32);
    }

    private static MessageDigest sha256() {
        try {
            return MessageDigest.getInstance("SHA-256");
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }

    private static void put(MessageDigest digest, ObjectId id) {
        put(digest, id.kind().name());
        put(digest, id.parent().orElse(""));
        put(digest, id.name());
    }

    private static void put(MessageDigest digest, String field) {
        final var bytes = field.getBytes(StandardCharsets.UTF_8);
        digest.update((bytes.length + ":").getBytes(StandardCharsets.US_ASCII));
        digest.update(bytes);
    }

    /** The target, what goes or changes with it, and else what makes it change. */
    private Set<ObjectId> affected(ObjectId target, DestructiveAction action) {
        final var out = new HashSet<ObjectId>();
        out.add(target);
        if ((action == DestructiveAction.DROP || action == DestructiveAction.RECREATE)
                && PlanBuilder.PRUNE_CONTAINERS.contains(target.kind())) {
            out.addAll(contentsOf(target.name()));
            if (oldNames.containsKey(target.name())) {
                out.addAll(contentsOf(oldNames.get(target.name())));
            }
        }
        covered.getOrDefault(target, Map.of()).keySet().stream()
                .filter(this::isAffected).forEach(out::add);
        if (out.stream().noneMatch(this::differs)) {
            if (used == null) {
                used = List.of(Dependencies.prerequisitesOf(dialect, actual),
                        Dependencies.prerequisitesOf(dialect, desired));
            }
            for (final var edges : used) {
                Dependencies.reachable(target, edges).stream()
                        .filter(this::isAffected).forEach(out::add);
            }
        }
        return out;
    }

    private boolean isAffected(ObjectId id) {
        return !PlanBuilder.ANNOTATIONS.contains(id.kind()) && differs(id);
    }

    private boolean differs(ObjectId id) {
        return !definition(actual, id).equals(definition(desired, id));
    }

    private static Optional<Definition> definition(SchemaSnapshot snapshot, ObjectId id) {
        return snapshot.object(id).map(SchemaObject::definition);
    }

    private List<ObjectId> contentsOf(String parent) {
        if (contents == null) {
            contents = new HashMap<>();
            for (final var snapshot : List.of(actual, desired)) {
                for (final var id : snapshot.objects().keySet()) {
                    if (id.parent().isPresent() && PlanBuilder.PRUNE_CONTAINED.contains(id.kind())
                            && !PlanBuilder.ANNOTATIONS.contains(id.kind())) {
                        contents.computeIfAbsent(id.parent().get(), k -> new ArrayList<>()).add(id);
                    }
                }
            }
        }
        return contents.getOrDefault(parent, List.of());
    }
}
