package studio.epicquest.schema.reconciler.internal;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashMap;
import java.util.HashSet;
import java.util.IdentityHashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import java.util.PriorityQueue;
import java.util.Set;
import java.util.stream.Collectors;
import java.util.function.Predicate;
import java.util.stream.IntStream;
import java.util.stream.Stream;
import studio.epicquest.schema.reconciler.PlanningException;
import studio.epicquest.schema.reconciler.model.ChangeAction;
import studio.epicquest.schema.reconciler.model.ChangeSafety;
import studio.epicquest.schema.reconciler.model.Definition;
import studio.epicquest.schema.reconciler.model.Difference;
import studio.epicquest.schema.reconciler.model.DifferenceType;
import studio.epicquest.schema.reconciler.model.ObjectId;
import studio.epicquest.schema.reconciler.model.ObjectIds;
import studio.epicquest.schema.reconciler.model.ObjectKind;
import studio.epicquest.schema.reconciler.model.PlannedChange;
import studio.epicquest.schema.reconciler.model.ReconcilePlan;
import studio.epicquest.schema.reconciler.model.RenameHint;
import studio.epicquest.schema.reconciler.model.SchemaObject;
import studio.epicquest.schema.reconciler.model.SchemaSnapshot;
import studio.epicquest.schema.reconciler.spi.Dialect;
import studio.epicquest.schema.reconciler.spi.RenderOptions;

/**
 * Turns differences into an ordered {@link ReconcilePlan}: covered-child
 * suppression (5.8.4), dependent-rebuild expansion (5.8.2, 5.8.3), drop/create
 * pairing (4.4), name-collision detection (5.8.7) and two-phase ordering
 * (5.8.5). With {@code prune} on, UNEXPECTED objects produce standalone
 * DROPs (5.5); with rename hints, matching from/to pairs collapse to an
 * {@code ALTER ... RENAME} plus a drift fix when the definition moved.
 */
final class PlanBuilder {

    /** Result of plan building: the plan plus covered-child expectations per parent. */
    record Built(ReconcilePlan plan, Map<ObjectId, Map<ObjectId, Definition>> coveredByParent) { }

    private static final Comparator<PlannedChange> TIE = Comparator
            .comparing((PlannedChange c) -> c.target().kind().ordinal())
            .thenComparing(c -> c.target(), ObjectIds.ORDER)
            .thenComparing(PlannedChange::nonTransactional)
            .thenComparing(c -> c.action() == ChangeAction.ALTER ? 0 : c.action() == ChangeAction.CREATE ? 1 : 2);

    /** Objects that hold rows: altered in place, never rebuilt for a dependency. */
    private static final Set<ObjectKind> ROW_HOLDERS = Set.of(ObjectKind.TABLE,
            ObjectKind.PARTITION, ObjectKind.FOREIGN_TABLE, ObjectKind.COLUMN);

    /** Annotations that vanish with the object they describe. */
    private static final Set<ObjectKind> ANNOTATIONS = Set.of(ObjectKind.COMMENT,
            ObjectKind.SECURITY_LABEL, ObjectKind.OWNERSHIP, ObjectKind.PRIVILEGES);

    private final Dialect dialect;
    private final String targetNamespace;
    private final SchemaSnapshot actual;
    private final SchemaSnapshot desired;
    private final boolean prune;
    private final List<RenameHint> renameHints;
    private final List<ObjectId> retireTargets;
    private final Predicate<ObjectId> pruneFilter;
    private final RenderOptions options;
    private List<RenameHint> activeHints = List.of();
    private Map<String, String> renamedParents = Map.of();
    private Set<ObjectId> approvedDrops = Set.of();

    PlanBuilder(Dialect dialect, String targetNamespace, SchemaSnapshot actual, SchemaSnapshot desired) {
        this(dialect, targetNamespace, actual, desired, false, List.of(),
                List.of(), id -> true, RenderOptions.DEFAULT);
    }

    PlanBuilder(Dialect dialect, String targetNamespace, SchemaSnapshot actual,
                SchemaSnapshot desired, boolean prune, List<RenameHint> renameHints,
                RenderOptions options) {
        this(dialect, targetNamespace, actual, desired, prune, renameHints,
                List.of(), id -> true, options);
    }

    PlanBuilder(Dialect dialect, String targetNamespace, SchemaSnapshot actual,
                SchemaSnapshot desired, boolean prune, List<RenameHint> renameHints,
                List<ObjectId> retireTargets, Predicate<ObjectId> pruneFilter,
                RenderOptions options) {
        this.dialect = dialect;
        this.targetNamespace = targetNamespace;
        this.actual = actual;
        this.desired = desired;
        this.prune = prune;
        this.renameHints = renameHints;
        this.retireTargets = retireTargets;
        this.pruneFilter = pruneFilter;
        this.options = options;
    }

    Built build(List<Difference> differences) {
        final var coveredByParent = coverage(differences);
        final var covered = coveredByParent.values().stream()
                .flatMap(m -> m.keySet().stream())
                .collect(Collectors.toCollection(HashSet::new));

        // active rename hints hide the UNEXPECTED(from)/MISSING(to) pair
        // (and the unexpected-column table-shape conflict) behind one
        // RENAME change plus an optional drift fix (5.5.1)
        final var renamed = activeRenames();
        this.activeHints = renamed;
        for (final var hint : renamed) {
            covered.add(hint.from());
            covered.add(hint.to());
        }
        // targeted retirements are standalone drops even when prune is off;
        // scoped pruning decides which other UNEXPECTED objects are approved
        final var retired = activeRetireTargets();
        final var retireSet = new HashSet<>(retired);
        final var pruneApproved = pruneApproved(differences, retireSet);
        renamed.forEach(hint -> pruneApproved.remove(hint.from()));
        this.approvedDrops = pruneApproved;
        // an UNEXPECTED object implicitly removed by an approved container's
        // DROP needs no DROP of its own — containment, serial ownership and
        // mirrored annotations only; ordinary dependents still fail planning
        final var pruned = suppressedUnexpected(differences, pruneApproved);

        // a parent rename carries its same-named children along: their
        // UNEXPECTED(old.x)/MISSING(new.x) pairs are the same object with
        // a moved parent, not a drop+create; a def change still gets a
        // DRIFTED fix on the new id. Children dropped under prune with
        // no desired counterpart render through the NEW parent name —
        // the old one is gone once the rename ran (5.5.1)
        final var carried = carriedChildren(renamed);
        covered.addAll(carried.suppressed());
        this.renamedParents = carried.parentNames();

        final var changes = new ArrayList<PlannedChange>();
        for (final var drift : carried.drift()) {
            changes.addAll(render(drift));
        }
        for (final var target : retired) {
            if (!covered.contains(target) && !pruned.contains(target)) {
                final var have = actual.objects().get(target);
                changes.addAll(renderRetired(new Difference(target, DifferenceType.UNEXPECTED,
                        Optional.empty(), Optional.of(have.definition()))));
            }
        }
        for (final var d : differences) {
            if (covered.contains(d.id()) || pruned.contains(d.id())) {
                continue;
            }
            if (d.type() == DifferenceType.MISSING || d.type() == DifferenceType.DRIFTED) {
                changes.addAll(render(d));
            } else if (d.type() == DifferenceType.UNEXPECTED
                    && pruneApproved.contains(d.id()) && !retireSet.contains(d.id())) {
                final var drops = render(d);
                if (drops.isEmpty()) {
                    pruned.add(d.id()); // nothing to do: another drop removes it
                }
                changes.addAll(drops);
            }
        }
        changes.addAll(tableShapeConflicts(differences, covered, pruneApproved));
        changes.removeIf(c -> covered.contains(c.target()));

        // rename changes arrive after the covered-children splice: they
        // legitimately target {@code to}, which {@code covered} holds to
        // suppress the MISSING difference — splicing them away with it
        // would silently drop the rename
        final var renameChanges = new ArrayList<PlannedChange>();
        for (final var hint : renamed) {
            final var rendered = renderRename(hint);
            // the ALTER ... RENAME must precede everything else that
            // touches {@code to} — a drift recreate's DROP targets the
            // new name, which only exists after the rename ran
            renameChanges.addAll(rendered.early());
            changes.addAll(rendered.late());
        }

        addDependentRebuilds(changes, coveredByParent, pruned);
        validatePairs(changes);
        checkNameCollisions(changes);
        final var ordered = orderChanges(changes, renameChanges);

        final var visible = differences.stream()
                .filter(d -> !covered.contains(d.id()))
                .toList();
        final var plan = new ReconcilePlan(targetNamespace, dialect.id(),
                actual.fingerprint(), desired.fingerprint(), visible, ordered);
        return new Built(plan, coveredByParent);
    }

    /**
     * The hints that are active in this diff: {@code from} exists in the
     * actual snapshot, {@code to} does not, {@code to} is desired and
     * {@code from} is not. Both sides present in actual is a conflict a
     * rename cannot resolve.
     */
    private List<RenameHint> activeRenames() {
        final var active = new ArrayList<RenameHint>();
        for (final var hint : renameHints) {
            final var haveFrom = actual.objects().containsKey(hint.from());
            final var haveTo = actual.objects().containsKey(hint.to());
            if (haveFrom && haveTo) {
                throw new PlanningException("namespace '" + targetNamespace
                        + "': rename " + hint.from() + " -> " + hint.to()
                        + " is ambiguous, both objects exist");
            }
            if (haveFrom && !haveTo && desired.objects().containsKey(hint.to())
                    && !desired.objects().containsKey(hint.from())) {
                active.add(hint);
            }
        }
        // a child is renamed through its parent's new name, so parents go first
        active.sort(Comparator.comparing((RenameHint h) -> h.from().parent().isPresent())
                .thenComparing(RenameHint::from, ObjectIds.ORDER));
        return active;
    }

    /**
     * One rename change, then a drift fix on {@code to} when the
     * definition moved. {@code early} runs before all drops (the rename
     * makes {@code to} exist); {@code late} joins the normal phases.
     */
    private RenamedChange renderRename(RenameHint hint) {
        final List<PlannedChange> early;
        try {
            early = dialect.renderRename(hint.from(), hint.to(),
                    actual, desired, targetNamespace);
        } catch (PlanningException e) {
            throw e;
        } catch (RuntimeException e) {
            throw new PlanningException("namespace '" + targetNamespace
                    + "': dialect failed to render rename " + hint.from()
                    + " -> " + hint.to(), e);
        }
        if (early == null || early.isEmpty()) {
            throw new PlanningException("namespace '" + targetNamespace
                    + "': dialect rendered no changes for rename " + hint.from()
                    + " -> " + hint.to());
        }
        final var late = new ArrayList<PlannedChange>();
        final var want = desired.objects().get(hint.to());
        final var have = actual.objects().get(hint.from());
        if (!want.definition().equals(have.definition())) {
            final var drift = new Difference(hint.to(), DifferenceType.DRIFTED,
                    Optional.of(want.definition()), Optional.of(have.definition()));
            late.addAll(render(drift));
        }
        return new RenamedChange(early, late);
    }

    private record RenamedChange(List<PlannedChange> early, List<PlannedChange> late) { }

    /**
     * Children of renamed parents: {@code suppressed} holds both sides of
     * each UNEXPECTED(old.x)/MISSING(new.x) pair that the rename carries,
     * {@code drift} the synthetic DRIFTED differences for carried
     * children whose definition also changed, and {@code parentNames}
     * the old-to-new parent name map for prune renders.
     */
    private CarriedChildren carriedChildren(List<RenameHint> renamed) {
        final var suppressed = new HashSet<ObjectId>();
        final var drift = new ArrayList<Difference>();
        final var parentNames = new LinkedHashMap<String, String>();
        for (final var hint : renamed) {
            if (hint.from().parent().isPresent()) {
                continue;
            }
            parentNames.put(hint.from().name(), hint.to().name());
            for (final var have : actual.objects().values()) {
                if (!have.id().parent().orElse("").equals(hint.from().name())) {
                    continue;
                }
                final var wantId = new ObjectId(have.id().kind(), have.id().name(),
                        hint.to().name());
                final var want = desired.objects().get(wantId);
                if (want == null) {
                    continue;
                }
                suppressed.add(have.id());
                suppressed.add(wantId);
                if (!want.definition().equals(have.definition())) {
                    drift.add(new Difference(wantId, DifferenceType.DRIFTED,
                            Optional.of(want.definition()),
                            Optional.of(have.definition())));
                }
            }
        }
        drift.sort((a, b) -> ObjectIds.ORDER.compare(a.id(), b.id()));
        return new CarriedChildren(suppressed, drift, parentNames);
    }

    private record CarriedChildren(Set<ObjectId> suppressed, List<Difference> drift,
                                   Map<String, String> parentNames) { }

    /** Retire targets present in actual, after contradiction validation. */
    private List<ObjectId> activeRetireTargets() {
        final var active = new ArrayList<ObjectId>();
        final var seen = new HashSet<ObjectId>();
        for (final var target : retireTargets) {
            if (desired.objects().containsKey(target)) {
                throw new PlanningException("namespace '" + targetNamespace
                        + "': retire target " + target + " is present in the desired state");
            }
            for (final var hint : renameHints) {
                if (target.equals(hint.from()) || target.equals(hint.to())) {
                    throw new PlanningException("namespace '" + targetNamespace
                            + "': " + target + " is both a retire target and a rename endpoint");
                }
            }
            if (actual.objects().containsKey(target) && seen.add(target)) {
                active.add(target);
            }
        }
        active.sort(ObjectIds.ORDER);
        return active;
    }

    /** The UNEXPECTED objects approved for a standalone drop. */
    private Set<ObjectId> pruneApproved(List<Difference> differences, Set<ObjectId> retired) {
        final var unexpected = differences.stream()
                .filter(d -> d.type() == DifferenceType.UNEXPECTED
                        && d.id().kind() != ObjectKind.OTHER)
                .map(Difference::id)
                .collect(Collectors.toSet());
        final var approved = new HashSet<ObjectId>(retired);
        if (!prune) {
            return approved;
        }
        final var protectedObjects = protectedUnexpected(unexpected);
        final var prereqs = Dependencies.prerequisitesOf(dialect, actual);
        for (final var id : unexpected) {
            // what an unsupported object contains stays with it: it has no drop
            final var inUnsupported = prereqs.getOrDefault(id, Set.of()).stream().anyMatch(dep ->
                    dep.kind() == ObjectKind.OTHER && !desired.objects().containsKey(dep));
            if (pruneFilter.test(id) && !protectedObjects.contains(id) && !inUnsupported) {
                approved.add(id);
            }
        }
        return approved;
    }

    /**
     * Objects protected because an unexpected container failed pruneFilter.
     * The cascade follows containment, serial ownership, mirrored annotations
     * and nested partitions transitively; explicit retire targets are added
     * back to the approved set by the caller.
     */
    private Set<ObjectId> protectedUnexpected(Set<ObjectId> unexpected) {
        final var prereqs = Dependencies.prerequisitesOf(dialect, actual);
        final var protectedObjects = new HashSet<ObjectId>();
        for (final var id : unexpected) {
            if (PRUNE_CONTAINERS.contains(id.kind()) && !pruneFilter.test(id)) {
                protectedObjects.add(id);
            }
        }
        final var containment = new HashSet<>(PRUNE_CONTAINED);
        containment.add(ObjectKind.PARTITION);
        var changed = true;
        while (changed) {
            changed = false;
            for (final var id : unexpected) {
                if (protectedObjects.contains(id)) {
                    continue;
                }
                final var deps = prereqs.getOrDefault(id, Set.of());
                final var contained = id.parent().isPresent()
                        && containment.contains(id.kind())
                        && deps.stream().anyMatch(dep -> protectedObjects.contains(dep)
                                && dep.name().equals(id.parent().orElseThrow()));
                final var serial = id.kind() == ObjectKind.SEQUENCE
                        && deps.stream().anyMatch(protectedObjects::contains);
                final var mirrored = PRUNE_MIRRORED.contains(id.kind())
                        && deps.stream().anyMatch(protectedObjects::contains);
                if (contained || serial || mirrored) {
                    protectedObjects.add(id);
                    changed = true;
                }
            }
        }
        return protectedObjects;
    }

    /** Renders a targeted retirement with a reason policy and verification can report clearly. */
    private List<PlannedChange> renderRetired(Difference difference) {
        return render(difference).stream()
                .map(c -> new PlannedChange(0, c.target(), c.action(), c.safety(),
                        c.statements(), c.expected(), "retired " + difference.id(),
                        c.nonTransactional(), c.hazard()))
                .toList();
    }

    private static final Set<ObjectKind> PRUNE_CONTAINERS = Set.of(
            ObjectKind.TABLE, ObjectKind.PARTITION, ObjectKind.FOREIGN_TABLE,
            ObjectKind.VIEW, ObjectKind.MATERIALIZED_VIEW);

    private static final Set<ObjectKind> PRUNE_CONTAINED = Set.of(
            ObjectKind.COLUMN, ObjectKind.PRIMARY_KEY, ObjectKind.UNIQUE,
            ObjectKind.FOREIGN_KEY, ObjectKind.CHECK, ObjectKind.EXCLUSION,
            ObjectKind.INDEX, ObjectKind.TRIGGER, ObjectKind.POLICY,
            ObjectKind.RULE, ObjectKind.COMMENT, ObjectKind.SECURITY_LABEL,
            ObjectKind.PRIVILEGES, ObjectKind.OWNERSHIP);

    private static final Set<ObjectKind> PRUNE_MIRRORED = Set.of(
            ObjectKind.COMMENT, ObjectKind.SECURITY_LABEL, ObjectKind.OWNERSHIP,
            ObjectKind.PRIVILEGES, ObjectKind.PUBLICATION);

    /**
     * UNEXPECTED objects implicitly removed by another UNEXPECTED object's
     * DROP — no CASCADE is ever rendered, so ordinary dependents need their
     * own standalone DROP (5.5). Only containment, serial ownership and
     * mirrored annotations are implicit removals.
     */
    private Set<ObjectId> suppressedUnexpected(List<Difference> differences,
                                                Set<ObjectId> approved) {
        if (approved.isEmpty()) {
            return new HashSet<>();
        }
        final var unexpected = differences.stream()
                .filter(d -> d.type() == DifferenceType.UNEXPECTED
                        && d.id().kind() != ObjectKind.OTHER)
                .map(Difference::id)
                .collect(Collectors.toSet());
        final var prereqs = Dependencies.prerequisitesOf(dialect, actual);
        final var suppressed = new HashSet<ObjectId>();
        for (final var id : unexpected) {
            final var deps = prereqs.getOrDefault(id, Set.of());
            if (!tiesTables(id, deps, approved, prereqs)
                            && containedInUnexpectedParent(id, deps, approved)
                    || serialOwnedByUnexpectedTable(id, deps, approved)
                    || mirroredOnUnexpected(id, deps, approved)) {
                suppressed.add(id);
            }
        }
        return suppressed;
    }

    /**
     * An object that ties its table to another dropped one goes first: a
     * foreign key, or a policy calling a routine over the table.
     */
    private static boolean tiesTables(ObjectId id, Set<ObjectId> deps, Set<ObjectId> approved,
                                      Map<ObjectId, Set<ObjectId>> prereqs) {
        final var parent = id.parent().orElse("");
        return PRUNE_CONTAINED.contains(id.kind()) && !ANNOTATIONS.contains(id.kind())
                && deps.stream().anyMatch(dep -> approved.contains(dep)
                        && !dep.name().equals(parent) && !dep.parent().equals(id.parent())
                        && (id.kind() == ObjectKind.FOREIGN_KEY
                                || Dependencies.reachable(dep, prereqs).stream().anyMatch(p ->
                                        PRUNE_CONTAINERS.contains(p.kind())
                                                && p.name().equals(parent))));
    }

    private static boolean containedInUnexpectedParent(ObjectId id,
            Set<ObjectId> prereqs, Set<ObjectId> unexpected) {
        if (!PRUNE_CONTAINED.contains(id.kind()) || id.parent().isEmpty()) {
            return false;
        }
        final var parent = id.parent().orElseThrow();
        return prereqs.stream().anyMatch(dep -> unexpected.contains(dep)
                && PRUNE_CONTAINERS.contains(dep.kind())
                && dep.name().equals(parent));
    }

    private static boolean serialOwnedByUnexpectedTable(ObjectId id,
            Set<ObjectId> prereqs, Set<ObjectId> unexpected) {
        return id.kind() == ObjectKind.SEQUENCE
                && prereqs.stream().anyMatch(dep -> unexpected.contains(dep)
                        && dep.kind() == ObjectKind.TABLE);
    }

    private static boolean mirroredOnUnexpected(ObjectId id,
            Set<ObjectId> prereqs, Set<ObjectId> unexpected) {
        return PRUNE_MIRRORED.contains(id.kind())
                && prereqs.stream().anyMatch(unexpected::contains);
    }

    private List<PlannedChange> render(Difference difference) {
        return render(difference, desired);
    }

    /** {@code from} is the actual snapshot when an object the script omits is restored. */
    private List<PlannedChange> render(Difference difference, SchemaSnapshot from) {
        final var unexpected = difference.type() == DifferenceType.UNEXPECTED;
        final var opts = new RenderOptions(options.concurrentIndexes(),
                unexpected ? renamedParents : options.renamedParents(),
                options.stagedConstraints()
                        && difference.id().parent().filter(this::tableExists).isPresent(),
                approvedDrops, activeHints);
        return renderWith(dialect, targetNamespace, difference, unexpected ? actual : from, opts);
    }

    /** Whether a table of that name is there before the run, under it or its old name. */
    private boolean tableExists(String name) {
        return actual.objects().keySet().stream().anyMatch(id ->
                (id.kind() == ObjectKind.TABLE || id.kind() == ObjectKind.PARTITION
                        || id.kind() == ObjectKind.FOREIGN_TABLE)
                && (id.name().equals(name) || name.equals(renamedParents.get(id.name()))));
    }

    private static List<PlannedChange> renderWith(Dialect dialect, String targetNamespace,
                                                  Difference difference,
                                                  SchemaSnapshot snapshot,
                                                  RenderOptions options) {
        List<PlannedChange> rendered;
        try {
            rendered = dialect.render(difference, snapshot, targetNamespace, options);
        } catch (PlanningException e) {
            if (e.getMessage() != null && e.getMessage().contains("namespace '" + targetNamespace + "'")) {
                throw e;
            }
            throw new PlanningException("namespace '" + targetNamespace + "': " + e.getMessage(), e);
        } catch (IllegalArgumentException e) {
            throw e;
        } catch (RuntimeException e) {
            throw new PlanningException(
                    "namespace '" + targetNamespace + "': dialect failed to render " + difference.id(), e);
        }
        if (rendered == null
                || rendered.isEmpty() && difference.type() != DifferenceType.UNEXPECTED) {
            throw new PlanningException("namespace '" + targetNamespace
                    + "': dialect rendered no changes for " + difference.id());
        }
        return rendered;
    }

    /** 5.8.4: for each MISSING difference, ask the dialect which children its create covers. */
    private Map<ObjectId, Map<ObjectId, Definition>> coverage(List<Difference> differences) {
        return coverageOf(dialect, targetNamespace, differences, desired);
    }

    /**
     * The covered-children map of 5.8.4 for a given difference list, change
     * list and desired snapshot; used both at plan time and by {@code apply()}
     * when the plan was issued by another engine instance. A recreated
     * object's CREATE half covers the same children a MISSING create does.
     */
    static Map<ObjectId, Map<ObjectId, Definition>> coverageOf(Dialect dialect,
            String targetNamespace, List<Difference> differences,
            SchemaSnapshot desired) {
        return coverageOf(dialect, targetNamespace, differences, List.of(), desired);
    }

    static Map<ObjectId, Map<ObjectId, Definition>> coverageOf(Dialect dialect,
            String targetNamespace, List<Difference> differences,
            List<PlannedChange> changes, SchemaSnapshot desired) {
        final var covered = new LinkedHashMap<ObjectId, Map<ObjectId, Definition>>();
        for (final var d : differences) {
            if (d.type() != DifferenceType.MISSING) {
                continue;
            }
            final var children = dialect.coveredChildren(d, desired);
            for (final var child : children) {
                if (child.equals(d.id())) {
                    continue;
                }
                final var object = desired.objects().get(child);
                if (object == null) {
                    throw new PlanningException("namespace '" + targetNamespace
                            + "': dialect claims " + d.id() + " covers " + child
                            + ", which is not in the desired snapshot");
                }
                covered.computeIfAbsent(d.id(), k -> new LinkedHashMap<>())
                        .put(child, object.definition());
            }
        }
        for (final var c : changes) {
            if (c.action() == ChangeAction.DROP
                    && desired.objects().containsKey(c.target()) && !dialect.keepsObject(c)) {
                coverRecreatedChildren(dialect, c.target(), desired, covered);
            }
        }
        return covered;
    }

    /**
     * Records the children a recreated object's CREATE fragment re-materializes
     * into {@code coveredByParent} — a partition's columns come back with its
     * {@code CREATE}, exactly as a MISSING create's covered children do.
     */
    private static void coverRecreatedChildren(Dialect dialect, ObjectId dropped,
            SchemaSnapshot desired, Map<ObjectId, Map<ObjectId, Definition>> coveredByParent) {
        for (final var child : dialect.coveredChildren(
                new Difference(dropped, DifferenceType.MISSING,
                        Optional.empty(), Optional.empty()), desired)) {
            final var object = desired.objects().get(child);
            if (object != null) {
                coveredByParent.computeIfAbsent(dropped, k -> new LinkedHashMap<>())
                        .put(child, object.definition());
            }
        }
    }

    /** 5.5: an unexpected COLUMN on an expected table is a table-shape conflict. */
    private List<PlannedChange> tableShapeConflicts(List<Difference> differences,
                                                    Set<ObjectId> covered,
                                                    Set<ObjectId> pruneApproved) {
        return differences.stream()
                .filter(d -> d.type() == DifferenceType.UNEXPECTED
                        && d.id().kind() == ObjectKind.COLUMN
                        && !covered.contains(d.id())
                        && !pruneApproved.contains(d.id())
                        && d.id().parent().isPresent())
                .filter(d -> desired.objects().containsKey(
                        new ObjectId(ObjectKind.TABLE, d.id().parent().get())))
                .map(d -> new PlannedChange(0,
                        new ObjectId(ObjectKind.TABLE, d.id().parent().get()),
                        ChangeAction.ALTER, ChangeSafety.DESTRUCTIVE, List.of(),
                        Optional.empty(), "unexpected column " + d.id().name()))
                .toList();
    }

    /**
     * 5.8.2 and 5.8.3: every dependent of a dropped or recreated object is
     * recreated via a synthetic DRIFTED render; dependents outside the desired
     * and actual snapshots, or UNEXPECTED ones, fail planning.
     */
    private void addDependentRebuilds(List<PlannedChange> changes,
                                      Map<ObjectId, Map<ObjectId, Definition>> coveredByParent,
                                      Set<ObjectId> pruned) {
        final var actualDeps = Dependencies.prerequisitesOf(dialect, actual);
        final var dependents = Dependencies.reverse(actualDeps);
        rebuildAroundAlterations(changes, dependents);

        final var targets = changes.stream().map(PlannedChange::target)
                .collect(Collectors.toCollection(HashSet::new));
        final var extra = new ArrayList<PlannedChange>();
        for (final var change : List.copyOf(changes)) {
            if (change.action() != ChangeAction.DROP || dialect.keepsObject(change)) {
                continue;
            }
            final var dropped = change.target();
            // a DROP is always half of a recreate: the object's CREATE
            // fragment re-materializes its covered children, so those
            // dependents need no rebuild of their own — they verify through
            // the parent's covered-children expectations
            if (desired.objects().containsKey(dropped)) {
                coverRecreatedChildren(dialect, dropped, desired, coveredByParent);
                final var covered = coveredByParent.get(dropped);
                if (covered != null) {
                    targets.addAll(covered.keySet());
                }
            }
            // what replaces a standalone drop's last reference in a table is an
            // alteration in place, which the drop waits for (5.8.5)
            final Predicate<ObjectId> altered = id -> !desired.objects().containsKey(dropped)
                    && ROW_HOLDERS.contains(id.kind()) && desired.objects().containsKey(id);
            for (final var dependent : Dependencies.reachable(dropped, dependents, altered)
                    .stream().sorted(ObjectIds.ORDER).toList()) {
                if (dependent.equals(dropped) || ANNOTATIONS.contains(dependent.kind())) {
                    continue;
                }
                final var have = actual.objects().get(dependent);
                if (have == null) {
                    continue;
                }
                final var want = desired.objects().get(dependent);
                if (targets.contains(dependent)) {
                    recreateInstead(changes, dropped, dependent, want);
                    continue;
                }
                if (want == null) {
                    // an out-of-namespace dependent can never be pruned —
                    // dropping the prerequisite would break it silently
                    if ("true".equals(have.attributes()
                            .get(Dialect.EXTERNAL_DEPENDENT_ATTRIBUTE))) {
                        throw new PlanningException("namespace '" + targetNamespace + "': "
                                + dependent + " depends on " + dropped
                                + " but is not part of the desired state");
                    }
                    if (pruned.contains(dependent)) {
                        // this in-namespace dependent is itself being dropped
                        // (or implicitly removed by an approved container); no rebuild
                        continue;
                    }
                    throw new PlanningException("namespace '" + targetNamespace + "': "
                            + dependent + " depends on " + dropped
                            + " but is not part of the desired state");
                }
                targets.add(dependent);
                for (final var c : renderDependent(want, dropped)) {
                    extra.add(c);
                    targets.add(c.target());
                }
            }
        }
        changes.addAll(extra);
        restoreAnnotations(changes, actualDeps, pruned);
    }

    /** 5.8.2: objects in the way of an alteration in place are recreated around it. */
    private void rebuildAroundAlterations(List<PlannedChange> changes,
                                          Map<ObjectId, Set<ObjectId>> dependents) {
        for (final var change : List.copyOf(changes)) {
            if (change.action() == ChangeAction.DROP) {
                continue;
            }
            for (final var dependent : dependents.getOrDefault(change.target(), Set.of())
                    .stream().sorted(ObjectIds.ORDER).toList()) {
                if (!dialect.mustRebuildAround(change, dependent) || hasDrop(changes, dependent)) {
                    continue;
                }
                final var want = desired.objects().get(dependent);
                if (want == null) {
                    throw new PlanningException("namespace '" + targetNamespace + "': "
                            + dependent + " depends on " + change.target()
                            + " but is not part of the desired state");
                }
                changes.removeIf(c -> c.target().equals(dependent));
                changes.addAll(renderDependent(want, change.target()));
            }
        }
    }

    private static boolean hasDrop(List<PlannedChange> changes, ObjectId target) {
        return changes.stream().anyMatch(c -> c.action() == ChangeAction.DROP
                && c.target().equals(target));
    }

    /** The changes that rebuild an object for a prerequisite: rendered as drift to itself. */
    private List<PlannedChange> renderDependent(SchemaObject want, ObjectId prerequisite) {
        final var itself = Optional.of(want.definition());
        return render(new Difference(want.id(), DifferenceType.DRIFTED, itself, itself)).stream()
                .map(c -> new PlannedChange(0, c.target(), c.action(), c.safety(),
                        c.statements(), c.expected(), "dependency of " + prerequisite,
                        c.nonTransactional(), c.hazard()))
                .toList();
    }

    /**
     * 5.8.2: a dependent altered in place still uses the prerequisite when that
     * is dropped. It is recreated instead where the dialect can; an object that
     * holds rows, or that has no recreate, keeps its alteration.
     */
    private void recreateInstead(List<PlannedChange> changes, ObjectId dropped,
                                 ObjectId dependent, SchemaObject want) {
        if (want == null || !desired.objects().containsKey(dropped)
                || ROW_HOLDERS.contains(dependent.kind())
                || changes.stream().noneMatch(c -> c.target().equals(dependent))
                || hasDrop(changes, dependent)) {
            return;
        }
        final var recreate = renderDependent(want, dropped);
        if (hasDrop(recreate, dependent)) {
            changes.removeIf(c -> c.target().equals(dependent));
            changes.addAll(recreate);
        }
    }

    /**
     * 5.8.2: a recreated object comes back without its annotations, so each is
     * issued in full — with its desired content, or as it was when the script
     * does not mention it. Its own difference, if any, assumed that the object
     * stays and is replaced.
     */
    private void restoreAnnotations(List<PlannedChange> changes,
                                    Map<ObjectId, Set<ObjectId>> actualDeps,
                                    Set<ObjectId> pruned) {
        final var recreated = changes.stream()
                .filter(c -> c.action() == ChangeAction.DROP
                        && desired.objects().containsKey(c.target()) && !dialect.keepsObject(c))
                .map(PlannedChange::target).collect(Collectors.toSet());
        if (recreated.isEmpty()) {
            return;
        }
        for (final var have : actual.objects().values()) {
            if (!ANNOTATIONS.contains(have.id().kind()) || pruned.contains(have.id())
                    || approvedDrops.contains(have.id())) {
                continue;
            }
            // directly, or through one of its columns
            final var owner = actualDeps.getOrDefault(have.id(), Set.of()).stream()
                    .flatMap(dep -> dep.kind() == ObjectKind.COLUMN
                            ? Stream.concat(Stream.of(dep),
                                    actualDeps.getOrDefault(dep, Set.of()).stream())
                            : Stream.of(dep))
                    .filter(recreated::contains).min(ObjectIds.ORDER);
            if (owner.isEmpty()) {
                continue;
            }
            changes.removeIf(c -> c.target().equals(have.id()));
            final var want = desired.objects().get(have.id());
            final var missing = new Difference(have.id(), DifferenceType.MISSING,
                    Optional.of((want == null ? have : want).definition()), Optional.empty());
            final var reason = (want == null ? "preserved on recreated " : "dependency of ")
                    + owner.orElseThrow();
            for (final var c : render(missing, want == null ? actual : desired)) {
                changes.add(new PlannedChange(0, c.target(), c.action(), c.safety(),
                        c.statements(), c.expected(), reason, c.nonTransactional(), c.hazard()));
            }
        }
    }

    /**
     * 4.4: a DROP is only ever half of a recreate, paired with a CREATE —
     * except a standalone DROP of an object the desired state does not
     * contain (a pruning drop of an UNEXPECTED object, 5.5).
     */
    private void validatePairs(List<PlannedChange> changes) {
        final var byTarget = new LinkedHashMap<ObjectId, List<PlannedChange>>();
        changes.forEach(c -> byTarget.computeIfAbsent(c.target(), k -> new ArrayList<>()).add(c));
        for (final var e : byTarget.entrySet()) {
            final var drops = e.getValue().stream().filter(c -> c.action() == ChangeAction.DROP).count();
            if (drops > 0) {
                final var creates = e.getValue().stream()
                        .filter(c -> c.action() == ChangeAction.CREATE).count();
                if (!desired.objects().containsKey(e.getKey())) {
                    // standalone DROP of an absent-from-desired object
                    // (prune, 5.5): valid only with no CREATE on the target
                    if (creates != 0) {
                        throw new PlanningException("namespace '" + targetNamespace + "': "
                                + e.getKey() + " is dropped but also created "
                                + "while absent from the desired state");
                    }
                    continue;
                }
                if (drops != creates) {
                    throw new PlanningException("namespace '" + targetNamespace + "': " + e.getKey()
                            + " has " + drops + " DROP change(s) but " + creates
                            + " CREATE change(s); a DROP is only ever half of a recreate");
                }
                // the halves must match — other actions on the same target
                // (a rename's ALTER followed by a drift recreate) carry
                // their own reason and safety
                final var pair = e.getValue().stream()
                        .filter(c -> c.action() != ChangeAction.ALTER).toList();
                final var safeties = pair.stream().map(PlannedChange::safety)
                        .collect(Collectors.toSet());
                final var reasons = pair.stream().map(PlannedChange::reason)
                        .collect(Collectors.toSet());
                if (safeties.size() != 1) {
                    throw new PlanningException("namespace '" + targetNamespace + "': the DROP and "
                            + "CREATE halves of " + e.getKey() + " have different safety classes");
                }
                if (reasons.size() != 1) {
                    throw new PlanningException("namespace '" + targetNamespace + "': the DROP and "
                            + "CREATE halves of " + e.getKey() + " have different reasons");
                }
            }
        }
    }

    /** 5.8.7: a CREATE must not collide on a name with anything not being dropped. */
    private void checkNameCollisions(List<PlannedChange> changes) {
        final var dropped = changes.stream()
                .filter(c -> c.action() == ChangeAction.DROP)
                .map(PlannedChange::target)
                .collect(Collectors.toSet());

        final var actualByScope = new HashMap<String, List<ObjectId>>();
        for (final var have : actual.objects().values()) {
            for (final var scope : dialect.nameScopes(have.id())) {
                actualByScope.computeIfAbsent(scope, k -> new ArrayList<>()).add(have.id());
            }
        }
        final var createScopes = new HashMap<String, ObjectId>();
        for (final var change : changes) {
            if (change.action() != ChangeAction.CREATE) {
                continue;
            }
            final var scopes = dialect.nameScopes(change.target());
            for (final var scope : scopes) {
                final var earlier = createScopes.putIfAbsent(scope, change.target());
                if (earlier != null && !earlier.equals(change.target())) {
                    throw new PlanningException("namespace '" + targetNamespace + "': "
                            + change.target() + " collides with " + earlier
                            + " in name scope '" + scope + "'");
                }
            }
            for (final var scope : scopes) {
                for (final var have : actualByScope.getOrDefault(scope, List.of())) {
                    if (!have.equals(change.target()) && !dropped.contains(have)) {
                        throw new PlanningException("namespace '" + targetNamespace + "': "
                                + change.target() + " collides with " + have
                                + " in name scope '" + scope + "'");
                    }
                }
            }
        }
    }

    /**
     * 5.8.5: all DROP changes in reverse dependency order of the actual
     * snapshot, then all CREATE and ALTER changes in dependency order of the
     * desired snapshot. {@code early} changes (rename ALTERs) run
     * first, in hint order — a drift fix on the new name cannot touch
     * it before the rename made it exist.
     */
    private List<PlannedChange> orderChanges(List<PlannedChange> changes,
                                             List<PlannedChange> early) {
        final var actualDeps = Dependencies.prerequisitesOf(dialect, actual);
        final var desiredDeps = Dependencies.withPreserved(changes,
                Dependencies.prerequisitesOf(dialect, desired), actualDeps);
        final var actualDependents = Dependencies.reverse(actualDeps);
        // nothing else may run while a kept object is out of service
        final var kept = changes.stream()
                .filter(c -> c.action() == ChangeAction.DROP && dialect.keepsObject(c))
                .map(PlannedChange::target).collect(Collectors.toSet());
        final var keptLast = Comparator.comparing(
                (PlannedChange c) -> kept.contains(c.target()));

        final var late = lateDrops(changes, actualDeps, actualDependents);
        final var drops = changes.stream().filter(c -> c.action() == ChangeAction.DROP
                && !late.contains(c.target())).toList();
        final var creates = changes.stream()
                .filter(c -> c.action() != ChangeAction.DROP).toList();
        final var lateDrops = changes.stream().filter(c -> late.contains(c.target())).toList();
        addContainedUses(changes, actualDeps, actualDependents);

        final var ordered = new ArrayList<PlannedChange>(early);
        ordered.addAll(topologicalOrder(drops, actualDependents, keptLast.thenComparing(TIE)));
        ordered.addAll(topologicalOrder(creates, desiredDeps,
                keptLast.reversed().thenComparing(TIE)));
        ordered.addAll(topologicalOrder(lateDrops, actualDependents, keptLast.thenComparing(TIE)));
        return IntStream.range(0, ordered.size())
                .mapToObj(i -> {
                    final var c = ordered.get(i);
                    return new PlannedChange(i + 1, c.target(), c.action(), c.safety(),
                            c.statements(), c.expected(), c.reason(),
                            c.nonTransactional(), c.hazard());
                })
                .toList();
    }

    /** What a dropped table takes along still uses other objects until then. */
    private static void addContainedUses(List<PlannedChange> changes,
            Map<ObjectId, Set<ObjectId>> actualDeps, Map<ObjectId, Set<ObjectId>> actualDependents) {
        final var dropped = dropTargets(changes);
        for (final var id : actualDeps.keySet().stream().sorted(ObjectIds.ORDER).toList()) {
            if (dropped.contains(id) || !PRUNE_CONTAINED.contains(id.kind())) {
                continue;
            }
            final var prereqs = actualDeps.get(id);
            final var owner = prereqs.stream().filter(p -> PRUNE_CONTAINERS.contains(p.kind())
                    && p.name().equals(id.parent().orElse(null)) && dropped.contains(p)).findFirst();
            if (owner.isEmpty()) {
                continue;
            }
            for (final var used : prereqs.stream().sorted(ObjectIds.ORDER).toList()) {
                if (!used.equals(owner.get()) && dropped.contains(used)
                        && !Dependencies.reachable(owner.get(), actualDependents).contains(used)) {
                    actualDependents.get(used).add(owner.get());
                }
            }
        }
    }

    private static Set<ObjectId> dropTargets(List<PlannedChange> changes) {
        return changes.stream().filter(c -> c.action() == ChangeAction.DROP)
                .map(PlannedChange::target).collect(Collectors.toSet());
    }

    /**
     * 5.8.5: standalone drops of objects that a surviving object still refers
     * to until its alteration in place has run, and of what only those need.
     * A drop that frees a name for a create cannot wait.
     */
    private Set<ObjectId> lateDrops(List<PlannedChange> changes,
            Map<ObjectId, Set<ObjectId>> prerequisites, Map<ObjectId, Set<ObjectId>> dependents) {
        final var dropped = dropTargets(changes);
        final var created = changes.stream().filter(c -> c.action() == ChangeAction.CREATE)
                .flatMap(c -> dialect.nameScopes(c.target()).stream()).collect(Collectors.toSet());
        final Predicate<ObjectId> standalone = id -> dropped.contains(id)
                && !desired.objects().containsKey(id)
                && dialect.nameScopes(id).stream().noneMatch(created::contains);
        final var late = new HashSet<ObjectId>();
        final var queue = new ArrayDeque<ObjectId>();
        dropped.stream().filter(standalone)
                .filter(id -> dependents.getOrDefault(id, Set.of()).stream().anyMatch(d ->
                        !dropped.contains(d) && desired.objects().containsKey(d)))
                .forEach(queue::add);
        while (!queue.isEmpty()) {
            final var id = queue.pop();
            if (late.add(id)) {
                prerequisites.getOrDefault(id, Set.of()).stream().filter(standalone)
                        .forEach(queue::add);
            }
        }
        return late;
    }

    /**
     * Orders changes so that each target comes after the targets in {@code edges}
     * it can reach: for creates, its prerequisites (desired graph); for drops,
     * its dependents (reversed actual graph). {@code ties} is 5.8.5's order.
     */
    private List<PlannedChange> topologicalOrder(
            List<PlannedChange> changes, Map<ObjectId, Set<ObjectId>> edges,
            Comparator<PlannedChange> ties) {
        final var targets = changes.stream().map(PlannedChange::target)
                .collect(Collectors.toSet());

        final var predecessors = new LinkedHashMap<PlannedChange, Set<ObjectId>>();
        final var dependentsOfTarget = new HashMap<ObjectId, List<PlannedChange>>();
        for (final var c : changes) {
            final var prereqs = new HashSet<ObjectId>(Dependencies.reachable(c.target(), edges));
            prereqs.retainAll(targets);
            predecessors.put(c, prereqs);
            for (final var prereq : prereqs) {
                dependentsOfTarget.computeIfAbsent(prereq, k -> new ArrayList<>()).add(c);
            }
        }

        // several alterations of one object keep the order they were rendered in
        final var position = new IdentityHashMap<PlannedChange, Integer>();
        changes.forEach(c -> position.put(c, position.size()));
        final var ready = new PriorityQueue<PlannedChange>(ties.thenComparing(position::get));
        predecessors.forEach((c, prereqs) -> {
            if (prereqs.isEmpty()) {
                ready.add(c);
            }
        });
        final var out = new ArrayList<PlannedChange>();
        while (!ready.isEmpty()) {
            final var c = ready.poll();
            out.add(c);
            for (final var dependent : dependentsOfTarget.getOrDefault(c.target(), List.of())) {
                if (dependent != c && predecessors.get(dependent).remove(c.target())
                        && predecessors.get(dependent).isEmpty()) {
                    ready.add(dependent);
                }
            }
        }
        if (out.size() < changes.size()) {
            final var cycle = predecessors.entrySet().stream()
                    .filter(e -> !e.getValue().isEmpty()).map(e -> e.getKey().target()).toList();
            throw new PlanningException(
                    "namespace '" + targetNamespace + "': dependency cycle involving " + cycle);
        }
        return out;
    }
}
