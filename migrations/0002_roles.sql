-- shadowlane schema, version 2: scoped roles.
--
-- Three roles without login, one per job. A login user gets its rights by
-- membership (CREATE ROLE ... LOGIN IN ROLE shadowlane_worker), so passwords
-- are managed apart from privileges. The roles belong to the server, not to
-- this database.
--
-- The function resets each role's rights to exactly the set below, and the
-- migrator calls it after every run, so a role created later or a table added
-- by a later migration is covered. Where the migrating user may not create
-- roles, a missing role is skipped.
CREATE FUNCTION shadowlane_grant_roles() RETURNS text[]
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
  r     text;
  found text[] := '{}';
BEGIN
  FOREACH r IN ARRAY ARRAY['shadowlane_capture', 'shadowlane_worker', 'shadowlane_report'] LOOP
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = r) THEN
      BEGIN
        EXECUTE format('CREATE ROLE %I NOLOGIN', r);
      EXCEPTION
        WHEN insufficient_privilege THEN
          RAISE NOTICE 'shadowlane: no right to create role %, its grants are skipped', r;
          CONTINUE;
        -- Another database on this server created it at the same moment.
        WHEN duplicate_object OR unique_violation THEN NULL;
      END;
    END IF;
    EXECUTE format('REVOKE ALL ON ALL TABLES IN SCHEMA public FROM %I', r);
    EXECUTE format('REVOKE ALL ON ALL FUNCTIONS IN SCHEMA public FROM %I', r);
    EXECUTE format('GRANT USAGE ON SCHEMA public TO %I', r);
    found := found || r;
  END LOOP;

  -- The proxy: two functions, and no table at all.
  IF 'shadowlane_capture' = ANY (found) THEN
    GRANT EXECUTE ON FUNCTION shadowlane_capture, shadowlane_snapshot TO shadowlane_capture;
  END IF;

  -- The worker reads captures and moves run state. It cannot create a run,
  -- raise a budget or a member limit, or delete a capture.
  IF 'shadowlane_worker' = ANY (found) THEN
    GRANT SELECT ON traces, trace_payloads, runs, run_members TO shadowlane_worker;
    GRANT UPDATE (status, closed_at, sealed_at, reserved_micro_usd, spent_micro_usd) ON runs TO shadowlane_worker;
    GRANT UPDATE (outcome, reason, source, codes, detail, finished_at) ON run_members TO shadowlane_worker;
    GRANT SELECT, UPDATE, DELETE ON work TO shadowlane_worker;
    GRANT SELECT, INSERT, UPDATE ON attempts TO shadowlane_worker;
    GRANT SELECT, INSERT ON answers TO shadowlane_worker;
  END IF;

  IF 'shadowlane_report' = ANY (found) THEN
    GRANT SELECT ON ALL TABLES IN SCHEMA public TO shadowlane_report;
  END IF;
  RETURN found;
END $$;
REVOKE ALL ON FUNCTION shadowlane_grant_roles FROM PUBLIC;
