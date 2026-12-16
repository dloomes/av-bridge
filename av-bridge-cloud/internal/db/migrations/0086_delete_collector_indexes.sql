-- Deleting a collector cascades to its devices, and each device row's
-- delete then looks up its rows in every table that references it. These
-- foreign keys had no index on the referencing column, so each deleted
-- device meant a full scan of the table (commands only had a partial
-- index for pending rows). Deleting a collector with a few devices timed
-- out in UAT.

CREATE INDEX IF NOT EXISTS commands_device_idx ON commands (device_id);
CREATE INDEX IF NOT EXISTS commands_collector_idx ON commands (collector_id);
CREATE INDEX IF NOT EXISTS nightly_step_result_device_idx
    ON nightly_step_result (device_id) WHERE device_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS remote_session_device_idx ON remote_session (device_id);
CREATE INDEX IF NOT EXISTS collector_enrollment_tokens_collector_idx
    ON collector_enrollment_tokens (collector_id);
