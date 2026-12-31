-- shadowlane schema, version 4: runs whose pairs were imported, not captured.

ALTER TABLE runs DROP CONSTRAINT runs_mode_check;
ALTER TABLE runs ADD CONSTRAINT runs_mode_check CHECK (mode IN ('shadow', 'replay', 'import'));
