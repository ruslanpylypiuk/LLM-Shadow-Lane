-- shadowlane schema, version 6: a trace's run members by trace ID.
--
-- A purge, and the cleanup job that reapplies every purge on record each
-- hour, find a trace's members through this index, and its answers and
-- attempts through the members. With few purges on record and no index,
-- each cleanup run reads all of run_members, answers and attempts. The build
-- blocks writes to run_members while it runs.

CREATE INDEX run_members_trace_id ON run_members (trace_id);
