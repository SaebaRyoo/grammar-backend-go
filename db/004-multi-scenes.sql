-- Preserve the original scene field for older clients, while retaining all
-- selected scenarios for incremental sessions and training history.
ALTER TABLE training_sessions ADD COLUMN IF NOT EXISTS scenes text[] NOT NULL DEFAULT '{}';
UPDATE training_sessions SET scenes=ARRAY[scene] WHERE cardinality(scenes)=0;
-- Empty arrays remain allowed for legacy direct inserts. Readers fall back to
-- scene; the current API validates a nonempty list and writes both fields.
