-- Store compact answer facts independently of disposable question content.
ALTER TABLE training_sessions ADD COLUMN IF NOT EXISTS expires_at timestamptz;
ALTER TABLE training_sessions ADD COLUMN IF NOT EXISTS question_count integer;
ALTER TABLE training_sessions ADD COLUMN IF NOT EXISTS purged_at timestamptz;

UPDATE training_sessions
SET expires_at = created_at + make_interval(days => COALESCE(NULLIF(current_setting('app.question_retention_days', true), ''), '7')::integer)
WHERE expires_at IS NULL;
UPDATE training_sessions s
SET question_count = (SELECT COUNT(*)::integer FROM training_questions q WHERE q.session_id = s.id)
WHERE question_count IS NULL;
ALTER TABLE training_sessions ALTER COLUMN expires_at SET NOT NULL;
ALTER TABLE training_sessions ALTER COLUMN question_count SET NOT NULL;
ALTER TABLE training_sessions ALTER COLUMN question_count SET DEFAULT 0;

ALTER TABLE training_attempts ADD COLUMN IF NOT EXISTS rule_id integer;
UPDATE training_attempts a SET rule_id = q.rule_id
FROM training_questions q
WHERE a.question_id = q.id AND a.session_id = q.session_id AND a.rule_id IS NULL;
-- Fail rather than dropping any answer records if backfill finds inconsistent data.
ALTER TABLE training_attempts ALTER COLUMN rule_id SET NOT NULL;
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'training_attempts'::regclass AND conname = 'training_attempts_rule_id_fkey') THEN
    ALTER TABLE training_attempts ADD CONSTRAINT training_attempts_rule_id_fkey FOREIGN KEY (rule_id) REFERENCES grammar_rules(id);
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'training_sessions'::regclass AND conname = 'training_sessions_question_count_check') THEN
    ALTER TABLE training_sessions ADD CONSTRAINT training_sessions_question_count_check CHECK (question_count >= 0);
  END IF;
END $$;

-- question_id remains a stable identifier, but no longer cascades on question purge.
DO $$
DECLARE constraint_record record;
BEGIN
  FOR constraint_record IN
    SELECT conname FROM pg_constraint
    WHERE conrelid = 'training_attempts'::regclass
      AND confrelid = 'training_questions'::regclass AND contype = 'f'
  LOOP
    EXECUTE format('ALTER TABLE training_attempts DROP CONSTRAINT %I', constraint_record.conname);
  END LOOP;
END $$;

CREATE INDEX IF NOT EXISTS training_expired_unpurged ON training_sessions(expires_at, id) WHERE purged_at IS NULL;
CREATE INDEX IF NOT EXISTS training_attempts_rule_answered ON training_attempts(rule_id, answered_at);
