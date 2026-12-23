package reconciler

import (
	"context"
	"slices"
	"time"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
	"github.com/EpicQuest-Studios/schema-reconciler/go/core/spi"
)

// proofCopy is the copy of the target that a proof runs on (spec 5.9): a
// namespace of the same name in the scratch database, on one connection that
// stays open, so that a database living in its connection works too.
type proofCopy struct {
	conn             spi.Conn
	dialect          spi.Dialect
	support          spi.ProofSupporter
	namespace        string
	statementTimeout *time.Duration
	filter           ObjectFilter
	created          bool
	committed        bool
}

// create leaves the transaction open: until the schema is in it, the copy
// belongs to nobody else.
func (c *proofCopy) create(ctx context.Context, target spi.Conn) error {
	if err := c.begin(ctx); err != nil {
		return err
	}
	if err := c.support.CreateProofNamespace(ctx, c.conn, c.namespace, target); err != nil {
		return err
	}
	c.created = true
	return nil
}

// run runs a script with ${namespace} bound to the copy, and commits.
func (c *proofCopy) run(ctx context.Context, script string) error {
	if err := c.begin(ctx); err != nil {
		return err
	}
	if c.dialect.Capabilities().SessionDefaultNamespace {
		if err := spi.BindSessionNamespace(ctx, c.dialect, c.conn, c.namespace); err != nil {
			return err
		}
	}
	quoted, err := c.dialect.QuoteIdentifier(c.namespace)
	if err != nil {
		return err
	}
	text, _ := substituteNamespace(script, quoted)
	if err := c.dialect.ExecuteScript(ctx, c.conn, text, c.namespace); err != nil {
		return err
	}
	return c.commit(ctx)
}

func (c *proofCopy) read(ctx context.Context) (model.SchemaSnapshot, error) {
	if err := c.begin(ctx); err != nil {
		return model.SchemaSnapshot{}, err
	}
	snapshot, err := c.dialect.ReadSnapshot(ctx, c.conn, c.namespace)
	if err != nil {
		return model.SchemaSnapshot{}, err
	}
	return applyObjectFilter(snapshot, c.filter), c.commit(ctx)
}

func (c *proofCopy) rows(ctx context.Context, snapshot model.SchemaSnapshot) ([]seededTable, error) {
	var tables []model.ObjectId
	for id := range snapshot.Objects {
		if id.Kind == model.KindTable {
			tables = append(tables, id)
		}
	}
	slices.SortFunc(tables, model.ObjectId.Compare)
	if err := c.begin(ctx); err != nil {
		return nil, err
	}
	var out []seededTable
	for _, id := range tables {
		rows, err := c.support.ReadRows(ctx, c.conn, c.namespace, id)
		if err != nil {
			return nil, err
		}
		out = append(out, seededTable{name: id.Name, rows: rows})
	}
	return out, c.commit(ctx)
}

// drop removes the copy. What was never committed is gone with the rollback,
// and the name may then already belong to somebody else.
func (c *proofCopy) drop(ctx context.Context) error {
	if err := c.conn.Rollback(ctx); err != nil {
		return err
	}
	if c.created && (c.committed || !c.dialect.Capabilities().TransactionalDDL) {
		if err := c.begin(ctx); err != nil {
			return err
		}
		if err := c.support.DropProofNamespace(ctx, c.conn, c.namespace); err != nil {
			return err
		}
		if err := c.commit(ctx); err != nil {
			return err
		}
	}
	if !c.conn.AutoCommit() {
		return c.conn.SetAutoCommit(ctx, true)
	}
	return nil
}

func (c *proofCopy) begin(ctx context.Context) error {
	if c.dialect.Capabilities().TransactionalDDL && c.conn.AutoCommit() {
		if err := c.conn.SetAutoCommit(ctx, false); err != nil {
			return err
		}
	}
	if c.statementTimeout == nil {
		return nil
	}
	return spi.SetStatementTimeout(ctx, c.dialect, c.conn, *c.statementTimeout)
}

// commit ends the transaction with an auto-commit round trip, which does so on
// every adapter.
func (c *proofCopy) commit(ctx context.Context) error {
	if err := c.conn.Commit(ctx); err != nil {
		return err
	}
	c.committed = c.committed || c.created
	if !c.conn.AutoCommit() {
		return c.conn.SetAutoCommit(ctx, true)
	}
	return nil
}
