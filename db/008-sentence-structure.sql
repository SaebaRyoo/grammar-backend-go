ALTER TABLE training_questions
  ADD COLUMN IF NOT EXISTS structure jsonb;

ALTER TABLE training_questions
  ADD CONSTRAINT training_question_structure_object
  CHECK (structure IS NULL OR jsonb_typeof(structure) = 'object');
