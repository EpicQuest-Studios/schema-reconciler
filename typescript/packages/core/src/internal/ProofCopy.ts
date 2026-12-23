import type { Duration } from "../Duration.ts";
import type { ObjectId } from "../model/ObjectId.ts";
import { ObjectIds } from "../model/ObjectIds.ts";
import { ObjectKind } from "../model/ObjectKind.ts";
import type { SchemaSnapshot } from "../model/SchemaSnapshot.ts";
import type { Dialect } from "../spi/Dialect.ts";
import type { SqlConnection } from "../spi/Sql.ts";
import { ObjectFilter } from "./ObjectFilter.ts";
import type { Row } from "./ProofRows.ts";
import { ScriptProcessor } from "./ScriptProcessor.ts";

/**
 * The copy of the target that a proof runs on (spec 5.9): a namespace of the
 * same name in the scratch database, on one connection that stays open, so
 * that a database living in its connection works too.
 */
export class ProofCopy {
    readonly connection: SqlConnection;
    private readonly dialect: Dialect;
    private readonly namespace: string;
    private readonly statementTimeout: Duration | undefined;
    private readonly filter: (id: ObjectId) => boolean;
    private created = false;
    private committed = false;

    constructor(connection: SqlConnection, dialect: Dialect, namespace: string,
                statementTimeout: Duration | undefined, filter: (id: ObjectId) => boolean) {
        this.connection = connection;
        this.dialect = dialect;
        this.namespace = namespace;
        this.statementTimeout = statementTimeout;
        this.filter = filter;
    }

    /** Leaves the transaction open: until the schema is in it, the copy belongs to nobody else. */
    async create(target: SqlConnection): Promise<void> {
        await this.begin();
        await this.dialect.createProofNamespace!(this.connection, this.namespace, target);
        this.created = true;
    }

    /** Runs a script with {@code ${namespace}} bound to the copy, and commits. */
    async run(script: string): Promise<void> {
        await this.begin();
        const { sessionDefaultNamespace } = this.dialect.capabilities();
        if (sessionDefaultNamespace) {
            await this.dialect.bindSessionNamespace?.(this.connection, this.namespace);
        }
        await this.dialect.executeScript(this.connection,
                ScriptProcessor.substitute(script, this.dialect.quoteIdentifier(this.namespace)).text,
                this.namespace);
        await this.commit();
    }

    async read(): Promise<SchemaSnapshot> {
        await this.begin();
        const snapshot = await this.dialect.readSnapshot(this.connection, this.namespace);
        await this.commit();
        return ObjectFilter.apply(snapshot, this.filter);
    }

    async rows(snapshot: SchemaSnapshot): Promise<Map<string, readonly Row[]>> {
        const rows = new Map<string, readonly Row[]>();
        await this.begin();
        for (const id of [...snapshot.objects.keys()].sort(ObjectIds.ORDER)) {
            if (id.kind === ObjectKind.TABLE) {
                rows.set(id.name, await this.dialect.readRows!(this.connection, this.namespace, id));
            }
        }
        await this.commit();
        return rows;
    }

    /**
     * Removes the copy. What was never committed is gone with the rollback,
     * and the name may then already belong to somebody else.
     */
    async drop(): Promise<void> {
        await this.connection.rollback();
        if (this.created && (this.committed || !this.dialect.capabilities().transactionalDdl)) {
            await this.begin();
            await this.dialect.dropProofNamespace!(this.connection, this.namespace);
            await this.commit();
        }
        if (!this.connection.getAutoCommit()) {
            await this.connection.setAutoCommit(true);
        }
    }

    private async begin(): Promise<void> {
        if (this.dialect.capabilities().transactionalDdl && this.connection.getAutoCommit()) {
            await this.connection.setAutoCommit(false);
        }
        if (this.statementTimeout !== undefined) {
            await this.dialect.statementTimeout?.(this.connection, this.statementTimeout);
        }
    }

    /** The auto-commit round trip ends the transaction on every adapter. */
    private async commit(): Promise<void> {
        await this.connection.commit();
        this.committed ||= this.created;
        if (!this.connection.getAutoCommit()) {
            await this.connection.setAutoCommit(true);
        }
    }
}
