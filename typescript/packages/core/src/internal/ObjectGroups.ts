import { ObjectKind } from "../model/ObjectKind.ts";

/** Annotations that vanish with the object they describe. */
export const ANNOTATIONS: ReadonlySet<ObjectKind> = new Set([
    ObjectKind.COMMENT, ObjectKind.SECURITY_LABEL, ObjectKind.OWNERSHIP,
    ObjectKind.PRIVILEGES]);

export const PRUNE_CONTAINERS: ReadonlySet<ObjectKind> = new Set([
    ObjectKind.TABLE, ObjectKind.PARTITION, ObjectKind.FOREIGN_TABLE,
    ObjectKind.VIEW, ObjectKind.MATERIALIZED_VIEW]);

export const PRUNE_CONTAINED: ReadonlySet<ObjectKind> = new Set([
    ObjectKind.COLUMN, ObjectKind.PRIMARY_KEY, ObjectKind.UNIQUE,
    ObjectKind.FOREIGN_KEY, ObjectKind.CHECK, ObjectKind.EXCLUSION,
    ObjectKind.INDEX, ObjectKind.TRIGGER, ObjectKind.POLICY,
    ObjectKind.RULE, ObjectKind.COMMENT, ObjectKind.SECURITY_LABEL,
    ObjectKind.PRIVILEGES, ObjectKind.OWNERSHIP]);
