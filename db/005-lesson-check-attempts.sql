CREATE TABLE lesson_check_attempts (
    owner_key text NOT NULL,
    attempt_id uuid NOT NULL,
    section_id text NOT NULL REFERENCES grammar_sections(id),
    choice integer NOT NULL CHECK (choice >= 0),
    answered_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner_key, attempt_id)
);
