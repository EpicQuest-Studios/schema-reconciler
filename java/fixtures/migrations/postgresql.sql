-- Migrations every PostgreSQL implementation must converge (SPEC 8).
-- Each case creates `actual`, reconciles to `desired` with prune and every
-- decision set to APPLY, then expects a second run to find nothing to do.
-- Flags: concurrent = concurrentIndexes, unsupported = unsupported objects are reported.

-- case: a pruned column takes its index along
-- actual
CREATE TABLE t (id int, a int);
CREATE INDEX i ON t (a);
-- desired
CREATE TABLE t (id int);

-- case: a pruned column used by an index predicate
-- actual
CREATE TABLE t (id int, a int, b int);
CREATE INDEX i ON t (id) INCLUDE (a) WHERE b > 1;
-- desired
CREATE TABLE t (id int);

-- case: a pruned column with a concurrent index drop
-- flags: concurrent
-- actual
CREATE TABLE t (id int, a int);
CREATE INDEX i ON t (a);
-- desired
CREATE TABLE t (id int);

-- case: a unique constraint moves off a pruned column
-- actual
CREATE TABLE t (id int, a int, CONSTRAINT q UNIQUE (a));
-- desired
CREATE TABLE t (id int, CONSTRAINT q UNIQUE (id));

-- case: a check moves off a pruned column
-- actual
CREATE TABLE t (id int, a int, CONSTRAINT q CHECK (a > 1));
-- desired
CREATE TABLE t (id int, CONSTRAINT q CHECK (id > 1));

-- case: a pruned column with a foreign key
-- actual
CREATE TABLE r (id int PRIMARY KEY);
CREATE TABLE t (id int, a int CONSTRAINT f REFERENCES r (id));
-- desired
CREATE TABLE r (id int PRIMARY KEY);
CREATE TABLE t (id int);

-- case: a pruned column with statistics
-- actual
CREATE TABLE t (id int, a int, b int);
CREATE STATISTICS s ON a, b FROM t;
-- desired
CREATE TABLE t (id int, a int);

-- case: a pruned column with a trigger
-- actual
CREATE FUNCTION tg() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
CREATE TABLE t (id int, a int);
CREATE TRIGGER x BEFORE UPDATE OF a ON t FOR EACH ROW EXECUTE FUNCTION tg();
-- desired
CREATE FUNCTION tg() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
CREATE TABLE t (id int);

-- case: a pruned column with a policy
-- actual
CREATE TABLE t (id int, a int);
CREATE POLICY p ON t USING (a > 1);
-- desired
CREATE TABLE t (id int);

-- case: a pruned column with a rule
-- actual
CREATE TABLE t (id int, a int);
CREATE RULE x AS ON DELETE TO t WHERE old.a > 1 DO INSTEAD NOTHING;
-- desired
CREATE TABLE t (id int);

-- case: a view moves off a pruned column
-- actual
CREATE TABLE t (id int, a int);
CREATE TABLE u (id int, a int);
CREATE VIEW v AS SELECT * FROM t;
-- desired
CREATE TABLE t (id int);
CREATE TABLE u (id int, a int);
CREATE VIEW v AS SELECT * FROM u;

-- case: a pruned column with a generated column
-- actual
CREATE TABLE t (id int, a int, g int GENERATED ALWAYS AS (a * 2) STORED);
-- desired
CREATE TABLE t (id int);

-- case: a routine body moves off a pruned column
-- actual
CREATE TABLE t (id int, a int);
CREATE FUNCTION g() RETURNS bigint LANGUAGE sql BEGIN ATOMIC SELECT max(a) FROM t; END;
-- desired
CREATE TABLE t (id int);
CREATE FUNCTION g() RETURNS bigint LANGUAGE sql BEGIN ATOMIC SELECT max(id) FROM t; END;

-- case: a column inherited by a child table is pruned once
-- flags: unsupported
-- actual
CREATE TABLE t (id int, a int);
CREATE TABLE c (k int) INHERITS (t);
-- desired
CREATE TABLE t (id int);
CREATE TABLE c (k int) INHERITS (t);

-- case: a pruned column and its enum
-- actual
CREATE TYPE e AS ENUM ('x');
CREATE TABLE t (id int, a e DEFAULT 'x');
CREATE VIEW v AS SELECT id FROM t;
-- desired
CREATE TABLE t (id int);
CREATE VIEW v AS SELECT id FROM t;

-- case: a pruned column, its domain and the domain's enum
-- actual
CREATE TYPE e AS ENUM ('x');
CREATE DOMAIN d AS e;
CREATE TABLE t (id int, a d);
-- desired
CREATE TABLE t (id int);

-- case: a dropped default and its routine
-- actual
CREATE FUNCTION f(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1 + 1';
CREATE TABLE t (id int, a int DEFAULT f(1));
CREATE VIEW v AS SELECT id FROM t;
CREATE INDEX i ON t (id);
-- desired
CREATE TABLE t (id int, a int);
CREATE VIEW v AS SELECT id FROM t;
CREATE INDEX i ON t (id);

-- case: a changed default and its sequence
-- actual
CREATE SEQUENCE s;
CREATE TABLE t (id int, a int DEFAULT nextval('s'));
-- desired
CREATE TABLE t (id int, a int DEFAULT 1);

-- case: a routine stops calling a pruned one
-- actual
CREATE FUNCTION f(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1 + 1';
CREATE FUNCTION g(int) RETURNS int LANGUAGE sql RETURN f($1);
-- desired
CREATE FUNCTION g(int) RETURNS int LANGUAGE sql RETURN $1;

-- case: a domain default stops calling a pruned routine
-- actual
CREATE FUNCTION f(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1 + 1';
CREATE DOMAIN d AS int DEFAULT f(1);
CREATE TABLE t (id int, a d);
-- desired
CREATE DOMAIN d AS int;
CREATE TABLE t (id int, a d);

-- case: a widened column under a view
-- actual
CREATE TABLE t (id int, a int);
CREATE VIEW v AS SELECT id FROM t;
CREATE VIEW w AS SELECT id FROM v;
-- desired
CREATE TABLE t (id bigint, a int);
CREATE VIEW v AS SELECT id FROM t;
CREATE VIEW w AS SELECT id FROM v;

-- case: a widened column under a view that does not show its type
-- actual
CREATE TABLE t (id int, a int);
CREATE VIEW v AS SELECT count(*) AS n FROM t WHERE id > 1;
COMMENT ON VIEW v IS 'c';
-- desired
CREATE TABLE t (id bigint, a int);
CREATE VIEW v AS SELECT count(*) AS n FROM t WHERE id > 1;
COMMENT ON VIEW v IS 'c';

-- case: a widened column under a policy
-- actual
CREATE TABLE t (id int, a int);
CREATE POLICY p ON t USING (id > 1);
-- desired
CREATE TABLE t (id bigint, a int);
CREATE POLICY p ON t USING (id > 1);

-- case: a widened column under a trigger
-- actual
CREATE FUNCTION tg() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
CREATE TABLE t (id int, a int);
CREATE TRIGGER x BEFORE UPDATE OF id ON t FOR EACH ROW EXECUTE FUNCTION tg();
-- desired
CREATE FUNCTION tg() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
CREATE TABLE t (id bigint, a int);
CREATE TRIGGER x BEFORE UPDATE OF id ON t FOR EACH ROW EXECUTE FUNCTION tg();

-- case: a widened column under a rule
-- actual
CREATE TABLE t (id int, a int);
CREATE RULE x AS ON DELETE TO t WHERE old.id > 1 DO INSTEAD NOTHING;
-- desired
CREATE TABLE t (id bigint, a int);
CREATE RULE x AS ON DELETE TO t WHERE old.id > 1 DO INSTEAD NOTHING;

-- case: a renamed routine parameter
-- actual
CREATE FUNCTION f(a int) RETURNS int LANGUAGE sql AS 'SELECT 1';
CREATE VIEW v AS SELECT f(1) AS n;
-- desired
CREATE FUNCTION f(b int) RETURNS int LANGUAGE sql AS 'SELECT 1';
CREATE VIEW v AS SELECT f(1) AS n;

-- case: a removed parameter default
-- actual
CREATE FUNCTION f(a int, b text DEFAULT concat('x,', ' DEFAULT ')) RETURNS int LANGUAGE sql AS 'SELECT 1';
-- desired
CREATE FUNCTION f(a int, b text) RETURNS int LANGUAGE sql AS 'SELECT 1';

-- case: a changed parameter default stays in place
-- actual
CREATE FUNCTION f(int, b text DEFAULT concat('x,', 'y')) RETURNS int LANGUAGE sql AS 'SELECT 1';
CREATE TABLE t (id int DEFAULT f(1));
-- desired
CREATE FUNCTION f(a int, b text DEFAULT 'z') RETURNS int LANGUAGE sql AS 'SELECT 2';
CREATE TABLE t (id int DEFAULT f(1));

-- case: a procedure's parameter mode
-- actual
CREATE PROCEDURE p(a int) LANGUAGE plpgsql AS 'BEGIN NULL; END';
-- desired
CREATE PROCEDURE p(INOUT a int) LANGUAGE plpgsql AS 'BEGIN NULL; END';

-- case: two alterations of one column among many changes
-- actual
CREATE TABLE t (a int, x int[] DEFAULT ARRAY[1, 2]);
-- desired
CREATE TABLE t (id int PRIMARY KEY, a int, x int[] NOT NULL, CONSTRAINT c CHECK (id <> 5));
CREATE TABLE t1 (id int PRIMARY KEY, a int);
CREATE TABLE t2 (id int PRIMARY KEY, a int);
CREATE TABLE t3 (id int PRIMARY KEY, a int);
CREATE TABLE t4 (id int PRIMARY KEY, a int);

-- case: two alterations of one domain among many changes
-- actual
CREATE DOMAIN d AS int NOT NULL DEFAULT 1;
-- desired
CREATE DOMAIN d AS int DEFAULT 5 CHECK (VALUE > 0);
CREATE FUNCTION f(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1 + 1';
CREATE TABLE t1 (id int PRIMARY KEY, a int);
CREATE TABLE t2 (id int PRIMARY KEY, a int);
CREATE TABLE t3 (id int PRIMARY KEY, a int);
CREATE TABLE t4 (id int PRIMARY KEY, a int);

-- case: statistics on a column added later
-- actual
CREATE TABLE t (a int, "X" int);
-- desired
CREATE TABLE t (a int, c int, "X" int);
CREATE STATISTICS s ON c, "X", (a + 1) FROM t;
CREATE STATISTICS e ON (c + 1) FROM t;

-- case: two pruned tables joined by a foreign key
-- actual
CREATE TABLE a (id int PRIMARY KEY);
CREATE TABLE b (id int PRIMARY KEY, x int REFERENCES a);
-- desired
;

-- case: two pruned tables that reference each other
-- actual
CREATE TABLE a (id int PRIMARY KEY, b int);
CREATE TABLE b (id int PRIMARY KEY, x int REFERENCES a);
ALTER TABLE a ADD CONSTRAINT z FOREIGN KEY (b) REFERENCES b;
-- desired
;

-- case: a pruned table waits for its view, its trigger function for the table
-- actual
CREATE FUNCTION tg() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
CREATE TABLE t (id int);
CREATE TRIGGER x AFTER INSERT ON t FOR EACH ROW EXECUTE FUNCTION tg();
CREATE MATERIALIZED VIEW m AS SELECT count(*) AS n FROM t;
-- desired
;

-- case: a pruned table whose policy uses a routine over the table
-- actual
CREATE TABLE t (id int);
CREATE FUNCTION g(t) RETURNS bool LANGUAGE sql AS 'SELECT true';
CREATE POLICY p ON t USING (g(t));
-- desired
;

-- case: a pruned column of a partitioned table
-- actual
CREATE TABLE p (k int, v text) PARTITION BY RANGE (k);
CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (5);
CREATE INDEX i ON p (v);
-- desired
CREATE TABLE p (k int) PARTITION BY RANGE (k);
CREATE TABLE p1 PARTITION OF p FOR VALUES FROM (0) TO (5);

-- case: a recreated routine under a routine that calls it
-- actual
CREATE FUNCTION f(int) RETURNS int LANGUAGE sql AS 'SELECT 1';
CREATE FUNCTION g(int) RETURNS bigint LANGUAGE sql RETURN f($1);
-- desired
CREATE FUNCTION f(int) RETURNS bigint LANGUAGE sql AS 'SELECT 1::bigint';
CREATE FUNCTION g(int) RETURNS bigint LANGUAGE sql RETURN f($1);

-- case: a recreated routine under a changed routine that calls it
-- actual
CREATE FUNCTION f(int) RETURNS int LANGUAGE sql AS 'SELECT 1';
CREATE FUNCTION g(int) RETURNS bigint LANGUAGE sql RETURN f($1);
-- desired
CREATE FUNCTION f(int) RETURNS bigint LANGUAGE sql AS 'SELECT 1::bigint';
CREATE FUNCTION g(int) RETURNS bigint LANGUAGE sql RETURN f($1) + 1;

-- case: an overload replaces a routine under a caller
-- actual
CREATE FUNCTION f(a int, z int DEFAULT 2) RETURNS int LANGUAGE sql AS 'SELECT $1';
CREATE FUNCTION g(int) RETURNS int LANGUAGE sql RETURN f($1);
-- desired
CREATE FUNCTION f(a int) RETURNS int LANGUAGE sql AS 'SELECT $1';
CREATE FUNCTION g(int) RETURNS int LANGUAGE sql RETURN f($1);

-- case: enum labels inserted anywhere
-- actual
CREATE TYPE e AS ENUM ('b', 'd');
CREATE TABLE t (a e);
-- desired
CREATE TYPE e AS ENUM ('a', 'b', 'c', 'c''c', 'd', 'e');
CREATE TABLE t (a e);

-- case: a pruned column grant keeps the table's grant
-- actual
CREATE TABLE t (id int, a int);
GRANT SELECT (a) ON t TO PUBLIC;
GRANT INSERT ON t TO PUBLIC;
-- desired
CREATE TABLE t (id int, a int);
GRANT INSERT ON t TO PUBLIC;

-- case: a revoked table privilege keeps the column's grant
-- actual
CREATE TABLE t (id int, a int);
GRANT SELECT (a) ON t TO PUBLIC;
GRANT SELECT, INSERT ON t TO PUBLIC;
-- desired
CREATE TABLE t (id int, a int);
GRANT SELECT (a) ON t TO PUBLIC;
GRANT INSERT ON t TO PUBLIC;

-- case: a pruned table grant keeps the column's grant
-- actual
CREATE TABLE t (id int, a int);
GRANT SELECT (a) ON t TO PUBLIC;
GRANT SELECT ON t TO PUBLIC;
-- desired
CREATE TABLE t (id int, a int);
GRANT SELECT (a) ON t TO PUBLIC;

-- case: a pruned revoke restores the built-in grant
-- actual
CREATE FUNCTION f(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1 + 1';
REVOKE ALL ON FUNCTION f(int) FROM PUBLIC;
CREATE TYPE e AS ENUM ('x');
REVOKE ALL ON TYPE e FROM PUBLIC;
-- desired
CREATE FUNCTION f(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1 + 1';
CREATE TYPE e AS ENUM ('x');

-- case: statements after a routine with an atomic body
-- actual
CREATE TABLE t (id int);
-- desired
CREATE TABLE t (id int);
CREATE FUNCTION g() RETURNS bigint LANGUAGE sql BEGIN ATOMIC SELECT max(id) FROM t; SELECT 1; END;
CREATE PROCEDURE p() LANGUAGE sql BEGIN ATOMIC INSERT INTO t VALUES (CASE WHEN true THEN 1 END); END;
CREATE VIEW v AS SELECT id FROM t;

-- case: a pruned routine and the generated column that calls it
-- actual
CREATE FUNCTION f(int) RETURNS int IMMUTABLE LANGUAGE sql AS 'SELECT $1';
CREATE TABLE t (id int, a int, g int GENERATED ALWAYS AS (f(a)) STORED);
-- desired
CREATE TABLE t (id int, a int);

-- case: a table created with a column storage
-- actual
CREATE TABLE u (id int);
-- desired
CREATE TABLE u (id int);
CREATE TABLE t (id int, body text COMPRESSION pglz NOT NULL);
ALTER TABLE t ALTER COLUMN body SET STORAGE EXTERNAL;

-- case: a column added with a storage
-- actual
CREATE TABLE t (id int);
-- desired
CREATE TABLE t (id int, body text);
ALTER TABLE t ALTER COLUMN body SET STORAGE MAIN;
