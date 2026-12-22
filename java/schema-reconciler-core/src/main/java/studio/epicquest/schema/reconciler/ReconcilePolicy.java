package studio.epicquest.schema.reconciler;

import java.util.Arrays;
import java.util.HashMap;
import java.util.Locale;
import java.util.Map;
import java.util.Objects;
import java.util.regex.Pattern;
import java.util.stream.Collectors;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectKind;

/**
 * Policy governing what a plan may do with each safety class of change, and
 * with {@code UNSUPPORTED} differences (spec 3.3). {@code unsupported} governs
 * differences, not changes; {@code APPLY} is not permitted for it.
 * {@code unsupportedCategories} overrides {@code unsupported} per difference
 * category: for {@link ObjectKind#OTHER} objects the category is the dialect's
 * name prefix before {@code ':'} (for example {@code "extension"},
 * {@code "comment"}, {@code "policy"}; a name without a prefix is
 * {@code "relation"}), for other kinds it is the lowercased
 * {@link ObjectKind} name.
 *
 * <p>{@code destructive} can be narrowed: {@code destructiveObjects} decides
 * for one object, {@code destructiveCategories} for a kind and action
 * ({@code "column:alter"}) or a whole kind ({@code "column"}). The most
 * specific entry wins.
 *
 * @param prune opt-in deletion of objects absent from the desired state
 *        (spec 5.5)
 * @param destructiveCategories overrides of {@code destructive} per
 *        {@code <kind>} or {@code <kind>:<create|alter|drop|recreate>}
 * @param destructiveObjects overrides of {@code destructive} for single objects
 */
public record ReconcilePolicy(
        Decision additive,
        Decision rebuild,
        Decision destructive,
        Decision unsupported,
        Map<String, Decision> unsupportedCategories,
        boolean prune,
        Map<String, Decision> destructiveCategories,
        Map<ObjectId, Decision> destructiveObjects) {

    private static final Pattern DESTRUCTIVE_CATEGORY = Pattern.compile("("
            + Arrays.stream(ObjectKind.values()).filter(kind -> kind != ObjectKind.OTHER)
                    .map(ReconcilePolicy::lower).collect(Collectors.joining("|"))
            + ")(:(create|alter|drop|recreate))?");

    public ReconcilePolicy {
        Objects.requireNonNull(additive, "additive");
        Objects.requireNonNull(rebuild, "rebuild");
        Objects.requireNonNull(destructive, "destructive");
        Objects.requireNonNull(unsupported, "unsupported");
        if (unsupported == Decision.APPLY) {
            throw new IllegalArgumentException("unsupported must not be APPLY");
        }
        unsupportedCategories = Map.copyOf(
                Objects.requireNonNull(unsupportedCategories, "unsupportedCategories"));
        if (unsupportedCategories.containsValue(Decision.APPLY)) {
            throw new IllegalArgumentException("unsupported categories must not be APPLY");
        }
        destructiveCategories = Map.copyOf(
                Objects.requireNonNull(destructiveCategories, "destructiveCategories"));
        for (final var category : destructiveCategories.keySet()) {
            // a misspelt category must not silently leave its changes to the fallback
            if (!DESTRUCTIVE_CATEGORY.matcher(category).matches()) {
                throw new IllegalArgumentException("unknown destructive category '" + category
                        + "', expected <kind> or <kind>:<create|alter|drop|recreate>");
            }
        }
        destructiveObjects = Map.copyOf(
                Objects.requireNonNull(destructiveObjects, "destructiveObjects"));
    }

    public ReconcilePolicy(Decision additive, Decision rebuild, Decision destructive,
                           Decision unsupported, Map<String, Decision> unsupportedCategories,
                           boolean prune) {
        this(additive, rebuild, destructive, unsupported, unsupportedCategories, prune,
                Map.of(), Map.of());
    }

    public ReconcilePolicy(Decision additive, Decision rebuild, Decision destructive,
                           Decision unsupported) {
        this(additive, rebuild, destructive, unsupported, Map.of(), false);
    }

    public ReconcilePolicy(Decision additive, Decision rebuild, Decision destructive,
                           Decision unsupported,
                           Map<String, Decision> unsupportedCategories) {
        this(additive, rebuild, destructive, unsupported, unsupportedCategories,
                false);
    }

    public static ReconcilePolicy defaults() {
        return new ReconcilePolicy(Decision.APPLY, Decision.APPLY, Decision.FAIL, Decision.FAIL);
    }

    public static ReconcilePolicy reportOnly() {
        return new ReconcilePolicy(Decision.REPORT, Decision.REPORT, Decision.REPORT, Decision.REPORT);
    }

    public ReconcilePolicy withAdditive(Decision decision) {
        return new ReconcilePolicy(decision, rebuild, destructive, unsupported,
                unsupportedCategories, prune, destructiveCategories, destructiveObjects);
    }

    public ReconcilePolicy withRebuild(Decision decision) {
        return new ReconcilePolicy(additive, decision, destructive, unsupported,
                unsupportedCategories, prune, destructiveCategories, destructiveObjects);
    }

    public ReconcilePolicy withDestructive(Decision decision) {
        return new ReconcilePolicy(additive, rebuild, decision, unsupported,
                unsupportedCategories, prune, destructiveCategories, destructiveObjects);
    }

    /**
     * Overrides {@code destructive} for one category of change: a lowercased
     * {@link ObjectKind} name, optionally with an action, for example
     * {@code "column:alter"} or {@code "table:drop"}.
     */
    public ReconcilePolicy withDestructiveCategory(String category, Decision decision) {
        return new ReconcilePolicy(additive, rebuild, destructive, unsupported,
                unsupportedCategories, prune, with(destructiveCategories, category, decision),
                destructiveObjects);
    }

    /** Overrides {@code destructive} for the changes to one object. */
    public ReconcilePolicy withDestructiveObject(ObjectId id, Decision decision) {
        return new ReconcilePolicy(additive, rebuild, destructive, unsupported,
                unsupportedCategories, prune, destructiveCategories,
                with(destructiveObjects, id, decision));
    }

    private static <K> Map<K, Decision> with(Map<K, Decision> map, K key, Decision decision) {
        final var out = new HashMap<>(map);
        out.put(Objects.requireNonNull(key, "key"), Objects.requireNonNull(decision, "decision"));
        return out;
    }

    public ReconcilePolicy withUnsupported(Decision decision) {
        return new ReconcilePolicy(additive, rebuild, destructive, decision,
                unsupportedCategories, prune, destructiveCategories, destructiveObjects);
    }

    /** Overrides the {@code unsupported} decision for one difference category. */
    public ReconcilePolicy withUnsupportedCategory(String category, Decision decision) {
        return new ReconcilePolicy(additive, rebuild, destructive, unsupported,
                with(unsupportedCategories, category, decision), prune,
                destructiveCategories, destructiveObjects);
    }

    /** Opt-in deletion of {@code UNEXPECTED} objects (spec 5.5). */
    public ReconcilePolicy withPrune(boolean prune) {
        return new ReconcilePolicy(additive, rebuild, destructive, unsupported,
                unsupportedCategories, prune, destructiveCategories, destructiveObjects);
    }

    /** The decision governing a change of the given safety class. */
    public Decision decisionFor(ChangeSafety safety) {
        return switch (safety) {
            case ADDITIVE -> additive;
            case REBUILD -> rebuild;
            case DESTRUCTIVE -> destructive;
        };
    }

    /** The decision governing a {@code DESTRUCTIVE} change: object, then kind and action, then kind. */
    public Decision destructiveDecision(ObjectId target, DestructiveAction action) {
        final var kind = lower(target.kind());
        final var byKind = destructiveCategories.getOrDefault(kind, destructive);
        return destructiveObjects.getOrDefault(target,
                destructiveCategories.getOrDefault(kind + ":" + lower(action), byKind));
    }

    private static String lower(Enum<?> constant) {
        return constant.name().toLowerCase(Locale.ROOT);
    }

    /** The decision governing an {@code UNSUPPORTED} difference, per category override. */
    public Decision unsupportedDecision(Difference difference) {
        return unsupportedCategories.getOrDefault(
                categoryOf(difference), unsupported);
    }

    /** The policy category of a difference's object: OTHER name prefix, else kind name. */
    private static String categoryOf(Difference difference) {
        final var id = difference.id();
        if (id.kind() == ObjectKind.OTHER) {
            final var colon = id.name().indexOf(':');
            return colon < 0 ? "relation" : id.name().substring(0, colon);
        }
        return lower(id.kind());
    }
}
