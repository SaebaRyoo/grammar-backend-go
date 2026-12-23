ALTER TABLE ai_jobs DROP CONSTRAINT ai_jobs_kind_check;
ALTER TABLE ai_jobs ADD CONSTRAINT ai_jobs_kind_check CHECK (kind IN ('training','refill','expression','feedback','vocabulary'));

CREATE TABLE vocabulary_practices (
    id uuid PRIMARY KEY,
    owner_key text NOT NULL,
    request_id uuid NOT NULL,
    input jsonb NOT NULL,
    target int NOT NULL CHECK (target BETWEEN 1 AND 30),
    remaining jsonb,
    questions jsonb NOT NULL DEFAULT '[]',
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    UNIQUE(owner_key, request_id)
);
CREATE INDEX vocabulary_owner ON vocabulary_practices(owner_key, created_at DESC);
CREATE INDEX vocabulary_expiry ON vocabulary_practices(expires_at) WHERE remaining IS NOT NULL;

-- Keep the lexical identity and correctness after question content expires.
CREATE TABLE vocabulary_answers (
    session_id uuid REFERENCES vocabulary_practices(id) ON DELETE CASCADE,
    question_id uuid NOT NULL,
    unit int NOT NULL,
    word text NOT NULL,
    response text NOT NULL,
    correct boolean NOT NULL,
    answered_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id,question_id)
);
