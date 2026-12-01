import { IllegalArgumentError } from "@epicquest-studios/schema-reconciler-core";
import { quoteIdentifier } from "./SqliteSql.ts";

export function quote(identifier: string): string {
    return quoteIdentifier(identifier);
}

export { quoteIdentifier };

/** `<target>__rcl_<12 hex>`; SQLite has no small identifier-length limit. */
export function scratchName(targetNamespace: string, seed: bigint | number): string {
    const suffix = "__rcl_" + seed.toString(16).padStart(12, "0");
    const prefix = targetNamespace.toLowerCase().replace(/[^a-z0-9_]/g, "_");
    if (prefix.length + suffix.length > 200) {
        throw new IllegalArgumentError("SQLite scratch namespace would be too long");
    }
    return prefix + suffix;
}
