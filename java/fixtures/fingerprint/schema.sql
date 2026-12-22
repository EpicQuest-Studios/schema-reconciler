-- Cross-language fingerprint contract (SPEC.md 5.7): every implementation must
-- compute the fingerprint in expected.txt for this script. Views select
-- literals only, because pg_get_viewdef qualifies columns differently before
-- PostgreSQL 16.
CREATE TYPE ${namespace}.mood AS ENUM ('sad', 'it''s ok', 'happy');
CREATE DOMAIN ${namespace}.posint AS integer CHECK (VALUE > 0);
CREATE TABLE ${namespace}.plain (
    id bigint PRIMARY KEY,
    mood ${namespace}.mood NOT NULL DEFAULT 'sad',
    qty ${namespace}.posint,
    note text DEFAULT 'a;b=[c]',
    CONSTRAINT plain_note_ck CHECK (note <> '')
);
CREATE TABLE ${namespace}.tuned (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    plain_id bigint NOT NULL REFERENCES ${namespace}.plain (id) ON DELETE CASCADE,
    at timestamptz NOT NULL DEFAULT now()
) WITH (fillfactor = 70, autovacuum_enabled = false);
CREATE INDEX tuned_at_ix ON ${namespace}.tuned (at DESC) WHERE plain_id > 0;
CREATE TABLE ${namespace}.parts (d integer) PARTITION BY RANGE (d);
CREATE TABLE ${namespace}.parts_1 PARTITION OF ${namespace}.parts FOR VALUES FROM (0) TO (10);
CREATE VIEW ${namespace}.v_plain AS SELECT 1 AS one;
CREATE VIEW ${namespace}.v_tuned WITH (security_barrier = true) AS SELECT 'zażółć'::text AS txt;
CREATE MATERIALIZED VIEW ${namespace}.mv_plain AS SELECT 1 AS one;
CREATE MATERIALIZED VIEW ${namespace}.mv_tuned WITH (fillfactor = 80) AS SELECT 2 AS two;
CREATE FUNCTION ${namespace}.f(a integer, b text) RETURNS integer LANGUAGE sql IMMUTABLE AS $$ SELECT a $$;
COMMENT ON TABLE ${namespace}.plain IS 'plain; options=[]';
