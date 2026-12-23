-- One object of every kind the SQLite dialect supports, in the forms that are
-- easy to lose, for the scenario that every schema can be copied without a
-- difference (SPEC.md 9.2, C-71).
CREATE TABLE parent (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    code TEXT NOT NULL COLLATE NOCASE DEFAULT 'a;b -- c',
    tenant INT NOT NULL,
    CONSTRAINT parent_code UNIQUE (tenant, code) ON CONFLICT REPLACE
);
CREATE TABLE "child ""x""" (
    id INTEGER NOT NULL,
    parent_id INTEGER CONSTRAINT child_parent REFERENCES parent (id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    "Mixed Case" VARCHAR(20) DEFAULT (lower('A')),
    doubled INT GENERATED ALWAYS AS (id * 2) VIRTUAL,
    stored INT AS (id * 3) STORED,
    CONSTRAINT child_pk PRIMARY KEY (id DESC),
    CONSTRAINT child_positive CHECK (id > 0 AND "Mixed Case" <> ')')
);
CREATE TABLE exact (id INTEGER PRIMARY KEY, any_value ANY, amount REAL) STRICT;
CREATE TABLE pairs (a TEXT, b BLOB, PRIMARY KEY (a, b)) WITHOUT ROWID;
CREATE TABLE copied AS SELECT 1 AS one, 'two' AS two;
CREATE UNIQUE INDEX child_partial ON "child ""x""" (lower("Mixed Case") DESC, id) WHERE id > 5;
CREATE INDEX pairs_b ON pairs (b COLLATE BINARY);
CREATE VIEW overview (parent, children) AS
    SELECT p.id, count(c.id) FROM parent p LEFT JOIN "child ""x""" c ON c.parent_id = p.id GROUP BY p.id;
CREATE VIEW above AS SELECT * FROM overview WHERE children > 0;
CREATE TRIGGER parent_log AFTER INSERT ON parent WHEN NEW.tenant > 0 BEGIN
    INSERT INTO pairs VALUES (NEW.code, x'00'); -- not the end;
    DELETE FROM pairs WHERE a = 'END;';
END;
CREATE TRIGGER overview_insert INSTEAD OF INSERT ON overview BEGIN SELECT 1; END;
CREATE VIRTUAL TABLE notes USING fts5(body, content = 'parent', content_rowid = 'id');
CREATE VIRTUAL TABLE plain_notes USING fts5(title, body);
CREATE VIRTUAL TABLE boxes USING rtree(id, x0, x1, +label TEXT);
