CREATE TABLE expression_practices (
    id uuid PRIMARY KEY,
    owner_key text NOT NULL,
    request_id uuid NOT NULL,
    input jsonb NOT NULL,
    task jsonb,
    answer text NOT NULL DEFAULT '',
    feedback jsonb,
    review_count integer NOT NULL DEFAULT 0 CHECK (review_count BETWEEN 0 AND 5),
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    UNIQUE (owner_key, request_id)
);
CREATE INDEX expression_practices_owner ON expression_practices(owner_key, created_at DESC);
CREATE INDEX expression_practices_expiry ON expression_practices(expires_at);
