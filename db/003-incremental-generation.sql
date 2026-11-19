-- Preserve the full-session plan while generating its questions incrementally.
-- Existing sessions already contain their complete question sets.
ALTER TABLE training_sessions ADD COLUMN IF NOT EXISTS generation_plan jsonb;
ALTER TABLE training_sessions ADD COLUMN IF NOT EXISTS generation_status text NOT NULL DEFAULT 'complete';
ALTER TABLE training_sessions ADD COLUMN IF NOT EXISTS generation_error text NOT NULL DEFAULT '';
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid='training_sessions'::regclass AND conname='training_sessions_generation_status_check') THEN
    ALTER TABLE training_sessions ADD CONSTRAINT training_sessions_generation_status_check CHECK (generation_status IN ('pending','generating','failed','complete'));
  END IF;
END $$;
