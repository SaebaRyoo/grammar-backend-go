CREATE TABLE grammar_seed_state (
    source text PRIMARY KEY,
    checksum text NOT NULL,
    synced_at timestamptz NOT NULL DEFAULT now()
);
