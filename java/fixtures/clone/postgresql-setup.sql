-- What postgresql.sql needs outside its own schema. Runs on the target and on
-- the scratch database, before the test and more than once.
DO $$ BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('rcl clone fixture'));
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'rcl_clone_owner') THEN
        CREATE ROLE rcl_clone_owner;
    END IF;
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'rcl_clone_reader') THEN
        CREATE ROLE rcl_clone_reader;
    END IF;
    IF NOT EXISTS (SELECT FROM pg_foreign_data_wrapper WHERE fdwname = 'rcl_clone_fdw') THEN
        CREATE FOREIGN DATA WRAPPER rcl_clone_fdw;
        CREATE SERVER rcl_clone_server FOREIGN DATA WRAPPER rcl_clone_fdw;
        CREATE PUBLICATION rcl_clone_publication;
    END IF;
END $$;
