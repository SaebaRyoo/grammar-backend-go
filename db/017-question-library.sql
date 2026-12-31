-- The shared catalog contains only exercises from built-in scenes. Neither
-- learner identifiers, custom descriptions nor responses are stored here.
CREATE TABLE question_library (
    id text PRIMARY KEY,
    example_key text NOT NULL,
    provider text NOT NULL CHECK (provider IN ('deepseek','openai')),
    rule_id integer NOT NULL,
    section_id text NOT NULL,
    level text NOT NULL,
    scene text NOT NULL,
    sentence text NOT NULL,
    options jsonb NOT NULL,
    answer integer NOT NULL,
    explanation text NOT NULL,
    structure jsonb,
    status text NOT NULL CHECK (status IN ('ready','review','structure','scene','invalid','disabled')),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX library_lookup ON question_library(provider,rule_id,section_id,level,scene) WHERE status='ready';

-- Session identity follows the existing guest-to-account transfer. Like
-- training_attempts, this survives cleanup of temporary training_questions.
CREATE TABLE question_library_uses (
    question_id uuid PRIMARY KEY,
    session_id uuid NOT NULL REFERENCES training_sessions(id) ON DELETE CASCADE,
    library_id text NOT NULL REFERENCES question_library(id),
    source text NOT NULL CHECK (source IN ('history','generated','reused'))
);
CREATE INDEX library_session ON question_library_uses(session_id,library_id);
CREATE INDEX library_uses_entry ON question_library_uses(library_id);
