-- Migrations every SQLite implementation must carry out: create "actual",
-- reconcile to "desired" with prune and destructive changes approved, then a
-- second run must find nothing to do.
--   -- rename: KIND [parent.]from -> [parent.]to   a rename hint
--   -- check: <query> => <value>   the first column of the first row afterwards

-- case: a pruned column under a constraint, an index and a generated column
-- check: SELECT a || count(*) FROM t => x1
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT, b INTEGER CHECK (b <> 5), c INTEGER AS (b * 2), UNIQUE (b));
CREATE INDEX i ON t (b, a);
INSERT INTO t (id, a, b) VALUES (1, 'x', 2);
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT);
CREATE INDEX i ON t (a);

-- case: a pruned primary-key column
-- check: SELECT count(*) FROM t => 2
-- actual
CREATE TABLE t (a INTEGER, b TEXT, PRIMARY KEY (a, b));
INSERT INTO t VALUES (1, 'x'), (2, 'y');
-- desired
CREATE TABLE t (b TEXT, c INTEGER DEFAULT 7);

-- case: a pruned column that a trigger mentions
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT);
CREATE TABLE u (id INTEGER PRIMARY KEY);
CREATE TRIGGER x AFTER INSERT ON u BEGIN UPDATE t SET a = 'n'; END;
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY);
CREATE TABLE u (id INTEGER PRIMARY KEY);
CREATE TRIGGER x AFTER INSERT ON u BEGIN UPDATE t SET id = 1; END;

-- case: a pruned column beside a view of a dropped table
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT);
CREATE TABLE u (id INTEGER PRIMARY KEY);
CREATE VIEW v AS SELECT id FROM u;
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY);
CREATE VIEW v AS SELECT id FROM t;

-- case: a rebuilt table that another table's trigger uses
-- check: SELECT a FROM t => 1
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT);
CREATE TABLE u (id INTEGER PRIMARY KEY);
CREATE TRIGGER x AFTER INSERT ON u BEGIN DELETE FROM t WHERE 0; END;
INSERT INTO t VALUES (1, '1');
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER);
CREATE TABLE u (id INTEGER PRIMARY KEY);
CREATE TRIGGER x AFTER INSERT ON u BEGIN DELETE FROM t WHERE 0; END;

-- case: a rebuilt table under a view that changes too
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT);
CREATE TABLE u (id INTEGER PRIMARY KEY, b TEXT);
CREATE VIEW v AS SELECT a FROM t;
CREATE VIEW w AS SELECT * FROM v;
CREATE TRIGGER x INSTEAD OF DELETE ON v BEGIN DELETE FROM t; END;
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER);
CREATE TABLE u (id INTEGER PRIMARY KEY, b INTEGER);
CREATE VIEW v AS SELECT b FROM u;
CREATE VIEW w AS SELECT * FROM v;
CREATE TRIGGER x INSTEAD OF DELETE ON v BEGIN DELETE FROM t; END;

-- case: several constraints dropped from one table
-- check: SELECT count(*) FROM t => 1
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT UNIQUE, b TEXT UNIQUE, CONSTRAINT k CHECK (a <> 'z'), CHECK (b <> 'z'));
CREATE INDEX i ON t (a);
INSERT INTO t VALUES (1, 'x', 'y');
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT, b TEXT);

-- case: a rebuild beside direct changes of the same table
-- check: SELECT a || b || c FROM t => 1y7
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT, b TEXT NOT NULL, z TEXT, CONSTRAINT k CHECK (z <> 'q'));
CREATE INDEX i ON t (z);
INSERT INTO t VALUES (1, '1', 'y', 'z');
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c INTEGER DEFAULT 7, CONSTRAINT n CHECK (c <> 5));
CREATE INDEX j ON t (c);

-- case: a parent key and the foreign key onto it change together
-- check: SELECT count(*) FROM c => 1
-- actual
CREATE TABLE p (id INTEGER PRIMARY KEY, a TEXT UNIQUE, b TEXT);
CREATE TABLE c (id INTEGER PRIMARY KEY, x TEXT REFERENCES p (a));
INSERT INTO p VALUES (1, 'k', 'k');
INSERT INTO c VALUES (1, 'k');
-- desired
CREATE TABLE p (id INTEGER PRIMARY KEY, a TEXT, b TEXT UNIQUE);
CREATE TABLE c (id INTEGER PRIMARY KEY, x TEXT REFERENCES p (b));

-- case: a unique constraint is dropped while its foreign key goes
-- actual
CREATE TABLE p (id INTEGER PRIMARY KEY, a TEXT UNIQUE);
CREATE TABLE c (id INTEGER PRIMARY KEY, x TEXT REFERENCES p (a));
-- desired
CREATE TABLE p (id INTEGER PRIMARY KEY, a TEXT);
CREATE TABLE c (id INTEGER PRIMARY KEY, x TEXT);

-- case: no column survives but the rows do
-- check: SELECT count(b) FROM t WHERE b = 'n' => 2
-- actual
CREATE TABLE t (a TEXT);
INSERT INTO t VALUES ('x'), ('y');
-- desired
CREATE TABLE t (b TEXT DEFAULT 'n');

-- case: a renamed column of a rebuilt table keeps its values
-- rename: COLUMN t.a -> t.b
-- check: SELECT b FROM t => precious
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT, c TEXT);
INSERT INTO t VALUES (1, 'precious', '2');
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, b TEXT, c INTEGER);

-- case: a renamed column whose own type changes
-- rename: COLUMN t.a -> t.b
-- check: SELECT b FROM t => 42
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT UNIQUE);
INSERT INTO t VALUES (1, '42');
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, b INTEGER UNIQUE);

-- case: a renamed table that is rebuilt
-- rename: TABLE t -> u
-- check: SELECT a FROM u => precious
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT, c TEXT, gone TEXT);
CREATE INDEX i ON t (gone);
INSERT INTO t VALUES (1, 'precious', '2', 'z');
-- desired
CREATE TABLE u (id INTEGER PRIMARY KEY, a TEXT, c INTEGER);
CREATE INDEX i ON u (a);

-- case: columns added with references and checks of their own
-- check: SELECT count(*) FROM t => 1
-- actual
CREATE TABLE u (id INTEGER PRIMARY KEY);
CREATE TABLE t (id INTEGER PRIMARY KEY, z INTEGER REFERENCES u (id), FOREIGN KEY (id) REFERENCES t (id));
INSERT INTO t VALUES (1, NULL);
-- desired
CREATE TABLE u (id INTEGER PRIMARY KEY);
CREATE TABLE t (id INTEGER PRIMARY KEY, z INTEGER REFERENCES u (id), a INTEGER REFERENCES u (id) ON DELETE SET NULL, b INTEGER CHECK (b > a), FOREIGN KEY (id) REFERENCES t (id));

-- case: a generated column over a column added with it
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY);
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER AS (b * 2), b INTEGER);

-- case: a renamed table and a renamed column of it
-- rename: TABLE t -> u
-- rename: COLUMN t.a -> u.b
-- check: SELECT b FROM u => precious
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT);
INSERT INTO t VALUES (1, 'precious');
-- desired
CREATE TABLE u (id INTEGER PRIMARY KEY, b TEXT);

-- case: an index on a column that lands in another position
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, z TEXT);
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, b TEXT, a TEXT, z TEXT);
CREATE INDEX i ON t (b, z DESC, a || 'x');

-- case: two pruned tables joined by a foreign key
-- actual
CREATE TABLE p (id INTEGER PRIMARY KEY);
CREATE TABLE c (id INTEGER PRIMARY KEY, p INTEGER REFERENCES p (id));
-- desired

-- case: a rebuilt table with a trigger and a reference to a pruned table
-- actual
CREATE TABLE p (id INTEGER PRIMARY KEY);
CREATE TABLE t (id INTEGER PRIMARY KEY, a TEXT REFERENCES p (id));
CREATE TRIGGER x AFTER INSERT ON t BEGIN DELETE FROM p; END;
CREATE TRIGGER y AFTER DELETE ON t BEGIN DELETE FROM p; END;
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER);
CREATE TRIGGER x AFTER INSERT ON t BEGIN DELETE FROM t; END;

-- case: two pruned tables that use each other through a trigger
-- actual
CREATE TABLE p (id INTEGER PRIMARY KEY);
CREATE TABLE c (id INTEGER PRIMARY KEY, p INTEGER REFERENCES p (id));
CREATE TRIGGER x AFTER INSERT ON p BEGIN DELETE FROM c; END;
-- desired

-- case: the primary key that made the columns of a strict table not null goes
-- actual
CREATE TABLE t (a TEXT, b INTEGER, PRIMARY KEY (a, b)) STRICT;
-- desired
CREATE TABLE t (a TEXT, b INTEGER) STRICT;

-- case: a changed inline check behind a default
-- check: SELECT sql LIKE '%a > 1)%' FROM sqlite_schema WHERE name = 't' => 1
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER DEFAULT 1234567890 CHECK (a > 0));
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER DEFAULT 1234567890 CHECK (a > 1));

-- case: an inline unique constraint gains a conflict clause behind a default
-- check: SELECT sql LIKE '%IGNORE%' FROM sqlite_schema WHERE name = 't' => 1
-- actual
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER DEFAULT 1234567890 UNIQUE);
-- desired
CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER DEFAULT 1234567890 UNIQUE ON CONFLICT IGNORE);
