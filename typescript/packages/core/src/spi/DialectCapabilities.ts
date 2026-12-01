import type { ObjectKind } from "../model/ObjectKind.ts";

/** What a dialect supports. */
export class DialectCapabilities {
    readonly transactionalDdl: boolean;
    readonly sessionDefaultNamespace: boolean;
    readonly supportedKinds: ReadonlySet<ObjectKind>;
    /**
     * Whether the dialect lexically anchors unqualified scratch-script object
     * DDL itself. This is distinct from a session default namespace.
     */
    readonly lexicalNamespaceAnchoring: boolean;

    constructor(transactionalDdl: boolean, sessionDefaultNamespace: boolean,
                supportedKinds: Iterable<ObjectKind>,
                lexicalNamespaceAnchoring = false) {
        this.transactionalDdl = transactionalDdl;
        this.sessionDefaultNamespace = sessionDefaultNamespace;
        this.supportedKinds = new Set(supportedKinds);
        this.lexicalNamespaceAnchoring = lexicalNamespaceAnchoring;
        Object.freeze(this);
    }
}
