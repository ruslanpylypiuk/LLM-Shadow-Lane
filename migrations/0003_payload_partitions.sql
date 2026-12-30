-- shadowlane schema, version 3: payloads partitioned by the day they expire.
--
-- A day's partition holds the payloads that expire on that UTC day. Once the
-- day is over every row in it has expired, and the table is dropped: no
-- DELETE, no dead rows for vacuum. A payload whose day has no partition goes
-- to the default partition and is deleted row by row, so a missing partition
-- costs efficiency and never a capture.
--
-- This migration rewrites trace_payloads under an exclusive lock.

ALTER TABLE trace_payloads RENAME TO trace_payloads_v2;
ALTER INDEX trace_payloads_pkey RENAME TO trace_payloads_v2_pkey;
DROP INDEX trace_payloads_expires_at;

-- expires_at equals traces.expires_at for the same trace. It is part of the
-- key because a partitioned table's key must contain the partition column.
CREATE TABLE trace_payloads (
  trace_id   uuid NOT NULL REFERENCES traces (id) ON DELETE CASCADE,
  expires_at timestamptz NOT NULL,
  request    text NOT NULL,
  answer     text NOT NULL,
  PRIMARY KEY (trace_id, expires_at)
) PARTITION BY RANGE (expires_at);
CREATE TABLE trace_payloads_default PARTITION OF trace_payloads DEFAULT;
CREATE INDEX trace_payloads_default_expires_at ON trace_payloads_default (expires_at);

-- Creates the partitions for today and the next p_days_ahead days, and drops
-- those whose day is over. Days are UTC.
CREATE FUNCTION shadowlane_payload_partitions(p_days_ahead integer, OUT created integer, OUT dropped integer)
LANGUAGE plpgsql SET search_path = public, pg_temp AS $$
DECLARE
  today date := (now() AT TIME ZONE 'UTC')::date;
  d     date;
  part  text;
BEGIN
  created := 0;
  dropped := 0;
  FOR i IN 0..p_days_ahead LOOP
    d := today + i;
    part := 'trace_payloads_p' || to_char(d, 'YYYYMMDD');
    IF to_regclass('public.' || part) IS NULL THEN
      BEGIN
        EXECUTE format('CREATE TABLE %I PARTITION OF trace_payloads FOR VALUES FROM (%L) TO (%L)',
          part, d::text || ' 00:00:00+00', (d + 1)::text || ' 00:00:00+00');
        created := created + 1;
      EXCEPTION WHEN check_violation THEN
        -- The default partition already holds payloads for this day. They
        -- stay there, and so does the rest of the day.
        NULL;
      END;
    END IF;
  END LOOP;
  FOR part IN
    SELECT c.relname FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
    WHERE i.inhparent = 'public.trace_payloads'::regclass AND c.relname ~ '^trace_payloads_p[0-9]{8}$'
  LOOP
    IF to_date(right(part, 8), 'YYYYMMDD') < today THEN
      EXECUTE format('DROP TABLE %I', part);
      dropped := dropped + 1;
    END IF;
  END LOOP;
END $$;
REVOKE ALL ON FUNCTION shadowlane_payload_partitions FROM PUBLIC;

-- Two weeks of partitions, so the rows copied below and the captures made
-- before the first cleanup run land in a day partition. The cleanup job keeps
-- the horizon at the configured retention.
SELECT shadowlane_payload_partitions(14);

INSERT INTO trace_payloads SELECT trace_id, expires_at, request, answer FROM trace_payloads_v2;
DROP TABLE trace_payloads_v2;
