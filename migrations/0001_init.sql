-- shadowlane schema, version 1.
--
-- Payload columns are text holding JSON, not jsonb: jsonb rejects the \u0000
-- escape, and a prompt that contains it must not fail a capture.

CREATE TABLE traces (
  id                uuid PRIMARY KEY,
  captured_at       timestamptz NOT NULL,
  expires_at        timestamptz NOT NULL,
  route             text NOT NULL,
  stable_revision   text NOT NULL,
  policy_revision   text NOT NULL,
  model             text NOT NULL,
  stream            boolean NOT NULL,
  fidelity          text NOT NULL CHECK (fidelity IN ('exact', 'transformed')),
  size_bucket       text NOT NULL,
  has_tools         boolean NOT NULL,
  request_bytes     integer NOT NULL,
  input_digest      text NOT NULL,
  first_byte_ms     double precision NOT NULL,
  ttft_ms           double precision,
  total_ms          double precision NOT NULL,
  prompt_tokens     integer,
  completion_tokens integer
);
CREATE INDEX traces_captured_at ON traces (captured_at);

-- Payloads live apart from metadata so they can expire first.
CREATE TABLE trace_payloads (
  trace_id   uuid PRIMARY KEY REFERENCES traces (id) ON DELETE CASCADE,
  expires_at timestamptz NOT NULL,
  request    text NOT NULL,
  answer     text NOT NULL
);
CREATE INDEX trace_payloads_expires_at ON trace_payloads (expires_at);

CREATE TABLE runs (
  id                 uuid PRIMARY KEY,
  name               text NOT NULL UNIQUE,
  mode               text NOT NULL CHECK (mode IN ('shadow', 'replay')),
  status             text NOT NULL CHECK (status IN ('open', 'closed', 'sealed', 'cancelled')),
  spec               text NOT NULL,
  spec_digest        text NOT NULL,
  manifest_digest    text,
  stable_revision    text NOT NULL,
  policy_revision    text NOT NULL,
  route              text NOT NULL DEFAULT '',
  created_at         timestamptz NOT NULL DEFAULT now(),
  deadline           timestamptz NOT NULL,
  closed_at          timestamptz,
  sealed_at          timestamptz,
  max_members        integer NOT NULL,
  admitted           integer NOT NULL DEFAULT 0,
  budget_micro_usd   bigint NOT NULL,
  reserved_micro_usd bigint NOT NULL DEFAULT 0,
  spent_micro_usd    bigint NOT NULL DEFAULT 0,
  CHECK (reserved_micro_usd >= 0 AND spent_micro_usd >= 0),
  CHECK (reserved_micro_usd + spent_micro_usd <= budget_micro_usd)
);
CREATE INDEX runs_open ON runs (mode) WHERE status = 'open';

CREATE TABLE run_members (
  run_id      uuid NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
  trace_id    uuid NOT NULL REFERENCES traces (id) ON DELETE CASCADE,
  ordinal     integer NOT NULL,
  cohort      text NOT NULL DEFAULT 'primary' CHECK (cohort IN ('primary', 'diagnostic')),
  admitted_at timestamptz NOT NULL DEFAULT now(),
  -- NULL until the member reaches a terminal state.
  outcome     text CHECK (outcome IN ('regression', 'improvement', 'tie', 'unresolved', 'candidate_failure', 'not_run')),
  reason      text NOT NULL DEFAULT '',
  source      text NOT NULL DEFAULT '' CHECK (source IN ('', 'deterministic', 'judge')),
  codes       text[] NOT NULL DEFAULT '{}',
  detail      text,
  finished_at timestamptz,
  PRIMARY KEY (run_id, trace_id)
);

-- One row per member that still needs work. A row is deleted when its member
-- becomes terminal, so the table is the runnable set.
CREATE TABLE work (
  run_id           uuid NOT NULL,
  trace_id         uuid NOT NULL,
  due_at           timestamptz NOT NULL DEFAULT now(),
  lease_owner      text,
  lease_token      bigint NOT NULL DEFAULT 0,
  lease_expires_at timestamptz,
  PRIMARY KEY (run_id, trace_id),
  FOREIGN KEY (run_id, trace_id) REFERENCES run_members (run_id, trace_id) ON DELETE CASCADE
);
CREATE INDEX work_due ON work (due_at);

-- One row per outbound call that may cost money. The row is written, with its
-- budget reservation, before the HTTP request is sent.
CREATE TABLE attempts (
  run_id             uuid NOT NULL,
  trace_id           uuid NOT NULL,
  kind               text NOT NULL CHECK (kind IN ('candidate', 'judge_ab', 'judge_ba')),
  status             text NOT NULL CHECK (status IN ('dispatched', 'ok', 'failed', 'unknown')),
  reserved_micro_usd bigint NOT NULL,
  actual_micro_usd   bigint,
  dispatched_at      timestamptz NOT NULL DEFAULT now(),
  finished_at        timestamptz,
  error_class        text NOT NULL DEFAULT '',
  result             text,
  PRIMARY KEY (run_id, trace_id, kind),
  FOREIGN KEY (run_id, trace_id) REFERENCES run_members (run_id, trace_id) ON DELETE CASCADE
);

CREATE TABLE answers (
  run_id            uuid NOT NULL,
  trace_id          uuid NOT NULL,
  status            text NOT NULL CHECK (status IN ('ok', 'failed')),
  error_class       text NOT NULL DEFAULT '',
  http_status       integer NOT NULL DEFAULT 0,
  answer            text,
  first_byte_ms     double precision,
  ttft_ms           double precision,
  total_ms          double precision,
  queue_ms          double precision,
  prompt_tokens     integer,
  completion_tokens integer,
  created_at        timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (run_id, trace_id),
  FOREIGN KEY (run_id, trace_id) REFERENCES run_members (run_id, trace_id) ON DELETE CASCADE
);

CREATE TABLE calibrations (
  id             bigserial PRIMARY KEY,
  created_at     timestamptz NOT NULL DEFAULT now(),
  judge_endpoint text NOT NULL,
  judge_model    text NOT NULL,
  rubric_digest  text NOT NULL,
  golden_digest  text NOT NULL,
  result         text NOT NULL
);
CREATE INDEX calibrations_key ON calibrations (judge_endpoint, judge_model, rubric_digest, golden_digest, created_at DESC);

-- Cumulative proxy counters, one series per proxy process. A report takes the
-- difference across a run's window.
CREATE TABLE proxy_snapshots (
  boot_id    uuid NOT NULL,
  at         timestamptz NOT NULL DEFAULT now(),
  started_at timestamptz NOT NULL,
  counters   text NOT NULL,
  PRIMARY KEY (boot_id, at)
);

-- Kept after the data is gone, so a purge can be reapplied after a restore.
CREATE TABLE purges (
  trace_id uuid PRIMARY KEY,
  at       timestamptz NOT NULL DEFAULT now()
);

-- The proxy's only write path. It runs with the owner's rights, so the
-- capture role needs EXECUTE on this function and nothing else on these
-- tables. A trace that matches an open shadow run is admitted in the same
-- transaction as the trace itself.
CREATE FUNCTION shadowlane_capture(
  p_id uuid, p_captured_at timestamptz, p_expires_at timestamptz, p_route text,
  p_stable_revision text, p_policy_revision text, p_model text, p_stream boolean,
  p_fidelity text, p_size_bucket text, p_has_tools boolean, p_request_bytes integer,
  p_input_digest text, p_first_byte_ms double precision, p_ttft_ms double precision,
  p_total_ms double precision, p_prompt_tokens integer, p_completion_tokens integer,
  p_request text, p_answer text
) RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp AS $$
DECLARE
  n   integer := 0;
  r   record;
  ord integer;
BEGIN
  INSERT INTO traces VALUES (
    p_id, p_captured_at, p_expires_at, p_route, p_stable_revision, p_policy_revision,
    p_model, p_stream, p_fidelity, p_size_bucket, p_has_tools, p_request_bytes,
    p_input_digest, p_first_byte_ms, p_ttft_ms, p_total_ms, p_prompt_tokens, p_completion_tokens);
  INSERT INTO trace_payloads VALUES (p_id, p_expires_at, p_request, p_answer);
  IF p_fidelity = 'exact' THEN
    -- Run rows are locked one at a time in id order. A single UPDATE over
    -- several runs locks them in scan order, which differs between
    -- concurrent captures and deadlocks them against each other.
    FOR r IN
      SELECT id FROM runs
      WHERE status = 'open' AND mode = 'shadow'
        AND stable_revision = p_stable_revision AND policy_revision = p_policy_revision
        AND (route = '' OR route = p_route)
      ORDER BY id
    LOOP
      UPDATE runs SET admitted = admitted + 1
      WHERE id = r.id AND status = 'open' AND deadline > now() AND admitted < max_members
      RETURNING admitted INTO ord;
      IF FOUND THEN
        INSERT INTO run_members (run_id, trace_id, ordinal) VALUES (r.id, p_id, ord);
        INSERT INTO work (run_id, trace_id) VALUES (r.id, p_id);
        n := n + 1;
      END IF;
    END LOOP;
  END IF;
  RETURN n;
END $$;
REVOKE ALL ON FUNCTION shadowlane_capture FROM PUBLIC;

CREATE FUNCTION shadowlane_snapshot(p_boot_id uuid, p_started_at timestamptz, p_counters text)
RETURNS void LANGUAGE sql SECURITY DEFINER SET search_path = public, pg_temp AS $$
  INSERT INTO proxy_snapshots (boot_id, started_at, counters) VALUES (p_boot_id, p_started_at, p_counters);
$$;
REVOKE ALL ON FUNCTION shadowlane_snapshot FROM PUBLIC;

-- Scoped roles. They are optional: grants are applied only to roles that
-- exist, so a single-user development database works unchanged.
DO $$
BEGIN
  IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'shadowlane_capture') THEN
    GRANT EXECUTE ON FUNCTION shadowlane_capture, shadowlane_snapshot TO shadowlane_capture;
  END IF;
  IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'shadowlane_worker') THEN
    GRANT SELECT ON traces, trace_payloads, calibrations TO shadowlane_worker;
    GRANT SELECT, UPDATE ON runs, run_members TO shadowlane_worker;
    GRANT SELECT, INSERT, UPDATE, DELETE ON work, attempts, answers TO shadowlane_worker;
  END IF;
  IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'shadowlane_report') THEN
    GRANT SELECT ON ALL TABLES IN SCHEMA public TO shadowlane_report;
  END IF;
END $$;
