import type { SqlConnection } from "@epicquest-studios/schema-reconciler-core";

/**
 * Runs `sql` until SQLite no longer reports the database as busy, or rethrows
 * the busy error once `millis` have passed.
 *
 * SQLite's own busy handler must not wait here: node:sqlite runs on the event
 * loop, so a blocking wait would starve the very in-process connection that
 * holds the file lock. The handler is off while this polls with asynchronous
 * sleeps; cross-process contention sees the same lock semantics with a small
 * additional delay.
 */
export async function executeWhenFree(connection: SqlConnection, sql: string,
        millis: number): Promise<void> {
    const deadline = performance.now() + millis;
    let previous = 0;
    try {
        const rows = await connection.query<Record<string, number>>("PRAGMA busy_timeout");
        previous = Number(Object.values(rows[0] ?? {})[0] ?? 0);
        await connection.execute("PRAGMA busy_timeout = 0");
        for (;;) {
            try {
                await connection.execute(sql);
                return;
            } catch (e) {
                const remaining = deadline - performance.now();
                if (!isBusy(e) || remaining <= 0) throw e;
                await new Promise(resolve => setTimeout(resolve,
                        Math.min(10, Math.max(1, remaining))));
            }
        }
    } finally {
        try {
            await connection.execute("PRAGMA busy_timeout = " + previous);
        } catch {
            // restoring the timeout must not mask the result
        }
    }
}

export function isBusy(e: unknown): boolean {
    const err = e as { errcode?: number; code?: string; message?: string };
    return err.errcode === 5 || err.errcode === 6
            || /SQLITE_(BUSY|LOCKED)|database is locked|database table is locked/i
                    .test(err.message ?? "");
}
