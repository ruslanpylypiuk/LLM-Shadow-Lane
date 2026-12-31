-- shadowlane schema, version 5: runs that score the stored answers of another run again.

ALTER TABLE runs DROP CONSTRAINT runs_mode_check;
ALTER TABLE runs ADD CONSTRAINT runs_mode_check CHECK (mode IN ('shadow', 'replay', 'import', 'rescore'));
